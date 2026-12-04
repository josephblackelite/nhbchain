package core

import (
	"bytes"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rlp"

	"nhbchain/core/types"
	"nhbchain/crypto"
	"nhbchain/storage"
	statetrie "nhbchain/storage/trie"
)

// Ledger PL-EXT-85: setAccount wrote the whole table of registered usernames to the state on every
// account write, so the work of a transaction grew with the number of names. From
// UsernameIndexWriteOnChangeActivationHeight it writes the table only when the table is not known to
// equal what the state holds. The rule changes work, not state: every test below that compares roots
// runs the same history twice, once under the rule and once the earlier way, and requires the same
// root and the same stored table after every step.

const usernameWriteRuleHeight = uint64(10)

var usernameWriteBlockTime = time.Date(2026, time.December, 4, 12, 0, 0, 0, time.UTC)

// newUsernameWriteProcessor opens a state processor on db at root (nil = the empty state), with the
// rule on from usernameWriteRuleHeight or off, inside a block at the height after it.
func newUsernameWriteProcessor(t *testing.T, db *storage.MemDB, root []byte, ruleOn bool) *StateProcessor {
	t.Helper()
	tr, err := statetrie.NewTrie(db, root)
	if err != nil {
		t.Fatalf("open the trie: %v", err)
	}
	sp, err := NewStateProcessor(tr)
	if err != nil {
		t.Fatalf("new state processor: %v", err)
	}
	var rules ValidatorRules
	if ruleOn {
		rules.UsernameIndexWriteOnChangeActivationHeight = usernameWriteRuleHeight
	}
	sp.SetValidatorRules(rules)
	sp.BeginBlock(usernameWriteRuleHeight+1, usernameWriteBlockTime)
	return sp
}

func usernameWriteAddr(n byte) []byte { return bytes.Repeat([]byte{n}, 20) }

// writeUsernameAccount writes wallet n with a balance and a username ("" = none), the way every
// transaction handler does: through setAccount.
func writeUsernameAccount(t *testing.T, sp *StateProcessor, n byte, balance int64, username string) {
	t.Helper()
	account := &types.Account{BalanceNHB: big.NewInt(balance), BalanceZNHB: big.NewInt(0), Stake: big.NewInt(0), Username: username}
	if err := sp.setAccount(usernameWriteAddr(n), account); err != nil {
		t.Fatalf("setAccount(wallet %d): %v", n, err)
	}
}

func storedUsernameTable(t *testing.T, sp *StateProcessor) []byte {
	t.Helper()
	value, err := sp.Trie.Get(usernameIndexKey)
	if err != nil {
		t.Fatalf("read the stored username table: %v", err)
	}
	return value
}

func decodeUsernameTable(t *testing.T, value []byte) map[string][]byte {
	t.Helper()
	var entries []usernameIndexEntry
	if err := rlp.DecodeBytes(value, &entries); err != nil {
		t.Fatalf("decode the stored username table %x: %v", value, err)
	}
	table := make(map[string][]byte, len(entries))
	for _, entry := range entries {
		table[entry.Username] = entry.Address
	}
	return table
}

// assertSameUsernameState requires the same working root and the same stored table in both.
func assertSameUsernameState(t *testing.T, step string, underRule, earlier *StateProcessor) {
	t.Helper()
	if a, b := underRule.PendingRoot(), earlier.PendingRoot(); a != b {
		t.Fatalf("%s: the state root is %x under the rule and %x written the earlier way", step, a, b)
	}
	if a, b := storedUsernameTable(t, underRule), storedUsernameTable(t, earlier); !bytes.Equal(a, b) {
		t.Fatalf("%s: the stored username table is %x under the rule and %x written the earlier way", step, a, b)
	}
}

// usernameTwins is one history applied to two processors on two databases of their own.
type usernameTwins struct {
	t   *testing.T
	dbs [2]*storage.MemDB
	sp  [2]*StateProcessor // 0: under the rule, 1: the earlier way
}

func newUsernameTwins(t *testing.T) *usernameTwins {
	t.Helper()
	tw := &usernameTwins{t: t}
	for i := range tw.sp {
		db := storage.NewMemDB()
		t.Cleanup(func() { db.Close() })
		tw.dbs[i] = db
		tw.sp[i] = newUsernameWriteProcessor(t, db, nil, i == 0)
	}
	return tw
}

func (tw *usernameTwins) same(step string) {
	tw.t.Helper()
	assertSameUsernameState(tw.t, step, tw.sp[0], tw.sp[1])
}

// each runs fn on both processors and requires them to agree afterwards.
func (tw *usernameTwins) each(step string, fn func(sp *StateProcessor)) {
	tw.t.Helper()
	for _, sp := range tw.sp {
		fn(sp)
	}
	tw.same(step)
}

func (tw *usernameTwins) commit(height uint64, step string) [2]common.Hash {
	tw.t.Helper()
	var roots [2]common.Hash
	for i, sp := range tw.sp {
		root, err := sp.Commit(height)
		if err != nil {
			tw.t.Fatalf("%s: commit: %v", step, err)
		}
		roots[i] = root
	}
	if roots[0] != roots[1] {
		tw.t.Fatalf("%s: the committed root is %x under the rule and %x written the earlier way", step, roots[0], roots[1])
	}
	return roots
}

func usernameOfWallet(n byte) string {
	if n <= 6 {
		return fmt.Sprintf("user%d", n)
	}
	return ""
}

// The whole life of the table, step by step: wallets with no name, registrations, many writes that
// change no name (the ones the rule skips), a rename, a removal, a name that moves, a speculative
// copy, a reset to a committed root, and a restart.
func TestUsernameIndexWriteOnChange_EveryStepGivesTheRootTheEarlierWayGives(t *testing.T) {
	tw := newUsernameTwins(t)

	for n := byte(1); n <= 12; n++ {
		n := n
		tw.each(fmt.Sprintf("a wallet with no name (%d)", n), func(sp *StateProcessor) { writeUsernameAccount(t, sp, n, int64(n)*100, "") })
	}
	for n := byte(1); n <= 6; n++ {
		n := n
		tw.each(fmt.Sprintf("registration of a name (wallet %d)", n), func(sp *StateProcessor) {
			writeUsernameAccount(t, sp, n, int64(n)*100, usernameOfWallet(n))
		})
	}
	for round := int64(1); round <= 3; round++ {
		for n := byte(1); n <= 12; n++ {
			n, round := n, round
			tw.each(fmt.Sprintf("balance of wallet %d, round %d, name unchanged", n, round), func(sp *StateProcessor) {
				writeUsernameAccount(t, sp, n, round*1000+int64(n), usernameOfWallet(n))
			})
		}
	}

	tw.each("a rename (wallet 3)", func(sp *StateProcessor) { writeUsernameAccount(t, sp, 3, 5000, "renamed3") })
	tw.each("a name removed (wallet 4)", func(sp *StateProcessor) { writeUsernameAccount(t, sp, 4, 5000, "") })
	tw.each("a name registered after a removal (wallet 4)", func(sp *StateProcessor) { writeUsernameAccount(t, sp, 4, 5001, "user4b") })
	// A name the table already gives to another wallet: the entry follows the last writer, as it always did.
	tw.each("a name taken over (wallet 7 takes the name of wallet 6)", func(sp *StateProcessor) { writeUsernameAccount(t, sp, 7, 5002, "user6") })
	tw.each("the owner writes again (wallet 6)", func(sp *StateProcessor) { writeUsernameAccount(t, sp, 6, 5003, "user6") })
	tw.each("a wallet that is written with no name again (wallet 9)", func(sp *StateProcessor) { writeUsernameAccount(t, sp, 9, 5004, "") })

	committed := tw.commit(usernameWriteRuleHeight+1, "commit after the history")

	// A speculative copy, as the admission check, the validation of a block and the build of a block make it.
	var copies [2]*StateProcessor
	for i, sp := range tw.sp {
		c, err := sp.Copy()
		if err != nil {
			t.Fatalf("copy: %v", err)
		}
		c.BeginBlock(usernameWriteRuleHeight+2, usernameWriteBlockTime)
		copies[i] = c
	}
	for _, c := range copies {
		writeUsernameAccount(t, c, 2, 7000, "user2")
		writeUsernameAccount(t, c, 30, 1, "fresh30")
	}
	assertSameUsernameState(t, "after writes on the copy", copies[0], copies[1])
	tw.same("the parents after the copies were written")
	for i, sp := range tw.sp {
		if got := sp.PendingRoot(); got != committed[i] {
			t.Fatalf("a write on a copy changed the root of the parent (%x, was %x)", got, committed[i])
		}
	}

	// A table change that a reset then discards. The processor keeps its table (the reset does not reload it), and the
	// next write puts that table into the state, exactly as the earlier way does: the rule must not skip it.
	tw.each("a name registered before a reset (wallet 20)", func(sp *StateProcessor) { writeUsernameAccount(t, sp, 20, 1, "late20") })
	for i, sp := range tw.sp {
		if err := sp.ResetToRoot(committed[i]); err != nil {
			t.Fatalf("reset to the committed root: %v", err)
		}
	}
	tw.same("right after the reset")
	// A speculative copy of a processor that was just reset carries the same doubt about the table.
	var afterReset [2]*StateProcessor
	for i, sp := range tw.sp {
		c, err := sp.Copy()
		if err != nil {
			t.Fatalf("copy after the reset: %v", err)
		}
		c.BeginBlock(usernameWriteRuleHeight+2, usernameWriteBlockTime)
		writeUsernameAccount(t, c, 21, 5, "")
		afterReset[i] = c
	}
	assertSameUsernameState(t, "a write on a copy of a processor that was just reset", afterReset[0], afterReset[1])
	tw.each("a write after the reset (wallet 21)", func(sp *StateProcessor) { writeUsernameAccount(t, sp, 21, 5, "") })
	if _, ok := decodeUsernameTable(t, storedUsernameTable(t, tw.sp[0]))["late20"]; !ok {
		t.Fatal("the stale name was not written after the reset: the earlier way writes the table the processor carries, and the rule must give the same state (if the table is now reloaded on a reset, that is a change of rule of its own)")
	}

	// A restart: a new processor on the same database, at the committed root.
	roots := tw.commit(usernameWriteRuleHeight+3, "commit before the restart")
	for i := range tw.sp {
		tw.sp[i] = newUsernameWriteProcessor(t, tw.dbs[i], roots[i].Bytes(), i == 0)
	}
	tw.same("right after the restart")
	var afterRestart [2]*StateProcessor
	for i, sp := range tw.sp {
		c, err := sp.Copy()
		if err != nil {
			t.Fatalf("copy after the restart: %v", err)
		}
		c.BeginBlock(usernameWriteRuleHeight+4, usernameWriteBlockTime)
		writeUsernameAccount(t, c, 8, 9000, "")
		afterRestart[i] = c
	}
	assertSameUsernameState(t, "a write on a copy of a processor that was just restarted", afterRestart[0], afterRestart[1])
	tw.each("the first write after the restart (wallet 8)", func(sp *StateProcessor) { writeUsernameAccount(t, sp, 8, 9000, "") })
	tw.each("a name after the restart (wallet 22)", func(sp *StateProcessor) { writeUsernameAccount(t, sp, 22, 1, "after22") })
	tw.each("a write after it (wallet 8)", func(sp *StateProcessor) { writeUsernameAccount(t, sp, 8, 9001, "") })
}

// Registrations and transfers as the node executes them, on funded wallets, some with a name.
func TestUsernameIndexWriteOnChange_RealRegistrationsAndTransfersGiveTheSameRoots(t *testing.T) {
	tw := newUsernameTwins(t)
	type wallet struct {
		addr []byte
		key  *crypto.PrivateKey
	}
	wallets := make([]wallet, 4)
	for i := range wallets {
		key := livenessKey(t)
		wallets[i] = wallet{addr: key.PubKey().Address().Bytes(), key: key}
		addr := wallets[i].addr
		tw.each(fmt.Sprintf("fund wallet %d", i), func(sp *StateProcessor) {
			funds := new(big.Int).Mul(big.NewInt(1_000_000), big.NewInt(1e12))
			if err := sp.setAccount(addr, &types.Account{BalanceNHB: funds, BalanceZNHB: big.NewInt(0), Stake: big.NewInt(0)}); err != nil {
				t.Fatalf("fund: %v", err)
			}
		})
	}
	// sign builds the next transaction of wallet i, at the nonce its account holds now.
	sign := func(i int, typ types.TxType, data, to []byte, value int64) *types.Transaction {
		t.Helper()
		account, err := tw.sp[0].getAccount(wallets[i].addr)
		if err != nil {
			t.Fatalf("read wallet %d: %v", i, err)
		}
		return livenessSign(t, wallets[i].key, typ, account.Nonce, data, to, value)
	}
	run := func(step string, tx *types.Transaction) {
		t.Helper()
		var errs [2]error
		for i, sp := range tw.sp {
			_, errs[i] = sp.ExecuteTransaction(tx)
		}
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("%s: the transaction failed (%v under the rule, %v the earlier way), so it proves nothing", step, errs[0], errs[1])
		}
		tw.same(step)
	}
	runRefused := func(step string, tx *types.Transaction) {
		t.Helper()
		var errs [2]error
		for i, sp := range tw.sp {
			_, errs[i] = sp.ExecuteTransaction(tx)
		}
		if errs[0] == nil || errs[1] == nil {
			t.Fatalf("%s: the transaction was accepted (%v under the rule, %v the earlier way)", step, errs[0], errs[1])
		}
		tw.same(step)
	}

	run("register a name (wallet 0)", sign(0, types.TxTypeRegisterIdentity, []byte("realone"), nil, 0))
	run("register a name (wallet 1)", sign(1, types.TxTypeRegisterIdentity, []byte("realtwo"), nil, 0))
	run("a transfer by a named wallet to a named wallet", sign(0, types.TxTypeTransfer, nil, wallets[1].addr, 1_000))
	run("a transfer by a wallet with no name to a named wallet", sign(2, types.TxTypeTransfer, nil, wallets[0].addr, 1_000))
	run("a transfer between two wallets with no name", sign(2, types.TxTypeTransfer, nil, wallets[3].addr, 1_000))
	runRefused("a registration of a taken name", sign(2, types.TxTypeRegisterIdentity, []byte("realone"), nil, 0))
	runRefused("a second registration by a named wallet", sign(0, types.TxTypeRegisterIdentity, []byte("realzero"), nil, 0))
	run("register a name (wallet 3)", sign(3, types.TxTypeRegisterIdentity, []byte("realthree"), nil, 0))
	run("a transfer by a named wallet to a wallet with no name", sign(3, types.TxTypeTransfer, nil, wallets[2].addr, 1_000))
	if got := len(tw.sp[0].usernameToAddr); got != 3 {
		t.Fatalf("the table holds %d names after three registrations", got)
	}
}

// The point of the rule: a write that changes no name does not write the table. The state is given
// a marker in place of the table, which a write of the table would overwrite and a skipped one leaves.
func TestUsernameIndexWriteOnChange_ATableThatDidNotChangeIsNotWritten(t *testing.T) {
	marker := []byte{0xc1, 0x2a}
	for _, tc := range []struct {
		name    string
		ruleOn  bool
		block   uint64 // 0 = no block context
		skipped bool
	}{
		{"under the rule", true, usernameWriteRuleHeight + 1, true},
		{"at the first height of the rule", true, usernameWriteRuleHeight, true},
		{"the earlier way (rule off)", false, usernameWriteRuleHeight + 1, false},
		{"below the height of the rule", true, usernameWriteRuleHeight - 1, false},
		{"with no block context (height 0)", true, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := storage.NewMemDB()
			defer db.Close()
			sp := newUsernameWriteProcessor(t, db, nil, tc.ruleOn)
			if tc.block == 0 {
				sp.EndBlock()
			} else {
				sp.BeginBlock(tc.block, usernameWriteBlockTime)
			}
			writeUsernameAccount(t, sp, 1, 100, "alice")

			if err := sp.Trie.Update(usernameIndexKey, marker); err != nil {
				t.Fatalf("plant the marker: %v", err)
			}
			check := func(step string, wantMarker bool) {
				t.Helper()
				got := storedUsernameTable(t, sp)
				if bytes.Equal(got, marker) != wantMarker {
					t.Fatalf("%s: the stored table is %x (marker kept: %v, want %v)", step, got, bytes.Equal(got, marker), wantMarker)
				}
				if !wantMarker {
					if err := sp.Trie.Update(usernameIndexKey, marker); err != nil { // plant it again for the next step
						t.Fatalf("plant the marker: %v", err)
					}
				}
			}

			writeUsernameAccount(t, sp, 2, 100, "")
			check("a wallet with no name", tc.skipped)
			writeUsernameAccount(t, sp, 1, 200, "alice")
			check("a named wallet written again with the same name", tc.skipped)
			writeUsernameAccount(t, sp, 1, 300, "alice")
			check("the same again", tc.skipped)

			// A change of the table is always written, under any rule.
			writeUsernameAccount(t, sp, 3, 100, "bob")
			table := decodeUsernameTable(t, storedUsernameTable(t, sp))
			if _, ok := table["bob"]; !ok || len(table) != 2 {
				t.Fatalf("a new name was not written to the table: %v", table)
			}
			if tc.ruleOn && tc.block >= usernameWriteRuleHeight && !sp.usernameIndexClean {
				t.Fatal("a write made under the rule left the table marked as not written")
			}
		})
	}
}

// A rename, a removal and a name that moves are changes too: each is written at once.
func TestUsernameIndexWriteOnChange_EveryKindOfChangeIsWritten(t *testing.T) {
	db := storage.NewMemDB()
	defer db.Close()
	sp := newUsernameWriteProcessor(t, db, nil, true)
	writeUsernameAccount(t, sp, 1, 1, "alice")
	writeUsernameAccount(t, sp, 2, 1, "bob")

	steps := []struct {
		name  string
		do    func()
		wants map[string]byte // username -> wallet byte
	}{
		{"a rename", func() { writeUsernameAccount(t, sp, 1, 2, "alicia") }, map[string]byte{"alicia": 1, "bob": 2}},
		{"a removal", func() { writeUsernameAccount(t, sp, 2, 2, "") }, map[string]byte{"alicia": 1}},
		{"a new name", func() { writeUsernameAccount(t, sp, 3, 2, "carol") }, map[string]byte{"alicia": 1, "carol": 3}},
		{"a name that moves to another wallet", func() { writeUsernameAccount(t, sp, 4, 2, "carol") }, map[string]byte{"alicia": 1, "carol": 4}},
	}
	for _, step := range steps {
		step.do()
		table := decodeUsernameTable(t, storedUsernameTable(t, sp))
		if len(table) != len(step.wants) {
			t.Fatalf("%s: the stored table is %v, want %v", step.name, table, step.wants)
		}
		for name, wallet := range step.wants {
			if !bytes.Equal(table[name], usernameWriteAddr(wallet)) {
				t.Fatalf("%s: %q resolves to %x in the stored table, want wallet %d", step.name, name, table[name], wallet)
			}
		}
	}
}

// A reset of the trie, a copy, a rebuilt processor and a load of the table each leave the next write to
// decide from what the state may hold, not from what the processor last wrote.
func TestUsernameIndexWriteOnChange_ResetCopyAndReloadKeepTheFlagHonest(t *testing.T) {
	marker := []byte{0xc1, 0x2a}
	newClean := func(t *testing.T) *StateProcessor {
		t.Helper()
		db := storage.NewMemDB()
		t.Cleanup(func() { db.Close() })
		sp := newUsernameWriteProcessor(t, db, nil, true)
		writeUsernameAccount(t, sp, 1, 100, "alice")
		if !sp.usernameIndexClean {
			t.Fatal("a write under the rule did not leave the table marked as written")
		}
		return sp
	}
	written := func(t *testing.T, sp *StateProcessor) bool {
		t.Helper()
		if err := sp.Trie.Update(usernameIndexKey, marker); err != nil {
			t.Fatalf("plant the marker: %v", err)
		}
		writeUsernameAccount(t, sp, 9, 1, "")
		return !bytes.Equal(storedUsernameTable(t, sp), marker)
	}

	t.Run("a reset to a committed root", func(t *testing.T) {
		sp := newClean(t)
		root, err := sp.Commit(usernameWriteRuleHeight + 1)
		if err != nil {
			t.Fatalf("commit: %v", err)
		}
		if !sp.usernameIndexClean {
			t.Fatal("a commit must not clear the flag: the committed trie holds the same value")
		}
		if err := sp.ResetToRoot(root); err != nil {
			t.Fatalf("reset: %v", err)
		}
		if sp.usernameIndexClean {
			t.Fatal("ResetToRoot left the table marked as written")
		}
		if !written(t, sp) {
			t.Fatal("the write after a reset did not write the table")
		}
		if !sp.usernameIndexClean {
			t.Fatal("the write after a reset did not mark the table as written")
		}
	})

	t.Run("a copy of a processor whose table is marked as written", func(t *testing.T) {
		sp := newClean(t)
		c, err := sp.Copy()
		if err != nil {
			t.Fatalf("copy: %v", err)
		}
		c.BeginBlock(usernameWriteRuleHeight+1, usernameWriteBlockTime)
		if !c.usernameIndexClean {
			t.Fatal("a copy lost the mark of its parent")
		}
		if written(t, c) {
			t.Fatal("a copy whose table is marked as written wrote it again")
		}
	})

	t.Run("a copy of a processor whose table is not marked as written", func(t *testing.T) {
		sp := newClean(t)
		sp.usernameIndexClean = false
		c, err := sp.Copy()
		if err != nil {
			t.Fatalf("copy: %v", err)
		}
		c.BeginBlock(usernameWriteRuleHeight+1, usernameWriteBlockTime)
		if c.usernameIndexClean {
			t.Fatal("a copy took a mark its parent does not have")
		}
		if !written(t, c) {
			t.Fatal("the first write of a copy whose parent had not written the table did not write it")
		}
	})

	t.Run("a copy is independent of its parent", func(t *testing.T) {
		sp := newClean(t)
		c, err := sp.Copy()
		if err != nil {
			t.Fatalf("copy: %v", err)
		}
		c.BeginBlock(usernameWriteRuleHeight+1, usernameWriteBlockTime)
		writeUsernameAccount(t, c, 1, 5, "alicia") // a rename on the copy
		if _, ok := sp.usernameToAddr["alicia"]; ok {
			t.Fatal("a name added on the copy appears in the parent's table")
		}
		if _, ok := sp.usernameToAddr["alice"]; !ok {
			t.Fatal("a name renamed on the copy left the parent's table")
		}
		if !sp.usernameIndexClean {
			t.Fatal("a change on the copy cleared the mark of the parent")
		}
		writeUsernameAccount(t, sp, 2, 5, "bob") // and a change on the parent
		if _, ok := c.usernameToAddr["bob"]; ok {
			t.Fatal("a name added on the parent appears in the copy's table")
		}
	})

	t.Run("a table loaded from the state", func(t *testing.T) {
		sp := newClean(t)
		if err := sp.loadUsernameIndex(); err != nil {
			t.Fatalf("load: %v", err)
		}
		if sp.usernameIndexClean {
			t.Fatal("a table loaded from the state is marked as written: the state may hold bytes the processor would not write")
		}
	})

	t.Run("a rebuilt processor", func(t *testing.T) {
		db := storage.NewMemDB()
		defer db.Close()
		sp := newUsernameWriteProcessor(t, db, nil, true)
		writeUsernameAccount(t, sp, 1, 100, "alice")
		root, err := sp.Commit(usernameWriteRuleHeight + 1)
		if err != nil {
			t.Fatalf("commit: %v", err)
		}
		again := newUsernameWriteProcessor(t, db, root.Bytes(), true)
		if again.usernameIndexClean {
			t.Fatal("a new processor starts with the table marked as written")
		}
		if !written(t, again) {
			t.Fatal("the first write of a new processor did not write the table")
		}
	})
}

// A write that changes no name leaves the table, the flag and the state as they were, also when the
// wallet written has a name.
func TestUsernameIndexWriteOnChange_AnUnchangedEntryDoesNotChangeTheTable(t *testing.T) {
	db := storage.NewMemDB()
	defer db.Close()
	sp := newUsernameWriteProcessor(t, db, nil, true)
	writeUsernameAccount(t, sp, 1, 100, "alice")
	before := sp.usernameToAddr["alice"]
	sp.setUsernameMapping("alice", usernameWriteAddr(1))
	if !sp.usernameIndexClean {
		t.Fatal("setting an entry to the value it has marked the table as changed")
	}
	sp.deleteUsernameMapping("nobody")
	if !sp.usernameIndexClean {
		t.Fatal("deleting an entry that is not there marked the table as changed")
	}
	if !bytes.Equal(sp.usernameToAddr["alice"], before) {
		t.Fatal("the entry changed")
	}
	sp.setUsernameMapping("alice", usernameWriteAddr(2))
	if sp.usernameIndexClean {
		t.Fatal("setting an entry to another wallet left the table marked as written")
	}
	sp.usernameIndexClean = true
	sp.deleteUsernameMapping("alice")
	if sp.usernameIndexClean {
		t.Fatal("deleting an entry left the table marked as written")
	}
}

// The table is shared by a processor and its copies. A copy takes the map of its parent instead of copying every entry, so
// it costs the same however many names are registered; a change of the table on either side replaces that side's map and
// reaches no other processor.
func TestUsernameIndexWriteOnChange_ACopyHoldsTheTableOfItsParentAndNoChangeReachesAnotherProcessor(t *testing.T) {
	tableOf := func(sp *StateProcessor) uintptr { return reflect.ValueOf(sp.usernameToAddr).Pointer() }
	requireTable := func(t *testing.T, what string, sp *StateProcessor, want map[string]byte) {
		t.Helper()
		got := make(map[string]string, len(sp.usernameToAddr))
		for name, addr := range sp.usernameToAddr {
			got[name] = fmt.Sprintf("%x", addr)
		}
		if len(got) != len(want) {
			t.Fatalf("%s: the table is %v, want %v", what, got, want)
		}
		for name, wallet := range want {
			if got[name] != fmt.Sprintf("%x", usernameWriteAddr(wallet)) {
				t.Fatalf("%s: %q resolves to %q, want wallet %d (table %v)", what, name, got[name], wallet, got)
			}
		}
	}
	newParent := func(t *testing.T) *StateProcessor {
		t.Helper()
		db := storage.NewMemDB()
		t.Cleanup(func() { db.Close() })
		sp := newUsernameWriteProcessor(t, db, nil, true)
		writeUsernameAccount(t, sp, 1, 100, "alice")
		writeUsernameAccount(t, sp, 2, 100, "bob")
		return sp
	}
	copyOf := func(t *testing.T, sp *StateProcessor) *StateProcessor {
		t.Helper()
		c, err := sp.Copy()
		if err != nil {
			t.Fatalf("copy: %v", err)
		}
		c.BeginBlock(usernameWriteRuleHeight+1, usernameWriteBlockTime)
		return c
	}
	original := map[string]byte{"alice": 1, "bob": 2}
	changes := []struct {
		name string
		do   func(t *testing.T, sp *StateProcessor)
		want map[string]byte
	}{
		{"a registration", func(t *testing.T, sp *StateProcessor) { writeUsernameAccount(t, sp, 3, 1, "carol") }, map[string]byte{"alice": 1, "bob": 2, "carol": 3}},
		{"a rename", func(t *testing.T, sp *StateProcessor) { writeUsernameAccount(t, sp, 1, 1, "alicia") }, map[string]byte{"alicia": 1, "bob": 2}},
		{"a removal", func(t *testing.T, sp *StateProcessor) { writeUsernameAccount(t, sp, 2, 1, "") }, map[string]byte{"alice": 1}},
		{"a name that moves", func(t *testing.T, sp *StateProcessor) { writeUsernameAccount(t, sp, 4, 1, "bob") }, map[string]byte{"alice": 1, "bob": 4}},
	}

	t.Run("a copy holds the table of its parent, not a copy of it", func(t *testing.T) {
		sp := newParent(t)
		c := copyOf(t, sp)
		if tableOf(c) != tableOf(sp) {
			t.Fatal("a copy has a table of its own: the work of a copy grows with the number of names")
		}
		requireTable(t, "the copy", c, original)
		requireTable(t, "the parent", sp, original)
	})

	for _, change := range changes {
		change := change
		t.Run(change.name+" on the copy", func(t *testing.T) {
			sp := newParent(t)
			c := copyOf(t, sp)
			parentTable := tableOf(sp)
			change.do(t, c)
			requireTable(t, "the copy", c, change.want)
			requireTable(t, "the parent", sp, original)
			if tableOf(sp) != parentTable {
				t.Fatal("a change on the copy replaced the table of the parent")
			}
			if tableOf(c) == tableOf(sp) {
				t.Fatal("a change on the copy was made in the table the parent holds")
			}
		})
		t.Run(change.name+" on the parent after the copy", func(t *testing.T) {
			sp := newParent(t)
			c := copyOf(t, sp)
			copyTable := tableOf(c)
			change.do(t, sp)
			requireTable(t, "the parent", sp, change.want)
			requireTable(t, "the copy", c, original)
			if tableOf(c) != copyTable {
				t.Fatal("a change on the parent replaced the table of the copy")
			}
			if tableOf(sp) == tableOf(c) {
				t.Fatal("a change on the parent was made in the table the copy holds")
			}
		})
	}

	t.Run("a copy of a copy, and two copies of one parent", func(t *testing.T) {
		sp := newParent(t)
		a := copyOf(t, sp)
		b := copyOf(t, sp)
		aa := copyOf(t, a)
		writeUsernameAccount(t, aa, 5, 1, "dave")
		requireTable(t, "the copy of the copy", aa, map[string]byte{"alice": 1, "bob": 2, "dave": 5})
		requireTable(t, "the copy it was made from", a, original)
		requireTable(t, "the other copy", b, original)
		requireTable(t, "the parent", sp, original)
		writeUsernameAccount(t, a, 6, 1, "erin")
		requireTable(t, "the copy after its own change", a, map[string]byte{"alice": 1, "bob": 2, "erin": 6})
		requireTable(t, "the copy made from it before that change", aa, map[string]byte{"alice": 1, "bob": 2, "dave": 5})
		requireTable(t, "the other copy again", b, original)
		requireTable(t, "the parent again", sp, original)
		writeUsernameAccount(t, b, 1, 1, "")
		requireTable(t, "the other copy after a removal", b, map[string]byte{"bob": 2})
		requireTable(t, "the first copy after it", a, map[string]byte{"alice": 1, "bob": 2, "erin": 6})
		requireTable(t, "the parent after it", sp, original)
	})

	t.Run("a write that changes no name keeps the table, on the parent and on a copy", func(t *testing.T) {
		sp := newParent(t)
		c := copyOf(t, sp)
		shared := tableOf(sp)
		writeUsernameAccount(t, sp, 1, 5, "alice")
		writeUsernameAccount(t, sp, 9, 5, "")
		writeUsernameAccount(t, c, 2, 5, "bob")
		writeUsernameAccount(t, c, 9, 5, "")
		if tableOf(sp) != shared || tableOf(c) != shared {
			t.Fatal("a write that changed no name built a new table")
		}
	})

	t.Run("a registration executed on a copy, as the admission check executes it", func(t *testing.T) {
		sp := newParent(t)
		key := livenessKey(t)
		funds := new(big.Int).Mul(big.NewInt(1_000_000), big.NewInt(1e12))
		if err := sp.setAccount(key.PubKey().Address().Bytes(), &types.Account{BalanceNHB: funds, BalanceZNHB: big.NewInt(0), Stake: big.NewInt(0)}); err != nil {
			t.Fatalf("fund: %v", err)
		}
		storedBefore := append([]byte(nil), storedUsernameTable(t, sp)...)
		c := copyOf(t, sp)
		tx := livenessSign(t, key, types.TxTypeRegisterIdentity, 0, []byte("simulated"), nil, 0)
		if _, err := c.ExecuteTransaction(tx); err != nil {
			t.Fatalf("the registration failed on the copy: %v", err)
		}
		if _, ok := c.ResolveUsername("simulated"); !ok {
			t.Fatal("the copy does not resolve the name it registered")
		}
		if _, ok := sp.ResolveUsername("simulated"); ok {
			t.Fatal("a registration simulated on a copy reached the table of the parent")
		}
		requireTable(t, "the parent", sp, original)
		if !bytes.Equal(storedUsernameTable(t, sp), storedBefore) {
			t.Fatal("a registration simulated on a copy reached the stored table of the parent")
		}
	})

	t.Run("an address handed out by ResolveUsername is a copy", func(t *testing.T) {
		sp := newParent(t)
		c := copyOf(t, sp)
		got, ok := sp.ResolveUsername("alice")
		if !ok || !bytes.Equal(got, usernameWriteAddr(1)) {
			t.Fatalf("alice resolves to %x (found %v)", got, ok)
		}
		for i := range got {
			got[i] ^= 0xff
		}
		for what, holder := range map[string]*StateProcessor{"the parent": sp, "the copy": c} {
			again, ok := holder.ResolveUsername("alice")
			if !ok || !bytes.Equal(again, usernameWriteAddr(1)) {
				t.Fatalf("%s: a caller that changed the address it was given changed the table (alice now resolves to %x)", what, again)
			}
		}
	})

	t.Run("a table loaded from the state is built apart from the map a copy holds", func(t *testing.T) {
		sp := newParent(t)
		c := copyOf(t, sp)
		encoded, err := rlp.EncodeToBytes([]usernameIndexEntry{{Username: "zed", Address: usernameWriteAddr(9)}})
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if err := sp.Trie.Update(usernameIndexKey, encoded); err != nil {
			t.Fatalf("plant the table: %v", err)
		}
		if err := sp.loadUsernameIndex(); err != nil {
			t.Fatalf("load: %v", err)
		}
		requireTable(t, "the parent after the load", sp, map[string]byte{"zed": 9})
		requireTable(t, "the copy made before the load", c, original)
	})
}

// What the proof above rests on: the value under usernameIndexKey changes only through
// persistUsernameIndex, the table changes only through the two helpers (and is built by
// loadUsernameIndex), no table is changed in place (a processor and its copies share the
// map), and every reset of the trie clears the flag. A new writer, a new reset, a new line
// that names the table or a moved line fails here, not on a validator.
func TestUsernameIndexWriteOnChange_NoOtherWriterOfTheKeyOrTheTableExists(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("list the package: %v", err)
	}
	// A table is never changed in place, in any function: the field is replaced, never written through.
	inPlace := regexp.MustCompile(`usernameToAddr\[[^\]]*\]\s*=[^=]|delete\(\s*[\w.]*usernameToAddr|\bclear\(\s*[\w.]*usernameToAddr`)
	// The field is replaced only by the two helpers, the load and the constructor.
	replace := regexp.MustCompile(`usernameToAddr\s*=\s`)
	// Every line of the package (tests excepted) that names the table, as it stands. A line that is not here is a new use
	// of the table, and a new use is read for a write through the map before it is added.
	knownUses := map[string]int{
		"usernameToAddr map[string][]byte":                                                  1, // the field
		"usernameToAddr: make(map[string][]byte),":                                          1, // the constructor
		"usernameToAddr: sp.usernameToAddr,":                                                1, // Copy hands the copy the map
		"if _, ok := sp.usernameToAddr[normalized]; ok {":                                   1, // applyRegisterIdentity: a name that is taken
		"sp.usernameToAddr = table":                                                         1, // loadUsernameIndex
		"entries := make([]usernameIndexEntry, 0, len(sp.usernameToAddr))":                  1, // persistUsernameIndex
		"for username, addr := range sp.usernameToAddr {":                                   1, // persistUsernameIndex
		"addr, ok := sp.usernameToAddr[trimmed]":                                            1, // ResolveUsername (copies the address out)
		"if current, ok := sp.usernameToAddr[username]; ok && bytes.Equal(current, addr) {": 1, // setUsernameMapping
		"next := cloneUsernameTable(sp.usernameToAddr, 1)":                                  1, // setUsernameMapping
		"next := cloneUsernameTable(sp.usernameToAddr, 0)":                                  1, // deleteUsernameMapping
		"sp.usernameToAddr = next":                                                          2, // setUsernameMapping, deleteUsernameMapping
		"if _, ok := sp.usernameToAddr[username]; !ok {":                                    1, // deleteUsernameMapping
	}
	seenUses := map[string]int{}
	keyWrite := regexp.MustCompile(`\.(Update|TryUpdate|Delete)\(\s*usernameIndexKey`)
	reset := regexp.MustCompile(`\bTrie\.Reset\(`)
	scanned := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		scanned++
		lines := strings.Split(string(raw), "\n")
		currentFunc := ""
		for i, line := range lines {
			if strings.HasPrefix(line, "func ") {
				currentFunc = line
			}
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "//") {
				continue
			}
			if strings.Contains(line, "usernameToAddr") {
				normalized := strings.Join(strings.Fields(line), " ")
				if cut := strings.Index(normalized, " //"); cut >= 0 {
					normalized = normalized[:cut]
				}
				seenUses[normalized]++
				if knownUses[normalized] == 0 {
					t.Errorf("%s:%d is a use of the username table that this test does not know: %s (read it for a write through the map, then add it to knownUses)", file, i+1, trimmed)
				}
			}
			if inPlace.MatchString(line) {
				t.Errorf("%s:%d changes the username table in place; a processor and its copies share the map, so a change replaces it: %s", file, i+1, trimmed)
			}
			if replace.MatchString(line) {
				allowed := (file == "username_index_write.go" && (strings.Contains(currentFunc, ") setUsernameMapping(") || strings.Contains(currentFunc, ") deleteUsernameMapping("))) ||
					(file == "state_transition.go" && strings.Contains(currentFunc, ") loadUsernameIndex("))
				if !allowed {
					t.Errorf("%s:%d replaces the username table outside setUsernameMapping, deleteUsernameMapping and the load: %s", file, i+1, trimmed)
				}
			}
			if keyWrite.MatchString(line) {
				if !(file == "state_transition.go" && strings.Contains(currentFunc, ") persistUsernameIndex(")) {
					t.Errorf("%s:%d writes usernameIndexKey outside persistUsernameIndex: %s", file, i+1, trimmed)
				}
			}
			if reset.MatchString(line) {
				cleared := false
				for j := i + 1; j < len(lines) && j <= i+8; j++ {
					if strings.Contains(lines[j], "usernameIndexClean = false") {
						cleared = true
						break
					}
				}
				if !cleared {
					t.Errorf("%s:%d resets the trie and does not clear usernameIndexClean in the lines after it: %s", file, i+1, trimmed)
				}
			}
		}
	}
	if scanned < 50 {
		t.Fatalf("scanned only %d source files: the test is not looking at the package", scanned)
	}
	for use, want := range knownUses {
		if seenUses[use] != want {
			t.Errorf("the line %q was expected %d time(s) in the package and was found %d time(s): a use of the username table was added, removed or moved", use, want, seenUses[use])
		}
	}
}

// core/state has a second writer of the key, ResetUsernameIndex, that the processor knows nothing about. It
// has no caller outside tests; a caller added to any package of the repository fails here.
func TestUsernameIndexWriteOnChange_NothingCallsResetUsernameIndex(t *testing.T) {
	call := regexp.MustCompile(`\.ResetUsernameIndex\(`)
	scanned := 0
	err := filepath.WalkDir("..", func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", "node_modules", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		scanned++
		for i, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			if call.MatchString(line) {
				t.Errorf("%s:%d calls ResetUsernameIndex, a writer of the username table key the processor does not know about: %s", path, i+1, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the repository: %v", err)
	}
	if scanned < 200 {
		t.Fatalf("scanned only %d source files: the test is not looking at the repository", scanned)
	}
}

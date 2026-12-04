package core

import (
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/rlp"

	"nhbchain/core/types"
)

// Ledger PL-EXT-118 said that a read of an account stored in the encoding that came before the state account would migrate it by writing (the state
// account, the metadata and the username index) under the read side of the state lock. loadStateAccount does call migrateLegacyAccount for an account
// that decodes as types.Account but is neither the state account nor its slim form. These tests show that this branch cannot be reached: types.Account
// cannot be decoded from RLP at all (it holds fields that RLP does not serialise, such as the int64 of its staking rewards), so an account in any other
// encoding makes the load fail with an error, a read returns that error, and nothing is written. They pin that property: if the account type ever becomes
// decodable, the first test fails and the read path has to be made write-free (read through a copy) before the migration can be reached by a read.

func TestTheAccountTypeCannotBeDecodedFromRLPSoTheLegacyMigrationIsNotReachable(t *testing.T) {
	for _, input := range [][]byte{{0xc0}, {0xc4, 0x01, 0x02, 0x03, 0x04}} {
		err := rlp.DecodeBytes(input, new(types.Account))
		if err == nil {
			t.Fatalf("types.Account decodes from RLP input %x: loadStateAccount can now migrate an account by a read (ledger PL-EXT-118); make the read path write-free first", input)
		}
		if !strings.Contains(err.Error(), "not RLP-serializable") {
			t.Fatalf("input %x: the decode failed for another reason than the type, so the branch may be reachable after all: %v", input, err)
		}
	}
}

func TestReadOfAnAccountInAnUnknownEncodingFailsAndWritesNothing(t *testing.T) {
	sp := newStakingStateProcessor(t)
	node := &Node{state: sp}
	addr := []byte{0xC0, 0xDE, 0x01, 0x18, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01}

	// A list of seven items: neither the four of the state account nor the four of the slim form, the shape an older account encoding had.
	old, err := rlp.EncodeToBytes([]interface{}{uint64(7), big.NewInt(1234), big.NewInt(55), big.NewInt(0), big.NewInt(0), big.NewInt(0), "legacyreader"})
	if err != nil {
		t.Fatalf("encode the old-shape account: %v", err)
	}
	if err := sp.Trie.Update(accountStateKey(addr), old); err != nil {
		t.Fatalf("store the old-shape account: %v", err)
	}
	rootBefore := sp.Trie.Hash()
	usernamesBefore := len(sp.usernameToAddr)

	for i := 0; i < 3; i++ {
		if _, err := node.GetAccount(addr); err == nil {
			t.Fatalf("read %d of an account in an unknown encoding returned no error", i)
		}
	}
	if got := sp.Trie.Hash(); got != rootBefore {
		t.Fatalf("a failed read changed the working state root from %x to %x", rootBefore, got)
	}
	if got := len(sp.usernameToAddr); got != usernamesBefore {
		t.Fatalf("a failed read changed the username index (%d entries, was %d)", got, usernamesBefore)
	}
}

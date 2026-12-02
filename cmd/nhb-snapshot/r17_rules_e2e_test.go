package main

// Release R17 rehearsal (opt-in: NHB_SNAPSHOT_E2E=1, like the other end-to-end proofs of this package): the config-only switch-on of three chain rules,
// done the way it is done on the validators, on a real-process local network of two validators of equal stake (every node a separate nhb process).
//
//	P0  both nodes start with a settings file that does NOT name the five R17 settings (the live file does not name them either); the first epoch passes.
//	P1  rules off: a sponsored transfer signed the legacy way (sponsor signs tx.Hash()) is included.
//	P2  the release: both nodes are stopped, the same five lines are inserted after the ZNHBCurveScaleFactor line of both files, both are started again.
//	    The settings digest root both log changes and is the same on both; no "different consensus settings" line.
//	P3  before the height: the legacy sponsored transfer is still included (a rule applies only from its height).
//	P4  from the height: a legacy-signed sponsored transfer is not included, a sender-bound sponsored transfer and a plain transfer are, no "state root mismatch"
//	    line on either node, and the two nodes hold the same block hash at a common height afterwards.
//
// The three settings and their sizes (the owner's "go R17" of 2026-12-03): EscrowEnvelopeChainBindingActivationHeight, PaymasterSponsorBindingActivationHeight and
// LendingRefPriceGuardsActivationHeight at one height H, LendingRefPriceMaxAheadSeconds = 300, LendingRefPriceMaxAgeSeconds = 3600.
// The escrow-envelope and reference-price refusals are proved by the core package tests (core/escrow_envelope_chain_test.go, core/lending_refprice_guards_test.go);
// this test proves the real-process path: the released binary parses the lines, both nodes agree on the digest, and the chain goes through the height.
//
//	NHB_SNAPSHOT_E2E=1 NHB_TEST_BASH="C:/Program Files/Git/bin/bash.exe" NHB_SNAPSHOT_E2E_TIMEOUT=1s go test ./cmd/nhb-snapshot -run TestR17RulesRealProcesses -v -timeout 40m
//
// Results are appended to $NHB_SNAPSHOT_E2E_DIR/r17-summary.txt.

import (
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	ethcrypto "github.com/ethereum/go-ethereum/crypto"

	"nhbchain/core/types"
	"nhbchain/crypto"
)

var r17Summary string

func r17Log(t *testing.T, format string, args ...any) {
	t.Helper()
	line := fmt.Sprintf(format, args...)
	t.Log(line)
	f, err := os.OpenFile(r17Summary, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err == nil {
		fmt.Fprintln(f, line)
		f.Close()
	}
}

func r17Edit(t *testing.T, n *e2eNode, edit func(string) string) {
	t.Helper()
	raw, err := os.ReadFile(n.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(n.cfgPath, []byte(edit(strings.ReplaceAll(string(raw), "\r\n", "\n"))), 0o644); err != nil {
		t.Fatal(err)
	}
}

func r17Peers(t *testing.T, n *e2eNode, peers ...*e2eNode) {
	t.Helper()
	var quoted []string
	for _, p := range peers {
		quoted = append(quoted, fmt.Sprintf(`"127.0.0.1:%d"`, p.p2p))
	}
	list := strings.Join(quoted, ", ")
	r17Edit(t, n, func(s string) string {
		s = setLine(t, s, `(?m)^  Bootnodes = \[.*\]`, "  Bootnodes = ["+list+"]")
		return setLine(t, s, `(?m)^  PersistentPeers = \[.*\]`, "  PersistentPeers = ["+list+"]")
	})
}

var r17Keys = []string{
	"EscrowEnvelopeChainBindingActivationHeight",
	"PaymasterSponsorBindingActivationHeight",
	"LendingRefPriceGuardsActivationHeight",
	"LendingRefPriceMaxAheadSeconds",
	"LendingRefPriceMaxAgeSeconds",
}

// r17Strip removes the five settings from a settings file (the shipped template names them with 0; the live files do not name them).
func r17Strip(t *testing.T, s string) string {
	t.Helper()
	for _, k := range r17Keys {
		re := regexp.MustCompile(`(?m)^` + k + ` = .*\n`)
		if !re.MatchString(s) {
			t.Fatalf("the template has no %s line to strip", k)
		}
		s = re.ReplaceAllString(s, "")
	}
	return s
}

// r17Insert adds the five lines after the single ZNHBCurveScaleFactor line, the anchor the production edit uses, and checks that the anchor sits before the first table.
func r17Insert(t *testing.T, s string, height uint64) string {
	t.Helper()
	anchor := regexp.MustCompile(`(?m)^ZNHBCurveScaleFactor = .*\n`)
	if len(anchor.FindAllStringIndex(s, -1)) != 1 {
		t.Fatal("the anchor line ZNHBCurveScaleFactor must appear exactly once")
	}
	loc := anchor.FindStringIndex(s)
	if table := regexp.MustCompile(`(?m)^\[`).FindStringIndex(s); table == nil || table[0] < loc[1] {
		t.Fatal("the anchor must sit before the first table header")
	}
	add := fmt.Sprintf("EscrowEnvelopeChainBindingActivationHeight = %d\nPaymasterSponsorBindingActivationHeight = %d\nLendingRefPriceGuardsActivationHeight = %d\nLendingRefPriceMaxAheadSeconds = 300\nLendingRefPriceMaxAgeSeconds = 3600\n", height, height, height)
	return s[:loc[1]] + add + s[loc[1]:]
}

var r17Root = regexp.MustCompile(`"root":"([0-9a-f]+)"`)

// r17DigestRoot is the settings-digest root the node logged at its newest start.
func r17DigestRoot(n *e2eNode) string {
	raw, _ := os.ReadFile(n.logPath)
	root := ""
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.Contains(l, "Consensus settings digest") {
			if m := r17Root.FindStringSubmatch(l); m != nil {
				root = m[1]
			}
		}
	}
	return root
}

func r17Tx(t *testing.T, e *e2eEnv, fromName string, to []byte, sponsorName string, bound bool, nonce uint64) *types.Transaction {
	t.Helper()
	from, err := crypto.PrivateKeyFromBytes(e.keys[fromName].raw)
	if err != nil {
		t.Fatal(err)
	}
	value, _ := new(big.Int).SetString("100000000000000000000", 10)
	tx := &types.Transaction{ChainID: types.NHBChainID(), Type: types.TxTypeTransfer, Nonce: nonce, To: append([]byte(nil), to...), Value: value, GasLimit: 21000, GasPrice: big.NewInt(1)}
	var sponsor *crypto.PrivateKey
	if sponsorName != "" {
		sponsor, err = crypto.PrivateKeyFromBytes(e.keys[sponsorName].raw)
		if err != nil {
			t.Fatal(err)
		}
		tx.Paymaster = append([]byte(nil), sponsor.PubKey().Address().Bytes()...)
	}
	if err := tx.Sign(from.PrivateKey); err != nil {
		t.Fatal(err)
	}
	if sponsor != nil {
		if bound {
			if err := tx.SignPaymasterBound(sponsor.PrivateKey, from.PubKey().Address().Bytes()); err != nil {
				t.Fatal(err)
			}
		} else {
			hash, err := tx.Hash()
			if err != nil {
				t.Fatal(err)
			}
			sig, err := ethcrypto.Sign(hash, sponsor.PrivateKey)
			if err != nil {
				t.Fatal(err)
			}
			tx.PaymasterR = new(big.Int).SetBytes(sig[:32])
			tx.PaymasterS = new(big.Int).SetBytes(sig[32:64])
			tx.PaymasterV = new(big.Int).SetUint64(uint64(sig[64]) + 27)
		}
	}
	return tx
}

func TestR17RulesRealProcesses(t *testing.T) {
	e2eEnabled(t)
	e := newE2EEnv(t)
	r17Summary = filepath.Join(e.dir, "r17-summary.txt")
	r17Log(t, "=== R17 rehearsal, %s", time.Now().Format(time.RFC3339))
	e.mintToken()

	raw, err := os.ReadFile(e.genesis)
	if err != nil {
		t.Fatal(err)
	}
	var g map[string]any
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	g["validators"] = append(g["validators"].([]any), map[string]any{"address": e.keys["follower"].addr, "power": 10, "moniker": "validator-2"})
	alloc := g["alloc"].(map[string]any)
	for _, name := range []string{"validator", "follower", "second"} {
		alloc[e.keys[name].addr] = map[string]any{"NHB": "1000000000000000000000", "ZNHB": "200000000000000000000000"}
	}
	out, _ := json.MarshalIndent(g, "", "  ")
	if err := os.WriteFile(e.genesis, out, 0o644); err != nil {
		t.Fatal(err)
	}

	stake := "20000000000000000000000"
	n1 := e.newNode("v1", e.keys["validator"], filepath.Join(e.dir, "v1-data"), nil, "1s", "")
	n2 := e.newNode("v2", e.keys["follower"], filepath.Join(e.dir, "v2-data"), nil, "1s", "")
	for _, n := range []*e2eNode{n1, n2} {
		r17Edit(t, n, func(s string) string { return r17Strip(t, s) })
	}
	r17Peers(t, n1, n2)
	r17Peers(t, n2, n1)
	n1.start()
	n2.start()
	e.waitUntil("v1 to produce blocks", 3*time.Minute, n1, func() bool { return n1.height() >= 3 })
	for _, p := range []struct {
		via  *e2eNode
		name string
	}{{n1, "validator"}, {n2, "follower"}} {
		o, err := e.runCLI(p.via, "register-validator", stake, e.keys[p.name].path)
		r17Log(t, "register-validator %s: err=%v out=%s", p.name, err, strings.TrimSpace(o))
	}
	e.waitUntil("height 115 (past the first epoch boundary)", 6*time.Minute, n1, func() bool { return n1.height() >= 115 })
	root0a, root0b := r17DigestRoot(n1), r17DigestRoot(n2)
	r17Log(t, "P0 settings not named; heights v1 %d v2 %d; digest root v1 %s v2 %s", n1.height(), n2.height(), root0a, root0b)
	if root0a == "" || root0a != root0b {
		t.Fatalf("P0: the two nodes must log the same non-empty digest root (v1 %q, v2 %q)", root0a, root0b)
	}

	bobAddr, err := crypto.DecodeAddress(e.keys["bob"].addr)
	if err != nil {
		t.Fatal(err)
	}
	mismatches := func() int { return n1.logCount("state root mismatch") + n2.logCount("state root mismatch") }

	// send submits tx to v1 and waits up to wait for bob's nonce to move; it returns whether it was included.
	send := func(label string, tx *types.Transaction, nonce uint64, wait time.Duration) bool {
		if err := e.sendSigned(n1, tx); err != nil {
			r17Log(t, "[%s] nhb_sendTransaction refused: %v", label, err)
			return false
		}
		h1, h2 := n1.height(), n2.height()
		start := time.Now()
		for time.Since(start) < wait {
			time.Sleep(2 * time.Second)
			if a, err := n1.account(e.keys["bob"].addr); err == nil && a.Nonce > nonce {
				r17Log(t, "[%s] accepted and included after %s (heights v1 %d->%d, v2 %d->%d)", label, time.Since(start).Round(time.Second), h1, n1.height(), h2, n2.height())
				return true
			}
		}
		r17Log(t, "[%s] accepted by the RPC but NOT included within %s (heights v1 %d->%d, v2 %d->%d)", label, wait, h1, n1.height(), h2, n2.height())
		return false
	}
	bobNonce := func() uint64 {
		a, err := n1.account(e.keys["bob"].addr)
		if err != nil {
			t.Fatalf("read bob: %v", err)
		}
		return a.Nonce
	}

	// P1: rules off.
	nonce := bobNonce()
	if !send("P1 legacy sponsored, rules off", r17Tx(t, e, "bob", bobAddr.Bytes(), "alice", false, nonce), nonce, 75*time.Second) {
		t.Fatal("P1: the legacy sponsored transfer must be included while the rule is off")
	}

	// P2: the release. H is far enough ahead for a restart and a send to pass before it.
	h := n1.height()
	if h2 := n2.height(); h2 > h {
		h = h2
	}
	height := h + 140
	r17Log(t, "P2 release: both nodes stopped at heights v1 %d v2 %d; H = %d", n1.height(), n2.height(), height)
	n1.kill()
	n2.kill()
	for _, n := range []*e2eNode{n1, n2} {
		r17Edit(t, n, func(s string) string { return r17Insert(t, s, height) })
	}
	a, _ := os.ReadFile(n1.cfgPath)
	b, _ := os.ReadFile(n2.cfgPath)
	for _, k := range r17Keys {
		la, lb := r17Line(string(a), k), r17Line(string(b), k)
		r17Log(t, "  v1 %s | v2 %s", la, lb)
		if la == "" || la[strings.Index(la, "="):] != lb[strings.Index(lb, "="):] {
			t.Fatalf("the two files must carry the same %s line", k)
		}
	}
	n1.start()
	n2.start()
	start := n1.height()
	e.waitUntil("both nodes to resume after the release restart", 3*time.Minute, n1, func() bool { return n1.height() >= start+3 && n2.height() >= n1.height()-3 })
	root1a, root1b := r17DigestRoot(n1), r17DigestRoot(n2)
	r17Log(t, "P2 restarted: heights v1 %d v2 %d; digest root v1 %s v2 %s (before: %s)", n1.height(), n2.height(), root1a, root1b, root0a)
	if root1a == "" || root1a != root1b {
		t.Fatalf("P2: the two nodes must log the same digest root after the release (v1 %q, v2 %q)", root1a, root1b)
	}
	if root1a == root0a {
		t.Fatal("P2: the digest root must change when the settings change")
	}
	if n := n1.logCount("different consensus settings") + n2.logCount("different consensus settings"); n != 0 {
		t.Fatalf("P2: %d 'different consensus settings' lines", n)
	}

	// P3: before the height.
	nonce = bobNonce()
	if n1.height() >= height-5 {
		t.Fatalf("P3: the height is too close (tip %d, H %d); raise the margin", n1.height(), height)
	}
	if !send("P3 legacy sponsored, before H", r17Tx(t, e, "bob", bobAddr.Bytes(), "alice", false, nonce), nonce, 75*time.Second) {
		t.Fatal("P3: before the height the old rule still holds, the legacy sponsored transfer must be included")
	}

	// P4: from the height.
	e.waitUntil(fmt.Sprintf("both nodes past H=%d", height), 8*time.Minute, n1, func() bool { return n1.height() >= height+3 && n2.height() >= height+3 })
	mm := mismatches()
	r17Log(t, "P4 past H: heights v1 %d v2 %d", n1.height(), n2.height())
	nonce = bobNonce()
	if send("P4 legacy sponsored, from H", r17Tx(t, e, "bob", bobAddr.Bytes(), "alice", false, nonce), nonce, 40*time.Second) {
		t.Errorf("P4: the legacy sponsored transfer was included after the height")
	}
	if got := bobNonce(); got != nonce {
		t.Errorf("P4: bob's nonce moved from %d to %d without a valid transaction", nonce, got)
	}
	if !send("P4 sender-bound sponsored, from H", r17Tx(t, e, "bob", bobAddr.Bytes(), "alice", true, nonce), nonce, 75*time.Second) {
		t.Errorf("P4: the sender-bound sponsored transfer must be included")
	}
	nonce = bobNonce()
	if !send("P4 plain, from H", r17Tx(t, e, "bob", bobAddr.Bytes(), "", false, nonce), nonce, 75*time.Second) {
		t.Errorf("P4: the plain transfer must be included")
	}
	// the two nodes hold the same block at a common height, and nothing disagreed.
	e.waitUntil("both nodes to move on", 2*time.Minute, n1, func() bool { return n1.height() >= height+15 && n2.height() >= height+15 })
	roots := func(n *e2eNode) map[uint64]string {
		out := map[uint64]string{}
		raw, err := n.call("nhb_getLatestBlocks", 12)
		if err != nil {
			return out
		}
		var blocks []struct {
			Header struct {
				Height    uint64 `json:"height"`
				StateRoot string `json:"stateRoot"`
			} `json:"Header"`
		}
		_ = json.Unmarshal(raw, &blocks)
		for _, b := range blocks {
			out[b.Header.Height] = b.Header.StateRoot
		}
		return out
	}
	r1, r2 := roots(n1), roots(n2)
	same, differ := 0, 0
	for h, root := range r1 {
		if other, ok := r2[h]; ok {
			if other == root && root != "" {
				same++
			} else {
				differ++
			}
		}
	}
	r17Log(t, "P4 the newest 12 blocks of each node: %d heights in common with the same state root, %d that differ; new 'state root mismatch' lines: %d; total %d", same, differ, mismatches()-mm, mismatches())
	if same == 0 || differ != 0 {
		t.Errorf("P4: the nodes must share heights with equal state roots (same %d, differ %d)", same, differ)
	}
	if mismatches() != 0 {
		t.Errorf("P4: %d 'state root mismatch' lines on the two nodes", mismatches())
	}
	r17Log(t, "end: heights v1 %d, v2 %d", n1.height(), n2.height())
}

// r17Line returns the first line of s that starts with key followed by " =", or "".
func r17Line(s, key string) string {
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(l, key+" =") {
			return l
		}
	}
	return ""
}

package main

// Release R19 rehearsal (opt-in: NHB_SNAPSHOT_E2E=1, like the other end-to-end proofs of this package): the config-only switch-on of eight chain settings,
// done the way it is done on the validators, on a real-process local network of two validators of equal stake (every node a separate nhb process).
//
//	P0  both nodes start with a settings file that does NOT name the eight R19 settings (the live file does not name them either); the first epoch passes.
//	P1  rules off: a lending pool whose id is 65 characters long is created (nothing bounds a pool id before the limits height).
//	P2  the release: both nodes are stopped, the same eight lines are inserted after the LendingRefPriceMaxAgeSeconds line of both files, both are started again.
//	    The settings digest root both log changes and is the same on both; no "different consensus settings" line.
//	P3  before the height: a second 65-character pool id is still created (a rule applies only from its height).
//	P4  from the height: a pool with a 65-character id is not created, a pool with a 64-character id is, a plain transfer is included, no "state root mismatch"
//	    line on either node, and the two nodes hold the same state root at every shared height of the newest twelve blocks.
//
// The eight settings and their sizes (the owner's "go R19" of 2026-12-03): StakeAPRFromStateActivationHeight, DelegatorHoldWeightActivationHeight,
// HeartbeatTimestampBoundActivationHeight, SlashSparesPOSHoldsActivationHeight, LendingAccountingFixesActivationHeight and LendingPoolLimitsActivationHeight at one
// height H, LendingMaxPools = 64 and LendingPoolIDMaxLength = 64. Only the pool limits show in a plain transfer-and-lending mix; the other five rules are proved by
// the core package tests and by the replay of real blocks (ledger PL-EXT-94, PL-EXT-25, PL-EXT-71, PL-R5T-50/52, PL-EXT-16, PL-R5T-27); this test proves the
// real-process path: the released binary parses the lines, both nodes agree on the digest, and the chain goes through the height.
//
//	NHB_SNAPSHOT_E2E=1 NHB_TEST_BASH="C:/Program Files/Git/bin/bash.exe" NHB_SNAPSHOT_E2E_TIMEOUT=1s go test ./cmd/nhb-snapshot -run TestR19RulesRealProcesses -v -timeout 40m
//
// Results are appended to $NHB_SNAPSHOT_E2E_DIR/r19-summary.txt (and logged).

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

	"nhbchain/core/types"
	"nhbchain/crypto"
)

var r19Keys = []string{
	"StakeAPRFromStateActivationHeight",
	"DelegatorHoldWeightActivationHeight",
	"HeartbeatTimestampBoundActivationHeight",
	"SlashSparesPOSHoldsActivationHeight",
	"LendingAccountingFixesActivationHeight",
	"LendingPoolLimitsActivationHeight",
	"LendingMaxPools",
	"LendingPoolIDMaxLength",
}

// r19Strip removes the eight settings from a settings file (the shipped template names them; the live files do not name them).
func r19Strip(t *testing.T, s string) string {
	t.Helper()
	for _, k := range r19Keys {
		re := regexp.MustCompile(`(?m)^` + k + ` = .*\n`)
		if len(re.FindAllStringIndex(s, -1)) != 1 {
			t.Fatalf("the template must name %s exactly once to strip it", k)
		}
		s = re.ReplaceAllString(s, "")
	}
	return s
}

// r19Insert adds the eight lines after the single LendingRefPriceMaxAgeSeconds line, the anchor the production edit uses, and checks that the anchor sits before the first table.
func r19Insert(t *testing.T, s string, height uint64) string {
	t.Helper()
	anchor := regexp.MustCompile(`(?m)^LendingRefPriceMaxAgeSeconds = .*\n`)
	if len(anchor.FindAllStringIndex(s, -1)) != 1 {
		t.Fatal("the anchor line LendingRefPriceMaxAgeSeconds must appear exactly once")
	}
	loc := anchor.FindStringIndex(s)
	if table := regexp.MustCompile(`(?m)^\[`).FindStringIndex(s); table == nil || table[0] < loc[1] {
		t.Fatal("the anchor must sit before the first table header")
	}
	add := fmt.Sprintf("StakeAPRFromStateActivationHeight = %d\nDelegatorHoldWeightActivationHeight = %d\nHeartbeatTimestampBoundActivationHeight = %d\nSlashSparesPOSHoldsActivationHeight = %d\nLendingAccountingFixesActivationHeight = %d\nLendingPoolLimitsActivationHeight = %d\nLendingMaxPools = 64\nLendingPoolIDMaxLength = 64\n",
		height, height, height, height, height, height)
	return s[:loc[1]] + add + s[loc[1]:]
}

// r19PoolTx builds a signed lending create-pool transaction (type 0x2C, payload {"poolId": id}).
func r19PoolTx(t *testing.T, e *e2eEnv, fromName, poolID string, nonce uint64) *types.Transaction {
	t.Helper()
	from, err := crypto.PrivateKeyFromBytes(e.keys[fromName].raw)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]string{"poolId": poolID})
	tx := &types.Transaction{ChainID: types.NHBChainID(), Type: types.TxTypeLendingCreatePool, Nonce: nonce, Data: data, Value: big.NewInt(0), GasLimit: 200000, GasPrice: big.NewInt(1)}
	if err := tx.Sign(from.PrivateKey); err != nil {
		t.Fatal(err)
	}
	return tx
}

// r19PoolListed says whether the node lists a lending pool with this id.
func r19PoolListed(t *testing.T, n *e2eNode, poolID string) bool {
	t.Helper()
	raw, err := n.call("lend_getPools")
	if err != nil {
		t.Fatalf("lend_getPools: %v", err)
	}
	var res struct {
		Pools []struct {
			PoolID string `json:"PoolID"`
		} `json:"pools"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("lend_getPools reply: %v", err)
	}
	for _, p := range res.Pools {
		if p.PoolID == poolID {
			return true
		}
	}
	return false
}

func TestR19RulesRealProcesses(t *testing.T) {
	e2eEnabled(t)
	e := newE2EEnv(t)
	r17Summary = filepath.Join(e.dir, "r19-summary.txt")
	r17Log(t, "=== R19 rehearsal, %s", time.Now().Format(time.RFC3339))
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
		r17Edit(t, n, func(s string) string { return r19Strip(t, s) })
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
	bobNonce := func() uint64 {
		a, err := n1.account(e.keys["bob"].addr)
		if err != nil {
			t.Fatalf("read bob: %v", err)
		}
		return a.Nonce
	}
	// createPool sends a create-pool transaction from bob and reports whether the pool is listed on BOTH nodes within wait.
	createPool := func(label, poolID string, wait time.Duration) bool {
		nonce := bobNonce()
		if err := e.sendSigned(n1, r19PoolTx(t, e, "bob", poolID, nonce)); err != nil {
			r17Log(t, "[%s] nhb_sendTransaction refused: %v", label, err)
			return false
		}
		h1, h2 := n1.height(), n2.height()
		start := time.Now()
		for time.Since(start) < wait {
			time.Sleep(2 * time.Second)
			if r19PoolListed(t, n1, poolID) && r19PoolListed(t, n2, poolID) {
				r17Log(t, "[%s] pool of %d characters listed on both nodes after %s (heights v1 %d->%d, v2 %d->%d)", label, len(poolID), time.Since(start).Round(time.Second), h1, n1.height(), h2, n2.height())
				return true
			}
		}
		r17Log(t, "[%s] pool of %d characters NOT listed within %s (heights v1 %d->%d, v2 %d->%d)", label, len(poolID), wait, h1, n1.height(), h2, n2.height())
		return false
	}
	pad := func(prefix string, n int) string { return prefix + strings.Repeat("a", n-len(prefix)) }

	// P1: rules off.
	if !createPool("P1 pool id of 65 characters, rules off", pad("p1", 65), 75*time.Second) {
		t.Fatal("P1: a pool with a 65-character id must be created while the limits are off")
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
		r17Edit(t, n, func(s string) string { return r19Insert(t, s, height) })
	}
	a, _ := os.ReadFile(n1.cfgPath)
	b, _ := os.ReadFile(n2.cfgPath)
	for _, k := range r19Keys {
		la, lb := r17Line(string(a), k), r17Line(string(b), k)
		r17Log(t, "  v1 %s | v2 %s", la, lb)
		if la == "" || lb == "" || la[strings.Index(la, "="):] != lb[strings.Index(lb, "="):] {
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
	if n1.height() >= height-5 {
		t.Fatalf("P3: the height is too close (tip %d, H %d); raise the margin", n1.height(), height)
	}
	if !createPool("P3 pool id of 65 characters, before H", pad("p3", 65), 75*time.Second) {
		t.Fatal("P3: before the height the limits are still off, a pool with a 65-character id must be created")
	}

	// P4: from the height.
	e.waitUntil(fmt.Sprintf("both nodes past H=%d", height), 8*time.Minute, n1, func() bool { return n1.height() >= height+3 && n2.height() >= height+3 })
	mm := mismatches()
	r17Log(t, "P4 past H: heights v1 %d v2 %d", n1.height(), n2.height())
	if createPool("P4 pool id of 65 characters, from H", pad("p4", 65), 40*time.Second) {
		t.Errorf("P4: a pool with a 65-character id was created after the limits height")
	}
	if !createPool("P4 pool id of 64 characters, from H", pad("p4b", 64), 75*time.Second) {
		t.Errorf("P4: a pool with a 64-character id must still be created")
	}
	nonce := bobNonce()
	if err := e.sendSigned(n1, r17Tx(t, e, "bob", bobAddr.Bytes(), "", false, nonce)); err != nil {
		t.Errorf("P4: the plain transfer was refused: %v", err)
	} else {
		deadline := time.Now().Add(75 * time.Second)
		included := false
		for time.Now().Before(deadline) {
			time.Sleep(2 * time.Second)
			if bobNonce() > nonce {
				included = true
				break
			}
		}
		r17Log(t, "[P4 plain transfer, from H] included=%v", included)
		if !included {
			t.Errorf("P4: the plain transfer must be included")
		}
	}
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

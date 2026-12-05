package main

// Release R18-plus rehearsal (opt-in: NHB_SNAPSHOT_E2E=1, like the other end-to-end proofs of this package): the config-only switch-on of the seven chain rules
// of the R18-plus candidate, done the way it is done on the validators, on a real-process local network of two validators of equal stake (every node a
// separate nhb process). The candidate binary carries the seven settings; the live validator files do not name them, so the test strips them first.
//
//	P0  both nodes start with a settings file that does NOT name the seven settings; the first epoch passes.
//	P1  rules off: a sponsored transfer (signed the legacy way; the R17 rule stays off in this rehearsal) is included.
//	P2  the release: both nodes are stopped, the same seven lines are inserted after the ZNHBCurveScaleFactor line of both files, both are started again.
//	    The settings digest root both log changes and is the same on both; no "different consensus settings" line.
//	P3  before the height: a sponsored transfer is still included.
//	P4  from the height: a sponsored transfer and a plain transfer are included (the rules change nothing for an ordinary payment), no
//	    "state root mismatch" line on either node, and the two nodes hold the same state root at every common height of their newest 12 blocks.
//	P5  from the height: two wallets register a username each (a change of the table, which is written), and a transfer by a named wallet follows
//	    (a write that changes no name, which is not); both nodes include them, hold the same state root at every common height, and log no mismatch.
//	P6  from the height: a wallet sends an honest heartbeat (dated now, a short device id), which both bounds of the seventh rule let through; both
//	    nodes include it and agree on the state root (a heartbeat outside the bounds is refused by the mempool before it can reach a block, so the
//	    refusal in the block path is proved by the core tests, not here).
//	P7  the eighth change of the candidate (it has no setting and no height: it changes what the binary does from its restart, not what a rule says):
//	    a subscription charge is settled, and its next one scheduled, by the node. alice creates two plans with no trial, one that bob can pay and
//	    one that he cannot; bob subscribes to both. The first charge of each is settled in the block of its Subscribe: the first is paid and the next
//	    one scheduled a day on, the second fails and its retry is scheduled a day on. Both nodes report the same records, and the chain goes on (a
//	    node that settled differently would refuse the block).
//
// The seven settings (PL-EXT-67, PL-EXT-69, PL-EXT-61, PL-EXT-86, PL-EXT-75, PL-EXT-85, PL-EXT-158) all at one height H. What each rule refuses or changes is proved by the core package tests
// (core/staker_pool_target_filter_test.go, core/pos_intent_ref_owner_test.go, core/loyalty_program_self_transfer_test.go, core/paymaster_caps_real_fee_test.go, core/swap_reconcile_id_comma_test.go,
// core/username_index_write_test.go, core/heartbeat_block_bounds_test.go);
// this test proves the real-process path: the candidate binary parses the lines, both nodes agree on the digest, and the chain goes through the height.
//
//	NHB_SNAPSHOT_E2E=1 NHB_TEST_BASH="C:/Program Files/Git/bin/bash.exe" NHB_SNAPSHOT_E2E_TIMEOUT=1s go test ./cmd/nhb-snapshot -run TestR18PlusRulesRealProcesses -v -timeout 40m
//
// Results are appended to $NHB_SNAPSHOT_E2E_DIR/r18plus-summary.txt.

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

	"github.com/ethereum/go-ethereum/rlp"

	"nhbchain/core/types"
	"nhbchain/crypto"
)

var r18plusKeys = []string{
	"StakerPoolTargetFilterActivationHeight",
	"POSIntentRefOwnerActivationHeight",
	"LoyaltyProgramSelfTransferActivationHeight",
	"PaymasterCapsOnRealFeeActivationHeight",
	"SwapReconcileIDNoCommaActivationHeight",
	"UsernameIndexWriteOnChangeActivationHeight",
	"HeartbeatBlockBoundsActivationHeight",
}

// r18plusHeartbeatTx is the transaction a wallet signs to send a heartbeat (a timestamp of 0 means the block time).
func r18plusHeartbeatTx(t *testing.T, e *e2eEnv, fromName, device string, timestamp int64, nonce uint64) *types.Transaction {
	t.Helper()
	from, err := crypto.PrivateKeyFromBytes(e.keys[fromName].raw)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(types.HeartbeatPayload{DeviceID: device, Timestamp: timestamp})
	if err != nil {
		t.Fatal(err)
	}
	tx := &types.Transaction{ChainID: types.NHBChainID(), Type: types.TxTypeHeartbeat, Nonce: nonce, Data: data, Value: big.NewInt(0), GasLimit: 21000, GasPrice: big.NewInt(1)}
	if err := tx.Sign(from.PrivateKey); err != nil {
		t.Fatal(err)
	}
	return tx
}

// r18plusRegisterTx is the transaction a wallet signs to claim a username.
func r18plusRegisterTx(t *testing.T, e *e2eEnv, fromName, username string, nonce uint64) *types.Transaction {
	t.Helper()
	from, err := crypto.PrivateKeyFromBytes(e.keys[fromName].raw)
	if err != nil {
		t.Fatal(err)
	}
	tx := &types.Transaction{ChainID: types.NHBChainID(), Type: types.TxTypeRegisterIdentity, Nonce: nonce, Data: []byte(username), Value: big.NewInt(0), GasLimit: 21000, GasPrice: big.NewInt(1)}
	if err := tx.Sign(from.PrivateKey); err != nil {
		t.Fatal(err)
	}
	return tx
}

// r18plusSubscriptionTx is the transaction a wallet signs for one of the subscription actions (create a plan, subscribe): the payload is RLP and the
// transaction carries no value, as nhb-cli sends it.
func r18plusSubscriptionTx(t *testing.T, e *e2eEnv, fromName string, txType types.TxType, payload any, nonce uint64) *types.Transaction {
	t.Helper()
	from, err := crypto.PrivateKeyFromBytes(e.keys[fromName].raw)
	if err != nil {
		t.Fatal(err)
	}
	data, err := rlp.EncodeToBytes(payload)
	if err != nil {
		t.Fatal(err)
	}
	tx := &types.Transaction{ChainID: types.NHBChainID(), Type: txType, Nonce: nonce, Data: data, GasLimit: 100_000, GasPrice: big.NewInt(1)}
	if err := tx.Sign(from.PrivateKey); err != nil {
		t.Fatal(err)
	}
	return tx
}

// r18plusStrip removes the seven settings from a settings file (the shipped template names them with 0; the live files do not name them).
func r18plusStrip(t *testing.T, s string) string {
	t.Helper()
	for _, k := range r18plusKeys {
		re := regexp.MustCompile(`(?m)^` + k + ` = .*\n`)
		if !re.MatchString(s) {
			t.Fatalf("the template has no %s line to strip", k)
		}
		s = re.ReplaceAllString(s, "")
	}
	return s
}

// r18plusInsert adds the seven lines after the single ZNHBCurveScaleFactor line, the anchor the production edit uses, and checks that the anchor sits before the first table.
func r18plusInsert(t *testing.T, s string, height uint64) string {
	t.Helper()
	anchor := regexp.MustCompile(`(?m)^ZNHBCurveScaleFactor = .*\n`)
	if len(anchor.FindAllStringIndex(s, -1)) != 1 {
		t.Fatal("the anchor line ZNHBCurveScaleFactor must appear exactly once")
	}
	loc := anchor.FindStringIndex(s)
	if table := regexp.MustCompile(`(?m)^\[`).FindStringIndex(s); table == nil || table[0] < loc[1] {
		t.Fatal("the anchor must sit before the first table header")
	}
	var add strings.Builder
	for _, k := range r18plusKeys {
		fmt.Fprintf(&add, "%s = %d\n", k, height)
	}
	return s[:loc[1]] + add.String() + s[loc[1]:]
}

func TestR18PlusRulesRealProcesses(t *testing.T) {
	e2eEnabled(t)
	e := newE2EEnv(t)
	r17Summary = filepath.Join(e.dir, "r18plus-summary.txt")
	r17Log(t, "=== R18-plus rehearsal, %s", time.Now().Format(time.RFC3339))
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
		r17Edit(t, n, func(s string) string { return r18plusStrip(t, s) })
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

	send := func(label string, nonce uint64, sponsor string, wait time.Duration) bool {
		tx := r17Tx(t, e, "bob", bobAddr.Bytes(), sponsor, false, nonce)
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
	if !send("P1 sponsored, rules off", nonce, "alice", 75*time.Second) {
		t.Fatal("P1: a sponsored transfer must be included while the rules are off")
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
		r17Edit(t, n, func(s string) string { return r18plusInsert(t, s, height) })
	}
	a, _ := os.ReadFile(n1.cfgPath)
	b, _ := os.ReadFile(n2.cfgPath)
	for _, k := range r18plusKeys {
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
	nonce = bobNonce()
	if n1.height() >= height-5 {
		t.Fatalf("P3: the height is too close (tip %d, H %d); raise the margin", n1.height(), height)
	}
	if !send("P3 sponsored, before H", nonce, "alice", 75*time.Second) {
		t.Fatal("P3: before the height a sponsored transfer must still be included")
	}

	// P4: from the height.
	e.waitUntil(fmt.Sprintf("both nodes past H=%d", height), 8*time.Minute, n1, func() bool { return n1.height() >= height+3 && n2.height() >= height+3 })
	mm := mismatches()
	r17Log(t, "P4 past H: heights v1 %d v2 %d", n1.height(), n2.height())
	nonce = bobNonce()
	if !send("P4 sponsored, from H", nonce, "alice", 75*time.Second) {
		t.Errorf("P4: a sponsored transfer must be included from the height (the rules change nothing for an ordinary payment)")
	}
	nonce = bobNonce()
	if !send("P4 plain, from H", nonce, "", 75*time.Second) {
		t.Errorf("P4: the plain transfer must be included")
	}

	// P5: usernames from the height. A registration changes the table (the rule writes it); the transfer that follows is made by a named wallet and
	// changes no name (the rule does not write it). Both nodes must include them, resolve the names, and agree on every state root.
	register := func(wallet, username string) bool {
		a, err := n1.account(e.keys[wallet].addr)
		if err != nil {
			t.Fatalf("read %s: %v", wallet, err)
		}
		regNonce := a.Nonce
		if err := e.sendSigned(n1, r18plusRegisterTx(t, e, wallet, username, regNonce)); err != nil {
			r17Log(t, "[P5 register %s as %q] nhb_sendTransaction refused: %v", wallet, username, err)
			return false
		}
		start := time.Now()
		for time.Since(start) < 75*time.Second {
			time.Sleep(2 * time.Second)
			if a, err := n1.account(e.keys[wallet].addr); err == nil && a.Nonce > regNonce {
				r17Log(t, "[P5 register %s as %q] included after %s (heights v1 %d, v2 %d)", wallet, username, time.Since(start).Round(time.Second), n1.height(), n2.height())
				return true
			}
		}
		r17Log(t, "[P5 register %s as %q] accepted by the RPC but NOT included within 75s (heights v1 %d, v2 %d)", wallet, username, n1.height(), n2.height())
		return false
	}
	resolves := func(n *e2eNode, username, wallet string) bool {
		raw, err := n.call("loyalty_resolveUsername", map[string]string{"username": username})
		if err != nil {
			r17Log(t, "[P5 resolve %q on %s] %v", username, n.name, err)
			return false
		}
		got := strings.Trim(strings.TrimSpace(string(raw)), `"`)
		r17Log(t, "[P5 resolve %q on %s] %s (wallet %s is %s)", username, n.name, got, wallet, e.keys[wallet].addr)
		return strings.EqualFold(got, e.keys[wallet].addr)
	}
	for _, p := range []struct{ wallet, username string }{{"bob", "bobr18plus"}, {"alice", "alicer18plus"}} {
		if !register(p.wallet, p.username) {
			t.Errorf("P5: the registration of %s must be included from the height", p.wallet)
		}
	}
	nonce = bobNonce()
	if !send("P5 plain, by a named wallet", nonce, "", 75*time.Second) {
		t.Errorf("P5: a transfer by a named wallet must be included")
	}
	e.waitUntil("both nodes to hold the registrations", 2*time.Minute, n1, func() bool { return n2.height() >= n1.height()-2 })
	for _, n := range []*e2eNode{n1, n2} {
		if !resolves(n, "bobr18plus", "bob") || !resolves(n, "alicer18plus", "alice") {
			t.Errorf("P5: %s does not resolve the usernames that were registered", n.name)
		}
	}

	// P6: a heartbeat from the height. An honest one (dated now, a short device id) is inside both bounds of the seventh rule: both nodes include it
	// and keep agreeing. (Outside the bounds the mempool refuses it before it can reach a block; the block path is proved by the core tests.)
	{
		a, err := n1.account(e.keys["bob"].addr)
		if err != nil {
			t.Fatalf("read bob: %v", err)
		}
		beatNonce := a.Nonce
		if err := e.sendSigned(n1, r18plusHeartbeatTx(t, e, "bob", "r18plus-e2e", time.Now().Unix(), beatNonce)); err != nil {
			t.Errorf("P6: an honest heartbeat was refused by the RPC: %v", err)
		} else {
			included := false
			start := time.Now()
			for time.Since(start) < 75*time.Second {
				time.Sleep(2 * time.Second)
				if a, err := n1.account(e.keys["bob"].addr); err == nil && a.Nonce > beatNonce {
					r17Log(t, "[P6 heartbeat by bob, from H] included after %s (heights v1 %d, v2 %d)", time.Since(start).Round(time.Second), n1.height(), n2.height())
					included = true
					break
				}
			}
			if !included {
				t.Errorf("P6: an honest heartbeat must be included from the height")
			}
		}
	}

	// P7: the eighth change. The shipped settings configure the subscription engine (a management fee of one per cent, three attempts, a day between
	// them). alice creates two plans with no trial, one that bob can pay (10 NHB) and one that he cannot (100,000 NHB), and bob subscribes to both. A
	// plan with no trial is charged in the block of the Subscribe itself: the first charge is paid and the next one scheduled a day on, the second
	// fails and its retry is scheduled a day on, both through the write of each day's due list that the eighth change makes once per pass. Both nodes
	// must report the same records, and the chain must go on (a node that settled differently would refuse the block, and the waits below would fail).
	{
		type planPayload struct {
			Name               string
			PriceWei           *big.Int
			Asset              string
			IntervalSeconds    uint64
			TrialPeriodSeconds uint64
		}
		type subscribePayload struct{ PlanID uint64 }
		tokens := func(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(1_000_000_000_000_000_000)) }
		submit := func(label, wallet string, txType types.TxType, payload any) bool {
			a, err := n1.account(e.keys[wallet].addr)
			if err != nil {
				t.Fatalf("read %s: %v", wallet, err)
			}
			txNonce := a.Nonce
			if err := e.sendSigned(n1, r18plusSubscriptionTx(t, e, wallet, txType, payload, txNonce)); err != nil {
				r17Log(t, "[%s] nhb_sendTransaction refused: %v", label, err)
				return false
			}
			start := time.Now()
			for time.Since(start) < 75*time.Second {
				time.Sleep(2 * time.Second)
				if a, err := n1.account(e.keys[wallet].addr); err == nil && a.Nonce > txNonce {
					r17Log(t, "[%s] included after %s (heights v1 %d, v2 %d)", label, time.Since(start).Round(time.Second), n1.height(), n2.height())
					return true
				}
			}
			r17Log(t, "[%s] accepted by the RPC but NOT included within 75s (heights v1 %d, v2 %d)", label, n1.height(), n2.height())
			return false
		}
		type subscriptionView struct {
			PlanID           string `json:"planId"`
			Status           string `json:"status"`
			CycleCount       uint64 `json:"cycleCount"`
			FailedAttempts   uint32 `json:"failedAttempts"`
			LastChargeAt     uint64 `json:"lastChargeAt"`
			LastChargeStatus string `json:"lastChargeStatus"`
			NextChargeAt     uint64 `json:"nextChargeAt"`
		}
		type chargeView struct {
			Status        string `json:"status"`
			AmountWei     string `json:"amountWei"`
			FeeWei        string `json:"feeWei"`
			AttemptNumber uint32 `json:"attemptNumber"`
			FailureReason string `json:"failureReason"`
		}
		// hold reads what a node reports for one subscription: its record and its charges, with the text the node sent (to compare the two nodes).
		hold := func(n *e2eNode, id string) (subscriptionView, []chargeView, string, bool) {
			var sub subscriptionView
			var charges []chargeView
			rawSub, err := n.call("subscriptions_getSubscription", map[string]string{"subscriptionId": id})
			if err != nil || json.Unmarshal(rawSub, &sub) != nil {
				return sub, nil, "", false
			}
			rawCharges, err := n.call("subscriptions_listCharges", map[string]string{"subscriptionId": id})
			if err != nil || json.Unmarshal(rawCharges, &charges) != nil {
				return sub, nil, "", false
			}
			return sub, charges, string(rawSub) + "\n" + string(rawCharges), true
		}
		created := submit("P7 alice creates the plan bob can pay", "alice", types.TxTypeSubscriptionCreatePlan, planPayload{Name: "r18plus e2e paid", PriceWei: tokens(10), Asset: "NHB", IntervalSeconds: 86400}) &&
			submit("P7 alice creates the plan bob cannot pay", "alice", types.TxTypeSubscriptionCreatePlan, planPayload{Name: "r18plus e2e unaffordable", PriceWei: tokens(100000), Asset: "NHB", IntervalSeconds: 86400})
		subscribed := created &&
			submit("P7 bob subscribes to plan 1", "bob", types.TxTypeSubscriptionSubscribe, subscribePayload{PlanID: 1}) &&
			submit("P7 bob subscribes to plan 2", "bob", types.TxTypeSubscriptionSubscribe, subscribePayload{PlanID: 2})
		if !subscribed {
			t.Errorf("P7: the two plans and the two subscriptions must be included")
		} else {
			for _, w := range []struct {
				id, plan, status, lastCharge string
				cycles                       uint64
				failed                       uint32
				amount, fee, reason          string
			}{
				{"1", "1", "active", "paid", 1, 0, "10000000000000000000", "100000000000000000", ""},
				{"2", "2", "past_due", "failed", 0, 1, "0", "0", "insufficient_balance"},
			} {
				e.waitUntil("both nodes to hold subscription "+w.id, 2*time.Minute, n1, func() bool {
					_, _, _, ok1 := hold(n1, w.id)
					_, _, _, ok2 := hold(n2, w.id)
					return ok1 && ok2
				})
				sub1, charges1, raw1, _ := hold(n1, w.id)
				_, _, raw2, _ := hold(n2, w.id)
				r17Log(t, "[P7 subscription %s] v1: plan %s, %s, %d cycle(s), %d failed attempt(s), last charge %s at %d, next at %d (%d s later); %d charge record(s)",
					w.id, sub1.PlanID, sub1.Status, sub1.CycleCount, sub1.FailedAttempts, sub1.LastChargeStatus, sub1.LastChargeAt, sub1.NextChargeAt, int64(sub1.NextChargeAt)-int64(sub1.LastChargeAt), len(charges1))
				if sub1.PlanID != w.plan || sub1.Status != w.status || sub1.CycleCount != w.cycles || sub1.FailedAttempts != w.failed || sub1.LastChargeStatus != w.lastCharge {
					t.Errorf("P7: subscription %s is not in the expected state: %+v (want plan %s, %s, %d cycle(s), %d failed attempt(s), last charge %s)", w.id, sub1, w.plan, w.status, w.cycles, w.failed, w.lastCharge)
				}
				if sub1.LastChargeAt == 0 || sub1.NextChargeAt != sub1.LastChargeAt+86400 {
					t.Errorf("P7: subscription %s must be scheduled a day after its first charge (last %d, next %d)", w.id, sub1.LastChargeAt, sub1.NextChargeAt)
				}
				if len(charges1) != 1 || charges1[0].Status != w.lastCharge || charges1[0].AmountWei != w.amount || charges1[0].FeeWei != w.fee || charges1[0].AttemptNumber != 1 || charges1[0].FailureReason != w.reason {
					t.Errorf("P7: subscription %s must have exactly the first charge, as expected (amount %s, fee %s, reason %q): %+v", w.id, w.amount, w.fee, w.reason, charges1)
				}
				if raw1 != raw2 {
					t.Errorf("P7: the two nodes report different records for subscription %s:\n  v1 %s\n  v2 %s", w.id, raw1, raw2)
				}
			}
		}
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

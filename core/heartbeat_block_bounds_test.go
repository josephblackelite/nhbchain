package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"nhbchain/core/types"
	"nhbchain/storage"
	statetrie "nhbchain/storage/trie"
)

// Ledger PL-EXT-158 and the consensus half of PL-EXT-93: the mempool refuses a heartbeat whose
// timestamp is more than a day from the node's clock and one whose device id is longer than 256
// bytes, but a block did not: a proposer that skips its own admission could put a heartbeat dated the
// year 1 into a block (it stores that day, and the account's next transaction walks some 740,000
// days in every validator) or a device id of hundreds of kilobytes (it is copied into the event
// log). From HeartbeatBlockBoundsActivationHeight applyHeartbeat refuses both, with the error the
// bound of PL-EXT-71 already uses, so the proposer prunes the transaction and the other validators
// refuse a block that carries one.

const heartbeatBoundsRuleHeight = uint64(100)

func heartbeatBoundsFixture(t *testing.T, activation, height uint64) (*StateProcessor, time.Time) {
	t.Helper()
	sp := newStakingStateProcessor(t)
	sp.SetValidatorRules(ValidatorRules{HeartbeatBlockBoundsActivationHeight: activation})
	blockTime := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	sp.BeginBlock(height, blockTime)
	t.Cleanup(sp.EndBlock)
	return sp, blockTime
}

func heartbeatTxWithDevice(t *testing.T, timestamp int64, device string) *types.Transaction {
	t.Helper()
	data, err := json.Marshal(types.HeartbeatPayload{DeviceID: device, Timestamp: timestamp})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return &types.Transaction{Type: types.TxTypeHeartbeat, Data: data}
}

func untouchedHeartbeatAccount(account *types.Account) bool {
	return account.EngagementLastHeartbeat == 0 && account.EngagementMinutes == 0 && account.Nonce == 0 && account.EngagementDay == ""
}

func TestHeartbeatBlockBounds_RefusesATimestampMoreThanADayBeforeTheBlock(t *testing.T) {
	for _, tc := range []struct {
		name      string
		timestamp func(block time.Time) int64
	}{
		{"one second past the window", func(b time.Time) int64 { return b.Unix() - heartbeatMaxBehindSeconds - 1 }},
		{"two days before", func(b time.Time) int64 { return b.Unix() - 2*86400 }},
		{"a year before", func(b time.Time) int64 { return b.AddDate(-1, 0, 0).Unix() }},
		{"the year 1, the report's first heartbeat", func(b time.Time) int64 { return time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC).Unix() }},
		{"the smallest timestamp there is", func(b time.Time) int64 { return math.MinInt64 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp, blockTime := heartbeatBoundsFixture(t, heartbeatBoundsRuleHeight, heartbeatBoundsRuleHeight)
			sender := bytes.Repeat([]byte{7}, 20)
			account := freshHeartbeatAccount()
			start := time.Now()
			err := sp.applyHeartbeat(heartbeatTx(t, tc.timestamp(blockTime)), sender, account)
			if !errors.Is(err, ErrHeartbeatTooSoon) {
				t.Fatalf("error %v, want ErrHeartbeatTooSoon", err)
			}
			if !strings.Contains(err.Error(), "before the block time") {
				t.Fatalf("the refusal does not say why: %v", err)
			}
			if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
				t.Fatalf("the refusal took %s; it must come before any walk over days", elapsed)
			}
			if !untouchedHeartbeatAccount(account) {
				t.Fatalf("a refused heartbeat changed the account: %+v", account)
			}
			if disposition := classifyProposalError(err); disposition != proposalDispositionPrune {
				t.Fatalf("the proposer's disposition is %v, want prune (a permanent refusal must not wedge block building)", disposition)
			}
		})
	}
}

func TestHeartbeatBlockBounds_AllowsTheEdgeAndEveryHonestHeartbeat(t *testing.T) {
	for _, tc := range []struct {
		name      string
		timestamp func(block time.Time) int64
		device    string
	}{
		{"exactly a day before", func(b time.Time) int64 { return b.Unix() - heartbeatMaxBehindSeconds }, "device-1"},
		{"a second inside the window", func(b time.Time) int64 { return b.Unix() - heartbeatMaxBehindSeconds + 1 }, "device-1"},
		{"an hour before", func(b time.Time) int64 { return b.Unix() - 3600 }, "device-1"},
		{"the block time", func(b time.Time) int64 { return b.Unix() }, "device-1"},
		{"two minutes ahead (that bound is PL-EXT-71's)", func(b time.Time) int64 { return b.Unix() + heartbeatMaxAheadSeconds }, "device-1"},
		{"zero means the block time", func(b time.Time) int64 { return 0 }, "device-1"},
		{"no device id", func(b time.Time) int64 { return b.Unix() }, ""},
		{"a uuid", func(b time.Time) int64 { return b.Unix() }, "3f2b8c1e-5a47-4d3b-9a62-0c1d7e8f9a10"},
		{"a device id of exactly 256 bytes", func(b time.Time) int64 { return b.Unix() }, strings.Repeat("d", heartbeatDeviceIDMaxBytes)},
		{"128 two-byte characters (256 bytes)", func(b time.Time) int64 { return b.Unix() }, strings.Repeat("é", 128)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp, blockTime := heartbeatBoundsFixture(t, heartbeatBoundsRuleHeight, heartbeatBoundsRuleHeight)
			sender := bytes.Repeat([]byte{8}, 20)
			account := freshHeartbeatAccount()
			if err := sp.applyHeartbeat(heartbeatTxWithDevice(t, tc.timestamp(blockTime), tc.device), sender, account); err != nil {
				t.Fatalf("refused: %v", err)
			}
			if account.EngagementLastHeartbeat == 0 {
				t.Fatalf("the heartbeat was not recorded")
			}
		})
	}
}

func TestHeartbeatBlockBounds_RefusesADeviceIDLongerThan256Bytes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		device string
	}{
		{"257 bytes", strings.Repeat("d", heartbeatDeviceIDMaxBytes+1)},
		{"129 two-byte characters (258 bytes), counted in bytes", strings.Repeat("é", 129)},
		{"1,000 bytes", strings.Repeat("d", 1000)},
		{"the report's 204,800 bytes", strings.Repeat("d", 204800)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp, blockTime := heartbeatBoundsFixture(t, heartbeatBoundsRuleHeight, heartbeatBoundsRuleHeight)
			sender := bytes.Repeat([]byte{9}, 20)
			account := freshHeartbeatAccount()
			err := sp.applyHeartbeat(heartbeatTxWithDevice(t, blockTime.Unix(), tc.device), sender, account)
			if !errors.Is(err, ErrHeartbeatTooSoon) {
				t.Fatalf("error %v, want ErrHeartbeatTooSoon", err)
			}
			if !strings.Contains(err.Error(), "device id") {
				t.Fatalf("the refusal does not say why: %v", err)
			}
			if !untouchedHeartbeatAccount(account) {
				t.Fatalf("a refused heartbeat changed the account: %+v", account)
			}
			for _, event := range sp.Events() {
				if event.Type == "engagement.heartbeat" {
					t.Fatalf("a refused heartbeat appended an event: %+v", event)
				}
			}
			if disposition := classifyProposalError(err); disposition != proposalDispositionPrune {
				t.Fatalf("the proposer's disposition is %v, want prune", disposition)
			}
		})
	}
}

func TestHeartbeatBlockBounds_OffBeforeItsHeightAndWhenZero(t *testing.T) {
	for _, tc := range []struct {
		name              string
		activation, block uint64
	}{
		{"rule off (0)", 0, 1_000_000},
		{"height below the activation", heartbeatBoundsRuleHeight, heartbeatBoundsRuleHeight - 1},
		{"no block context (height 0)", heartbeatBoundsRuleHeight, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp, _ := heartbeatBoundsFixture(t, tc.activation, tc.block)
			year1 := time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
			sender := bytes.Repeat([]byte{10}, 20)
			account := freshHeartbeatAccount()
			if err := sp.applyHeartbeat(heartbeatTxWithDevice(t, year1, strings.Repeat("d", 204800)), sender, account); err != nil {
				t.Fatalf("a heartbeat the bounds refuse was refused while the rule is off: %v", err)
			}
			if account.EngagementLastHeartbeat != uint64(year1) || account.EngagementDay != "0001-01-01" {
				t.Fatalf("the heartbeat was not recorded as before: last heartbeat %d, day %q", account.EngagementLastHeartbeat, account.EngagementDay)
			}
		})
	}
}

func TestHeartbeatBlockBounds_TheHeightIsTheFirstBlockUnderTheRule(t *testing.T) {
	year1 := time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	for _, tc := range []struct {
		height  uint64
		refused bool
	}{
		{heartbeatBoundsRuleHeight - 1, false},
		{heartbeatBoundsRuleHeight, true},
		{heartbeatBoundsRuleHeight + 1, true},
	} {
		sp, _ := heartbeatBoundsFixture(t, heartbeatBoundsRuleHeight, tc.height)
		err := sp.applyHeartbeat(heartbeatTx(t, year1), bytes.Repeat([]byte{11}, 20), freshHeartbeatAccount())
		if refused := errors.Is(err, ErrHeartbeatTooSoon); refused != tc.refused {
			t.Fatalf("height %d: refused = %v (error %v), want %v", tc.height, refused, err, tc.refused)
		}
	}
}

// The block path holds the mempool's own bounds, not numbers of its own: the constants are the same,
// and on a grid of timestamps and device ids the admission check (at a clock equal to the block time)
// and the block path under the rule give the same answer.
func TestHeartbeatBlockBounds_HoldsTheMempoolsOwnBounds(t *testing.T) {
	if heartbeatMaxBehindSeconds != heartbeatAdmissionWindowSeconds {
		t.Fatalf("the block path allows %d seconds behind the block, the mempool %d", heartbeatMaxBehindSeconds, heartbeatAdmissionWindowSeconds)
	}
	sp, blockTime := heartbeatBoundsFixture(t, heartbeatBoundsRuleHeight, heartbeatBoundsRuleHeight)
	for _, behind := range []int64{86401, 86400, 86399, 3600, 1, 0} {
		for _, deviceLen := range []int{0, 1, heartbeatDeviceIDMaxBytes, heartbeatDeviceIDMaxBytes + 1} {
			tx := heartbeatTxWithDevice(t, blockTime.Unix()-behind, strings.Repeat("d", deviceLen))
			admission := admissionHeartbeatError(tx, blockTime)
			block := sp.applyHeartbeat(tx, bytes.Repeat([]byte{12}, 20), freshHeartbeatAccount())
			if (admission != nil) != (block != nil) {
				t.Fatalf("%d seconds behind, device id of %d bytes: the mempool says %v, the block path says %v", behind, deviceLen, admission, block)
			}
		}
	}
}

// Honest traffic is untouched: the same heartbeats, applied to two processors, one with the rule on
// and one with it off, give the same refusals and the same state root after every step, including
// the rollover over several days and the heartbeats that are refused for the earlier reasons (too
// soon, replayed).
func TestHeartbeatBlockBounds_HonestHeartbeatsGiveTheSameRootsWithTheRuleOnAndOff(t *testing.T) {
	var sps [2]*StateProcessor // 0: rule on, 1: rule off
	for i := range sps {
		db := storage.NewMemDB()
		t.Cleanup(func() { db.Close() })
		tr, err := statetrie.NewTrie(db, nil)
		if err != nil {
			t.Fatalf("open the trie: %v", err)
		}
		sp, err := NewStateProcessor(tr)
		if err != nil {
			t.Fatalf("new state processor: %v", err)
		}
		var rules ValidatorRules
		if i == 0 {
			rules.HeartbeatBlockBoundsActivationHeight = heartbeatBoundsRuleHeight
		}
		sp.SetValidatorRules(rules)
		sps[i] = sp
	}

	start := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	type step struct {
		wallet  byte
		after   time.Duration // the block time, from the start
		stamp   func(block time.Time) int64
		device  string
		comment string
	}
	steps := []step{
		{1, 0, func(b time.Time) int64 { return 0 }, "web", "the web wallet's button: timestamp 0"},
		{2, 10 * time.Second, func(b time.Time) int64 { return b.Unix() }, "host-a", "a validator's own heartbeat"},
		{1, 30 * time.Second, func(b time.Time) int64 { return 0 }, "web", "too soon after its own heartbeat"},
		{1, 3 * time.Minute, func(b time.Time) int64 { return b.Unix() - 5 }, "web", "a few seconds old"},
		{3, 4 * time.Minute, func(b time.Time) int64 { return b.Unix() - 23*3600 }, "phone", "23 hours old, inside the window"},
		{3, 5 * time.Minute, func(b time.Time) int64 { return b.Unix() - 23*3600 }, "phone", "a replay of its own timestamp"},
		{2, 26 * time.Hour, func(b time.Time) int64 { return b.Unix() }, "host-a", "a day later: the rollover walks two days"},
		{1, 3 * 24 * time.Hour, func(b time.Time) int64 { return b.Unix() + 100 }, "web", "three days later, a little ahead"},
		{3, 3*24*time.Hour + time.Minute, func(b time.Time) int64 { return b.Unix() - 86400 }, "phone", "exactly a day old"},
		{2, 3*24*time.Hour + 2*time.Minute, func(b time.Time) int64 { return b.Unix() }, strings.Repeat("d", heartbeatDeviceIDMaxBytes), "a 256 byte device id"},
	}
	for i, st := range steps {
		height := heartbeatBoundsRuleHeight + 1 + uint64(i)
		blockTime := start.Add(st.after)
		var errs [2]error
		for j, sp := range sps {
			sp.BeginBlock(height, blockTime)
			sender := bytes.Repeat([]byte{st.wallet}, 20)
			account, err := sp.getAccount(sender)
			if err != nil {
				t.Fatalf("step %d (%s): load the account: %v", i, st.comment, err)
			}
			errs[j] = sp.applyHeartbeat(heartbeatTxWithDevice(t, st.stamp(blockTime), st.device), sender, account)
		}
		if (errs[0] == nil) != (errs[1] == nil) {
			t.Fatalf("step %d (%s): the rule on says %v, the rule off says %v", i, st.comment, errs[0], errs[1])
		}
		if a, b := sps[0].PendingRoot(), sps[1].PendingRoot(); a != b {
			t.Fatalf("step %d (%s): the state root is %x with the rule on and %x with it off", i, st.comment, a, b)
		}
	}
}

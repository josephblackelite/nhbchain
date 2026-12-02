package p2p

import (
	"testing"
	"time"
)

// Every valid message adds a point to the sender's standing. These tests are
// about the upper limit of that standing (ledger PL-EXT-84, item (a)): without
// one, a peer that does nothing but send valid messages could pile up a standing
// far above the ban threshold and then misbehave for a long time before it was
// banned.

func cappedTestReputation(banScore, maxScore int) *ReputationManager {
	return NewReputationManager(ReputationConfig{
		GreyScore:        banScore / 2,
		BanScore:         banScore,
		GreylistDuration: time.Minute,
		BanDuration:      time.Minute,
		// So long that nothing decays during a test.
		DecayHalfLife: 1000 * time.Hour,
		MaxScore:      maxScore,
	})
}

func TestValidMessagesCannotRaiseAStandingAboveTheBanThreshold(t *testing.T) {
	rep := cappedTestReputation(100, 0)
	now := time.Now()
	var status ReputationStatus
	for i := 0; i < 50000; i++ {
		status = rep.MarkHeartbeat("farmer", now)
		if status.Score > 100 {
			t.Fatalf("message %d: standing %d is above the ban threshold 100", i, status.Score)
		}
	}
	if status.Score != 100 {
		t.Fatalf("a peer that only sends valid messages should reach the cap, got %d", status.Score)
	}
	if got := rep.Score("farmer", now); got != 100 {
		t.Fatalf("Score reports %d, want 100", got)
	}
	// The other way of earning points is capped by the same rule.
	if got := rep.MarkUptime("farmer", 30*24*time.Hour, now).Score; got != 100 {
		t.Fatalf("an uptime reward lifted the standing to %d", got)
	}
	if got := rep.Reward("farmer", 5000, now).Score; got != 100 {
		t.Fatalf("a large reward lifted the standing to %d", got)
	}
}

func TestAFarmedStandingBuysOnlyOneBansWorthOfMisbehaviour(t *testing.T) {
	now := time.Now()
	penaltiesToBan := func(rep *ReputationManager, id string) int {
		for n := 1; n <= 100000; n++ {
			if rep.PenalizeMalformed(id, now, false).Banned {
				return n
			}
		}
		t.Fatalf("%s was never banned", id)
		return 0
	}

	fresh := penaltiesToBan(cappedTestReputation(100, 0), "fresh")
	if fresh != 20 {
		t.Fatalf("a peer with no standing is banned after %d malformed messages, expected 20", fresh)
	}

	rep := cappedTestReputation(100, 0)
	for i := 0; i < 50000; i++ {
		rep.MarkHeartbeat("farmer", now)
	}
	farmed := penaltiesToBan(rep, "farmer")
	// The standing starts at the cap (100) and the ban is at -100: 200 points at
	// 5 per message.
	if farmed != 40 {
		t.Fatalf("a farmed standing is banned after %d malformed messages, expected 40", farmed)
	}
	if farmed > 2*fresh {
		t.Fatalf("farming bought %d messages against %d, more than one ban's worth", farmed, fresh)
	}
}

func TestTheCapFollowsTheConfiguration(t *testing.T) {
	now := time.Now()
	farm := func(rep *ReputationManager) int {
		var score int
		for i := 0; i < 5000; i++ {
			score = rep.MarkHeartbeat("farmer", now).Score
		}
		return score
	}
	if got := farm(cappedTestReputation(100, 30)); got != 30 {
		t.Fatalf("with MaxScore 30 the standing is %d, want 30", got)
	}
	if got := farm(cappedTestReputation(100, 400)); got != 400 {
		t.Fatalf("with MaxScore 400 the standing is %d, want 400", got)
	}
	// No ban threshold: the peer store's own maximum is used.
	noBan := NewReputationManager(ReputationConfig{DecayHalfLife: 1000 * time.Hour})
	var score int
	for i := 0; i < 5000; i++ {
		score = noBan.MarkHeartbeat("farmer", now).Score
	}
	if score != int(peerstoreMaxScore) {
		t.Fatalf("with no ban threshold the standing is %d, want %d", score, int(peerstoreMaxScore))
	}
}

func TestTheCapDoesNotBlockPenaltiesOrDecay(t *testing.T) {
	now := time.Now()
	rep := NewReputationManager(ReputationConfig{
		GreyScore:        50,
		BanScore:         100,
		GreylistDuration: time.Minute,
		BanDuration:      time.Minute,
		DecayHalfLife:    time.Hour,
	})
	for i := 0; i < 1000; i++ {
		rep.MarkHeartbeat("peer", now)
	}
	if got := rep.PenalizeMalformed("peer", now, false).Score; got != 95 {
		t.Fatalf("a penalty on a capped standing gives %d, want 95", got)
	}
	// One half-life later the standing has halved, from the cap.
	if got := rep.Score("peer", now.Add(time.Hour)); got != 48 {
		t.Fatalf("after one half-life the standing is %d, want 48 (half of 95, rounded)", got)
	}
	// A small standing is untouched by the cap.
	if got := rep.MarkHeartbeat("small", now).Score; got != heartbeatRewardDelta {
		t.Fatalf("a first heartbeat gives %d, want %d", got, heartbeatRewardDelta)
	}
}

func TestRecordValidMessageIsCappedOnTheServer(t *testing.T) {
	cfg := identityTestConfig(0xE2)
	local := NewServer(noopHandler{}, mustKey(t), cfg)
	base := time.Now()
	local.now = func() time.Time { return base }
	local.reputation = NewReputationManager(ReputationConfig{
		BanScore:      cfg.BanScore,
		GreyScore:     cfg.GreyScore,
		BanDuration:   cfg.PeerBanDuration,
		DecayHalfLife: 1000 * time.Hour,
	})
	for i := 0; i < 20000; i++ {
		local.recordValidMessage("0xfarmer")
	}
	if got := local.reputation.Score("0xfarmer", base); got != cfg.BanScore {
		t.Fatalf("a peer that sent 20000 valid messages has a standing of %d, the cap is %d", got, cfg.BanScore)
	}
}

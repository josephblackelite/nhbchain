package governance

import (
	"math/big"
	"strings"
	"testing"
	"time"

	"nhbchain/native/potso"
)

// PL-EXT-39: a governance vote carries the voter's whole snapshot weight (70 percent stake share plus 30 percent engagement
// share). Engagement is a share of the engaged total and costs one transaction an epoch, so a wallet with no stake could hold the
// whole 30 percent, above the 20 percent quorum, and pass a proposal alone. From GovernanceStakeVotingActivationHeight a vote
// carries the stake share alone.

// snapshotWithAnAttacker is the live shape: two validators with all the stake and one account with no stake and the whole
// engagement share.
func snapshotWithAnAttacker() (snapshot *potso.StoredWeightSnapshot, v1, v2, attacker [20]byte) {
	v1[19], v2[19], attacker[19] = 0xA1, 0xA2, 0xEE
	return &potso.StoredWeightSnapshot{
		Epoch: 7,
		Entries: []potso.StoredWeightEntry{
			{Address: v1, Stake: big.NewInt(10_000), StakeShareBps: 5000, EngagementShareBps: 0, WeightBps: 3500},
			{Address: v2, Stake: big.NewInt(10_000), StakeShareBps: 5000, EngagementShareBps: 0, WeightBps: 3500},
			{Address: attacker, Stake: big.NewInt(0), Engagement: 565, StakeShareBps: 0, EngagementShareBps: 10000, WeightBps: 3000},
		},
	}, v1, v2, attacker
}

func voteEngine(t *testing.T, height *uint64, fromHeight uint64) (*Engine, *mockGovernanceState, time.Time) {
	t.Helper()
	snapshot, _, _, _ := snapshotWithAnAttacker()
	now := time.Unix(1_700_000_500, 0).UTC()
	state := newMockGovernanceState(nil)
	state.proposals[1] = &Proposal{ID: 1, Status: ProposalStatusVotingPeriod, VotingStart: now.Add(-time.Hour), VotingEnd: now.Add(time.Hour)}
	state.snapshots[7] = snapshot
	state.lastEpoch = 7
	state.hasLastEpoch = true
	engine := NewEngine()
	engine.SetState(state)
	engine.SetNowFunc(func() time.Time { return now })
	if height != nil {
		engine.SetStakeVoting(fromHeight, func() uint64 { return *height })
	}
	return engine, state, now
}

func TestWithTheRuleOffAnAccountWithNoStakeVotesWithItsEngagementShare(t *testing.T) {
	_, v1, _, attacker := snapshotWithAnAttacker()
	for name, setup := range map[string]func() *Engine{
		"never set": func() *Engine { e, _, _ := voteEngine(t, nil, 0); return e },
		"height zero": func() *Engine {
			h := uint64(1_000)
			e, _, _ := voteEngine(t, &h, 0)
			return e
		},
	} {
		engine := setup()
		if err := engine.CastVote(1, attacker, "yes"); err != nil {
			t.Fatalf("%s: the engaged account could not vote: %v", name, err)
		}
		if err := engine.CastVote(1, v1, "no"); err != nil {
			t.Fatalf("%s: validator vote: %v", name, err)
		}
	}
	engine, state, _ := voteEngine(t, nil, 0)
	if err := engine.CastVote(1, attacker, "yes"); err != nil {
		t.Fatal(err)
	}
	if got := state.votes[voteStorageKey(1, attacker)].PowerBps; got != 3000 {
		t.Fatalf("with the rule off the engaged account's power is %d, want its whole weight 3000", got)
	}
	if err := engine.CastVote(1, v1, "yes"); err != nil {
		t.Fatal(err)
	}
	if got := state.votes[voteStorageKey(1, v1)].PowerBps; got != 3500 {
		t.Fatalf("with the rule off a validator's power is %d, want its whole weight 3500", got)
	}
}

func TestFromTheHeightAnAccountWithNoStakeHasNoVotingPower(t *testing.T) {
	height := uint64(100)
	engine, state, _ := voteEngine(t, &height, 100)
	_, v1, v2, attacker := snapshotWithAnAttacker()

	err := engine.CastVote(1, attacker, "yes")
	if err == nil || !strings.Contains(err.Error(), "zero voting power") {
		t.Fatalf("the engaged account with no stake voted with the rule on: %v", err)
	}
	if _, ok := state.votes[voteStorageKey(1, attacker)]; ok {
		t.Fatalf("a ballot of the account with no stake was stored")
	}
	// The validators vote with their stake share, which sums to the whole scale.
	for _, v := range [][20]byte{v1, v2} {
		if err := engine.CastVote(1, v, "no"); err != nil {
			t.Fatalf("validator vote: %v", err)
		}
		if got := state.votes[voteStorageKey(1, v)].PowerBps; got != 5000 {
			t.Fatalf("a validator's power is %d with the rule on, want its stake share 5000", got)
		}
	}
}

func TestTheRuleStartsAtItsHeightAndNotBefore(t *testing.T) {
	_, v1, _, attacker := snapshotWithAnAttacker()
	for _, tc := range []struct {
		height    uint64
		wantAtt   bool
		wantPower uint32
	}{{99, true, 3500}, {100, false, 5000}, {101, false, 5000}} {
		h := tc.height
		engine, state, _ := voteEngine(t, &h, 100)
		attErr := engine.CastVote(1, attacker, "yes")
		if (attErr == nil) != tc.wantAtt {
			t.Fatalf("height %d: the account with no stake voted=%v (%v), want %v", h, attErr == nil, attErr, tc.wantAtt)
		}
		if err := engine.CastVote(1, v1, "yes"); err != nil {
			t.Fatalf("height %d: %v", h, err)
		}
		if got := state.votes[voteStorageKey(1, v1)].PowerBps; got != tc.wantPower {
			t.Fatalf("height %d: a validator's power is %d, want %d", h, got, tc.wantPower)
		}
	}
}

// A function that reports no height leaves the rule off, so an engine built without a block context behaves as before.
func TestARuleWithoutABlockHeightFunctionIsOff(t *testing.T) {
	_, _, _, attacker := snapshotWithAnAttacker()
	engine, _, _ := voteEngine(t, nil, 0)
	engine.SetStakeVoting(1, nil)
	if err := engine.CastVote(1, attacker, "yes"); err != nil {
		t.Fatalf("a rule with no height function must stay off: %v", err)
	}
}

// The whole point: one account with no stake can no longer pass a proposal by itself, and the validators' ballots decide it.
func TestAProposalCannotBePassedByAnAccountWithNoStake(t *testing.T) {
	_, v1, v2, attacker := snapshotWithAnAttacker()
	policy := ProposalPolicy{MinDepositWei: big.NewInt(0), VotingPeriodSeconds: 1000, TimelockSeconds: 1000, QuorumBps: 2000, PassThresholdBps: 5000}
	tallyWith := func(rule bool) (*Tally, ProposalStatus, int) {
		height := uint64(200)
		from := uint64(0)
		if rule {
			from = 100
		}
		engine, state, _ := voteEngine(t, &height, from)
		engine.SetPolicy(policy)
		cast := 0
		if err := engine.CastVote(1, attacker, "yes"); err == nil {
			cast++
		}
		votes := make([]*Vote, 0, 3)
		for _, voter := range [][20]byte{attacker, v1, v2} {
			if v, ok := state.votes[voteStorageKey(1, voter)]; ok {
				votes = append(votes, v)
			}
		}
		tally, status, err := engine.ComputeTally(&Proposal{ID: 1}, votes)
		if err != nil {
			t.Fatalf("tally: %v", err)
		}
		return tally, status, cast
	}
	_, status, cast := tallyWith(false)
	if status != ProposalStatusPassed || cast != 1 {
		t.Fatalf("with the rule off the account with no stake should pass the proposal alone (status %v, cast %d): the test setup does not show the problem", status, cast)
	}
	tally, status, cast := tallyWith(true)
	if cast != 0 || status == ProposalStatusPassed {
		t.Fatalf("with the rule on a proposal voted by the account with no stake alone has status %v and tally %+v (ballots cast: %d)", status, tally, cast)
	}
}

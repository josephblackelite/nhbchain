package core

import (
	"strings"
	"testing"

	"nhbchain/config"
)

// PL-EXT-39 through the real epoch processing and the real transaction-path governance engine: an account with no stake that
// made a transaction holds engagement weight in the stored snapshot, and from GovernanceStakeVotingActivationHeight a vote
// carries the stake share alone (StateProcessor.governanceEngine hands the height to the engine).

func engagedEnv(t *testing.T) (*govWeightEnv, [20]byte) {
	t.Helper()
	var engaged [20]byte
	engaged[19] = 0xE1
	env := newGovWeightEnv(t, 0, 100)
	if err := env.manager.PotsoMetricsAddEngagement(0, engaged, 5, 0, 0); err != nil {
		t.Fatalf("seed engagement: %v", err)
	}
	env.advance(2)
	snap := env.govSnapshot(0)
	entry, ok := snap[engaged]
	if !ok || entry.WeightBps == 0 || stakeOf(t, snap, engaged).Sign() != 0 {
		t.Fatalf("test setup: the engaged account with no stake should hold engagement weight in the snapshot (%+v, %v)", entry, ok)
	}
	if entry.StakeShareBps != 0 {
		t.Fatalf("test setup: the account with no stake has a stake share of %d", entry.StakeShareBps)
	}
	return env, engaged
}

func TestGovernanceStakeVoting_OffAnAccountWithNoStakeVotes(t *testing.T) {
	env, engaged := engagedEnv(t)
	for _, height := range []uint64{0, env.height + 100} { // never, and a height this run never reaches
		env.sp.SetValidatorRules(ValidatorRules{GovernanceStakeVotingActivationHeight: height})
		id, err := castVote(t, env, engaged)
		if err != nil {
			t.Fatalf("rule height %d: the account with no stake could not vote: %v", height, err)
		}
		vote, ok, err := env.manager.GovernanceGetVote(id, engaged[:])
		if err != nil || !ok || vote.PowerBps == 0 {
			t.Fatalf("rule height %d: ballot not recorded with power: %v %v %+v", height, ok, err, vote)
		}
		if want := uint32(env.govSnapshot(0)[engaged].WeightBps); vote.PowerBps != want {
			t.Fatalf("rule height %d: power %d, want its whole weight %d", height, vote.PowerBps, want)
		}
	}
}

func TestGovernanceStakeVoting_OnAnAccountWithNoStakeCannotVoteAndValidatorsVoteWithTheirStakeShare(t *testing.T) {
	env, engaged := engagedEnv(t)
	env.sp.SetValidatorRules(ValidatorRules{GovernanceStakeVotingActivationHeight: env.height})
	_, err := castVote(t, env, engaged)
	if err == nil || !strings.Contains(err.Error(), "zero voting power") {
		t.Fatalf("the account with no stake voted with the rule in force: %v", err)
	}
	for _, v := range [][20]byte{env.v1, env.v2} {
		id, err := castVote(t, env, v)
		if err != nil {
			t.Fatalf("a validator could not vote with the rule on: %v", err)
		}
		vote, ok, err := env.manager.GovernanceGetVote(id, v[:])
		if err != nil || !ok {
			t.Fatalf("ballot: %v %v", ok, err)
		}
		entry := env.govSnapshot(0)[v]
		if vote.PowerBps != uint32(entry.StakeShareBps) || entry.StakeShareBps == 0 {
			t.Fatalf("a validator's power is %d, want its stake share %d", vote.PowerBps, entry.StakeShareBps)
		}
		if uint64(vote.PowerBps) == entry.WeightBps {
			t.Fatalf("the ballot carries the whole weight %d: the rule is not applied", entry.WeightBps)
		}
	}
}

func TestGovernanceStakeVoting_TheRuleComesFromTheSettingsByName(t *testing.T) {
	// The setting reaches the rules by its name, so a configured height is the one the engine is given.
	if got := ValidatorRulesFromConfig(&config.Config{GovernanceStakeVotingActivationHeight: 123}).GovernanceStakeVotingActivationHeight; got != 123 {
		t.Fatalf("the rules read from the settings carry height %d, want 123", got)
	}
	if got := ValidatorRulesFromConfig(&config.Config{}).GovernanceStakeVotingActivationHeight; got != 0 {
		t.Fatalf("an unset setting reads as %d, want 0 (never)", got)
	}
	rules := ValidatorRules{GovernanceStakeVotingActivationHeight: 123}
	env, engaged := engagedEnv(t)
	env.sp.SetValidatorRules(rules)
	if got := env.sp.ValidatorRulesInForce().GovernanceStakeVotingActivationHeight; got != 123 {
		t.Fatalf("the rules in force carry height %d, want 123", got)
	}
	// Below the height the engagement vote is still accepted: the processor's block height is the one in the engine.
	if env.height >= 123 {
		t.Fatalf("test setup: the chain is already at height %d", env.height)
	}
	if _, err := castVote(t, env, engaged); err != nil {
		t.Fatalf("below the rule's height the account with no stake could not vote: %v", err)
	}
}

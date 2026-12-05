package core

import (
	"math/big"
	"testing"
	"time"

	"nhbchain/config"
	nhbstate "nhbchain/core/state"
	"nhbchain/core/types"
)

// A wallet that undelegates fully while a pending POS hold keeps its locked balance above
// zero stays in the validator's delegator index (the entry is removed only when the locked
// balance reaches zero), and its DelegatedValidator is not cleared either. Once the hold
// clears the wallet may delegate to another validator, and both validators' staker pools
// then paid it by its whole locked balance. These tests cover
// StakerPoolTargetFilterActivationHeight (ledger PL-EXT-67): from the height a pool pays
// only the indexed delegators whose own delegation points at that validator.

const stakerPoolTargetFilterActivation = uint64(300)

// stalePoolFixture is the unstake guard's fixture (validator A funded by an honest
// delegator with 5000 and by the holder with 100) with the holder taken through the
// sequence of the report: undelegate everything while its 6000 hold is pending, let the
// hold be voided, delegate 100 to validator B. The holder is then delegated to B and still
// listed under A.
type stalePoolFixture struct {
	*posGuardFixture
	validatorB [20]byte
}

func newStalePoolFixture(t *testing.T, activation uint64) *stalePoolFixture {
	t.Helper()
	f := newPOSGuardFixture(t, 0, 100)
	f.sp.SetValidatorRules(ValidatorRules{StakerPoolTargetFilterActivationHeight: activation})
	s := &stalePoolFixture{posGuardFixture: f}
	s.validatorB[19] = 0xc6
	writeAccount(t, f.sp, s.validatorB, &types.Account{BalanceZNHB: big.NewInt(0)})

	f.atHeight(150, time.Second)
	if _, err := f.sp.StakeUndelegate(f.holder[:], big.NewInt(100)); err != nil {
		t.Fatalf("holder undelegates: %v", err)
	}
	// The hold keeps the locked balance above zero, so the delegation is not cleared.
	f.requireLocked(f.holder, 6_000)
	if _, err := f.lifecycle.Void(f.holderHold, "test", f.holder); err != nil {
		t.Fatalf("void: %v", err)
	}
	f.requireLocked(f.holder, 0)
	if got := f.account(f.holder).DelegatedValidator; string(got) != string(f.validator[:]) {
		t.Fatalf("the test needs the holder still recorded as delegated to A: %x", got)
	}
	if _, err := f.sp.StakeDelegate(f.holder[:], s.validatorB[:], big.NewInt(100)); err != nil {
		t.Fatalf("holder delegates to B: %v", err)
	}
	f.requireLocked(f.holder, 100)
	if got := f.account(f.holder).DelegatedValidator; string(got) != string(s.validatorB[:]) {
		t.Fatalf("the holder is not delegated to B: %x", got)
	}
	if !s.indexedUnder(f.validator) {
		t.Fatalf("the test needs the holder still listed under A")
	}
	if !s.indexedUnder(s.validatorB) {
		t.Fatalf("the holder is not listed under B")
	}
	return s
}

func (s *stalePoolFixture) indexedUnder(validator [20]byte) bool {
	s.t.Helper()
	delegators, err := nhbstate.NewManager(s.sp.Trie).StakeValidatorDelegators(validator)
	if err != nil {
		s.t.Fatalf("read the delegator index: %v", err)
	}
	for _, d := range delegators {
		if d == s.holder {
			return true
		}
	}
	return false
}

// splitFor pays amount through the staker pool of validator at height and returns what
// each wallet was credited; the amounts must add up to amount.
func (f *posGuardFixture) splitFor(validator [20]byte, height uint64, amount int64) map[[20]byte]int64 {
	f.t.Helper()
	f.atHeight(height, time.Second)
	rewardMap := make(map[string]*accountReward)
	f.sp.splitStakerReward(nhbstate.NewManager(f.sp.Trie), validator[:], big.NewInt(amount), rewardMap)
	got := make(map[[20]byte]int64)
	var total int64
	for key, reward := range rewardMap {
		var addr [20]byte
		copy(addr[:], key)
		got[addr] = reward.stakers.Int64()
		total += reward.stakers.Int64()
	}
	if total != amount {
		f.t.Fatalf("the split paid %d of %d: %v", total, amount, got)
	}
	return got
}

// Off, by default and below the height, the stale entry is paid: the holder's 100 in B is
// paid by A's pool as well as by B's.
func TestStakerPoolTargetFilterOffPaysTheStaleEntry(t *testing.T) {
	for _, tc := range []struct {
		name       string
		activation uint64
		height     uint64
	}{
		{"default", 0, 1_000_000},
		{"below the height", stakerPoolTargetFilterActivation, stakerPoolTargetFilterActivation - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStalePoolFixture(t, tc.activation)
			a := s.splitFor(s.validator, tc.height, 5_100)
			if a[s.honest] != 5_000 || a[s.holder] != 100 {
				t.Fatalf("A's pool: honest %d (want 5000), holder %d (want 100): %v", a[s.honest], a[s.holder], a)
			}
			b := s.splitFor(s.validatorB, tc.height, 1_000)
			if b[s.holder] != 1_000 || len(b) != 1 {
				t.Fatalf("B's pool must pay its delegator in full: %v", b)
			}
		})
	}
}

// From the height A's pool no longer pays the holder: it is delegated to B, and B's pool
// pays it exactly as before.
func TestStakerPoolTargetFilterOnSkipsTheStaleEntry(t *testing.T) {
	for _, height := range []uint64{stakerPoolTargetFilterActivation, stakerPoolTargetFilterActivation + 1, 5_000_000} {
		s := newStalePoolFixture(t, stakerPoolTargetFilterActivation)
		a := s.splitFor(s.validator, height, 5_000)
		if a[s.honest] != 5_000 {
			t.Fatalf("height %d: honest delegator %d, want all 5000: %v", height, a[s.honest], a)
		}
		if _, ok := a[s.holder]; ok {
			t.Fatalf("height %d: A's pool paid a wallet delegated to B: %v", height, a)
		}
		b := s.splitFor(s.validatorB, height, 1_000)
		if b[s.holder] != 1_000 || len(b) != 1 {
			t.Fatalf("height %d: B's pool must pay its delegator in full: %v", height, b)
		}
	}
}

// A delegator that is delegated to the validator being paid is weighed exactly as before.
func TestStakerPoolTargetFilterLeavesAnHonestDelegatorAlone(t *testing.T) {
	f := newPOSGuardFixture(t, 0, 100)
	f.sp.SetValidatorRules(ValidatorRules{StakerPoolTargetFilterActivationHeight: stakerPoolTargetFilterActivation})
	f.requireShares(f.split(stakerPoolTargetFilterActivation, 5_100+6_000), 5_000, 6_100)
}

// With PL-EXT-25 on as well (a hold is not weight) the two rules agree on the honest
// delegator: the filter takes nothing off a wallet delegated to the validator.
func TestStakerPoolTargetFilterTogetherWithTheHoldWeightRule(t *testing.T) {
	f := newPOSGuardFixture(t, 0, 100)
	f.sp.SetValidatorRules(ValidatorRules{
		StakerPoolTargetFilterActivationHeight: stakerPoolTargetFilterActivation,
		DelegatorHoldWeightActivationHeight:    stakerPoolTargetFilterActivation,
	})
	f.requireShares(f.split(stakerPoolTargetFilterActivation, 5_100), 5_000, 100)
}

// An indexed wallet with no delegation recorded at all (its locked balance is all held)
// is not paid from the height.
func TestStakerPoolTargetFilterSkipsAWalletWithNoDelegation(t *testing.T) {
	f := newPOSGuardFixture(t, 0, 100)
	f.sp.SetValidatorRules(ValidatorRules{StakerPoolTargetFilterActivationHeight: stakerPoolTargetFilterActivation})
	holder := f.account(f.holder)
	holder.DelegatedValidator = nil
	writeAccount(t, f.sp, f.holder, holder)

	off := f.split(stakerPoolTargetFilterActivation-1, 11_100)
	if off[f.honest] != 5_000 || off[f.holder] != 6_100 {
		t.Fatalf("before the height: %v, want 5000 and 6100", off)
	}
	on := f.split(stakerPoolTargetFilterActivation, 5_000)
	if on[f.honest] != 5_000 {
		t.Fatalf("from the height the honest delegator is paid in full: %v", on)
	}
	if _, ok := on[f.holder]; ok {
		t.Fatalf("from the height a wallet with no delegation was paid: %v", on)
	}
}

// When no indexed delegator is delegated to the validator and the validator staked nothing
// itself, the pool is paid to the validator, as it always was for a pool without weights:
// the epoch's emission is accounted for to the last unit.
func TestStakerPoolTargetFilterNobodyLeftPaysTheValidator(t *testing.T) {
	s := newStalePoolFixture(t, stakerPoolTargetFilterActivation)
	// The honest delegator is no longer delegated to A either.
	honest := s.account(s.honest)
	honest.DelegatedValidator = nil
	writeAccount(t, s.sp, s.honest, honest)

	got := s.splitFor(s.validator, stakerPoolTargetFilterActivation, 1_000)
	if got[s.validator] != 1_000 || len(got) != 1 {
		t.Fatalf("the validator is paid in full when no one is left: %v", got)
	}
}

// The rule is read from the setting of the same name, off when the setting is not there,
// and the processor reports what it was given.
func TestStakerPoolTargetFilterRuleIsReadFromTheConfig(t *testing.T) {
	if got := ValidatorRulesFromConfig(&config.Config{}).StakerPoolTargetFilterActivationHeight; got != 0 {
		t.Fatalf("rule with no setting = %d, want 0 (off)", got)
	}
	cfg := &config.Config{StakerPoolTargetFilterActivationHeight: stakerPoolTargetFilterActivation}
	if got := ValidatorRulesFromConfig(cfg).StakerPoolTargetFilterActivationHeight; got != stakerPoolTargetFilterActivation {
		t.Fatalf("rule read from the config = %d, want %d", got, stakerPoolTargetFilterActivation)
	}
	s := newStalePoolFixture(t, stakerPoolTargetFilterActivation)
	if got := s.sp.ValidatorRulesInForce().StakerPoolTargetFilterActivationHeight; got != stakerPoolTargetFilterActivation {
		t.Fatalf("rule in force = %d, want %d", got, stakerPoolTargetFilterActivation)
	}
}

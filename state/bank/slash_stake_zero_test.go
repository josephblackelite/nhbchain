package bank

import (
	"math/big"
	"testing"
)

// PL-R5T-26, the case of Arifin (@pinrocks): an offender whose recorded Stake is 0 but
// that still holds a locked balance (a pending point-of-sale hold, an outgoing
// delegation) and an unclaimed unbond made out of its own stake. The slasher skips the
// clamp by Stake when Stake is 0, so the penalty is bounded by the locked balance alone
// and falls on it first; the unbond that really was the stake is reached only for what
// the locked balance does not cover. The total forfeited is the same either way. These
// tests state both facts so a later change to which balance bears the penalty has to be
// made on purpose (it is a consensus change, behind an activation height).

// The total forfeited is min(amount, locked + own unbonds) for any mix, whatever the
// recorded Stake, and the locked balance bears it first.
func TestReachingSlasherWithNoStakeForfeitsTheLockedBalanceAndTheUnbondTogether(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		locked, unbonded, amount  int64
		wantForfeited, wantLocked int64
		wantUnbondLeft            int64
	}{
		{"amount inside the locked balance", 300, 500, 100, 100, 200, 500},
		{"amount equal to the locked balance", 300, 500, 300, 300, 0, 500},
		{"amount past the locked balance", 300, 500, 400, 400, 0, 400},
		{"amount past both", 300, 500, 1_000, 800, 0, 0},
		{"nothing locked", 0, 500, 400, 400, 0, 100},
		{"no unbond", 300, 0, 400, 300, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr := newTestManager(t)
			offender, treasury := [20]byte{0x01}, [20]byte{0xEE}
			var unbonds = []int64{}
			if tc.unbonded > 0 {
				seedOffender(t, mgr, offender, tc.locked, 0, unbond(1, offender[:], tc.unbonded))
				unbonds = []int64{tc.wantUnbondLeft}
			} else {
				seedOffender(t, mgr, offender, tc.locked, 0)
			}
			applied, err := NewValidatorSlasher(mgr, treasury).ReachingPendingUnbonds().SlashApplied(offender, big.NewInt(tc.amount))
			if err != nil {
				t.Fatalf("slash: %v", err)
			}
			if applied.Cmp(big.NewInt(tc.wantForfeited)) != 0 {
				t.Fatalf("forfeited %s, want %d", applied, tc.wantForfeited)
			}
			acct, _ := mgr.GetAccount(offender[:])
			if acct.LockedZNHB.Cmp(big.NewInt(tc.wantLocked)) != 0 {
				t.Fatalf("locked %s, want %d", acct.LockedZNHB, tc.wantLocked)
			}
			if acct.Stake.Sign() != 0 {
				t.Fatalf("stake %s, want it left at 0", acct.Stake)
			}
			left := unbondAmounts(t, mgr, offender)
			if tc.wantUnbondLeft == 0 {
				unbonds = []int64{}
			}
			if !eq(left, unbonds) {
				t.Fatalf("unbonds left %v, want %v", left, unbonds)
			}
			tr, _ := mgr.GetAccount(treasury[:])
			if tr.BalanceZNHB.Cmp(big.NewInt(tc.wantForfeited)) != 0 {
				t.Fatalf("treasury holds %s, want %d", tr.BalanceZNHB, tc.wantForfeited)
			}
		})
	}
}

// With no recorded stake the locked balance is not clamped by it, so a locked balance that
// is not stake (here 300, all of it held) bears the whole penalty while the unbond that was
// the stake stays whole. With a recorded stake of 100 the clamp protects the rest of the
// locked balance, and the unbond bears what the stake does not cover. This is the
// mis-targeting of PL-R5T-26; the test pins today's behaviour.
func TestReachingSlasherStakeZeroLetsTheLockedBalanceBearThePenaltyBeforeTheUnbond(t *testing.T) {
	offender, treasury := [20]byte{0x01}, [20]byte{0xEE}

	noStake := newTestManager(t)
	seedOffender(t, noStake, offender, 300, 0, unbond(1, offender[:], 500))
	applied, err := NewValidatorSlasher(noStake, treasury).ReachingPendingUnbonds().SlashApplied(offender, big.NewInt(300))
	if err != nil {
		t.Fatalf("slash with no stake: %v", err)
	}
	if applied.Cmp(big.NewInt(300)) != 0 {
		t.Fatalf("forfeited %s, want 300", applied)
	}
	acct, _ := noStake.GetAccount(offender[:])
	if acct.LockedZNHB.Sign() != 0 {
		t.Fatalf("no stake: locked %s, want 0 (it bore the whole penalty)", acct.LockedZNHB)
	}
	if got := unbondAmounts(t, noStake, offender); !eq(got, []int64{500}) {
		t.Fatalf("no stake: unbonds %v, want the unbond untouched at 500", got)
	}

	withStake := newTestManager(t)
	seedOffender(t, withStake, offender, 300, 100, unbond(1, offender[:], 500))
	applied, err = NewValidatorSlasher(withStake, treasury).ReachingPendingUnbonds().SlashApplied(offender, big.NewInt(300))
	if err != nil {
		t.Fatalf("slash with a stake: %v", err)
	}
	if applied.Cmp(big.NewInt(300)) != 0 {
		t.Fatalf("forfeited %s, want 300 (100 locked + 200 of the unbond)", applied)
	}
	acct, _ = withStake.GetAccount(offender[:])
	if acct.LockedZNHB.Cmp(big.NewInt(200)) != 0 {
		t.Fatalf("stake 100: locked %s, want 200 (the clamp spared the rest)", acct.LockedZNHB)
	}
	if got := unbondAmounts(t, withStake, offender); !eq(got, []int64{300}) {
		t.Fatalf("stake 100: unbonds %v, want 300 left", got)
	}
}

// With both rules on (the slasher spares pending point-of-sale holds, PL-EXT-94, and reaches
// the offender's own unbonds, PL-R5T-26 part 1) a locked balance that is all held is not
// touched at all, and the unbond that was the stake bears the penalty: the two rules
// together remove the mis-targeting for a hold.
func TestSparingAndReachingSlasherTakesTheUnbondNotTheHold(t *testing.T) {
	mgr := newTestManager(t)
	offender, treasury := [20]byte{0x01}, [20]byte{0xEE}
	seedOffender(t, mgr, offender, 300, 0, unbond(1, offender[:], 500))
	slasher := NewValidatorSlasher(mgr, treasury).
		SparingPendingHolds(holdsOf(map[[20]byte]int64{offender: 300})).
		ReachingPendingUnbonds()
	applied, err := slasher.SlashApplied(offender, big.NewInt(300))
	if err != nil {
		t.Fatalf("slash: %v", err)
	}
	if applied.Cmp(big.NewInt(300)) != 0 {
		t.Fatalf("forfeited %s, want 300", applied)
	}
	acct, _ := mgr.GetAccount(offender[:])
	if acct.LockedZNHB.Cmp(big.NewInt(300)) != 0 {
		t.Fatalf("locked %s, want the 300 held untouched", acct.LockedZNHB)
	}
	if got := unbondAmounts(t, mgr, offender); !eq(got, []int64{200}) {
		t.Fatalf("unbonds %v, want 200 left (300 of 500 taken)", got)
	}
}

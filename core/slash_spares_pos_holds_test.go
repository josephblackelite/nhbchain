package core

import (
	"math/big"
	"testing"
	"time"

	"nhbchain/core/types"
	"nhbchain/native/pos"
)

// PL-EXT-94: a proven double-sign forfeits the offender's locked ZNHB, and a validator that is
// also a point-of-sale payer carries its pending holds in the same balance as its bond. These
// tests place a real hold through the POS lifecycle, process a genuine double-sign report the
// way a block does, and look at what is left, with the rule off and on.

func sparesAt(h uint64) ValidatorRules { return ValidatorRules{SlashSparesPOSHoldsActivationHeight: h} }

// hold places a pending authorization of amount with payer as the payer and returns the
// lifecycle that can capture or void it.
func (e *slashEnv) hold(payer [20]byte, amount int64) (*pos.Lifecycle, [32]byte) {
	e.t.Helper()
	var merchant [20]byte
	merchant[19] = 0xE1
	writeAccount(e.t, e.sp, merchant, &types.Account{BalanceZNHB: big.NewInt(0)})
	e.sp.BeginBlock(60, slashNow)
	lc := pos.NewLifecycle(e.manager)
	lc.SetNowFunc(func() time.Time { return e.sp.blockTimestamp() })
	auth, err := lc.Authorize(payer, merchant, big.NewInt(amount), uint64(slashNow.Add(48*time.Hour).Unix()), nil)
	if err != nil {
		e.t.Fatalf("authorize %d: %v", amount, err)
	}
	return lc, auth.ID
}

func (e *slashEnv) requireLocked(addr [20]byte, want int64) {
	e.t.Helper()
	locked, _, _, _ := e.account(addr)
	if locked.Cmp(big.NewInt(want)) != 0 {
		e.t.Fatalf("locked balance is %s, want %d", locked, want)
	}
}

// Off, the slash takes into the hold and leaves the authorization uncoverable: today's
// behaviour, pinned. Own bond 2,000, 3,000 delegated in, a hold of 6,000: the stake is 5,000
// and the locked balance 8,000.
func TestSlashSparesPOSHolds_OffTakesIntoTheHold(t *testing.T) {
	for _, from := range []uint64{0, 1_000_000} {
		env := newSlashEnv(t, sparesAt(from), 2_000, 3_000)
		lc, id := env.hold(env.offender, 6_000)
		env.requireLocked(env.offender, 8_000)
		env.process(200)
		env.requireLocked(env.offender, 3_000)
		if got := env.penaltyEventAmount(); got != "5000" {
			t.Fatalf("height %d: penalty event slashAmt = %s, want 5000", from, got)
		}
		held, err := lc.PendingHeld(env.offender)
		if err != nil || held.Cmp(big.NewInt(6_000)) != 0 {
			t.Fatalf("pending held = %v (%v), want 6000", held, err)
		}
		if _, err := lc.Void(id, "payer", env.offender); err == nil {
			t.Fatalf("height %d: the hold was voided although the locked balance no longer covers it", from)
		}
	}
}

// On, only the bond is forfeited: the hold stays locked, the payer can void it and get the
// ZNHB back, and the stake is what was delegated in.
func TestSlashSparesPOSHolds_OnTakesOnlyTheBond(t *testing.T) {
	env := newSlashEnv(t, sparesAt(100), 2_000, 3_000)
	lc, id := env.hold(env.offender, 6_000)
	_, _, _, treasuryBefore := env.account(env.sp.evidenceSlashTreasury())
	env.process(200)

	env.requireLocked(env.offender, 6_000)
	_, stake, _, _ := env.account(env.offender)
	if stake.Cmp(big.NewInt(3_000)) != 0 {
		t.Fatalf("stake %s, want the 3000 delegated in", stake)
	}
	if got := env.penaltyEventAmount(); got != "2000" {
		t.Fatalf("penalty event slashAmt = %s, want 2000", got)
	}
	_, _, _, treasuryAfter := env.account(env.sp.evidenceSlashTreasury())
	if gained := new(big.Int).Sub(treasuryAfter, treasuryBefore); gained.Cmp(big.NewInt(2_000)) != 0 {
		t.Fatalf("the treasury gained %s, want 2000", gained)
	}
	held, err := lc.PendingHeld(env.offender)
	if err != nil || held.Cmp(big.NewInt(6_000)) != 0 {
		t.Fatalf("pending held = %v (%v), want the 6000 untouched", held, err)
	}
	_, _, _, liquidBefore := env.account(env.offender)
	if _, err := lc.Void(id, "payer", env.offender); err != nil {
		t.Fatalf("the payer cannot void its hold after the slash: %v", err)
	}
	env.requireLocked(env.offender, 0)
	_, _, _, liquidAfter := env.account(env.offender)
	if returned := new(big.Int).Sub(liquidAfter, liquidBefore); returned.Cmp(big.NewInt(6_000)) != 0 {
		t.Fatalf("the voided hold returned %s, want 6000", returned)
	}
}

// The merchant's capture still works after the slash.
func TestSlashSparesPOSHolds_OnTheMerchantCanStillCapture(t *testing.T) {
	env := newSlashEnv(t, sparesAt(100), 2_000, 3_000)
	lc, id := env.hold(env.offender, 6_000)
	env.process(200)
	var merchant [20]byte
	merchant[19] = 0xE1
	if _, err := lc.Capture(id, big.NewInt(6_000), merchant); err != nil {
		t.Fatalf("the merchant cannot capture after the slash: %v", err)
	}
	_, _, _, merchantBalance := env.account(merchant)
	if merchantBalance.Cmp(big.NewInt(6_000)) != 0 {
		t.Fatalf("the merchant received %s, want 6000", merchantBalance)
	}
	env.requireLocked(env.offender, 0)
}

// The rule starts at its height.
func TestSlashSparesPOSHolds_ActivationBoundary(t *testing.T) {
	before := newSlashEnv(t, sparesAt(200), 2_000, 3_000)
	before.hold(before.offender, 6_000)
	before.process(199)
	before.requireLocked(before.offender, 3_000)

	at := newSlashEnv(t, sparesAt(200), 2_000, 3_000)
	at.hold(at.offender, 6_000)
	at.process(200)
	at.requireLocked(at.offender, 6_000)
}

// With no hold, the rule changes nothing: the whole bond is forfeited either way.
func TestSlashSparesPOSHolds_NoHoldIsUnchanged(t *testing.T) {
	for _, from := range []uint64{0, 100} {
		env := newSlashEnv(t, sparesAt(from), 2_000, 3_000)
		env.process(200)
		env.requireLocked(env.offender, 0)
		if got := env.penaltyEventAmount(); got != "2000" {
			t.Fatalf("rule from %d: penalty event slashAmt = %s, want 2000", from, got)
		}
	}
}

// A hold some OTHER payer has placed does not reduce what the offender forfeits.
func TestSlashSparesPOSHolds_AnotherPayersHoldIsNotTheOffenders(t *testing.T) {
	env := newSlashEnv(t, sparesAt(100), 2_000, 0)
	var other [20]byte
	other[19] = 0xB7
	writeAccount(t, env.sp, other, &types.Account{BalanceZNHB: big.NewInt(50_000)})
	env.hold(other, 4_000)
	env.process(200)
	env.requireLocked(env.offender, 0)
	env.requireLocked(other, 4_000)
	if got := env.penaltyEventAmount(); got != "2000" {
		t.Fatalf("penalty event slashAmt = %s, want the whole 2000 bond", got)
	}
}

// Together with the reach into pending unbonds: the hold is spared, then the part the locked
// balance could not give is taken from the offender's own unbond.
func TestSlashSparesPOSHolds_WithPendingUnbonds(t *testing.T) {
	rules := ValidatorRules{SlashSparesPOSHoldsActivationHeight: 100, SlashPendingUnbondsActivationHeight: 100}
	env := newSlashEnv(t, rules, 2_000, 0)
	env.unbondOwn(1_000)
	env.hold(env.offender, 6_000)
	env.requireLocked(env.offender, 7_000)
	env.process(200)
	locked, stake, unbonding, _ := env.account(env.offender)
	if locked.Cmp(big.NewInt(6_000)) != 0 {
		t.Fatalf("locked %s, want exactly the 6000 held", locked)
	}
	if stake.Sign() != 0 || unbonding.Sign() != 0 {
		t.Fatalf("stake %s unbonding %s, want both forfeited", stake, unbonding)
	}
	if got := env.penaltyEventAmount(); got != "2000" {
		t.Fatalf("penalty event slashAmt = %s, want 2000 (1000 locked + 1000 unbonded)", got)
	}
}

// Nothing is created or destroyed: the offender and the treasury hold the same total before
// and after, liquid plus locked.
func TestSlashSparesPOSHolds_ConservesZNHB(t *testing.T) {
	env := newSlashEnv(t, sparesAt(100), 2_000, 3_000)
	env.hold(env.offender, 6_000)
	total := func() *big.Int {
		sum := big.NewInt(0)
		for _, addr := range [][20]byte{env.offender, env.sp.evidenceSlashTreasury()} {
			locked, _, _, balance := env.account(addr)
			sum.Add(sum, locked).Add(sum, balance)
		}
		return sum
	}
	before := total()
	env.process(200)
	if after := total(); after.Cmp(before) != 0 {
		t.Fatalf("offender plus treasury held %s before and %s after", before, after)
	}
}

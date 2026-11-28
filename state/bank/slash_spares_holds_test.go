package bank

import (
	"errors"
	"math/big"
	"testing"
)

// PL-EXT-94: the slasher can be told to leave the part of the offender's locked balance
// that pending point-of-sale authorizations hold. The default slasher is unchanged (the
// first test pins that).

func holdsOf(amounts map[[20]byte]int64) func([20]byte) (*big.Int, error) {
	return func(addr [20]byte) (*big.Int, error) {
		return big.NewInt(amounts[addr]), nil
	}
}

func TestDefaultSlasherTakesTheHeldPartToo(t *testing.T) {
	mgr := newTestManager(t)
	offender, treasury := [20]byte{0x01}, [20]byte{0xEE}
	seedOffender(t, mgr, offender, 8_000, 5_000) // 2,000 bond + 6,000 held, 5,000 stake (3,000 delegated in)
	applied, err := NewValidatorSlasher(mgr, treasury).SlashApplied(offender, big.NewInt(5_000))
	if err != nil {
		t.Fatalf("slash: %v", err)
	}
	if applied.Cmp(big.NewInt(5_000)) != 0 {
		t.Fatalf("the default slasher forfeited %s, want 5000 (today's behaviour)", applied)
	}
	acct, _ := mgr.GetAccount(offender[:])
	if acct.LockedZNHB.Cmp(big.NewInt(3_000)) != 0 {
		t.Fatalf("locked %s, want 3000: the held 6000 is now short by 3000", acct.LockedZNHB)
	}
}

func TestSparingSlasherLeavesTheHeldPart(t *testing.T) {
	mgr := newTestManager(t)
	offender, treasury := [20]byte{0x01}, [20]byte{0xEE}
	seedOffender(t, mgr, offender, 8_000, 5_000)
	slasher := NewValidatorSlasher(mgr, treasury).SparingPendingHolds(holdsOf(map[[20]byte]int64{offender: 6_000}))
	applied, err := slasher.SlashApplied(offender, big.NewInt(5_000))
	if err != nil {
		t.Fatalf("slash: %v", err)
	}
	if applied.Cmp(big.NewInt(2_000)) != 0 {
		t.Fatalf("forfeited %s, want 2000 (the bond; the 6000 held is spared)", applied)
	}
	acct, _ := mgr.GetAccount(offender[:])
	if acct.LockedZNHB.Cmp(big.NewInt(6_000)) != 0 {
		t.Fatalf("locked %s, want exactly the 6000 held", acct.LockedZNHB)
	}
	if acct.Stake.Cmp(big.NewInt(3_000)) != 0 {
		t.Fatalf("stake %s, want 3000 (5000 less what was forfeited)", acct.Stake)
	}
	treasuryAcct, _ := mgr.GetAccount(treasury[:])
	if treasuryAcct.BalanceZNHB.Cmp(big.NewInt(2_000)) != 0 {
		t.Fatalf("treasury received %s, want 2000", treasuryAcct.BalanceZNHB)
	}
}

func TestSparingSlasherWithNothingHeldIsTheDefault(t *testing.T) {
	for name, held := range map[string]func([20]byte) (*big.Int, error){
		"zero":   holdsOf(nil),
		"nil":    func([20]byte) (*big.Int, error) { return nil, nil },
		"absent": holdsOf(map[[20]byte]int64{{0x77}: 9_999}),
	} {
		t.Run(name, func(t *testing.T) {
			mgr := newTestManager(t)
			offender, treasury := [20]byte{0x01}, [20]byte{0xEE}
			seedOffender(t, mgr, offender, 2_000, 2_000)
			applied, err := NewValidatorSlasher(mgr, treasury).SparingPendingHolds(held).SlashApplied(offender, big.NewInt(2_000))
			if err != nil || applied.Cmp(big.NewInt(2_000)) != 0 {
				t.Fatalf("forfeited %v (%v), want the whole 2000 bond", applied, err)
			}
		})
	}
}

// Held at or above the locked balance leaves nothing to forfeit, and never goes negative.
func TestSparingSlasherHeldAtOrAboveLockedForfeitsNothing(t *testing.T) {
	for _, held := range []int64{3_000, 3_001, 1_000_000} {
		mgr := newTestManager(t)
		offender, treasury := [20]byte{0x01}, [20]byte{0xEE}
		seedOffender(t, mgr, offender, 3_000, 3_000)
		applied, err := NewValidatorSlasher(mgr, treasury).SparingPendingHolds(holdsOf(map[[20]byte]int64{offender: held})).SlashApplied(offender, big.NewInt(3_000))
		if err != nil {
			t.Fatalf("held %d: %v", held, err)
		}
		if applied.Sign() != 0 {
			t.Fatalf("held %d: forfeited %s, want 0", held, applied)
		}
		acct, _ := mgr.GetAccount(offender[:])
		if acct.LockedZNHB.Cmp(big.NewInt(3_000)) != 0 || acct.Stake.Cmp(big.NewInt(3_000)) != 0 {
			t.Fatalf("held %d: locked %s stake %s, want both untouched", held, acct.LockedZNHB, acct.Stake)
		}
	}
}

// The part held is read for the OFFENDER, not for the treasury or anyone else.
func TestSparingSlasherAsksAboutTheOffender(t *testing.T) {
	mgr := newTestManager(t)
	offender, treasury := [20]byte{0x01}, [20]byte{0xEE}
	seedOffender(t, mgr, offender, 5_000, 5_000)
	var asked [][20]byte
	held := func(addr [20]byte) (*big.Int, error) {
		asked = append(asked, addr)
		return big.NewInt(0), nil
	}
	if _, err := NewValidatorSlasher(mgr, treasury).SparingPendingHolds(held).SlashApplied(offender, big.NewInt(1_000)); err != nil {
		t.Fatalf("slash: %v", err)
	}
	if len(asked) != 1 || asked[0] != offender {
		t.Fatalf("asked about %x, want exactly the offender", asked)
	}
}

// A failed read of the holds fails the slash and changes nothing.
func TestSparingSlasherFailsWhenTheHoldsCannotBeRead(t *testing.T) {
	mgr := newTestManager(t)
	offender, treasury := [20]byte{0x01}, [20]byte{0xEE}
	seedOffender(t, mgr, offender, 5_000, 5_000)
	boom := errors.New("index unreadable")
	_, err := NewValidatorSlasher(mgr, treasury).SparingPendingHolds(func([20]byte) (*big.Int, error) { return nil, boom }).SlashApplied(offender, big.NewInt(5_000))
	if !errors.Is(err, boom) {
		t.Fatalf("want the read error, got %v", err)
	}
	acct, _ := mgr.GetAccount(offender[:])
	if acct.LockedZNHB.Cmp(big.NewInt(5_000)) != 0 || acct.Stake.Cmp(big.NewInt(5_000)) != 0 {
		t.Fatalf("a failed slash changed the account: locked %s stake %s", acct.LockedZNHB, acct.Stake)
	}
}

// SparingPendingHolds returns a copy: the slasher it was called on keeps its behaviour.
func TestSparingPendingHoldsDoesNotChangeTheReceiver(t *testing.T) {
	mgr := newTestManager(t)
	offender, treasury := [20]byte{0x01}, [20]byte{0xEE}
	seedOffender(t, mgr, offender, 4_000, 4_000)
	base := NewValidatorSlasher(mgr, treasury)
	_ = base.SparingPendingHolds(holdsOf(map[[20]byte]int64{offender: 4_000}))
	applied, err := base.SlashApplied(offender, big.NewInt(4_000))
	if err != nil || applied.Cmp(big.NewInt(4_000)) != 0 {
		t.Fatalf("the receiver was changed: forfeited %v (%v), want 4000", applied, err)
	}
}

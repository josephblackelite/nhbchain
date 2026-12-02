package core

import (
	"errors"
	"math/big"
	"strings"
	"testing"

	"nhbchain/config"
	"nhbchain/core/types"
)

// The eighth outside review, item 37: the cap on one lock was one base value for every height, so it could only ever be raised
// (lowering it after a lock above the new cap had been accepted would make the node refuse that block on replay). A rotation can
// now name a cap from its height on, which is how the cap is lowered at a FUTURE height; a rotation that names none leaves the
// cap as it was.

func TestTheLockCapFollowsTheRulesInForce(t *testing.T) {
	f := newSenderFixture(t)
	f.fund("alice", wei(10_000), wei(0))
	first := f.defaultParams(100)
	lowered := f.defaultParams(200)
	lowered.MaxLockWei = wei(500)
	silent := f.defaultParams(300) // names no cap: it stays at 500, it does not go back to the base 1000
	raised := f.defaultParams(400)
	raised.MaxLockWei = wei(2_000)
	f.sp.SetBridge(BridgeSettings{ActivationHeight: 100, MaxLockWei: wei(1_000), Params: []BridgeParams{first, lowered, silent, raised}})

	lock := func(amount int64) error {
		return f.send("alice", types.TxTypeBridgeLock, wei(amount), lockPayload())
	}
	statusCap := func() *big.Int {
		t.Helper()
		view, err := f.sp.BridgeStatus()
		if err != nil || view.MaxLockWei == nil {
			t.Fatalf("status: %+v %v", view, err)
		}
		return view.MaxLockWei
	}

	f.atHeight(199)
	if got := statusCap(); got.Cmp(wei(1_000)) != 0 {
		t.Fatalf("before the first rotation the status shows a cap of %s, want 1000", got)
	}
	if err := lock(700); err != nil {
		t.Fatalf("a lock of 700 under the base cap of 1000: %v", err)
	}
	if err := lock(1_100); !errors.Is(err, ErrBridgeAboveMax) {
		t.Fatalf("a lock of 1100 under the base cap of 1000: %v, want ErrBridgeAboveMax", err)
	}

	f.atHeight(200)
	if got := statusCap(); got.Cmp(wei(500)) != 0 {
		t.Fatalf("from the rotation that lowers it the status shows %s, want 500", got)
	}
	if err := lock(700); !errors.Is(err, ErrBridgeAboveMax) {
		t.Fatalf("a lock of 700 after the cap was lowered to 500: %v, want ErrBridgeAboveMax", err)
	}
	if err := lock(500); err != nil {
		t.Fatalf("a lock of 500 at the lowered cap: %v", err)
	}

	f.atHeight(300)
	if got := statusCap(); got.Cmp(wei(500)) != 0 {
		t.Fatalf("a rotation that names no cap shows %s, want the cap of the rotation before it (500), not the base", got)
	}
	if err := lock(600); !errors.Is(err, ErrBridgeAboveMax) {
		t.Fatalf("a lock of 600 under a rotation that names no cap: %v, want ErrBridgeAboveMax (the cap stays 500)", err)
	}

	f.atHeight(400)
	if got := statusCap(); got.Cmp(wei(2_000)) != 0 {
		t.Fatalf("from the rotation that raises it the status shows %s, want 2000", got)
	}
	if err := lock(1_500); err != nil {
		t.Fatalf("a lock of 1500 under the raised cap of 2000: %v", err)
	}
	f.checkInvariants("after locks under rotating caps")
}

// A rotation that names no cap, and a bridge with no rotation, behave exactly as before.
func TestTheLockCapOfARuleSetThatNamesNoneIsTheBaseCap(t *testing.T) {
	b := BridgeSettings{ActivationHeight: 5, MaxLockWei: big.NewInt(77), Params: []BridgeParams{{FromHeight: 5}, {FromHeight: 9}}}
	for _, h := range []uint64{0, 5, 8, 9, 1_000} {
		if got := b.maxLockAt(h); got == nil || got.Int64() != 77 {
			t.Fatalf("at height %d the cap is %v, want the base 77", h, got)
		}
	}
	var none BridgeSettings
	if none.maxLockAt(10) != nil {
		t.Fatalf("a bridge with no cap has one")
	}
}

// A copy of the settings does not share the rotation's cap with the original.
func TestARotationsLockCapIsCopiedWithTheSettings(t *testing.T) {
	orig := BridgeSettings{ActivationHeight: 1, MaxLockWei: big.NewInt(10), Params: []BridgeParams{{FromHeight: 1}, {FromHeight: 5, MaxLockWei: big.NewInt(3)}}}
	cp := orig.clone()
	cp.Params[1].MaxLockWei.SetInt64(999)
	if orig.Params[1].MaxLockWei.Int64() != 3 {
		t.Fatalf("a copy shares a rotation's lock cap with the original: %v", orig.Params[1].MaxLockWei)
	}
}

func TestARotationsLockCapFromConfig(t *testing.T) {
	s1, _ := configAddress(t)
	s2, _ := configAddress(t)
	s3, _ := configAddress(t)
	g, _ := configAddress(t)
	l1, _ := configAddress(t)
	cfgWith := func(lockCap string) *config.Config {
		cfg := newTestConfigForBridge()
		cfg.Bridge.BridgeActivationHeight = 100
		cfg.Bridge.Signers = []string{s1, s2, s3}
		cfg.Bridge.SignerThreshold = 2
		cfg.Bridge.Guardian = g
		cfg.Bridge.MaxReleaseZNHBWei = "1000"
		cfg.Bridge.WindowBlocks = 100
		cfg.Bridge.WindowCapZNHBWei = "1000"
		cfg.Bridge.Destinations = testConfigDestinations()
		cfg.Bridge.LockSenders = []string{l1}
		cfg.Bridge.MaxLockZNHBWei = "1000"
		cfg.Bridge.Rotations = []config.BridgeRotationConfig{{FromHeight: 200, Signers: []string{s1, s2}, SignerThreshold: 2, Guardian: g, MaxReleaseZNHBWei: "10",
			WindowBlocks: 100, WindowCapZNHBWei: "10", Destinations: testConfigDestinations(), LockSenders: []string{l1}, MaxLockZNHBWei: lockCap}}
		return cfg
	}

	b, _, err := BridgeAmmSettingsFromConfig(cfgWith("500"))
	if err != nil || len(b.Params) != 2 || b.Params[0].MaxLockWei != nil || b.Params[1].MaxLockWei == nil || b.Params[1].MaxLockWei.Int64() != 500 {
		t.Fatalf("a rotation that names a cap of 500: %+v %v", b, err)
	}
	if b.maxLockAt(150).Int64() != 1000 || b.maxLockAt(200).Int64() != 500 {
		t.Fatalf("the parsed caps are %v before and %v from the rotation, want 1000 and 500", b.maxLockAt(150), b.maxLockAt(200))
	}
	for _, empty := range []string{"", "  "} {
		b, _, err := BridgeAmmSettingsFromConfig(cfgWith(empty))
		if err != nil || b.Params[1].MaxLockWei != nil || b.maxLockAt(300).Int64() != 1000 {
			t.Fatalf("a rotation that names no cap (%q): %+v %v", empty, b, err)
		}
	}
	for name, bad := range map[string]string{"zero": "0", "not a number": "lots", "negative": "-5"} {
		if _, _, err := BridgeAmmSettingsFromConfig(cfgWith(bad)); err == nil || !strings.Contains(err.Error(), "MaxLockZNHBWei") {
			t.Fatalf("a rotation cap that is %s (%q): %v, want a refusal naming MaxLockZNHBWei", name, bad, err)
		}
	}
}

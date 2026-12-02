package core

import (
	"errors"
	"strings"
	"testing"

	"nhbchain/config"
	nhbstate "nhbchain/core/state"
	"nhbchain/core/types"
	"nhbchain/crypto"
)

// The second amendment of the bridge head (owner's delegation of 2026-11-26, after the sixth outside review): A, a zero signer
// or guardian address is refused when the settings are read (PL-BC-Q item 1); D, a lock whose destination is the zero address or
// the destination chain's own token contract is refused before the debit; E, a finite lock cap is required once the bridge is
// activated (tested with the other settings in bridge_amm_config_test.go).

const (
	zeroDest      = "0x0000000000000000000000000000000000000000"
	otherDest     = "0x1111111111111111111111111111111111111111"
	tokenDestUp   = "0x2222222222222222222222222222222222222222" // bridgeTestToken, the token of bridgeTestChain
	secondTokenUp = "0x3333333333333333333333333333333333333333" // bridgeTestToken2, the token of eip155:84532
)

func TestALockToTheZeroAddressIsRefusedBeforeTheDebit(t *testing.T) {
	f := newSenderFixture(t)
	aliceBefore, _ := f.balances(f.addr["alice"])
	nonceBefore := f.nonceOf("alice")
	err := f.send("alice", types.TxTypeBridgeLock, wei(10), bridgeLockPayload{DestChain: bridgeTestChain, Dest: zeroDest})
	if !errors.Is(err, ErrBridgeInvalidPayload) || !strings.Contains(err.Error(), "zero address") {
		t.Fatalf("a lock to the zero address: %v, want ErrBridgeInvalidPayload naming the zero address", err)
	}
	aliceAfter, _ := f.balances(f.addr["alice"])
	if aliceBefore.Cmp(aliceAfter) != 0 || f.nonceOf("alice") != nonceBefore {
		t.Fatalf("a refused lock changed alice's balance or nonce")
	}
	status, _ := f.sp.BridgeStatus()
	if status.LockedWei.Sign() != 0 || status.NextLockID != 1 || status.EscrowBalanceWei.Sign() != 0 {
		t.Fatalf("a refused lock left a trace: %+v", status)
	}
	if found, _ := nhbstate.NewManager(f.sp.Trie).KVGet(bridgeLockKey(1), nil); found {
		t.Fatalf("a refused lock left a lock record")
	}
	// The same to the other served chain, and from a sender the list refuses: the destination is judged first.
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), bridgeLockPayload{DestChain: bridgeSecondChain, Dest: zeroDest}); !errors.Is(err, ErrBridgeInvalidPayload) {
		t.Fatalf("a lock to the zero address on the second chain: %v", err)
	}
	f.setParams(f.onlySenders("relayer"))
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), bridgeLockPayload{DestChain: bridgeTestChain, Dest: zeroDest}); !errors.Is(err, ErrBridgeInvalidPayload) {
		t.Fatalf("an unlisted sender to the zero address: %v, want ErrBridgeInvalidPayload", err)
	}
	f.checkInvariants("after refused locks to the zero address")
}

func TestALockToTheTokenContractItselfIsRefusedBeforeTheDebit(t *testing.T) {
	f := newSenderFixture(t)
	aliceBefore, _ := f.balances(f.addr["alice"])
	err := f.send("alice", types.TxTypeBridgeLock, wei(10), bridgeLockPayload{DestChain: bridgeTestChain, Dest: tokenDestUp})
	if !errors.Is(err, ErrBridgeInvalidPayload) || !strings.Contains(err.Error(), "token contract") {
		t.Fatalf("a lock to the token itself: %v, want ErrBridgeInvalidPayload naming the token contract", err)
	}
	// The comparison is of the 20 bytes, not of the text: a token with letters in its address is refused in either case.
	mixed := f.defaultParams(100)
	var letters [20]byte
	for i := range letters {
		letters[i] = 0xAB
	}
	mixed.Destinations = []BridgeDestination{{Chain: bridgeTestChain, Token: letters}}
	f.sp.SetBridge(BridgeSettings{ActivationHeight: 100, Params: []BridgeParams{mixed}})
	for _, dest := range []string{"0x" + strings.Repeat("ab", 20), "0x" + strings.Repeat("AB", 20), "0x" + strings.Repeat("aB", 20)} {
		if err := f.send("alice", types.TxTypeBridgeLock, wei(10), bridgeLockPayload{DestChain: bridgeTestChain, Dest: dest}); !errors.Is(err, ErrBridgeInvalidPayload) {
			t.Fatalf("a lock to the token itself written as %s: %v", dest, err)
		}
	}
	f.sp.SetBridge(BridgeSettings{ActivationHeight: 100, Params: []BridgeParams{f.defaultParams(100)}})
	// The second chain's token is a different contract on a different chain: an address like any other here, and the other
	// way round.
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), bridgeLockPayload{DestChain: bridgeTestChain, Dest: secondTokenUp}); err != nil {
		t.Fatalf("a lock whose destination is another chain's token address: %v", err)
	}
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), bridgeLockPayload{DestChain: bridgeSecondChain, Dest: tokenDestUp}); err != nil {
		t.Fatalf("a lock on the second chain whose destination is the first chain's token address: %v", err)
	}
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), bridgeLockPayload{DestChain: bridgeSecondChain, Dest: secondTokenUp}); !errors.Is(err, ErrBridgeInvalidPayload) {
		t.Fatalf("a lock on the second chain to its own token: %v", err)
	}
	if aliceAfter, _ := f.balances(f.addr["alice"]); aliceBefore.Sub(aliceBefore, aliceAfter).Cmp(wei(2)) != 0 {
		t.Fatalf("alice should have locked exactly the two accepted amounts")
	}
	f.checkInvariants("after refused and accepted locks")
}

func TestTheTokenDestinationRuleFollowsTheRulesInForce(t *testing.T) {
	f := newSenderFixture(t)
	first := f.defaultParams(100)
	first.Destinations = []BridgeDestination{{Chain: bridgeTestChain, Token: bridgeTestToken}}
	second := f.defaultParams(200)
	second.Destinations = []BridgeDestination{{Chain: bridgeTestChain, Token: bridgeTestToken2}} // a replacement token on the same chain
	f.sp.SetBridge(BridgeSettings{ActivationHeight: 100, Params: []BridgeParams{first, second}})

	f.atHeight(199)
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), bridgeLockPayload{DestChain: bridgeTestChain, Dest: tokenDestUp}); !errors.Is(err, ErrBridgeInvalidPayload) {
		t.Fatalf("the old token as a destination before the rotation: %v", err)
	}
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), bridgeLockPayload{DestChain: bridgeTestChain, Dest: secondTokenUp}); err != nil {
		t.Fatalf("the replacement token's address as a destination before the rotation: %v", err)
	}
	f.atHeight(200)
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), bridgeLockPayload{DestChain: bridgeTestChain, Dest: secondTokenUp}); !errors.Is(err, ErrBridgeInvalidPayload) {
		t.Fatalf("the replacement token as a destination after the rotation: %v", err)
	}
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), bridgeLockPayload{DestChain: bridgeTestChain, Dest: tokenDestUp}); err != nil {
		t.Fatalf("the old token's address as a destination after the rotation: %v", err)
	}
	f.checkInvariants("after rotating the token")
}

func TestARealDestinationStillLocks(t *testing.T) {
	f := newSenderFixture(t)
	if err := f.send("alice", types.TxTypeBridgeLock, wei(5), bridgeLockPayload{DestChain: bridgeTestChain, Dest: otherDest}); err != nil {
		t.Fatalf("a lock to an ordinary address: %v", err)
	}
	// The all-ones address, an address whose first byte alone is set and the first address above the reserved range (0x10000)
	// are ordinary destinations. (The address whose last byte alone is set is a precompile of every EVM chain: refused, see
	// TestAReservedLowDestinationIsRefusedBeforeTheDebit.)
	for _, dest := range []string{"0x" + strings.Repeat("ff", 20), "0x01" + strings.Repeat("00", 19), "0x" + strings.Repeat("00", 17) + "010000"} {
		if err := f.send("alice", types.TxTypeBridgeLock, wei(1), bridgeLockPayload{DestChain: bridgeTestChain, Dest: dest}); err != nil {
			t.Fatalf("a lock to %s: %v", dest, err)
		}
	}
	f.checkInvariants("after ordinary locks")
}

// A token that itself sits in the reserved range is still reported as the token contract (that refusal comes first), and an
// address in the range that is not the token is reported as reserved.
func TestTheTokenContractRefusalComesBeforeTheReservedRange(t *testing.T) {
	f := newSenderFixture(t)
	lowToken := [20]byte{19: 5}
	p := f.defaultParams(100)
	p.Destinations = []BridgeDestination{{Chain: bridgeTestChain, Token: lowToken}}
	f.sp.SetBridge(BridgeSettings{ActivationHeight: 100, Params: []BridgeParams{p}})
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), bridgeLockPayload{DestChain: bridgeTestChain, Dest: "0x" + strings.Repeat("00", 19) + "05"}); !errors.Is(err, ErrBridgeInvalidPayload) || !strings.Contains(err.Error(), "token contract") {
		t.Fatalf("a lock to a token that sits in the reserved range: %v, want the token contract named", err)
	}
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), bridgeLockPayload{DestChain: bridgeTestChain, Dest: "0x" + strings.Repeat("00", 19) + "06"}); !errors.Is(err, ErrBridgeInvalidPayload) || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("a lock to another reserved address: %v, want a reserved address named", err)
	}
}

// The eighth outside review, item 15: every precompile of an EVM chain lives in the lowest addresses, and a token minted to one
// can never be spent, so a destination below 0x10000 is refused before the debit, like the zero address.
func TestAReservedLowDestinationIsRefusedBeforeTheDebit(t *testing.T) {
	f := newSenderFixture(t)
	aliceBefore, _ := f.balances(f.addr["alice"])
	nonceBefore := f.nonceOf("alice")
	for name, dest := range map[string]string{
		"ecrecover, the address whose last byte alone is 1": "0x" + strings.Repeat("00", 19) + "01",
		"sha256":                               "0x" + strings.Repeat("00", 19) + "02",
		"the last precompile of 0x0a":          "0x" + strings.Repeat("00", 19) + "0a",
		"a precompile on some rollups (0x100)": "0x" + strings.Repeat("00", 18) + "0100",
		"the last reserved address":            "0x" + strings.Repeat("00", 18) + "ffff",
	} {
		err := f.send("alice", types.TxTypeBridgeLock, wei(10), bridgeLockPayload{DestChain: bridgeTestChain, Dest: dest})
		if !errors.Is(err, ErrBridgeInvalidPayload) || !strings.Contains(err.Error(), "reserved") {
			t.Fatalf("%s (%s): %v, want ErrBridgeInvalidPayload naming a reserved address", name, dest, err)
		}
	}
	aliceAfter, _ := f.balances(f.addr["alice"])
	if aliceBefore.Cmp(aliceAfter) != 0 || f.nonceOf("alice") != nonceBefore {
		t.Fatalf("a refused lock changed alice's balance or nonce")
	}
	status, _ := f.sp.BridgeStatus()
	if status.LockedWei.Sign() != 0 || status.NextLockID != 1 || status.EscrowBalanceWei.Sign() != 0 {
		t.Fatalf("a refused lock left a trace: %+v", status)
	}
	// The same on the other served chain, and from a sender the list refuses: the destination is judged before the sender.
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), bridgeLockPayload{DestChain: bridgeSecondChain, Dest: "0x" + strings.Repeat("00", 19) + "01"}); !errors.Is(err, ErrBridgeInvalidPayload) {
		t.Fatalf("a precompile destination on the second chain: %v", err)
	}
	f.setParams(f.onlySenders("relayer"))
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), bridgeLockPayload{DestChain: bridgeTestChain, Dest: "0x" + strings.Repeat("00", 19) + "09"}); !errors.Is(err, ErrBridgeInvalidPayload) {
		t.Fatalf("an unlisted sender to a precompile destination: %v, want ErrBridgeInvalidPayload", err)
	}
	f.checkInvariants("after refused locks to reserved addresses")
}

// ---- A: no zero signer or guardian

func TestBridgeSettingsRefuseAZeroSignerOrGuardian(t *testing.T) {
	s1, _ := configAddress(t)
	s2, _ := configAddress(t)
	s3, _ := configAddress(t)
	g, _ := configAddress(t)
	zero := crypto.MustNewAddress(crypto.NHBPrefix, make([]byte, 20)).String()
	good := func() *config.Config {
		cfg := newTestConfigForBridge()
		cfg.Bridge.BridgeActivationHeight = 100
		cfg.Bridge.MaxLockZNHBWei = "1000"
		cfg.Bridge.Signers = []string{s1, s2, s3}
		cfg.Bridge.SignerThreshold = 2
		cfg.Bridge.Guardian = g
		cfg.Bridge.MaxReleaseZNHBWei = "1000"
		cfg.Bridge.WindowBlocks = 100
		cfg.Bridge.WindowCapZNHBWei = "1000"
		cfg.Bridge.Destinations = testConfigDestinations()
		cfg.Bridge.AnyLockSender = true
		return cfg
	}
	if _, _, err := BridgeAmmSettingsFromConfig(good()); err != nil {
		t.Fatalf("the base config: %v", err)
	}
	rotation := func(signers []string, guardian string) config.BridgeRotationConfig {
		return config.BridgeRotationConfig{FromHeight: 200, Signers: signers, SignerThreshold: 2, Guardian: guardian, MaxReleaseZNHBWei: "10",
			WindowBlocks: 100, WindowCapZNHBWei: "10", Destinations: testConfigDestinations(), AnyLockSender: true}
	}
	for name, tc := range map[string]struct {
		edit func(*config.Config)
		want string
	}{
		"a zero signer first":         {func(c *config.Config) { c.Bridge.Signers = []string{zero, s2, s3} }, "Signers[0] is the zero address"},
		"a zero signer in the middle": {func(c *config.Config) { c.Bridge.Signers = []string{s1, zero, s3} }, "Signers[1] is the zero address"},
		"a zero signer last":          {func(c *config.Config) { c.Bridge.Signers = []string{s1, s2, zero} }, "Signers[2] is the zero address"},
		"a zero guardian":             {func(c *config.Config) { c.Bridge.Guardian = zero }, "Guardian is the zero address"},
		"a zero signer in a rotation": {func(c *config.Config) {
			c.Bridge.Rotations = []config.BridgeRotationConfig{rotation([]string{s1, zero}, g)}
		}, "Rotations[0] Signers[1] is the zero address"},
		"a zero guardian in a rotation": {func(c *config.Config) {
			c.Bridge.Rotations = []config.BridgeRotationConfig{rotation([]string{s1, s2}, zero)}
		}, "Rotations[0] Guardian is the zero address"},
	} {
		cfg := good()
		tc.edit(cfg)
		if _, _, err := BridgeAmmSettingsFromConfig(cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: got %v, want an error naming %q", name, err, tc.want)
		}
	}
	// A rotation with real addresses is read as before.
	cfg := good()
	cfg.Bridge.Rotations = []config.BridgeRotationConfig{rotation([]string{s1, s2}, g)}
	if b, _, err := BridgeAmmSettingsFromConfig(cfg); err != nil || len(b.Params) != 2 {
		t.Fatalf("a rotation with real addresses: %+v %v", b, err)
	}
}

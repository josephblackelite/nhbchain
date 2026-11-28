package core

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"testing"

	"nhbchain/config"
	nhbstate "nhbchain/core/state"
	"nhbchain/core/types"
)

// PL-BC-P, outside review 4: H1 and H3 (the bridge serves a list of destination chains, each bound to a token contract, and a
// lock to any other chain is refused before the debit) and H7 (the guardian may reinstate a release it cancelled). Every test
// runs the real apply path and checks the supply and bridge invariants.

const (
	unservedChain     = "eip155:5"     // well formed, not served by the fixture
	bridgeSecondChain = "eip155:84532" // served by the fixture, with the second token
	tokenHex1         = "0x" + "22222222" + "22222222" + "22222222" + "22222222" + "22222222"
	tokenHex2         = "0x" + "33333333" + "33333333" + "33333333" + "33333333" + "33333333"
	_                 = tokenHex1 + tokenHex2
)

// ---- H1 and H3: served destinations

func TestALockToAServedChainRecordsItsTokenAndReportsIt(t *testing.T) {
	f := newBridgeFixture(t)
	if err := f.send("alice", types.TxTypeBridgeLock, wei(10), bridgeLockPayload{DestChain: bridgeSecondChain, Dest: bridgeTestDest}); err != nil {
		t.Fatalf("a lock to a served chain: %v", err)
	}
	if err := f.send("alice", types.TxTypeBridgeLock, wei(20), lockPayload()); err != nil {
		t.Fatalf("a lock to the first served chain: %v", err)
	}
	var rec bridgeLockRecord
	if found, err := nhbstate.NewManager(f.sp.Trie).KVGet(bridgeLockKey(1), &rec); err != nil || !found {
		t.Fatalf("lock record 1: %v %v", found, err)
	}
	if !bytes.Equal(rec.Token, bridgeTestToken2[:]) || rec.DestChain != bridgeSecondChain {
		t.Fatalf("lock 1 records chain %s token %x, want %s and the second token", rec.DestChain, rec.Token, bridgeSecondChain)
	}
	if found, err := nhbstate.NewManager(f.sp.Trie).KVGet(bridgeLockKey(2), &rec); err != nil || !found || !bytes.Equal(rec.Token, bridgeTestToken[:]) {
		t.Fatalf("lock 2 records token %x (%v %v), want the first token", rec.Token, found, err)
	}
	expectAttrs(t, lastEvent(t, f.sp, "bridge.locked"), map[string]string{
		"id": "2", "sender": ammAddrString(f.addr["alice"]), "amountWei": wei(20).String(), "destChain": bridgeTestChain, "dest": bridgeTestDest,
		"token": "0x" + hex.EncodeToString(bridgeTestToken[:]),
	})
	view, err := f.sp.BridgeLock(1)
	if err != nil || view == nil || view.Token != "0x"+hex.EncodeToString(bridgeTestToken2[:]) {
		t.Fatalf("the lock view of lock 1 is %+v (%v), want the second token", view, err)
	}
	status, err := f.sp.BridgeStatus()
	if err != nil || len(status.Destinations) != 2 || status.Destinations[0].Chain != bridgeTestChain || status.Destinations[1].Chain != bridgeSecondChain ||
		status.Destinations[0].Token != "0x"+hex.EncodeToString(bridgeTestToken[:]) || status.Destinations[1].Token != "0x"+hex.EncodeToString(bridgeTestToken2[:]) {
		t.Fatalf("the status lists %+v (%v), want both served chains with their tokens", status.Destinations, err)
	}
	f.checkInvariants("after locks to two served chains")
}

func TestALockToAChainThatIsNotServedIsRefusedBeforeTheDebit(t *testing.T) {
	f := newBridgeFixture(t)
	aliceBefore, _ := f.balances(f.addr["alice"])
	nonceBefore := f.nonceOf("alice")
	for _, chain := range []string{unservedChain, "eip155:56", "eip155:84531", "eip155:8454", "eip155:84532000"} {
		err := f.send("alice", types.TxTypeBridgeLock, wei(10), bridgeLockPayload{DestChain: chain, Dest: bridgeTestDest})
		if !errors.Is(err, ErrBridgeDestinationNotServed) {
			t.Fatalf("a lock to %s: %v, want ErrBridgeDestinationNotServed", chain, err)
		}
	}
	aliceAfter, _ := f.balances(f.addr["alice"])
	if aliceBefore.Cmp(aliceAfter) != 0 {
		t.Fatalf("a refused lock changed alice's balance: %s -> %s", aliceBefore, aliceAfter)
	}
	if got := f.nonceOf("alice"); got != nonceBefore {
		t.Fatalf("a refused lock changed alice's nonce: %d -> %d", nonceBefore, got)
	}
	status, _ := f.sp.BridgeStatus()
	if status.LockedWei.Sign() != 0 || status.NextLockID != 1 || status.EscrowBalanceWei.Sign() != 0 {
		t.Fatalf("a refused lock left a trace: %+v", status)
	}
	if found, _ := nhbstate.NewManager(f.sp.Trie).KVGet(bridgeLockKey(1), nil); found {
		t.Fatalf("a refused lock left a lock record")
	}
	// A malformed chain is still an invalid payload, not an unserved chain: the syntax is checked first.
	if err := f.send("alice", types.TxTypeBridgeLock, wei(10), bridgeLockPayload{DestChain: "eip155:0", Dest: bridgeTestDest}); !errors.Is(err, ErrBridgeInvalidPayload) {
		t.Fatalf("a malformed chain: %v, want ErrBridgeInvalidPayload", err)
	}
	f.checkInvariants("after refused locks")
}

func TestTheServedDestinationsChangeWithARotation(t *testing.T) {
	f := newBridgeFixture(t)
	first := f.defaultParams(100)
	first.Destinations = []BridgeDestination{{Chain: bridgeTestChain, Token: bridgeTestToken}}
	second := f.defaultParams(200)
	second.Destinations = []BridgeDestination{{Chain: bridgeSecondChain, Token: bridgeTestToken2}}
	f.sp.SetBridge(BridgeSettings{ActivationHeight: 100, Params: []BridgeParams{first, second}})
	f.atHeight(199)
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), bridgeLockPayload{DestChain: bridgeSecondChain, Dest: bridgeTestDest}); !errors.Is(err, ErrBridgeDestinationNotServed) {
		t.Fatalf("the second chain one block before its rotation: %v", err)
	}
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), lockPayload()); err != nil {
		t.Fatalf("the first chain one block before the rotation: %v", err)
	}
	f.atHeight(200)
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), lockPayload()); !errors.Is(err, ErrBridgeDestinationNotServed) {
		t.Fatalf("the first chain at the rotation: %v", err)
	}
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), bridgeLockPayload{DestChain: bridgeSecondChain, Dest: bridgeTestDest}); err != nil {
		t.Fatalf("the second chain at the rotation: %v", err)
	}
	// The record of the first lock keeps the token the first rules named, whatever the rules say now.
	var rec bridgeLockRecord
	if found, err := nhbstate.NewManager(f.sp.Trie).KVGet(bridgeLockKey(1), &rec); err != nil || !found || !bytes.Equal(rec.Token, bridgeTestToken[:]) {
		t.Fatalf("lock 1 token %x (%v %v), want the first token", rec.Token, found, err)
	}
	if found, err := nhbstate.NewManager(f.sp.Trie).KVGet(bridgeLockKey(2), &rec); err != nil || !found || !bytes.Equal(rec.Token, bridgeTestToken2[:]) {
		t.Fatalf("lock 2 token %x (%v %v), want the second token", rec.Token, found, err)
	}
	f.checkInvariants("after a rotation of the destinations")
}

func TestBridgeSettingsCopyTheirDestinationsDeeply(t *testing.T) {
	a := testBridgeParams(10)
	s := BridgeSettings{ActivationHeight: 10, Params: []BridgeParams{a}}
	c := s.clone()
	s.Params[0].Destinations[0].Chain = "eip155:999"
	s.Params[0].Destinations[0].Token[0] = 0xEE
	if c.Params[0].Destinations[0].Chain != bridgeTestChain || c.Params[0].Destinations[0].Token != bridgeTestToken {
		t.Fatalf("a clone shares its destinations with the original: %+v", c.Params[0].Destinations[0])
	}
	if c.Params[0].destination(bridgeTestChain) == nil || c.Params[0].destination("eip155:999") != nil {
		t.Fatalf("destination() does not find the clone's chain only")
	}
}

func TestBridgeDestinationsFromConfig(t *testing.T) {
	s1, _ := configAddress(t)
	s2, _ := configAddress(t)
	g, _ := configAddress(t)
	good := func() *config.Config {
		cfg := newTestConfigForBridge()
		cfg.Bridge.BridgeActivationHeight = 100
		cfg.Bridge.Signers = []string{s1, s2}
		cfg.Bridge.SignerThreshold = 2
		cfg.Bridge.Guardian = g
		cfg.Bridge.MaxReleaseZNHBWei = "1000"
		cfg.Bridge.WindowBlocks = 100
		cfg.Bridge.WindowCapZNHBWei = "1000"
		cfg.Bridge.Destinations = testConfigDestinations()
		cfg.Bridge.AnyLockSender = true
		cfg.Bridge.MaxLockZNHBWei = "1000"
		return cfg
	}
	// A good list is read as written, in order, with the token as 20 bytes (upper and lower case hex are the same address).
	cfg := good()
	cfg.Bridge.Destinations = []config.BridgeDestinationConfig{{Chain: "eip155:8453", Token: "0xABCDEF0123456789abcdef0123456789ABCDEF01"}, {Chain: "eip155:1", Token: tokenHex2}}
	b, _, err := BridgeAmmSettingsFromConfig(cfg)
	if err != nil || len(b.Params[0].Destinations) != 2 {
		t.Fatalf("a good list: %+v %v", b, err)
	}
	want, _ := hex.DecodeString("abcdef0123456789abcdef0123456789abcdef01")
	if d := b.Params[0].Destinations[0]; d.Chain != "eip155:8453" || !bytes.Equal(d.Token[:], want) {
		t.Fatalf("first destination %+v, want eip155:8453 and token %x", d, want)
	}
	if d := b.Params[0].Destinations[1]; d.Chain != "eip155:1" || d.Token[0] != 0x33 {
		t.Fatalf("second destination %+v", d)
	}
	// Exactly the most allowed is fine.
	cfg = good()
	cfg.Bridge.Destinations = nil
	for i := 1; i <= maxBridgeDestinations; i++ {
		cfg.Bridge.Destinations = append(cfg.Bridge.Destinations, config.BridgeDestinationConfig{Chain: "eip155:" + big.NewInt(int64(i)).String(), Token: tokenHex1})
	}
	if b, _, err := BridgeAmmSettingsFromConfig(cfg); err != nil || len(b.Params[0].Destinations) != maxBridgeDestinations {
		t.Fatalf("the most destinations allowed: %v", err)
	}
	for name, tc := range map[string]struct {
		edit func(*config.Config)
		want string
	}{
		"no destinations": {func(c *config.Config) { c.Bridge.Destinations = nil }, "Destinations is required"},
		"an empty list":   {func(c *config.Config) { c.Bridge.Destinations = []config.BridgeDestinationConfig{} }, "Destinations is required"},
		"one more than allowed": {func(c *config.Config) {
			c.Bridge.Destinations = nil
			for i := 1; i <= maxBridgeDestinations+1; i++ {
				c.Bridge.Destinations = append(c.Bridge.Destinations, config.BridgeDestinationConfig{Chain: "eip155:" + big.NewInt(int64(i)).String(), Token: tokenHex1})
			}
		}, "at most"},
		"a chain that is not eip155": {func(c *config.Config) {
			c.Bridge.Destinations = []config.BridgeDestinationConfig{{Chain: "solana", Token: tokenHex1}}
		}, "must look like eip155"},
		"a chain id of zero": {func(c *config.Config) {
			c.Bridge.Destinations = []config.BridgeDestinationConfig{{Chain: "eip155:0", Token: tokenHex1}}
		}, "must look like eip155"},
		"a chain listed twice": {func(c *config.Config) {
			c.Bridge.Destinations = []config.BridgeDestinationConfig{{Chain: "eip155:8453", Token: tokenHex1}, {Chain: "eip155:8453", Token: tokenHex2}}
		}, "listed twice"},
		"a token that is too short": {func(c *config.Config) {
			c.Bridge.Destinations = []config.BridgeDestinationConfig{{Chain: "eip155:8453", Token: "0x1234"}}
		}, "20 bytes"},
		"a token that is not hex": {func(c *config.Config) {
			c.Bridge.Destinations = []config.BridgeDestinationConfig{{Chain: "eip155:8453", Token: "0xZZ22222222222222222222222222222222222222"}}
		}, "20 bytes"},
		"no token": {func(c *config.Config) {
			c.Bridge.Destinations = []config.BridgeDestinationConfig{{Chain: "eip155:8453"}}
		}, "20 bytes"},
		"the zero token": {func(c *config.Config) {
			c.Bridge.Destinations = []config.BridgeDestinationConfig{{Chain: "eip155:8453", Token: "0x" + strings.Repeat("0", 40)}}
		}, "zero address"},
		"a rotation without destinations": {func(c *config.Config) {
			c.Bridge.Rotations = []config.BridgeRotationConfig{{FromHeight: 200, Signers: []string{s1, s2}, SignerThreshold: 2, Guardian: g, MaxReleaseZNHBWei: "10", WindowBlocks: 100, WindowCapZNHBWei: "10"}}
		}, "Rotations[0] Destinations is required"},
		"a rotation with a bad destination": {func(c *config.Config) {
			c.Bridge.Rotations = []config.BridgeRotationConfig{{FromHeight: 200, Signers: []string{s1, s2}, SignerThreshold: 2, Guardian: g, MaxReleaseZNHBWei: "10", WindowBlocks: 100, WindowCapZNHBWei: "10",
				Destinations: []config.BridgeDestinationConfig{{Chain: "eip155:8453", Token: "nope"}}}}
		}, "Rotations[0] Destinations[0]"},
	} {
		cfg := good()
		tc.edit(cfg)
		if _, _, err := BridgeAmmSettingsFromConfig(cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: got %v, want an error naming %q", name, err, tc.want)
		}
	}
	// A rotation may serve other chains than the first rules did, and each rule set keeps its own list.
	cfg = good()
	cfg.Bridge.Rotations = []config.BridgeRotationConfig{{FromHeight: 200, Signers: []string{s1, s2}, SignerThreshold: 2, Guardian: g, MaxReleaseZNHBWei: "10", WindowBlocks: 100, WindowCapZNHBWei: "10",
		AnyLockSender: true, Destinations: []config.BridgeDestinationConfig{{Chain: "eip155:56", Token: tokenHex2}}}}
	if b, _, err := BridgeAmmSettingsFromConfig(cfg); err != nil || len(b.Params) != 2 || len(b.Params[0].Destinations) != 2 || len(b.Params[1].Destinations) != 1 || b.Params[1].Destinations[0].Chain != "eip155:56" {
		t.Fatalf("a rotation with its own destinations: %+v %v", b, err)
	}
	// A bridge that is off ignores the list.
	off := newTestConfigForBridge()
	off.Bridge.Destinations = []config.BridgeDestinationConfig{{Chain: "junk"}}
	if b, _, err := BridgeAmmSettingsFromConfig(off); err != nil || len(b.Params) != 0 {
		t.Fatalf("an unactivated bridge must ignore the list: %+v %v", b, err)
	}
}

// ---- H7: the guardian reinstates a cancelled release

// cancelledFixture is a bridge with 8,000 locked, a delay of 20 blocks above 100, and a release x-1 of 250 to bob that the
// guardian cancelled at height 100.
func cancelledFixture(t *testing.T, mutate func(*BridgeParams)) *bcFixture {
	t.Helper()
	f := stage1Fixture(t, func(p *BridgeParams) {
		p.DelayAboveWei = wei(100)
		p.DelayBlocks = 20
		if mutate != nil {
			mutate(p)
		}
	})
	f.atHeight(100)
	if err := f.release("x-1", "bob", wei(250)); err != nil {
		t.Fatalf("the release: %v", err)
	}
	if err := f.op("guardian", BridgeOpCancel, "x-1"); err != nil {
		t.Fatalf("the cancel: %v", err)
	}
	return f
}

func TestTheGuardianReinstatesACancelledReleaseWithAFreshDelay(t *testing.T) {
	f := cancelledFixture(t, nil)
	escrowBefore, _ := f.balances(bridgeEscrowAddress())
	if v, _ := f.sp.BridgeRelease([]byte("x-1")); v.Status != BridgeReleaseCancelled {
		t.Fatalf("test setup: the release should be cancelled, it is %+v", v)
	}
	f.atHeight(110)
	nonceBefore := f.nonceOf("guardian")
	if err := f.op("guardian", BridgeOpReinstate, "x-1"); err != nil {
		t.Fatalf("reinstate: %v", err)
	}
	if got := f.nonceOf("guardian"); got != nonceBefore+1 {
		t.Fatalf("the guardian's nonce is %d, want %d", got, nonceBefore+1)
	}
	expectAttrs(t, lastEvent(t, f.sp, "bridge.release.reinstated"), map[string]string{
		"burnId": hex.EncodeToString([]byte("x-1")), "recipient": ammAddrString(f.addr["bob"]), "amountWei": wei(250).String(), "executableAt": "130",
	})
	// What is on record now: waiting, for the same recipient and amount, with a delay counted from the reinstatement.
	v, err := f.sp.BridgeRelease([]byte("x-1"))
	if err != nil || v.Status != BridgeReleasePending || v.Recipient != ammAddrString(f.addr["bob"]) || v.AmountWei.Cmp(wei(250)) != 0 || v.Height != 110 || v.ExecutableAt != 130 {
		t.Fatalf("after the reinstatement the release reads %+v (%v)", v, err)
	}
	status, _ := f.sp.BridgeStatus()
	if status.PendingWei.Cmp(wei(250)) != 0 || status.ReleasedWei.Sign() != 0 || status.OutstandingWei.Cmp(wei(8_000)) != 0 {
		t.Fatalf("status after a reinstatement: %+v", status)
	}
	if escrowAfter, _ := f.balances(bridgeEscrowAddress()); escrowAfter.Cmp(escrowBefore) != 0 {
		t.Fatalf("a reinstatement moved ZNHB: escrow %s -> %s", escrowBefore, escrowAfter)
	}
	// It cannot be executed before its new time, and pays exactly once at it.
	f.atHeight(129)
	if err := f.op("relayer", BridgeOpExecute, "x-1"); !errors.Is(err, ErrBridgeNotYet) {
		t.Fatalf("an execution one block early: %v", err)
	}
	f.atHeight(130)
	if err := f.op("relayer", BridgeOpExecute, "x-1"); err != nil {
		t.Fatalf("the execution when due: %v", err)
	}
	if bob, _ := f.balances(f.addr["bob"]); bob.Cmp(wei(250)) != 0 {
		t.Fatalf("bob holds %s, want 250", bob)
	}
	if v, _ := f.sp.BridgeRelease([]byte("x-1")); v.Status != BridgeReleasePaid {
		t.Fatalf("after the execution the release reads %+v", v)
	}
	if status, _ := f.sp.BridgeStatus(); status.PendingWei.Sign() != 0 || status.ReleasedWei.Cmp(wei(250)) != 0 {
		t.Fatalf("status after the payment: %+v", status)
	}
	// A paid release cannot be reinstated, and cannot be paid a second time.
	if err := f.op("guardian", BridgeOpReinstate, "x-1"); !errors.Is(err, ErrBridgeNotCancelled) {
		t.Fatalf("reinstating a paid release: %v", err)
	}
	f.checkInvariants("after a reinstated release was paid")
}

func TestOnlyTheGuardianCanReinstate(t *testing.T) {
	f := cancelledFixture(t, nil)
	for _, who := range []string{"relayer", "alice", "bob", "signer1", "signer2", "signer3"} {
		if err := f.op(who, BridgeOpReinstate, "x-1"); !errors.Is(err, ErrBridgeNotGuardian) {
			t.Fatalf("%s reinstating: %v, want ErrBridgeNotGuardian", who, err)
		}
	}
	// The whole signer quorum together cannot undo the guardian's cancellation either: a signed release of the same burn id
	// stays refused, and nothing came back.
	if err := f.release("x-1", "bob", wei(250), "signer1", "signer2", "signer3"); !errors.Is(err, ErrBridgeAlreadyReleased) {
		t.Fatalf("a quorum re-releasing a cancelled burn id: %v, want ErrBridgeAlreadyReleased", err)
	}
	if v, _ := f.sp.BridgeRelease([]byte("x-1")); v.Status != BridgeReleaseCancelled {
		t.Fatalf("the release should still be cancelled: %+v", v)
	}
	f.checkInvariants("after refused reinstatements")
}

func TestOnlyACancelledReleaseCanBeReinstated(t *testing.T) {
	f := cancelledFixture(t, nil)
	if err := f.release("w-1", "bob", wei(300)); err != nil { // waiting, never cancelled
		t.Fatal(err)
	}
	if err := f.release("p-1", "bob", wei(50)); err != nil { // paid at once (below the waiting threshold)
		t.Fatal(err)
	}
	for name, id := range map[string]string{"an unknown burn id": "nope", "a waiting release": "w-1", "a paid release": "p-1"} {
		if err := f.op("guardian", BridgeOpReinstate, id); !errors.Is(err, ErrBridgeNotCancelled) {
			t.Fatalf("reinstating %s: %v, want ErrBridgeNotCancelled", name, err)
		}
	}
	if err := f.send("guardian", types.TxTypeBridgeRelease, big.NewInt(0), bridgeReleasePayload{Op: BridgeOpReinstate}); err == nil {
		t.Fatalf("reinstating with no burn id succeeded")
	}
	f.checkInvariants("after refused reinstatements")
}

func TestNothingIsReinstatedWhileThePauseLasts(t *testing.T) {
	f := cancelledFixture(t, nil)
	if err := f.op("guardian", BridgeOpPause, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.op("guardian", BridgeOpReinstate, "x-1"); !errors.Is(err, ErrBridgePaused) {
		t.Fatalf("reinstating while paused: %v", err)
	}
	if err := f.op("guardian", BridgeOpUnpause, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.op("guardian", BridgeOpReinstate, "x-1"); err != nil {
		t.Fatalf("reinstating after the pause: %v", err)
	}
}

func TestAReinstatedReleaseIsWhatTheQuorumSignedNotWhatTheGuardianSends(t *testing.T) {
	f := cancelledFixture(t, nil)
	payload := bridgeReleasePayload{Op: BridgeOpReinstate, BurnID: []byte("x-1"), Recipient: f.addr["guardian"], Amount: wei(999)}
	if err := f.send("guardian", types.TxTypeBridgeRelease, big.NewInt(0), payload); err != nil {
		t.Fatalf("reinstate with other fields in the payload: %v", err)
	}
	v, _ := f.sp.BridgeRelease([]byte("x-1"))
	if v.Status != BridgeReleasePending || v.Recipient != ammAddrString(f.addr["bob"]) || v.AmountWei.Cmp(wei(250)) != 0 {
		t.Fatalf("the reinstated release reads %+v, want bob and 250 whatever the payload carried", v)
	}
	f.atHeight(120)
	if err := f.op("relayer", BridgeOpExecute, "x-1"); err != nil {
		t.Fatal(err)
	}
	if g, _ := f.balances(f.addr["guardian"]); g.Sign() != 0 {
		t.Fatalf("the guardian received %s", g)
	}
	if b, _ := f.balances(f.addr["bob"]); b.Cmp(wei(250)) != 0 {
		t.Fatalf("bob received %s, want 250", b)
	}
}

func TestAReinstatedBurnIdStaysSpentAndMayBeCancelledAndReinstatedAgain(t *testing.T) {
	f := cancelledFixture(t, nil)
	if err := f.op("guardian", BridgeOpReinstate, "x-1"); err != nil {
		t.Fatal(err)
	}
	// While waiting, the id is spent for a new signed release; the same reinstatement cannot be repeated.
	if err := f.release("x-1", "bob", wei(250)); !errors.Is(err, ErrBridgeAlreadyReleased) {
		t.Fatalf("a signed release of a reinstated burn id: %v", err)
	}
	if err := f.op("guardian", BridgeOpReinstate, "x-1"); !errors.Is(err, ErrBridgeNotCancelled) {
		t.Fatalf("a second reinstatement of the same waiting release: %v", err)
	}
	// The guardian may cancel it again, and then reinstate it again: the guardian is the brake and the way back.
	if err := f.op("guardian", BridgeOpCancel, "x-1"); err != nil {
		t.Fatalf("a second cancel: %v", err)
	}
	if status, _ := f.sp.BridgeStatus(); status.PendingWei.Sign() != 0 {
		t.Fatalf("pending after the second cancel: %v", status.PendingWei)
	}
	if err := f.op("guardian", BridgeOpReinstate, "x-1"); err != nil {
		t.Fatalf("a second reinstatement after a second cancel: %v", err)
	}
	if status, _ := f.sp.BridgeStatus(); status.PendingWei.Cmp(wei(250)) != 0 {
		t.Fatalf("pending after the second reinstatement: %v", status.PendingWei)
	}
	f.checkInvariants("after a cancel and a reinstatement, twice")
}

func TestAReinstatedReleaseMustStillBeCoveredByWhatIsLockedAndFree(t *testing.T) {
	f := cancelledFixture(t, nil)
	// Spend the whole free amount on other waiting releases, over three windows: 8,000 locked in all.
	n := 0
	queue := func(height uint64, count int) {
		f.atHeight(height)
		for i := 0; i < count; i++ {
			n++
			if err := f.release("f-"+big.NewInt(int64(n)).String(), "bob", wei(1_000)); err != nil {
				t.Fatalf("filler %d: %v", n, err)
			}
		}
	}
	queue(1_100, 5)
	queue(2_100, 3)
	if status, _ := f.sp.BridgeStatus(); status.PendingWei.Cmp(wei(8_000)) != 0 {
		t.Fatalf("test setup: pending is %v, want 8,000", status.PendingWei)
	}
	f.atHeight(3_100)
	// The escrow still holds all 8,000 (nothing was paid), so only the free amount can refuse this.
	if err := f.op("guardian", BridgeOpReinstate, "x-1"); !errors.Is(err, ErrBridgeEscrowShort) {
		t.Fatalf("reinstating with nothing free: %v, want ErrBridgeEscrowShort", err)
	}
	if v, _ := f.sp.BridgeRelease([]byte("x-1")); v.Status != BridgeReleaseCancelled {
		t.Fatalf("a refused reinstatement changed the record: %+v", v)
	}
	// One filler is cancelled: 1,000 is free again and the reinstatement fits.
	if err := f.op("guardian", BridgeOpCancel, "f-8"); err != nil {
		t.Fatal(err)
	}
	if err := f.op("guardian", BridgeOpReinstate, "x-1"); err != nil {
		t.Fatalf("reinstating with 1,000 free: %v", err)
	}
	if status, _ := f.sp.BridgeStatus(); status.PendingWei.Cmp(wei(7_250)) != 0 {
		t.Fatalf("pending after the reinstatement: %v, want 7,250", status.PendingWei)
	}
	f.checkInvariants("after a reinstatement that just fits")
}

func TestAReinstatedReleaseIsCountedInTheWindowItComesBackIn(t *testing.T) {
	f := cancelledFixture(t, func(p *BridgeParams) { p.WindowCapWei = wei(1_000) })
	// Window 0 (heights 0 to 999): x-1 used 250 when it was queued and the cancel did not give it back; y-1 takes the rest.
	if err := f.release("y-1", "bob", wei(750)); err != nil {
		t.Fatal(err)
	}
	if err := f.op("guardian", BridgeOpReinstate, "x-1"); !errors.Is(err, ErrBridgeWindowCap) {
		t.Fatalf("reinstating into a full window: %v, want ErrBridgeWindowCap", err)
	}
	// In the next window it fits and is counted there.
	f.atHeight(1_100)
	if err := f.op("guardian", BridgeOpReinstate, "x-1"); err != nil {
		t.Fatalf("reinstating in the next window: %v", err)
	}
	if status, _ := f.sp.BridgeStatus(); status.WindowUsedWei.Cmp(wei(250)) != 0 {
		t.Fatalf("the window used after a reinstatement is %v, want 250", status.WindowUsedWei)
	}
	f.checkInvariants("after a reinstatement counted in a window")
}

func TestAReinstatedReleaseFollowsTheRulesInForceNotTheOldOnes(t *testing.T) {
	f := stage1Fixture(t, nil)
	first := f.defaultParams(100)
	first.DelayAboveWei = wei(100)
	first.DelayBlocks = 20
	second := f.defaultParams(300)
	second.MaxReleaseWei = wei(200)
	second.DelayAboveWei = wei(50)
	second.DelayBlocks = 50
	f.sp.SetBridge(BridgeSettings{ActivationHeight: 100, Params: []BridgeParams{first, second}})
	f.atHeight(100)
	for _, r := range []struct {
		id     string
		amount int64
	}{{"big", 250}, {"small", 150}} {
		if err := f.release(r.id, "bob", wei(r.amount)); err != nil {
			t.Fatal(err)
		}
		if err := f.op("guardian", BridgeOpCancel, r.id); err != nil {
			t.Fatal(err)
		}
	}
	f.atHeight(300)
	if err := f.op("guardian", BridgeOpReinstate, "big"); !errors.Is(err, ErrBridgeAboveMaxRelease) {
		t.Fatalf("a release above the maximum now in force: %v, want ErrBridgeAboveMaxRelease", err)
	}
	if err := f.op("guardian", BridgeOpReinstate, "small"); err != nil {
		t.Fatalf("a release within the maximum now in force: %v", err)
	}
	if v, _ := f.sp.BridgeRelease([]byte("small")); v.Status != BridgeReleasePending || v.ExecutableAt != 350 {
		t.Fatalf("the reinstated release reads %+v, want waiting until 350 (the delay now in force is 50)", v)
	}
	f.checkInvariants("after rotated rules")
}

func TestAReleaseToAnAddressThatCannotReceiveIsNotReinstated(t *testing.T) {
	f := cancelledFixture(t, nil)
	// The admin wallet may not receive a release; if the cancelled recipient has since become the admin wallet, nothing is reinstated.
	var bob [20]byte
	copy(bob[:], f.addr["bob"])
	f.sp.SetAdminWallet(bob, true)
	if err := f.op("guardian", BridgeOpReinstate, "x-1"); !errors.Is(err, ErrBridgeAdminWallet) {
		t.Fatalf("reinstating to the admin wallet: %v, want ErrBridgeAdminWallet", err)
	}
	if v, _ := f.sp.BridgeRelease([]byte("x-1")); v.Status != BridgeReleaseCancelled {
		t.Fatalf("a refused reinstatement changed the record: %+v", v)
	}
}

// The three limits a reinstatement is held to accept exactly what they allow: a window filled to its cap, the whole free amount,
// and a release equal to the maximum.
func TestAReinstatedReleaseMayFillTheWindowExactly(t *testing.T) {
	f := cancelledFixture(t, func(p *BridgeParams) { p.WindowCapWei = wei(1_000) })
	if err := f.release("y-1", "bob", wei(500)); err != nil { // window 0 is used 250 + 500 = 750
		t.Fatal(err)
	}
	if err := f.op("guardian", BridgeOpReinstate, "x-1"); err != nil {
		t.Fatalf("a reinstatement that fills the window to its cap exactly: %v", err)
	}
	if status, _ := f.sp.BridgeStatus(); status.WindowUsedWei.Cmp(wei(1_000)) != 0 {
		t.Fatalf("the window used is %v, want 1,000", status.WindowUsedWei)
	}
}

func TestAReinstatedReleaseMayUseExactlyWhatIsFree(t *testing.T) {
	f := cancelledFixture(t, nil)
	// 8,000 locked; 7,750 spoken for by other waiting releases leaves exactly the 250 of x-1 free.
	n := 0
	queue := func(height uint64, amount int64, count int) {
		f.atHeight(height)
		for i := 0; i < count; i++ {
			n++
			if err := f.release("e-"+big.NewInt(int64(n)).String(), "bob", wei(amount)); err != nil {
				t.Fatalf("filler %d: %v", n, err)
			}
		}
	}
	queue(1_100, 1_000, 5)
	queue(2_100, 1_000, 2)
	queue(2_100, 750, 1)
	if status, _ := f.sp.BridgeStatus(); status.PendingWei.Cmp(wei(7_750)) != 0 {
		t.Fatalf("test setup: pending is %v, want 7,750", status.PendingWei)
	}
	f.atHeight(3_100)
	if err := f.op("guardian", BridgeOpReinstate, "x-1"); err != nil {
		t.Fatalf("a reinstatement of exactly the free amount: %v", err)
	}
	if status, _ := f.sp.BridgeStatus(); status.PendingWei.Cmp(wei(8_000)) != 0 {
		t.Fatalf("pending after the reinstatement: %v, want 8,000", status.PendingWei)
	}
	f.checkInvariants("after a reinstatement that uses all that is free")
}

func TestAReinstatedReleaseMayEqualTheMaximumInForce(t *testing.T) {
	f := stage1Fixture(t, nil)
	first := f.defaultParams(100)
	first.DelayAboveWei = wei(100)
	first.DelayBlocks = 20
	second := f.defaultParams(300)
	second.MaxReleaseWei = wei(200)
	second.DelayAboveWei = wei(100)
	second.DelayBlocks = 20
	f.sp.SetBridge(BridgeSettings{ActivationHeight: 100, Params: []BridgeParams{first, second}})
	f.atHeight(100)
	for _, id := range []string{"exact", "over"} {
		amount := wei(200)
		if id == "over" {
			amount = wei(201)
		}
		if err := f.release(id, "bob", amount); err != nil {
			t.Fatal(err)
		}
		if err := f.op("guardian", BridgeOpCancel, id); err != nil {
			t.Fatal(err)
		}
	}
	f.atHeight(300)
	if err := f.op("guardian", BridgeOpReinstate, "over"); !errors.Is(err, ErrBridgeAboveMaxRelease) {
		t.Fatalf("one unit above the maximum now in force: %v", err)
	}
	if err := f.op("guardian", BridgeOpReinstate, "exact"); err != nil {
		t.Fatalf("exactly the maximum now in force: %v", err)
	}
}

package core

import (
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"

	"nhbchain/config"
	nhbstate "nhbchain/core/state"
	"nhbchain/core/types"
	"nhbchain/crypto"
)

// The bridge's list of lock senders (owner's order of 2026-11-26, after the fifth outside review, R5-11 and R5-4(c)): the
// rules in force name the addresses that may lock ZNHB, or open the bridge to everyone explicitly, and a lock from any other
// address is refused BEFORE the sender is debited, so ZNHB that no relayer accepts is never locked. Every test runs the real
// apply path and checks the supply and bridge invariants.

// newSenderFixture is the bridge fixture with every account that sends in these tests funded, so that a refusal can only be
// about the sender and never about a missing balance.
func newSenderFixture(t *testing.T) *bcFixture {
	f := newBridgeFixture(t)
	for _, name := range []string{"bob", "relayer", "provider", "guardian", "signer1"} {
		f.fund(name, wei(1_000), wei(0))
	}
	return f
}

// onlySenders narrows the fixture's rule set to the named accounts as the only allowed lock senders.
func (f *bcFixture) onlySenders(names ...string) func(*BridgeParams) {
	return func(p *BridgeParams) {
		p.AnyLockSender = false
		p.LockSenders = nil
		for _, n := range names {
			var a [20]byte
			copy(a[:], f.addr[n])
			p.LockSenders = append(p.LockSenders, a)
		}
	}
}

func TestALockFromASenderNotOnTheListIsRefusedBeforeTheDebit(t *testing.T) {
	f := newSenderFixture(t)
	f.setParams(f.onlySenders("alice"))
	bobBefore, _ := f.balances(f.addr["bob"])
	nonceBefore := f.nonceOf("bob")
	err := f.send("bob", types.TxTypeBridgeLock, wei(10), lockPayload())
	if !errors.Is(err, ErrBridgeSenderNotAllowed) {
		t.Fatalf("a lock from a sender that is not listed: %v, want ErrBridgeSenderNotAllowed", err)
	}
	bobAfter, _ := f.balances(f.addr["bob"])
	if bobBefore.Cmp(bobAfter) != 0 {
		t.Fatalf("a refused lock changed bob's balance: %s -> %s", bobBefore, bobAfter)
	}
	if got := f.nonceOf("bob"); got != nonceBefore {
		t.Fatalf("a refused lock changed bob's nonce: %d -> %d", nonceBefore, got)
	}
	status, _ := f.sp.BridgeStatus()
	if status.LockedWei.Sign() != 0 || status.NextLockID != 1 || status.EscrowBalanceWei.Sign() != 0 {
		t.Fatalf("a refused lock left a trace: %+v", status)
	}
	if found, _ := nhbstate.NewManager(f.sp.Trie).KVGet(bridgeLockKey(1), nil); found {
		t.Fatalf("a refused lock left a lock record")
	}
	// The listed sender locks as before.
	if err := f.send("alice", types.TxTypeBridgeLock, wei(10), lockPayload()); err != nil {
		t.Fatalf("a lock from the listed sender: %v", err)
	}
	f.checkInvariants("after a refused and an accepted lock")
}

func TestSeveralListedSendersMayLockAndOthersMayNot(t *testing.T) {
	f := newSenderFixture(t)
	f.setParams(f.onlySenders("alice", "relayer"))
	for _, name := range []string{"alice", "relayer"} {
		if err := f.send(name, types.TxTypeBridgeLock, wei(1), lockPayload()); err != nil {
			t.Fatalf("%s is listed: %v", name, err)
		}
	}
	for _, name := range []string{"bob", "provider", "guardian", "signer1"} {
		if err := f.send(name, types.TxTypeBridgeLock, wei(1), lockPayload()); !errors.Is(err, ErrBridgeSenderNotAllowed) {
			t.Fatalf("%s is not listed: %v, want ErrBridgeSenderNotAllowed", name, err)
		}
	}
	f.checkInvariants("after listed and unlisted locks")
}

func TestAnOpenBridgeLetsEverySenderLock(t *testing.T) {
	f := newSenderFixture(t)
	f.setParams(func(p *BridgeParams) {
		p.AnyLockSender = true
		p.LockSenders = nil
	})
	for _, name := range []string{"alice", "bob", "relayer"} {
		if err := f.send(name, types.TxTypeBridgeLock, wei(1), lockPayload()); err != nil {
			t.Fatalf("an open bridge refused %s: %v", name, err)
		}
	}
	f.checkInvariants("after locks on an open bridge")
}

func TestARuleSetWithNeitherAListNorTheOpenFlagLetsNobodyLock(t *testing.T) {
	f := newSenderFixture(t)
	f.setParams(func(p *BridgeParams) {
		p.AnyLockSender = false
		p.LockSenders = nil
	})
	for _, name := range []string{"alice", "bob"} {
		if err := f.send(name, types.TxTypeBridgeLock, wei(1), lockPayload()); !errors.Is(err, ErrBridgeSenderNotAllowed) {
			t.Fatalf("%s locked under a rule set with no senders: %v", name, err)
		}
	}
	f.checkInvariants("after refused locks")
}

// The other refusals keep their meaning: syntax first, then the destination, then the sender, and a listed sender still meets
// the cap, the pause and its own balance.
func TestTheSenderCheckSitsAfterTheDestinationCheckAndBeforeTheDebit(t *testing.T) {
	f := newSenderFixture(t)
	f.setParams(f.onlySenders("alice"))
	if err := f.send("bob", types.TxTypeBridgeLock, wei(1), bridgeLockPayload{DestChain: "eip155:0", Dest: bridgeTestDest}); !errors.Is(err, ErrBridgeInvalidPayload) {
		t.Fatalf("a malformed chain from an unlisted sender: %v, want ErrBridgeInvalidPayload", err)
	}
	if err := f.send("bob", types.TxTypeBridgeLock, wei(1), bridgeLockPayload{DestChain: unservedChain, Dest: bridgeTestDest}); !errors.Is(err, ErrBridgeDestinationNotServed) {
		t.Fatalf("an unserved chain from an unlisted sender: %v, want ErrBridgeDestinationNotServed", err)
	}
	if err := f.send("bob", types.TxTypeBridgeLock, wei(1), lockPayload()); !errors.Is(err, ErrBridgeSenderNotAllowed) {
		t.Fatalf("a served chain from an unlisted sender: %v, want ErrBridgeSenderNotAllowed", err)
	}
	// A listed sender with a balance that is too small is refused for the balance, not the sender.
	f.fund("alice", wei(5), wei(0))
	if err := f.send("alice", types.TxTypeBridgeLock, wei(50), lockPayload()); !errors.Is(err, ErrBridgeInsufficientBalance) {
		t.Fatalf("a listed sender without the balance: %v, want ErrBridgeInsufficientBalance", err)
	}
	f.checkInvariants("after refused locks")
}

func TestTheListOfLockSendersChangesWithARotation(t *testing.T) {
	f := newSenderFixture(t)
	first := f.defaultParams(100)
	f.onlySenders("alice")(&first)
	second := f.defaultParams(200)
	f.onlySenders("bob")(&second)
	third := f.defaultParams(300) // open again
	f.sp.SetBridge(BridgeSettings{ActivationHeight: 100, Params: []BridgeParams{first, second, third}})

	f.atHeight(199)
	if err := f.send("bob", types.TxTypeBridgeLock, wei(1), lockPayload()); !errors.Is(err, ErrBridgeSenderNotAllowed) {
		t.Fatalf("bob one block before the rotation that lists him: %v", err)
	}
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), lockPayload()); err != nil {
		t.Fatalf("alice one block before the rotation: %v", err)
	}
	f.atHeight(200)
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), lockPayload()); !errors.Is(err, ErrBridgeSenderNotAllowed) {
		t.Fatalf("alice at the rotation that drops her: %v", err)
	}
	if err := f.send("bob", types.TxTypeBridgeLock, wei(1), lockPayload()); err != nil {
		t.Fatalf("bob at the rotation that lists him: %v", err)
	}
	f.atHeight(300)
	if err := f.send("relayer", types.TxTypeBridgeLock, wei(1), lockPayload()); err != nil {
		t.Fatalf("anyone at the rotation that opens the bridge: %v", err)
	}
	f.checkInvariants("after rotations of the lock senders")
}

func TestTheStatusShowsTheLockSendersInForce(t *testing.T) {
	f := newSenderFixture(t)
	first := f.defaultParams(100)
	f.onlySenders("alice", "bob")(&first)
	second := f.defaultParams(200) // open
	f.sp.SetBridge(BridgeSettings{ActivationHeight: 100, Params: []BridgeParams{first, second}})

	f.atHeight(150)
	view, err := f.sp.BridgeStatus()
	if err != nil || view.AnyLockSender || len(view.LockSenders) != 2 ||
		view.LockSenders[0] != ammAddrString(f.addr["alice"]) || view.LockSenders[1] != ammAddrString(f.addr["bob"]) {
		t.Fatalf("the status before the rotation: %+v (%v), want alice and bob and not open", view, err)
	}
	f.atHeight(200)
	view, err = f.sp.BridgeStatus()
	if err != nil || !view.AnyLockSender || len(view.LockSenders) != 0 {
		t.Fatalf("the status from the rotation: %+v (%v), want open with no list", view, err)
	}
}

func TestTheLockSenderListIsCopiedWithTheSettings(t *testing.T) {
	f := newSenderFixture(t)
	p := f.defaultParams(100)
	f.onlySenders("alice")(&p)
	settings := BridgeSettings{ActivationHeight: 100, Params: []BridgeParams{p}}
	f.sp.SetBridge(settings)
	listed := p.LockSenders[0]
	// Changing the caller's copy afterwards must not change the rules in force.
	settings.Params[0].LockSenders[0] = [20]byte{9}
	settings.Params[0].AnyLockSender = true
	if err := f.send("bob", types.TxTypeBridgeLock, wei(1), lockPayload()); !errors.Is(err, ErrBridgeSenderNotAllowed) {
		t.Fatalf("the rules in force followed a later change of the caller's slice: %v", err)
	}
	if err := f.send("alice", types.TxTypeBridgeLock, wei(1), lockPayload()); err != nil {
		t.Fatalf("alice after the caller's slice changed: %v", err)
	}
	cp, err := f.sp.Copy()
	if err != nil {
		t.Fatalf("copy: %v", err)
	}
	if got := cp.bridge.Params[0]; got.AnyLockSender || len(got.LockSenders) != 1 || got.LockSenders[0] != listed {
		t.Fatalf("a copy of the processor lost the list: %+v", got)
	}
}

// ---- the settings a main refuses to start with

func TestBridgeLockSendersFromConfig(t *testing.T) {
	s1, _ := configAddress(t)
	s2, _ := configAddress(t)
	s3, _ := configAddress(t)
	g, _ := configAddress(t)
	l1, _ := configAddress(t)
	l2, _ := configAddress(t)
	zeroSender := crypto.MustNewAddress(crypto.NHBPrefix, make([]byte, 20)).String()
	good := func() *config.Config {
		cfg := newTestConfigForBridge()
		cfg.Bridge.BridgeActivationHeight = 100
		cfg.Bridge.Signers = []string{s1, s2, s3}
		cfg.Bridge.SignerThreshold = 2
		cfg.Bridge.Guardian = g
		cfg.Bridge.MaxReleaseZNHBWei = "1000"
		cfg.Bridge.WindowBlocks = 100
		cfg.Bridge.WindowCapZNHBWei = "1000"
		cfg.Bridge.Destinations = testConfigDestinations()
		cfg.Bridge.LockSenders = []string{l1, l2}
		cfg.Bridge.MaxLockZNHBWei = "1000"
		return cfg
	}
	b, _, err := BridgeAmmSettingsFromConfig(good())
	if err != nil || len(b.Params) != 1 || b.Params[0].AnyLockSender || len(b.Params[0].LockSenders) != 2 {
		t.Fatalf("the base config: %+v %v", b, err)
	}
	// The listed addresses are the ones parsed, in the order written.
	want1, _ := parseSettingAddress("l1", l1)
	want2, _ := parseSettingAddress("l2", l2)
	if b.Params[0].LockSenders[0] != want1 || b.Params[0].LockSenders[1] != want2 {
		t.Fatalf("the parsed list is %x, want %x then %x", b.Params[0].LockSenders, want1, want2)
	}

	many := make([]string, 0, maxBridgeLockSenders+1)
	for i := 0; i <= maxBridgeLockSenders; i++ {
		a, _ := configAddress(t)
		many = append(many, a)
	}
	for name, tc := range map[string]struct {
		edit func(*config.Config)
		want string
	}{
		"neither a list nor the open flag":   {func(c *config.Config) { c.Bridge.LockSenders = nil }, "LockSenders (at least one address) or AnyLockSender"},
		"an empty list is not the open flag": {func(c *config.Config) { c.Bridge.LockSenders = []string{} }, "is not read as"},
		"both a list and the open flag":      {func(c *config.Config) { c.Bridge.AnyLockSender = true }, "choose one"},
		"a repeated sender":                  {func(c *config.Config) { c.Bridge.LockSenders = []string{l1, l2, l1} }, "LockSenders[2] repeats"},
		"a bad address":                      {func(c *config.Config) { c.Bridge.LockSenders = []string{l1, "nope"} }, "LockSenders[1]"},
		"a blank address":                    {func(c *config.Config) { c.Bridge.LockSenders = []string{l1, "  "} }, "LockSenders[1]"},
		"too many senders":                   {func(c *config.Config) { c.Bridge.LockSenders = many }, "at most 256"},
		// The eighth outside review, item 46: nobody holds the zero address, so it is refused like a zero signer or guardian.
		"the zero address alone":     {func(c *config.Config) { c.Bridge.LockSenders = []string{zeroSender} }, "LockSenders[0] is the zero address"},
		"the zero address in a list": {func(c *config.Config) { c.Bridge.LockSenders = []string{l1, zeroSender, l2} }, "LockSenders[1] is the zero address"},
		"a rotation with the zero address": {func(c *config.Config) {
			c.Bridge.Rotations = []config.BridgeRotationConfig{{FromHeight: 200, Signers: []string{s1, s2}, SignerThreshold: 2, Guardian: g, MaxReleaseZNHBWei: "10",
				WindowBlocks: 100, WindowCapZNHBWei: "10", Destinations: testConfigDestinations(), LockSenders: []string{zeroSender}}}
		}, "Rotations[0] LockSenders[0] is the zero address"},
		"a rotation without senders": {func(c *config.Config) {
			c.Bridge.Rotations = []config.BridgeRotationConfig{{FromHeight: 200, Signers: []string{s1, s2}, SignerThreshold: 2, Guardian: g, MaxReleaseZNHBWei: "10",
				WindowBlocks: 100, WindowCapZNHBWei: "10", Destinations: testConfigDestinations()}}
		}, "Rotations[0] needs LockSenders"},
		"a rotation with both": {func(c *config.Config) {
			c.Bridge.Rotations = []config.BridgeRotationConfig{{FromHeight: 200, Signers: []string{s1, s2}, SignerThreshold: 2, Guardian: g, MaxReleaseZNHBWei: "10",
				WindowBlocks: 100, WindowCapZNHBWei: "10", Destinations: testConfigDestinations(), LockSenders: []string{l1}, AnyLockSender: true}}
		}, "Rotations[0] AnyLockSender is set and LockSenders is not empty"},
		"a rotation with a bad sender": {func(c *config.Config) {
			c.Bridge.Rotations = []config.BridgeRotationConfig{{FromHeight: 200, Signers: []string{s1, s2}, SignerThreshold: 2, Guardian: g, MaxReleaseZNHBWei: "10",
				WindowBlocks: 100, WindowCapZNHBWei: "10", Destinations: testConfigDestinations(), LockSenders: []string{"nope"}}}
		}, "Rotations[0] LockSenders[0]"},
	} {
		cfg := good()
		tc.edit(cfg)
		if _, _, err := BridgeAmmSettingsFromConfig(cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: got %v, want an error naming %q", name, err, tc.want)
		}
	}

	// The open flag alone is a valid rule set, and each rotation gives its own answer.
	open := good()
	open.Bridge.LockSenders = nil
	open.Bridge.AnyLockSender = true
	open.Bridge.Rotations = []config.BridgeRotationConfig{{FromHeight: 200, Signers: []string{s1, s2}, SignerThreshold: 2, Guardian: g, MaxReleaseZNHBWei: "10",
		WindowBlocks: 100, WindowCapZNHBWei: "10", Destinations: testConfigDestinations(), LockSenders: []string{l2}}}
	b, _, err = BridgeAmmSettingsFromConfig(open)
	if err != nil || len(b.Params) != 2 || !b.Params[0].AnyLockSender || len(b.Params[0].LockSenders) != 0 ||
		b.Params[1].AnyLockSender || len(b.Params[1].LockSenders) != 1 || b.Params[1].LockSenders[0] != want2 {
		t.Fatalf("an open first rule set and a listed rotation: %+v %v", b, err)
	}
	// The longest list allowed is accepted.
	longest := good()
	longest.Bridge.LockSenders = many[:maxBridgeLockSenders]
	if b, _, err := BridgeAmmSettingsFromConfig(longest); err != nil || len(b.Params[0].LockSenders) != maxBridgeLockSenders {
		t.Fatalf("a list of %d senders: %v", maxBridgeLockSenders, err)
	}
	// A bridge that is off ignores both fields.
	off := newTestConfigForBridge()
	off.Bridge.LockSenders = []string{"junk"}
	off.Bridge.AnyLockSender = true
	if b, _, err := BridgeAmmSettingsFromConfig(off); err != nil || len(b.Params) != 0 {
		t.Fatalf("an unactivated bridge must ignore the fields: %+v %v", b, err)
	}
}

// ---- every refusal is classified

// A lock refused for its sender, its destination, or a release that is not cancelled can be undone by a later rotation or
// transaction, so each is skipped, never pruned and never left to the default quarantine.
func TestTheNewBridgeRefusalsAreSkipped(t *testing.T) {
	for _, e := range []error{ErrBridgeSenderNotAllowed, ErrBridgeDestinationNotServed, ErrBridgeNotCancelled} {
		wrapped := errors.Join(errors.New("apply"), e)
		if got := classifyProposalError(wrapped); got != proposalDispositionSkip {
			t.Fatalf("%v is classified %v, want skip", e, got)
		}
	}
}

// Every error the bridge's lock and release handlers declare is named in the classifier, so none can fall to the default
// quarantine again (two were missed in the first R16f candidate).
func TestEveryDeclaredBridgeErrorIsNamedInTheClassifier(t *testing.T) {
	decl, err := os.ReadFile("bridge_lock_release.go")
	if err != nil {
		t.Fatal(err)
	}
	class, err := os.ReadFile("bridge_amm_classify.go")
	if err != nil {
		t.Fatal(err)
	}
	names := regexp.MustCompile(`(?m)^\s*(ErrBridge[A-Za-z]+)\s*=\s*errors\.New`).FindAllSubmatch(decl, -1)
	if len(names) < 14 {
		t.Fatalf("found only %d declared bridge errors: the pattern no longer matches the declarations", len(names))
	}
	for _, m := range names {
		if !strings.Contains(string(class), "errors.Is(err, "+string(m[1])+")") {
			t.Errorf("%s is declared in bridge_lock_release.go and not named in bridge_amm_classify.go", m[1])
		}
	}
}

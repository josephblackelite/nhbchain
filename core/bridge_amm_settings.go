package core

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"

	"nhbchain/config"
	"nhbchain/crypto"
)

// BridgeSettings are the chain rules of the ZNHB bridge escrow (ledger PL-BC-C), parsed from config.BridgeConfig.
// The zero value is off.
type BridgeSettings struct {
	ActivationHeight uint64
	MaxLockWei       *big.Int // nil = no cap
	// Params are the release rules in force from each height, ascending; Params[0].FromHeight is the activation
	// height. A rotation is a later entry: nothing is inherited, and the entry in force at a block's height applies.
	Params []BridgeParams
}

// BridgeParams are the signers, the guardian and the limits of the bridge from FromHeight on (Stage 1 of the trust plan).
type BridgeParams struct {
	FromHeight    uint64
	Signers       [][20]byte
	Threshold     uint32
	Guardian      [20]byte
	MaxReleaseWei *big.Int
	WindowBlocks  uint64
	WindowCapWei  *big.Int
	DelayAboveWei *big.Int // nil = no waiting
	DelayBlocks   uint64
	// Destinations are the outside chains served from FromHeight on, each with the token contract on it (PL-BC-P, review 4,
	// H1 and H3). A lock to any other chain is refused before the debit.
	Destinations []BridgeDestination
	// LockSenders are the addresses that may lock ZNHB from FromHeight on, and AnyLockSender opens the bridge to every
	// address instead (then LockSenders is empty). A lock from an address that is neither is refused before the debit.
	// A rule set that has neither (only a test can build one) lets nobody lock.
	LockSenders   [][20]byte
	AnyLockSender bool
	// MaxLockWei, when not nil, is the cap on one lock from FromHeight on: it replaces the cap of the rule set before it (the
	// base BridgeSettings.MaxLockWei for the first, which never sets one). A rotation that leaves it nil leaves the cap as it was.
	// It is how the cap is lowered at a future height (the eighth outside review, item 37). See BridgeSettings.maxLockAt.
	MaxLockWei *big.Int
}

// BridgeDestination is one served outside chain (eip155:<id>) and the wrapped token contract on it.
type BridgeDestination struct {
	Chain string
	Token [20]byte
}

// destination is the served destination for chain, or nil when the chain is not served.
func (p *BridgeParams) destination(chain string) *BridgeDestination {
	for i := range p.Destinations {
		if p.Destinations[i].Chain == chain {
			return &p.Destinations[i]
		}
	}
	return nil
}

// senderMayLock reports whether the address may lock ZNHB under these rules: any address when AnyLockSender is set,
// otherwise only the ones on the list. An address that is not 20 bytes is never on it.
func (p *BridgeParams) senderMayLock(addr []byte) bool {
	if p.AnyLockSender {
		return true
	}
	if len(addr) != 20 {
		return false
	}
	for i := range p.LockSenders {
		if bytes.Equal(p.LockSenders[i][:], addr) {
			return true
		}
	}
	return false
}

func (p BridgeParams) clone() BridgeParams {
	p.Signers = append([][20]byte(nil), p.Signers...)
	p.LockSenders = append([][20]byte(nil), p.LockSenders...)
	p.Destinations = append([]BridgeDestination(nil), p.Destinations...)
	for _, f := range []**big.Int{&p.MaxReleaseWei, &p.WindowCapWei, &p.DelayAboveWei, &p.MaxLockWei} {
		if *f != nil {
			*f = new(big.Int).Set(*f)
		}
	}
	return p
}

// paramsAt is the release rule set in force at height: the last entry whose FromHeight is not above it. It is nil
// before the first entry (the bridge is not active).
func (b BridgeSettings) paramsAt(height uint64) *BridgeParams {
	var found *BridgeParams
	for i := range b.Params {
		if b.Params[i].FromHeight <= height {
			found = &b.Params[i]
		}
	}
	return found
}

// maxLockAt is the cap on one lock at height: the base MaxLockWei, replaced by the cap of every rotation up to and including the
// one in force that names one (a rotation that names none leaves it as it was). nil = no cap (only a test can build that).
func (b BridgeSettings) maxLockAt(height uint64) *big.Int {
	cur := b.MaxLockWei
	for i := range b.Params {
		if b.Params[i].FromHeight > height {
			break
		}
		if b.Params[i].MaxLockWei != nil {
			cur = b.Params[i].MaxLockWei
		}
	}
	return cur
}

// AmmSettings are the chain rules of the native ZNHB/NHB pool (ledger PL-BC-B), parsed from config.AmmConfig.
// The zero value is off.
type AmmSettings struct {
	ActivationHeight uint64
	SwapStartHeight  uint64
	FeeBps           uint32
	MaxSwapBps       uint32 // already defaulted: never zero when the pool is on
	Provider         [20]byte
	HasProvider      bool
	MinReserveZNHB   *big.Int // never nil when the pool is on
	MinReserveNHB    *big.Int
}

func (b BridgeSettings) clone() BridgeSettings {
	if b.MaxLockWei != nil {
		b.MaxLockWei = new(big.Int).Set(b.MaxLockWei)
	}
	if b.Params != nil {
		params := make([]BridgeParams, len(b.Params))
		for i := range b.Params {
			params[i] = b.Params[i].clone()
		}
		b.Params = params
	}
	return b
}

func (a AmmSettings) clone() AmmSettings {
	if a.MinReserveZNHB != nil {
		a.MinReserveZNHB = new(big.Int).Set(a.MinReserveZNHB)
	}
	if a.MinReserveNHB != nil {
		a.MinReserveNHB = new(big.Int).Set(a.MinReserveNHB)
	}
	return a
}

func parseSettingAddress(name, value string) ([20]byte, error) {
	var out [20]byte
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return out, fmt.Errorf("%s is required once the module is activated", name)
	}
	addr, err := crypto.DecodeAddress(trimmed)
	if err != nil {
		return out, fmt.Errorf("%s is not a valid address: %w", name, err)
	}
	raw := addr.Bytes()
	if len(raw) != len(out) {
		return out, fmt.Errorf("%s is not a 20 byte address", name)
	}
	copy(out[:], raw)
	return out, nil
}

func parseSettingWei(name, value string) (*big.Int, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil, nil
	}
	n, ok := new(big.Int).SetString(trimmed, 10)
	if !ok || n.Sign() < 0 {
		return nil, fmt.Errorf("%s is not a non-negative decimal amount: %q", name, value)
	}
	return n, nil
}

// parseBridgeParams reads and checks one complete rule set (the activation set or a rotation). Nothing is defaulted:
// a bridge that is switched on with a missing or inconsistent limit must not start.
func parseBridgeParams(name string, fromHeight uint64, signers []string, threshold uint32, guardian, maxRelease string,
	windowBlocks uint64, windowCap, delayAbove string, delayBlocks uint64, destinations []config.BridgeDestinationConfig,
	lockSenders []string, anyLockSender bool) (BridgeParams, error) {
	p := BridgeParams{FromHeight: fromHeight, Threshold: threshold, WindowBlocks: windowBlocks, DelayBlocks: delayBlocks}
	if len(signers) < 2 {
		return BridgeParams{}, fmt.Errorf("%s Signers needs at least two addresses: no single key may release ZNHB", name)
	}
	seen := map[[20]byte]bool{}
	for i, s := range signers {
		addr, err := parseSettingAddress(fmt.Sprintf("%s Signers[%d]", name, i), s)
		if err != nil {
			return BridgeParams{}, err
		}
		if addr == ([20]byte{}) {
			// No key recovers to the zero address: a zero signer only fills a slot toward the threshold (PL-BC-Q item 1).
			return BridgeParams{}, fmt.Errorf("%s Signers[%d] is the zero address: no key can sign for it", name, i)
		}
		if seen[addr] {
			return BridgeParams{}, fmt.Errorf("%s Signers[%d] repeats an address", name, i)
		}
		seen[addr] = true
		p.Signers = append(p.Signers, addr)
	}
	if threshold < 2 || int(threshold) > len(signers) {
		return BridgeParams{}, fmt.Errorf("%s SignerThreshold %d must be between 2 and the %d signers", name, threshold, len(signers))
	}
	g, err := parseSettingAddress(name+" Guardian", guardian)
	if err != nil {
		return BridgeParams{}, err
	}
	if g == ([20]byte{}) {
		// A zero guardian means nobody can pause the bridge or cancel a waiting release (PL-BC-Q item 1).
		return BridgeParams{}, fmt.Errorf("%s Guardian is the zero address: nobody could pause the bridge or cancel a release", name)
	}
	if seen[g] {
		return BridgeParams{}, fmt.Errorf("%s Guardian is also a signer: the one that can stop the bridge must not be one that can release", name)
	}
	p.Guardian = g
	if p.MaxReleaseWei, err = parseSettingWei(name+" MaxReleaseZNHBWei", maxRelease); err != nil {
		return BridgeParams{}, err
	}
	if p.MaxReleaseWei == nil || p.MaxReleaseWei.Sign() == 0 {
		return BridgeParams{}, fmt.Errorf("%s MaxReleaseZNHBWei is required and must be above zero", name)
	}
	if windowBlocks == 0 {
		return BridgeParams{}, fmt.Errorf("%s WindowBlocks is required and must be above zero", name)
	}
	if p.WindowCapWei, err = parseSettingWei(name+" WindowCapZNHBWei", windowCap); err != nil {
		return BridgeParams{}, err
	}
	if p.WindowCapWei == nil || p.WindowCapWei.Cmp(p.MaxReleaseWei) < 0 {
		return BridgeParams{}, fmt.Errorf("%s WindowCapZNHBWei is required and must be at least MaxReleaseZNHBWei", name)
	}
	if p.DelayAboveWei, err = parseSettingWei(name+" DelayAboveZNHBWei", delayAbove); err != nil {
		return BridgeParams{}, err
	}
	switch {
	case p.DelayAboveWei == nil && delayBlocks != 0:
		return BridgeParams{}, fmt.Errorf("%s DelayBlocks is set but DelayAboveZNHBWei is empty: set both or neither", name)
	case p.DelayAboveWei != nil && delayBlocks == 0:
		return BridgeParams{}, fmt.Errorf("%s DelayAboveZNHBWei is set but DelayBlocks is zero: set both or neither", name)
	case p.DelayAboveWei != nil && p.DelayAboveWei.Cmp(p.MaxReleaseWei) >= 0:
		// A release waits only when its amount is ABOVE DelayAboveWei and no release is above MaxReleaseWei, so a delay
		// threshold equal to the maximum is as good as none (PL-BC-P, C2).
		return BridgeParams{}, fmt.Errorf("%s DelayAboveZNHBWei is not below MaxReleaseZNHBWei, so no release would ever wait", name)
	case delayBlocks > maxBridgeDelayBlocks:
		// height + DelayBlocks is added unchecked when a release is queued; keep it far from the end of uint64 (PL-BC-P, C2).
		return BridgeParams{}, fmt.Errorf("%s DelayBlocks is above %d", name, maxBridgeDelayBlocks)
	}
	if len(destinations) == 0 {
		return BridgeParams{}, fmt.Errorf("%s Destinations is required and needs at least one served chain: a lock to a chain no one serves could never be paid", name)
	}
	if len(destinations) > maxBridgeDestinations {
		return BridgeParams{}, fmt.Errorf("%s Destinations has %d entries, at most %d are allowed", name, len(destinations), maxBridgeDestinations)
	}
	servedChains := map[string]bool{}
	for i, d := range destinations {
		dname := fmt.Sprintf("%s Destinations[%d]", name, i)
		if !bridgeDestChainPattern.MatchString(d.Chain) {
			return BridgeParams{}, fmt.Errorf("%s Chain %q must look like eip155:<id>", dname, d.Chain)
		}
		if servedChains[d.Chain] {
			return BridgeParams{}, fmt.Errorf("%s Chain %s is listed twice", dname, d.Chain)
		}
		servedChains[d.Chain] = true
		if !bridgeDestAddrPattern.MatchString(d.Token) {
			return BridgeParams{}, fmt.Errorf("%s Token must be a 0x address of 20 bytes", dname)
		}
		raw, err := hex.DecodeString(d.Token[2:])
		if err != nil || len(raw) != 20 {
			return BridgeParams{}, fmt.Errorf("%s Token must be a 0x address of 20 bytes", dname)
		}
		var token [20]byte
		copy(token[:], raw)
		if token == ([20]byte{}) {
			return BridgeParams{}, fmt.Errorf("%s Token is the zero address", dname)
		}
		p.Destinations = append(p.Destinations, BridgeDestination{Chain: d.Chain, Token: token})
	}
	// Who may lock (owner's order of 2026-11-26): a list, or an explicit "anyone", never neither and never both, so that
	// an empty list cannot silently open the bridge to everybody.
	switch {
	case anyLockSender && len(lockSenders) != 0:
		return BridgeParams{}, fmt.Errorf("%s AnyLockSender is set and LockSenders is not empty: choose one", name)
	case !anyLockSender && len(lockSenders) == 0:
		return BridgeParams{}, fmt.Errorf("%s needs LockSenders (at least one address) or AnyLockSender = true: an empty list is not read as \"anyone\"", name)
	case len(lockSenders) > maxBridgeLockSenders:
		return BridgeParams{}, fmt.Errorf("%s LockSenders has %d entries, at most %d are allowed", name, len(lockSenders), maxBridgeLockSenders)
	}
	p.AnyLockSender = anyLockSender
	seenSenders := map[[20]byte]bool{}
	for i, s := range lockSenders {
		addr, err := parseSettingAddress(fmt.Sprintf("%s LockSenders[%d]", name, i), s)
		if err != nil {
			return BridgeParams{}, err
		}
		if addr == ([20]byte{}) {
			// Nobody holds the zero address, so a list made only of it would start a chain on which nobody can lock (the eighth
			// outside review, item 46); a signer or a guardian that is the zero address is refused for the same reason.
			return BridgeParams{}, fmt.Errorf("%s LockSenders[%d] is the zero address: no key can lock from it", name, i)
		}
		if seenSenders[addr] {
			return BridgeParams{}, fmt.Errorf("%s LockSenders[%d] repeats an address", name, i)
		}
		seenSenders[addr] = true
		p.LockSenders = append(p.LockSenders, addr)
	}
	return p, nil
}

// maxBridgeLockSenders is the most addresses one rule set may list as lock senders; it only keeps the settings and the status
// readable and the lock check short (a wider bridge sets AnyLockSender).
const maxBridgeLockSenders = 256

// maxBridgeDestinations is the most chains one rule set may serve; it only keeps the settings readable and the lock check short.
const maxBridgeDestinations = 32

// maxBridgeDelayBlocks is the longest wait the settings may name for a large release (about 1.1e12 blocks, thousands of
// years); it only keeps height + DelayBlocks from wrapping.
const maxBridgeDelayBlocks = uint64(1) << 40

// BridgeAmmSettingsFromConfig reads both blocks. A block whose activation height is zero is off and its other
// values are not looked at (so an unfinished block can sit in the file); a block that is activated and has a bad
// value is an error, which the mains turn into a refusal to start: a half-configured chain rule must never run.
func BridgeAmmSettingsFromConfig(cfg *config.Config) (BridgeSettings, AmmSettings, error) {
	var bridge BridgeSettings
	var amm AmmSettings
	if cfg == nil {
		return bridge, amm, nil
	}
	if cfg.Bridge.BridgeActivationHeight != 0 {
		bridge.ActivationHeight = cfg.Bridge.BridgeActivationHeight
		maxLock, err := parseSettingWei("[bridge] MaxLockZNHBWei", cfg.Bridge.MaxLockZNHBWei)
		if err != nil {
			return BridgeSettings{}, AmmSettings{}, err
		}
		if maxLock == nil || maxLock.Sign() == 0 {
			// A bridge with no cap on one lock, or a cap of zero that refuses every lock, must not start: the cap is the chain's
			// bound on what one deposit can ask of the token's mint window (outside review of 2026-11-26, item E).
			return BridgeSettings{}, AmmSettings{}, fmt.Errorf("[bridge] MaxLockZNHBWei is required once the bridge is activated and must be above zero: the chain refuses a lock above it")
		}
		bridge.MaxLockWei = maxLock
		first, err := parseBridgeParams("[bridge]", cfg.Bridge.BridgeActivationHeight, cfg.Bridge.Signers, cfg.Bridge.SignerThreshold,
			cfg.Bridge.Guardian, cfg.Bridge.MaxReleaseZNHBWei, cfg.Bridge.WindowBlocks, cfg.Bridge.WindowCapZNHBWei,
			cfg.Bridge.DelayAboveZNHBWei, cfg.Bridge.DelayBlocks, cfg.Bridge.Destinations, cfg.Bridge.LockSenders, cfg.Bridge.AnyLockSender)
		if err != nil {
			return BridgeSettings{}, AmmSettings{}, err
		}
		bridge.Params = []BridgeParams{first}
		for i, r := range cfg.Bridge.Rotations {
			name := fmt.Sprintf("[bridge] Rotations[%d]", i)
			if r.FromHeight <= bridge.Params[len(bridge.Params)-1].FromHeight {
				return BridgeSettings{}, AmmSettings{}, fmt.Errorf("%s FromHeight %d is not above the one before it (%d)", name, r.FromHeight, bridge.Params[len(bridge.Params)-1].FromHeight)
			}
			rot, err := parseBridgeParams(name, r.FromHeight, r.Signers, r.SignerThreshold, r.Guardian, r.MaxReleaseZNHBWei,
				r.WindowBlocks, r.WindowCapZNHBWei, r.DelayAboveZNHBWei, r.DelayBlocks, r.Destinations, r.LockSenders, r.AnyLockSender)
			if err != nil {
				return BridgeSettings{}, AmmSettings{}, err
			}
			if strings.TrimSpace(r.MaxLockZNHBWei) != "" {
				lockCap, err := parseSettingWei(name+" MaxLockZNHBWei", r.MaxLockZNHBWei)
				if err != nil {
					return BridgeSettings{}, AmmSettings{}, err
				}
				if lockCap == nil || lockCap.Sign() == 0 {
					return BridgeSettings{}, AmmSettings{}, fmt.Errorf("%s MaxLockZNHBWei must be above zero when it is given: a cap of zero refuses every lock", name)
				}
				rot.MaxLockWei = lockCap
			}
			// The release window of a block is counted under a key made of the window length and the window's index
			// (bridge/win/<blocks>/<index>), so a rotation that changes the length starts the new windows empty: debits
			// made earlier in the same stretch of blocks under the old length are not seen, and one more window cap could
			// be released across the change (PL-BC-P review 4, M13). At a height that both lengths divide, the old window has
			// just ended and the new one begins, so nothing is missed.
			if prev := bridge.Params[len(bridge.Params)-1]; rot.WindowBlocks != prev.WindowBlocks &&
				(r.FromHeight%prev.WindowBlocks != 0 || r.FromHeight%rot.WindowBlocks != 0) {
				return BridgeSettings{}, AmmSettings{}, fmt.Errorf("%s changes WindowBlocks from %d to %d at FromHeight %d, which is not a multiple of both: a window that straddles the change would be counted twice over", name, prev.WindowBlocks, rot.WindowBlocks, r.FromHeight)
			}
			bridge.Params = append(bridge.Params, rot)
		}
	}
	if cfg.Amm.AmmActivationHeight != 0 {
		amm.ActivationHeight = cfg.Amm.AmmActivationHeight
		amm.SwapStartHeight = cfg.Amm.SwapStartHeight
		if cfg.Amm.SwapStartHeight != 0 && cfg.Amm.SwapStartHeight < cfg.Amm.AmmActivationHeight {
			return BridgeSettings{}, AmmSettings{}, fmt.Errorf("[amm] SwapStartHeight %d is below AmmActivationHeight %d", cfg.Amm.SwapStartHeight, cfg.Amm.AmmActivationHeight)
		}
		if cfg.Amm.FeeBps >= 10_000 {
			return BridgeSettings{}, AmmSettings{}, fmt.Errorf("[amm] FeeBps must be below 10000")
		}
		amm.FeeBps = cfg.Amm.FeeBps
		amm.MaxSwapBps = cfg.Amm.MaxSwapBps
		if amm.MaxSwapBps == 0 {
			amm.MaxSwapBps = 500
		}
		if amm.MaxSwapBps > 10_000 {
			return BridgeSettings{}, AmmSettings{}, fmt.Errorf("[amm] MaxSwapBps must be at most 10000")
		}
		provider, err := parseSettingAddress("[amm] LiquidityProvider", cfg.Amm.LiquidityProvider)
		if err != nil {
			return BridgeSettings{}, AmmSettings{}, err
		}
		amm.Provider, amm.HasProvider = provider, true
		minZ, err := parseSettingWei("[amm] MinReserveZNHBWei", cfg.Amm.MinReserveZNHBWei)
		if err != nil {
			return BridgeSettings{}, AmmSettings{}, err
		}
		minN, err := parseSettingWei("[amm] MinReserveNHBWei", cfg.Amm.MinReserveNHBWei)
		if err != nil {
			return BridgeSettings{}, AmmSettings{}, err
		}
		if minZ == nil || minZ.Sign() == 0 {
			minZ = big.NewInt(1)
		}
		if minN == nil || minN.Sign() == 0 {
			minN = big.NewInt(1)
		}
		amm.MinReserveZNHB, amm.MinReserveNHB = minZ, minN
	}
	return bridge, amm, nil
}

// SetBridge sets the bridge's chain rules. The zero value leaves the bridge off at every height.
func (sp *StateProcessor) SetBridge(settings BridgeSettings) {
	if sp == nil {
		return
	}
	sp.bridge = settings.clone()
}

// SetAmm sets the pool's chain rules. The zero value leaves the pool off at every height.
func (sp *StateProcessor) SetAmm(settings AmmSettings) {
	if sp == nil {
		return
	}
	sp.amm = settings.clone()
}

func (sp *StateProcessor) bridgeActive() bool {
	return sp != nil && sp.bridge.ActivationHeight != 0 && sp.blockHeight() >= sp.bridge.ActivationHeight
}

func (sp *StateProcessor) ammActive() bool {
	return sp != nil && sp.amm.ActivationHeight != 0 && sp.blockHeight() >= sp.amm.ActivationHeight
}

// SetBridgeAndAmm sets both blocks on the node, and on the processor now and after every rebuild.
func (n *Node) SetBridgeAndAmm(bridge BridgeSettings, amm AmmSettings) {
	if n == nil {
		return
	}
	n.stateMu.Lock()
	defer n.stateMu.Unlock()
	n.bridgeSettings = bridge.clone()
	n.ammSettings = amm.clone()
	if n.state != nil {
		n.state.SetBridge(n.bridgeSettings)
		n.state.SetAmm(n.ammSettings)
	}
}

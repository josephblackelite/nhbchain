package core

import (
	"encoding/hex"
	"errors"
	"math/big"
	"testing"
	"time"

	"nhbchain/config"
	nhbstate "nhbchain/core/state"
	"nhbchain/core/types"
	"nhbchain/crypto"
	"nhbchain/native/pos"
	posv1 "nhbchain/proto/pos"
)

// The lookup by intent reference returns the newest authorization written with it, and
// the authorize handler wrote the index for every authorization with no check, so a later
// one from any payer to any merchant moved the lookup to its own record. These tests cover
// POSIntentRefOwnerActivationHeight (ledger PL-EXT-69): from the height the first
// authorization written with a reference owns it, and the same payer and merchant may
// still reuse their own.

const posIntentRefActivation = uint64(500)

type posRefFixture struct {
	t        *testing.T
	node     *Node
	keys     map[string]*crypto.PrivateKey
	addrs    map[string][20]byte
	ref      []byte
	activate uint64
}

// newPOSRefFixture builds a node with two payers (victim, attacker) and two merchants,
// each payer funded with 100000 ZNHB.
func newPOSRefFixture(t *testing.T, activation uint64) *posRefFixture {
	t.Helper()
	f := &posRefFixture{
		t:        t,
		node:     newTestNode(t),
		keys:     map[string]*crypto.PrivateKey{},
		addrs:    map[string][20]byte{},
		ref:      []byte("0123456789abcdef0123456789abcdef"),
		activate: activation,
	}
	f.node.state.SetValidatorRules(ValidatorRules{POSIntentRefOwnerActivationHeight: activation})
	for _, name := range []string{"victim", "attacker", "merchant1", "merchant2"} {
		key, err := crypto.GeneratePrivateKey()
		if err != nil {
			t.Fatalf("key %s: %v", name, err)
		}
		f.keys[name] = key
		f.addrs[name] = toAddress(key)
	}
	fundAccount(t, f.node, f.addrs["victim"], big.NewInt(100_000))
	fundAccount(t, f.node, f.addrs["attacker"], big.NewInt(100_000))
	return f
}

func (f *posRefFixture) at(height uint64) {
	f.t.Helper()
	f.node.state.BeginBlock(height, time.Unix(1_700_000_000, 0).UTC())
}

func (f *posRefFixture) nonce(who string) uint64 {
	f.t.Helper()
	addr := f.addrs[who]
	acc, err := f.node.state.GetAccount(addr[:])
	if err != nil {
		f.t.Fatalf("account %s: %v", who, err)
	}
	return acc.Nonce
}

// authorize sends an authorize from payer to merchant carrying ref and returns the error
// of the transaction path.
func (f *posRefFixture) authorize(payer, merchant string, amount int64, ref []byte) error {
	f.t.Helper()
	payerAddr, merchantAddr := f.addrs[payer], f.addrs[merchant]
	msg := &posv1.MsgAuthorizePayment{
		Payer:     crypto.MustNewAddress(crypto.ZNHBPrefix, payerAddr[:]).String(),
		Merchant:  crypto.MustNewAddress(crypto.ZNHBPrefix, merchantAddr[:]).String(),
		Amount:    big.NewInt(amount).String(),
		Expiry:    4102444800,
		IntentRef: ref,
	}
	return applyPOSMsg(f.t, f.node, f.keys[payer], f.nonce(payer), types.TxTypePOSAuthorize, msg)
}

// owner is the record the lookup by reference returns.
func (f *posRefFixture) owner(ref []byte) *pos.Authorization {
	f.t.Helper()
	auth, err := pos.NewLifecycle(nhbstate.NewManager(f.node.state.Trie)).FindByIntentRef(ref)
	if err != nil {
		f.t.Fatalf("lookup by reference: %v", err)
	}
	return auth
}

func (f *posRefFixture) requireOwner(ref []byte, payer, merchant string, amount int64) {
	f.t.Helper()
	got := f.owner(ref)
	if got.Payer != f.addrs[payer] || got.Merchant != f.addrs[merchant] || got.Amount.Cmp(big.NewInt(amount)) != 0 {
		f.t.Fatalf("the lookup returned payer %x merchant %x amount %s, want %s to %s for %d", got.Payer, got.Merchant, got.Amount, payer, merchant, amount)
	}
}

func (f *posRefFixture) requireLocked(who string, want int64) {
	f.t.Helper()
	addr := f.addrs[who]
	acc, err := f.node.state.GetAccount(addr[:])
	if err != nil {
		f.t.Fatalf("account %s: %v", who, err)
	}
	if acc.LockedZNHB.Cmp(big.NewInt(want)) != 0 {
		f.t.Fatalf("%s has %s locked, want %d", who, acc.LockedZNHB, want)
	}
}

// Off, by default and below the height, the newest authorization takes the reference:
// the attacker's 1 ZNHB moves the lookup away from the victim's 1000.
func TestPOSIntentRefOffLetsTheNewestAuthorizationTakeIt(t *testing.T) {
	for _, tc := range []struct {
		name       string
		activation uint64
		height     uint64
	}{
		{"default", 0, 1_000_000},
		{"below the height", posIntentRefActivation, posIntentRefActivation - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPOSRefFixture(t, tc.activation)
			f.at(tc.height)
			if err := f.authorize("victim", "merchant1", 1_000, f.ref); err != nil {
				t.Fatalf("the victim's authorize: %v", err)
			}
			f.requireOwner(f.ref, "victim", "merchant1", 1_000)
			if err := f.authorize("attacker", "merchant2", 1, f.ref); err != nil {
				t.Fatalf("the attacker's authorize: %v", err)
			}
			f.requireOwner(f.ref, "attacker", "merchant2", 1)
		})
	}
}

// From the height the attacker's authorize is refused before anything is locked or any
// nonce moves, and the lookup keeps returning the victim's record.
func TestPOSIntentRefOnRefusesAnotherPayerAndKeepsTheFirstOwner(t *testing.T) {
	for _, height := range []uint64{posIntentRefActivation, posIntentRefActivation + 1, 5_000_000} {
		f := newPOSRefFixture(t, posIntentRefActivation)
		f.at(height)
		if err := f.authorize("victim", "merchant1", 1_000, f.ref); err != nil {
			t.Fatalf("height %d: the victim's authorize: %v", height, err)
		}
		attackerNonce := f.nonce("attacker")
		err := f.authorize("attacker", "merchant2", 1, f.ref)
		if !errors.Is(err, ErrPOSIntentRefInUse) {
			t.Fatalf("height %d: the attacker's authorize returned %v, want ErrPOSIntentRefInUse", height, err)
		}
		f.requireOwner(f.ref, "victim", "merchant1", 1_000)
		f.requireLocked("attacker", 0)
		if got := f.nonce("attacker"); got != attackerNonce {
			t.Fatalf("height %d: a refused authorize moved the attacker's nonce %d -> %d", height, attackerNonce, got)
		}
		f.requireLocked("victim", 1_000)
	}
}

// The reference belongs to a payer and a merchant together: a different merchant with the
// same payer is refused, and so is a different payer with the same merchant.
func TestPOSIntentRefOnRefusesAnotherMerchantOrAnotherPayerAlone(t *testing.T) {
	f := newPOSRefFixture(t, posIntentRefActivation)
	f.at(posIntentRefActivation)
	if err := f.authorize("victim", "merchant1", 1_000, f.ref); err != nil {
		t.Fatalf("the victim's authorize: %v", err)
	}
	if err := f.authorize("victim", "merchant2", 1, f.ref); !errors.Is(err, ErrPOSIntentRefInUse) {
		t.Fatalf("same payer, another merchant: %v, want ErrPOSIntentRefInUse", err)
	}
	if err := f.authorize("attacker", "merchant1", 1, f.ref); !errors.Is(err, ErrPOSIntentRefInUse) {
		t.Fatalf("another payer, same merchant: %v, want ErrPOSIntentRefInUse", err)
	}
	f.requireOwner(f.ref, "victim", "merchant1", 1_000)
}

// The same payer and merchant may reuse their reference (a retry after a void or an
// expiry): the lookup then returns their newer record, as it always did.
func TestPOSIntentRefOnLetsTheSamePayerAndMerchantReuseIt(t *testing.T) {
	f := newPOSRefFixture(t, posIntentRefActivation)
	f.at(posIntentRefActivation)
	if err := f.authorize("victim", "merchant1", 1_000, f.ref); err != nil {
		t.Fatalf("first authorize: %v", err)
	}
	if err := f.authorize("victim", "merchant1", 400, f.ref); err != nil {
		t.Fatalf("the same pair reusing its reference: %v", err)
	}
	f.requireOwner(f.ref, "victim", "merchant1", 400)
	f.requireLocked("victim", 1_400)
}

// A reference nobody used is free for anyone, and an authorization without a reference is
// never checked.
func TestPOSIntentRefOnLeavesOtherReferencesAndEmptyOnesAlone(t *testing.T) {
	f := newPOSRefFixture(t, posIntentRefActivation)
	f.at(posIntentRefActivation)
	if err := f.authorize("victim", "merchant1", 1_000, f.ref); err != nil {
		t.Fatalf("victim: %v", err)
	}
	other := []byte("another-reference-another-payer!")
	if err := f.authorize("attacker", "merchant2", 5, other); err != nil {
		t.Fatalf("a different reference from another payer: %v", err)
	}
	f.requireOwner(other, "attacker", "merchant2", 5)
	f.requireOwner(f.ref, "victim", "merchant1", 1_000)
	for _, who := range []string{"victim", "attacker", "victim"} {
		if err := f.authorize(who, "merchant1", 1, nil); err != nil {
			t.Fatalf("an authorization with no reference from %s: %v", who, err)
		}
	}
}

// The first owner keeps the reference after its authorization is voided: a settled or
// cancelled record is still what a merchant resolves by reference.
func TestPOSIntentRefOnKeepsTheOwnerAfterTheAuthorizationIsVoided(t *testing.T) {
	f := newPOSRefFixture(t, posIntentRefActivation)
	f.at(posIntentRefActivation)
	if err := f.authorize("victim", "merchant1", 1_000, f.ref); err != nil {
		t.Fatalf("victim: %v", err)
	}
	id := f.owner(f.ref).ID
	void := &posv1.MsgVoidPayment{AuthorizationId: hex.EncodeToString(id[:]), Reason: "cancelled"}
	if err := applyPOSMsg(t, f.node, f.keys["victim"], f.nonce("victim"), types.TxTypePOSVoid, void); err != nil {
		t.Fatalf("void: %v", err)
	}
	f.requireLocked("victim", 0)
	if err := f.authorize("attacker", "merchant2", 1, f.ref); !errors.Is(err, ErrPOSIntentRefInUse) {
		t.Fatalf("after the void: %v, want ErrPOSIntentRefInUse", err)
	}
	if got := f.owner(f.ref); got.ID != id {
		t.Fatalf("the lookup moved off the voided record: %x", got.ID)
	}
}

// The rule is read from the setting of the same name, off when the setting is not there,
// and the processor reports what it was given.
func TestPOSIntentRefRuleIsReadFromTheConfig(t *testing.T) {
	if got := ValidatorRulesFromConfig(&config.Config{}).POSIntentRefOwnerActivationHeight; got != 0 {
		t.Fatalf("rule with no setting = %d, want 0 (off)", got)
	}
	cfg := &config.Config{POSIntentRefOwnerActivationHeight: posIntentRefActivation}
	if got := ValidatorRulesFromConfig(cfg).POSIntentRefOwnerActivationHeight; got != posIntentRefActivation {
		t.Fatalf("rule read from the config = %d, want %d", got, posIntentRefActivation)
	}
	f := newPOSRefFixture(t, posIntentRefActivation)
	if got := f.node.state.ValidatorRulesInForce().POSIntentRefOwnerActivationHeight; got != posIntentRefActivation {
		t.Fatalf("rule in force = %d, want %d", got, posIntentRefActivation)
	}
}

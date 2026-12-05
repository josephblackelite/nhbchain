package core

import (
	"errors"
	"math/big"
	"testing"
	"time"

	"nhbchain/config"
	nhbstate "nhbchain/core/state"
	"nhbchain/core/types"
	"nhbchain/crypto"
	swap "nhbchain/native/swap"

	ethcrypto "github.com/ethereum/go-ethereum/crypto"
)

// PL-EXT-75: the digest the swap admin signs for a "mark reconciled" batch joins the
// provider transaction ids with a comma and no length prefix, so a signature over the two
// ids [A, B] is also a signature over the single id "A,B". The tests cover
// SwapReconcileIDNoCommaActivationHeight: from the height a batch that names an id with a
// comma is refused, which removes the ambiguity.

const reconcileCommaActivation = uint64(5_000)

type reconcileCommaEnv struct {
	t        *testing.T
	node     *Node
	adminKey *crypto.PrivateKey
}

// newReconcileCommaEnv builds a node with a swap admin and minted vouchers with the given
// provider transaction ids, with the rule at activation (0 = off).
func newReconcileCommaEnv(t *testing.T, activation uint64, voucherIDs ...string) *reconcileCommaEnv {
	t.Helper()
	node := buildSwapAdminTestNode(t, writeSwapAdminGenesis(t))
	adminKey, err := crypto.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("generate admin key: %v", err)
	}
	recipientKey, err := crypto.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("generate recipient key: %v", err)
	}
	var adminAddr [20]byte
	copy(adminAddr[:], adminKey.PubKey().Address().Bytes())
	recipient := toAddress(recipientKey)
	for _, id := range voucherIDs {
		seedSwapAdminVoucher(t, node, adminAddr, recipient, id, big.NewInt(500))
	}
	node.stateMu.Lock()
	node.state.SetValidatorRules(ValidatorRules{SwapReconcileIDNoCommaActivationHeight: activation})
	node.stateMu.Unlock()
	return &reconcileCommaEnv{t: t, node: node, adminKey: adminKey}
}

// apply signs signedIDs and submits the batch payloadIDs with that signature at height.
func (e *reconcileCommaEnv) apply(height uint64, signedIDs, payloadIDs []string) error {
	e.t.Helper()
	signature, err := ethcrypto.Sign(SwapMarkReconciledSigningHash(signedIDs), e.adminKey.PrivateKey)
	if err != nil {
		e.t.Fatalf("sign: %v", err)
	}
	payload, err := encodeSwapMarkReconciledTransaction(payloadIDs, signature)
	if err != nil {
		e.t.Fatalf("encode: %v", err)
	}
	tx := &types.Transaction{ChainID: types.NHBChainID(), Type: types.TxTypeSwapMarkReconciled, Data: payload, GasLimit: 0, GasPrice: big.NewInt(0)}
	e.node.stateMu.Lock()
	defer e.node.stateMu.Unlock()
	e.node.state.BeginBlock(height, time.Date(2024, time.January, 2, 8, 0, 0, 0, time.UTC))
	return e.node.state.ApplyTransaction(tx)
}

func (e *reconcileCommaEnv) status(id string) string {
	e.t.Helper()
	e.node.stateMu.Lock()
	defer e.node.stateMu.Unlock()
	record, ok, err := swap.NewLedger(nhbstate.NewManager(e.node.state.Trie)).Get(id)
	if err != nil || !ok {
		e.t.Fatalf("voucher %q: ok=%v err=%v", id, ok, err)
	}
	return record.Status
}

// The ambiguity itself: two different batches, one digest.
func TestPLEXT75_TheDigestOfTwoIdsEqualsTheDigestOfOneIdWithAComma(t *testing.T) {
	two := SwapMarkReconciledSigningHash([]string{"order-1", "order-2"})
	one := SwapMarkReconciledSigningHash([]string{"order-1,order-2"})
	if string(two) != string(one) {
		t.Fatal("the digests differ: the signing hash no longer joins ids with a bare comma; if it now carries a length prefix the rule is no longer needed (PL-EXT-75)")
	}
}

// Off (by default and below the height): a signature the admin made for the two ids
// authorises the batch of the one id with a comma, and the voucher with that id is marked
// reconciled although the admin never named it.
func TestPLEXT75_Off_ASignatureForTwoIdsMarksTheCommaIdReconciled(t *testing.T) {
	for name, activation := range map[string]uint64{"by default": 0, "below the height": reconcileCommaActivation} {
		t.Run(name, func(t *testing.T) {
			e := newReconcileCommaEnv(t, activation, "order-1,order-2")
			height := uint64(100)
			if err := e.apply(height, []string{"order-1", "order-2"}, []string{"order-1,order-2"}); err != nil {
				t.Fatalf("the swapped batch was refused while the rule is off: %v", err)
			}
			if got := e.status("order-1,order-2"); got != swap.VoucherStatusReconciled {
				t.Fatalf("the voucher is %s, want reconciled (the report)", got)
			}
		})
	}
}

// From the height the batch that names an id with a comma is refused and the voucher is
// left as it was.
func TestPLEXT75_FromTheHeight_ACommaIdIsRefused(t *testing.T) {
	for name, height := range map[string]uint64{"at the height": reconcileCommaActivation, "after it": reconcileCommaActivation + 1, "far after it": reconcileCommaActivation * 100} {
		t.Run(name, func(t *testing.T) {
			e := newReconcileCommaEnv(t, reconcileCommaActivation, "order-1,order-2")
			err := e.apply(height, []string{"order-1", "order-2"}, []string{"order-1,order-2"})
			if !errors.Is(err, ErrSwapAdminInvalidPayload) {
				t.Fatalf("got %v, want ErrSwapAdminInvalidPayload", err)
			}
			if got := e.status("order-1,order-2"); got != swap.VoucherStatusMinted {
				t.Fatalf("the voucher is %s, want it untouched (minted)", got)
			}
			// the same refusal even when the admin signed the single comma id honestly.
			err = e.apply(height, []string{"order-1,order-2"}, []string{"order-1,order-2"})
			if !errors.Is(err, ErrSwapAdminInvalidPayload) {
				t.Fatalf("an honestly signed comma id: got %v, want ErrSwapAdminInvalidPayload", err)
			}
		})
	}
}

// From the height an ordinary batch (ids without a comma) still works, one id or many.
func TestPLEXT75_FromTheHeight_OrdinaryBatchesStillWork(t *testing.T) {
	e := newReconcileCommaEnv(t, reconcileCommaActivation, "order-1", "order-2", "order-3")
	if err := e.apply(reconcileCommaActivation+10, []string{"order-1", "order-2"}, []string{"order-1", "order-2"}); err != nil {
		t.Fatalf("a batch of two ordinary ids: %v", err)
	}
	if err := e.apply(reconcileCommaActivation+11, []string{"order-3"}, []string{"order-3"}); err != nil {
		t.Fatalf("a single ordinary id: %v", err)
	}
	for _, id := range []string{"order-1", "order-2", "order-3"} {
		if got := e.status(id); got != swap.VoucherStatusReconciled {
			t.Fatalf("voucher %s is %s, want reconciled", id, got)
		}
	}
}

// A batch of two ordinary ids is not a batch of the one id: the signature a different
// batch needs is its own (the rule does not touch that).
func TestPLEXT75_FromTheHeight_AnOrdinaryBatchWithTheWrongSignatureIsStillRefused(t *testing.T) {
	e := newReconcileCommaEnv(t, reconcileCommaActivation, "order-1", "order-2")
	err := e.apply(reconcileCommaActivation+1, []string{"order-1"}, []string{"order-1", "order-2"})
	if err == nil {
		t.Fatal("a batch not covered by the signature was applied")
	}
	if errors.Is(err, ErrSwapAdminInvalidPayload) {
		t.Fatalf("got the payload refusal, want the signer refusal of the existing check: %v", err)
	}
	if got := e.status("order-2"); got != swap.VoucherStatusMinted {
		t.Fatalf("order-2 is %s, want minted", got)
	}
}

func TestPLEXT75_TheSettingIsReadFromTheConfig(t *testing.T) {
	if got := ValidatorRulesFromConfig(&config.Config{}).SwapReconcileIDNoCommaActivationHeight; got != 0 {
		t.Fatalf("default %d, want 0", got)
	}
	cfg := &config.Config{SwapReconcileIDNoCommaActivationHeight: reconcileCommaActivation}
	if got := ValidatorRulesFromConfig(cfg).SwapReconcileIDNoCommaActivationHeight; got != reconcileCommaActivation {
		t.Fatalf("got %d, want %d", got, reconcileCommaActivation)
	}
}

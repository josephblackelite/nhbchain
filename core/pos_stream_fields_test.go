package core

import (
	"bytes"
	"context"
	"math/big"
	"testing"

	"nhbchain/core/types"
)

// posStreamTx builds a transaction that carries a payment reference. The
// finality stream used to publish every such transaction as "finalized" with
// no hint of what it was (ledger PL-EXT-143): a zero-value heartbeat that
// carried a merchant's reference read the same as the payment itself.
func posStreamTx(t *testing.T, txType types.TxType, nonce uint64, to []byte, value int64, ref []byte) *types.Transaction {
	t.Helper()
	tx := &types.Transaction{
		ChainID:   types.NHBChainID(),
		Type:      txType,
		Nonce:     nonce,
		To:        to,
		Value:     big.NewInt(value),
		GasLimit:  21_000,
		GasPrice:  big.NewInt(1),
		IntentRef: ref,
	}
	return tx
}

func drainPOSUpdates(t *testing.T, node *Node, want int) []POSFinalityUpdate {
	t.Helper()
	_, cancel, backlog, err := node.POSFinalitySubscribe(context.Background(), "")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer cancel()
	if len(backlog) != want {
		t.Fatalf("expected %d retained updates, got %d", want, len(backlog))
	}
	return backlog
}

// TestPOSFinalityFinalizedCarriesTypeValueAndRecipient states what a merchant
// needs to tell a payment from anything else that carries its reference: the
// type, the amount and the recipient of the transaction, on the finalized
// update, for every transaction type.
func TestPOSFinalityFinalizedCarriesTypeValueAndRecipient(t *testing.T) {
	node := newTestNode(t)
	merchant := bytes.Repeat([]byte{0x11}, 20)
	other := bytes.Repeat([]byte{0x22}, 20)

	payment := posStreamTx(t, types.TxTypeTransfer, 1, merchant, 7_000, []byte("ref-payment"))
	znhbPayment := posStreamTx(t, types.TxTypeTransferZNHB, 2, merchant, 5, []byte("ref-znhb"))
	heartbeat := posStreamTx(t, types.TxTypeHeartbeat, 3, other, 0, []byte("ref-heartbeat"))

	block := &types.Block{
		Header:       &types.BlockHeader{Height: 42, Timestamp: 1_700_000_000},
		Transactions: []*types.Transaction{payment, znhbPayment, heartbeat},
	}
	node.publishPOSFinalityFinalized(block)

	got := drainPOSUpdates(t, node, 3)
	byRef := map[string]POSFinalityUpdate{}
	for _, u := range got {
		byRef[string(u.IntentRef)] = u
	}

	check := func(ref string, wantType types.TxType, wantValue int64, wantTo []byte) {
		t.Helper()
		u, ok := byRef[ref]
		if !ok {
			t.Fatalf("no update for %s", ref)
		}
		if u.Status != POSFinalityStatusFinalized {
			t.Fatalf("%s: status %s", ref, u.Status)
		}
		if u.TxType != wantType {
			t.Fatalf("%s: tx type %#x, want %#x", ref, u.TxType, wantType)
		}
		if u.Value == nil || u.Value.Cmp(big.NewInt(wantValue)) != 0 {
			t.Fatalf("%s: value %v, want %d", ref, u.Value, wantValue)
		}
		if !bytes.Equal(u.Recipient, wantTo) {
			t.Fatalf("%s: recipient %x, want %x", ref, u.Recipient, wantTo)
		}
	}
	check("ref-payment", types.TxTypeTransfer, 7_000, merchant)
	check("ref-znhb", types.TxTypeTransferZNHB, 5, merchant)
	// The heartbeat is the case of the report: same reference shape, no money,
	// a recipient that is not the merchant, and a type that says so.
	check("ref-heartbeat", types.TxTypeHeartbeat, 0, other)
}

// TestPOSFinalityUpdateIsolatedFromTransaction states that the published
// update owns its copies: a later change to the transaction's value or
// recipient bytes must not rewrite what a subscriber was already told.
func TestPOSFinalityUpdateIsolatedFromTransaction(t *testing.T) {
	node := newTestNode(t)
	merchant := bytes.Repeat([]byte{0x33}, 20)
	tx := posStreamTx(t, types.TxTypeTransfer, 1, append([]byte(nil), merchant...), 100, []byte("ref-iso"))

	node.publishPOSFinalityFinalized(&types.Block{
		Header:       &types.BlockHeader{Height: 1, Timestamp: 1},
		Transactions: []*types.Transaction{tx},
	})

	tx.Value.SetInt64(999)
	tx.To[0] ^= 0xFF

	got := drainPOSUpdates(t, node, 1)[0]
	if got.Value.Cmp(big.NewInt(100)) != 0 {
		t.Fatalf("update value changed with the transaction: %v", got.Value)
	}
	if !bytes.Equal(got.Recipient, merchant) {
		t.Fatalf("update recipient changed with the transaction: %x", got.Recipient)
	}

	// The copy a subscriber receives must not alias the retained history.
	got.Value.SetInt64(1)
	got.Recipient[0] ^= 0xFF
	again := drainPOSUpdates(t, node, 1)[0]
	if again.Value.Cmp(big.NewInt(100)) != 0 || !bytes.Equal(again.Recipient, merchant) {
		t.Fatalf("history was changed through a delivered copy: value %v recipient %x", again.Value, again.Recipient)
	}
}

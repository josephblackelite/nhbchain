package rpc

import (
	"bytes"
	"encoding/json"
	"math/big"
	"testing"

	"nhbchain/core"
	"nhbchain/core/types"
	"nhbchain/crypto"
)

func finalityPayloadJSON(t *testing.T, update core.POSFinalityUpdate) map[string]any {
	t.Helper()
	raw, err := json.Marshal(finalityUpdatePayloadFrom(update))
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	return out
}

// TestFinalityPayloadCarriesTypeValueAndRecipient states what a merchant sees
// on the WebSocket (ledger PL-EXT-143): the type, the amount and the recipient
// of the transaction that carries the reference, so a zero-value heartbeat
// does not read like the payment.
func TestFinalityPayloadCarriesTypeValueAndRecipient(t *testing.T) {
	merchant := bytes.Repeat([]byte{0x44}, 20)
	merchantAddr, err := crypto.NewAddress(crypto.NHBPrefix, merchant)
	if err != nil {
		t.Fatalf("address: %v", err)
	}

	payment := finalityPayloadJSON(t, core.POSFinalityUpdate{
		Cursor:    "1",
		IntentRef: []byte("ref"),
		TxHash:    []byte{0x01},
		Status:    core.POSFinalityStatusFinalized,
		TxType:    types.TxTypeTransfer,
		Value:     big.NewInt(7_000),
		Recipient: merchant,
	})
	if got := payment["txType"]; got != float64(types.TxTypeTransfer) {
		t.Fatalf("txType = %v", got)
	}
	if got := payment["value"]; got != "7000" {
		t.Fatalf("value = %v", got)
	}
	if got := payment["recipient"]; got != merchantAddr.String() {
		t.Fatalf("recipient = %v, want %s", got, merchantAddr.String())
	}

	// A zero value is stated, not left out: "0" is exactly what tells a
	// heartbeat from a payment.
	heartbeat := finalityPayloadJSON(t, core.POSFinalityUpdate{
		Cursor:    "2",
		IntentRef: []byte("ref"),
		TxHash:    []byte{0x02},
		Status:    core.POSFinalityStatusFinalized,
		TxType:    types.TxTypeHeartbeat,
		Value:     big.NewInt(0),
		Recipient: merchant,
	})
	if got := heartbeat["txType"]; got != float64(types.TxTypeHeartbeat) {
		t.Fatalf("heartbeat txType = %v", got)
	}
	if got, ok := heartbeat["value"]; !ok || got != "0" {
		t.Fatalf("heartbeat value = %v (present %v), want \"0\"", got, ok)
	}
}

// TestFinalityPayloadWithoutTransactionFieldsIsAsBefore states that an update
// whose publisher did not know the transaction produces the same frame as
// before the fields existed: the new keys are left out, nothing else changes.
func TestFinalityPayloadWithoutTransactionFieldsIsAsBefore(t *testing.T) {
	got := finalityPayloadJSON(t, core.POSFinalityUpdate{
		Cursor:    "9",
		IntentRef: []byte("ref"),
		TxHash:    []byte{0x09},
		Status:    core.POSFinalityStatusPending,
		Timestamp: 5,
	})
	for _, key := range []string{"txType", "value", "recipient"} {
		if _, present := got[key]; present {
			t.Fatalf("key %q present on an update without transaction fields", key)
		}
	}
	for _, key := range []string{"type", "cursor", "intentRef", "txHash", "status", "ts"} {
		if _, present := got[key]; !present {
			t.Fatalf("key %q missing", key)
		}
	}
}

// TestFinalityPayloadIgnoresMalformedRecipient states that a recipient that is
// not a 20-byte address is left out of the frame and does not break it.
func TestFinalityPayloadIgnoresMalformedRecipient(t *testing.T) {
	got := finalityPayloadJSON(t, core.POSFinalityUpdate{
		Cursor:    "3",
		IntentRef: []byte("ref"),
		TxHash:    []byte{0x03},
		Status:    core.POSFinalityStatusFinalized,
		TxType:    types.TxTypeTransfer,
		Value:     big.NewInt(1),
		Recipient: []byte{0x01, 0x02, 0x03},
	})
	if _, present := got["recipient"]; present {
		t.Fatalf("recipient present for a malformed address: %v", got["recipient"])
	}
	if got["value"] != "1" {
		t.Fatalf("value = %v", got["value"])
	}
}

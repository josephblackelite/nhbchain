package core

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"nhbchain/core/types"
	"nhbchain/p2p"
)

// PL-EXT-85 (2): the standard decoder turns a decimal number token into a big
// integer in time quadratic in its length, so one gossiped message at the frame
// limit (one million digits) kept a core busy for about a second, before a single
// validation rule ran. A node now refuses such a number before it decodes the
// message. This is this node's own limit, like the byte limit of PL-R5T-03: the
// transaction is dropped quietly and the relaying peer, which may be an honest
// node of an older build that admitted it, is not penalised.

// gossipDigitsBudget is far above what the scan costs (about a millisecond for a
// megabyte) and below what the old decode took (about a second), so the test does
// not depend on the speed of the machine.
const gossipDigitsBudget = 500 * time.Millisecond

// txPayloadWithField returns the JSON of tx with one field set to the given raw
// JSON token.
func txPayloadWithField(t testing.TB, tx *types.Transaction, field, token string) []byte {
	t.Helper()
	encoded, err := json.Marshal(tx)
	if err != nil {
		t.Fatalf("marshal transaction: %v", err)
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatalf("split transaction: %v", err)
	}
	fields[field] = json.RawMessage(token)
	out, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("join transaction: %v", err)
	}
	return out
}

func gossipDigitsNode(t *testing.T) (*Node, *types.Transaction) {
	t.Helper()
	node := newTestNode(t)
	node.SetTransactionSimulationEnabled(false)
	key := livenessKey(t)
	livenessFund(t, node, key.PubKey().Address().Bytes(), 1_000_000_000_000, 0)
	return node, signedTransferWithData(t, key, 0, 1, 0)
}

func TestGossipedTransactionWithAnOversizedNumberIsDroppedBeforeItIsParsed(t *testing.T) {
	node, tx := gossipDigitsNode(t)
	// paymasterV is a field the transaction does not use when it names no paymaster:
	// before the limit, a correctly signed transaction carrying a million digits
	// there was decoded (a second of work) and admitted.
	payload := txPayloadWithField(t, tx, "paymasterV", "1"+strings.Repeat("7", 999_999))

	start := time.Now()
	err := node.ProcessNetworkMessage(&p2p.Message{Type: p2p.MsgTypeTx, Payload: payload})
	elapsed := time.Since(start)

	if p2p.IsInvalidPayload(err) {
		t.Fatalf("a number over this node's digit limit was reported as an invalid payload (the relaying peer would be penalised): %v", err)
	}
	if err != nil {
		t.Fatalf("expected the gossiped transaction to be dropped quietly, got %v", err)
	}
	if livenessResident(t, node, tx) {
		t.Fatalf("a gossiped transaction carrying a number of a million digits was admitted to the mempool")
	}
	if elapsed > gossipDigitsBudget {
		t.Fatalf("the message took %v: the number was parsed before it was refused", elapsed)
	}
}

// The limit is a limit on the run of digits, at the same size for every field of
// the message, and it sits where no number of a valid transaction can reach it.
func TestGossipedTransactionDigitLimitSitsAtTheBoundary(t *testing.T) {
	inside := strings.Repeat("1", types.MaxDecimalDigits)
	over := strings.Repeat("1", types.MaxDecimalDigits+1)

	node, tx := gossipDigitsNode(t)
	if err := node.ProcessNetworkMessage(&p2p.Message{Type: p2p.MsgTypeTx, Payload: txPayloadWithField(t, tx, "paymasterV", inside)}); err != nil {
		t.Fatalf("a number of exactly %d digits must still be read: %v", types.MaxDecimalDigits, err)
	}
	if !livenessResident(t, node, tx) {
		t.Fatalf("a transaction whose extra number has %d digits was not admitted", types.MaxDecimalDigits)
	}

	node, tx = gossipDigitsNode(t)
	if err := node.ProcessNetworkMessage(&p2p.Message{Type: p2p.MsgTypeTx, Payload: txPayloadWithField(t, tx, "paymasterV", over)}); err != nil {
		t.Fatalf("a number of %d digits must be dropped quietly: %v", types.MaxDecimalDigits+1, err)
	}
	if livenessResident(t, node, tx) {
		t.Fatalf("a transaction with a number of %d digits was admitted", types.MaxDecimalDigits+1)
	}
}

// Digits that sit inside a string are text, not a number: a long run of them in
// the data field (base64 of the bytes d3 4d 34 is "0000") does not trip the limit.
func TestGossipedTransactionDigitsInsideAStringAreNotANumber(t *testing.T) {
	node := newTestNode(t)
	node.SetTransactionSimulationEnabled(false)
	key := livenessKey(t)
	livenessFund(t, node, key.PubKey().Address().Bytes(), 1_000_000_000_000, 0)

	tx := signedTransferWithData(t, key, 0, 1, 0)
	tx.Data = bytes.Repeat([]byte{0xd3, 0x4d, 0x34}, 90)
	if err := tx.Sign(key.PrivateKey); err != nil {
		t.Fatalf("sign: %v", err)
	}
	payload, err := json.Marshal(tx)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(payload), strings.Repeat("0", 200)) {
		t.Fatalf("the test payload does not carry a long run of digits inside a string")
	}
	if err := node.ProcessNetworkMessage(&p2p.Message{Type: p2p.MsgTypeTx, Payload: payload}); err != nil {
		t.Fatalf("process: %v", err)
	}
	if !livenessResident(t, node, tx) {
		t.Fatalf("a transaction whose data field holds a long run of digit characters was refused")
	}
}

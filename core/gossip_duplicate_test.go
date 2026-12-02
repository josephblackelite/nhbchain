package core

import (
	"encoding/json"
	"errors"
	"testing"

	"nhbchain/core/types"
	"nhbchain/p2p"
)

// PL-EXT-141: an exact duplicate of a transaction that is already in this node's mempool, arriving by gossip, is not a protocol violation by the peer that
// relayed it. With two validators the same signed transaction can reach both by the public route before either gossip arrives, and the gossip of the one is
// then an exact duplicate at the other; it used to be refused as an invalid transaction, wrapped as an invalid payload and punished by ending the link to the only
// other validator. The RPC path still reports a duplicate, the replace-by-fee rule is unchanged, and every other invalid transaction still is a violation.

func gossipTx(t *testing.T, node *Node, tx *types.Transaction) error {
	t.Helper()
	payload, err := json.Marshal(tx)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return node.ProcessNetworkMessage(&p2p.Message{Type: p2p.MsgTypeTx, Payload: payload})
}

func mempoolLen(node *Node) int {
	node.mempoolMu.Lock()
	defer node.mempoolMu.Unlock()
	return len(node.mempool)
}

func TestDuplicateGossipedTransactionDoesNotEndTheLinkToThePeer(t *testing.T) {
	node := newTestNode(t)
	node.SetTransactionSimulationEnabled(false)
	key := livenessKey(t)
	livenessFund(t, node, key.PubKey().Address().Bytes(), 1_000_000_000_000, 0)

	tx := signedTransferWithData(t, key, 0, 1, 0)
	if err := gossipTx(t, node, tx); err != nil {
		t.Fatalf("the first gossip of a valid transaction must be admitted, got %v", err)
	}
	if !livenessResident(t, node, tx) || mempoolLen(node) != 1 {
		t.Fatalf("the first gossip was not admitted exactly once (mempool %d)", mempoolLen(node))
	}

	err := gossipTx(t, node, tx)
	if p2p.IsInvalidPayload(err) {
		t.Fatalf("an exact duplicate was reported as an invalid payload (the relaying peer would be punished and its link ended): %v", err)
	}
	if err != nil {
		t.Fatalf("an exact duplicate must be dropped quietly, got %v", err)
	}
	if mempoolLen(node) != 1 {
		t.Fatalf("the duplicate changed the mempool: %d transactions", mempoolLen(node))
	}
}

func TestDuplicateStillRefusedOnTheRPCPath(t *testing.T) {
	node := newTestNode(t)
	node.SetTransactionSimulationEnabled(false)
	key := livenessKey(t)
	livenessFund(t, node, key.PubKey().Address().Bytes(), 1_000_000_000_000, 0)

	tx := signedTransferWithData(t, key, 0, 1, 0)
	if err := node.AddTransaction(tx); err != nil {
		t.Fatalf("add: %v", err)
	}
	err := node.AddTransaction(tx)
	if !errors.Is(err, ErrInvalidTransaction) {
		t.Fatalf("a caller who sends the same transaction twice must still be told it is invalid, got %v", err)
	}
	if mempoolLen(node) != 1 {
		t.Fatalf("mempool %d", mempoolLen(node))
	}
}

func TestADifferentTransactionWithTheSameNonceAndNoHigherFeeIsStillAViolation(t *testing.T) {
	node := newTestNode(t)
	node.SetTransactionSimulationEnabled(false)
	key := livenessKey(t)
	livenessFund(t, node, key.PubKey().Address().Bytes(), 1_000_000_000_000, 0)

	first := signedTransferWithData(t, key, 0, 1, 0)
	if err := gossipTx(t, node, first); err != nil {
		t.Fatalf("first: %v", err)
	}
	// Same sender and nonce, same fee, different bytes: not a duplicate, and not a better offer.
	other := signedTransferWithData(t, key, 0, 1, 8)
	err := gossipTx(t, node, other)
	if !p2p.IsInvalidPayload(err) {
		t.Fatalf("a different transaction with the same nonce and no higher fee must still be an invalid payload, got %v", err)
	}
	if !livenessResident(t, node, first) || livenessResident(t, node, other) {
		t.Fatalf("the original must stay and the other must not be admitted")
	}
}

func TestReplaceByFeeStillWorksOnTheGossipPath(t *testing.T) {
	node := newTestNode(t)
	node.SetTransactionSimulationEnabled(false)
	key := livenessKey(t)
	livenessFund(t, node, key.PubKey().Address().Bytes(), 1_000_000_000_000, 0)

	first := signedTransferWithData(t, key, 0, 1, 0)
	if err := gossipTx(t, node, first); err != nil {
		t.Fatalf("first: %v", err)
	}
	better := signedTransferWithData(t, key, 0, 2, 0)
	if err := gossipTx(t, node, better); err != nil {
		t.Fatalf("a higher fee for the same nonce must replace the first, got %v", err)
	}
	if livenessResident(t, node, first) || !livenessResident(t, node, better) || mempoolLen(node) != 1 {
		t.Fatalf("the replacement did not happen (mempool %d)", mempoolLen(node))
	}
}

package core

import (
	"bytes"
	"errors"
	"math/big"
	"strings"
	"testing"

	"nhbchain/core/types"
	"nhbchain/crypto"
	"nhbchain/p2p"
)

// PL-EXT-85 (1): with the admission simulation on, the mempool's own replace-by-fee rule ran AFTER the simulation,
// so a transaction the node already held, sent again, cost a state copy and an execution under the exclusive state
// lock each time, and so did a different transaction with the same sender and nonce and no higher fee. The
// duplicate costs the sending peer nothing (PL-EXT-141: it is dropped quietly). The same rule now runs first.
// The simulation counter (admissionSimulations) is the measure: each simulation is one state copy.

// transferTo signs a plain transfer to a real recipient (the simulation refuses the zero address).
func transferTo(t testing.TB, key *crypto.PrivateKey, nonce uint64, gasPrice int64, value int64) *types.Transaction {
	t.Helper()
	tx := &types.Transaction{
		ChainID:  types.NHBChainID(),
		Type:     types.TxTypeTransfer,
		Nonce:    nonce,
		To:       bytes.Repeat([]byte{0x11}, 20),
		Value:    big.NewInt(value),
		GasLimit: 21_000,
		GasPrice: big.NewInt(gasPrice),
	}
	if err := tx.Sign(key.PrivateKey); err != nil {
		t.Fatalf("sign transaction: %v", err)
	}
	return tx
}

// simulatingNode is a node with the admission simulation ON (the way a validator runs) and one funded sender.
func simulatingNode(t *testing.T) (*Node, *crypto.PrivateKey) {
	t.Helper()
	node := newTestNode(t)
	node.SetTransactionSimulationEnabled(true)
	key := livenessKey(t)
	livenessFund(t, node, key.PubKey().Address().Bytes(), 1_000_000_000_000, 0)
	return node, key
}

func TestDuplicateOfAHeldTransactionIsNotSimulated(t *testing.T) {
	node, key := simulatingNode(t)
	tx := transferTo(t, key, 0, 10, 1)
	if err := node.AddTransaction(tx); err != nil {
		t.Fatalf("admit: %v", err)
	}
	if got := simulationsRun(node); got != 1 {
		t.Fatalf("the first admission must be simulated once, ran %d", got)
	}

	const repeats = 25
	for i := 0; i < repeats; i++ {
		if err := gossipTx(t, node, tx); err != nil {
			t.Fatalf("repeat %d: an exact duplicate must still be dropped quietly, got %v", i, err)
		}
	}
	if got := simulationsRun(node); got != 1 {
		t.Fatalf("%d repeats of a held transaction ran %d more state copies; the mempool refuses them before the state is copied", repeats, got-1)
	}
	err := node.AddTransaction(tx)
	if !errors.Is(err, ErrInvalidTransaction) || !errors.Is(err, errDuplicateTransaction) {
		t.Fatalf("a caller who sends a held transaction again must still be told it is a duplicate, got %v", err)
	}
	if got := simulationsRun(node); got != 1 {
		t.Fatalf("the refused repeat ran %d more state copies", got-1)
	}
	if mempoolLen(node) != 1 || !livenessResident(t, node, tx) {
		t.Fatalf("the held transaction must stay alone in the mempool (%d held)", mempoolLen(node))
	}
}

func TestAnEqualOrLowerFeeForAHeldNonceIsNotSimulated(t *testing.T) {
	node, key := simulatingNode(t)
	held := transferTo(t, key, 0, 10, 1)
	if err := node.AddTransaction(held); err != nil {
		t.Fatalf("admit: %v", err)
	}
	cases := []struct {
		name  string
		price int64
		value int64
	}{
		{"the same fee, a different transaction", 10, 2},
		{"a lower fee", 3, 1},
	}
	for _, c := range cases {
		other := transferTo(t, key, 0, c.price, c.value)
		err := node.AddTransaction(other)
		if !errors.Is(err, ErrInvalidTransaction) || errors.Is(err, errDuplicateTransaction) || err == nil || !strings.Contains(err.Error(), "fee is not higher") {
			t.Fatalf("%s: expected the 'fee is not higher' refusal, got %v", c.name, err)
		}
		// Not a duplicate, so it is still a violation for a peer that sends it (PL-EXT-141 keeps that).
		if gerr := gossipTx(t, node, other); !p2p.IsInvalidPayload(gerr) {
			t.Fatalf("%s: by gossip it must still be an invalid payload, got %v", c.name, gerr)
		}
	}
	if got := simulationsRun(node); got != 1 {
		t.Fatalf("refusing %d transactions that cannot replace the held one ran %d more state copies", 2*len(cases), got-1)
	}
	if !livenessResident(t, node, held) || mempoolLen(node) != 1 {
		t.Fatalf("the held transaction must stay (%d held)", mempoolLen(node))
	}
}

func TestAHigherFeeForAHeldNonceIsStillSimulatedAndReplaces(t *testing.T) {
	node, key := simulatingNode(t)
	held := transferTo(t, key, 0, 10, 1)
	if err := node.AddTransaction(held); err != nil {
		t.Fatalf("admit: %v", err)
	}
	better := transferTo(t, key, 0, 11, 1)
	if err := node.AddTransaction(better); err != nil {
		t.Fatalf("a higher fee for the same nonce must replace the held transaction, got %v", err)
	}
	if got := simulationsRun(node); got != 2 {
		t.Fatalf("a replacement is judged by the simulation like any admission: expected 2 simulations in all, ran %d", got)
	}
	if livenessResident(t, node, held) || !livenessResident(t, node, better) || mempoolLen(node) != 1 {
		t.Fatalf("the replacement did not happen (%d held)", mempoolLen(node))
	}
}

// What the early rule leaves to the simulation is still judged by it: a higher fee does not get a transaction
// admitted that could not execute.
func TestAHigherFeeReplacementThatCannotExecuteIsStillRefusedBySimulation(t *testing.T) {
	node, key := simulatingNode(t)
	held := transferTo(t, key, 0, 10, 1)
	if err := node.AddTransaction(held); err != nil {
		t.Fatalf("admit: %v", err)
	}
	bad := transferTo(t, key, 0, 11, 1)
	bad.To = make([]byte, 20) // the zero address: the simulation refuses it, an account read does not
	if err := bad.Sign(key.PrivateKey); err != nil {
		t.Fatalf("sign: %v", err)
	}
	err := node.AddTransaction(bad)
	if !errors.Is(err, ErrInvalidTransaction) {
		t.Fatalf("a replacement that cannot execute must be refused, got %v", err)
	}
	if got := simulationsRun(node); got != 2 {
		t.Fatalf("the replacement should have been simulated (and refused there): ran %d simulations in all", got)
	}
	if !livenessResident(t, node, held) || livenessResident(t, node, bad) {
		t.Fatalf("the held transaction must stay and the refused one must not be admitted")
	}
}

// The same nonce from another sender is not a conflict.
func TestTheSameNonceFromAnotherSenderIsNotAConflict(t *testing.T) {
	node, first := simulatingNode(t)
	second := livenessKey(t)
	livenessFund(t, node, second.PubKey().Address().Bytes(), 1_000_000_000_000, 0)
	a := transferTo(t, first, 0, 10, 1)
	b := transferTo(t, second, 0, 10, 1)
	if err := node.AddTransaction(a); err != nil {
		t.Fatalf("admit first: %v", err)
	}
	if err := node.AddTransaction(b); err != nil {
		t.Fatalf("a transaction with the same nonce and fee from another sender must be admitted, got %v", err)
	}
	if got := simulationsRun(node); got != 2 {
		t.Fatalf("both must be simulated, ran %d", got)
	}
	if mempoolLen(node) != 2 {
		t.Fatalf("expected both held, found %d", mempoolLen(node))
	}
}

// The answers do not depend on which rule sees the transaction first: with the simulation off the mempool's rule is
// the only one, with it on the early rule answers before the simulation. Same sequence, same answers.
func TestConflictAnswersAreTheSameWithAndWithoutSimulation(t *testing.T) {
	classify := func(err error) string {
		switch {
		case err == nil:
			return "admitted"
		case errors.Is(err, errDuplicateTransaction):
			return "duplicate"
		case strings.Contains(err.Error(), "fee is not higher"):
			return "fee-not-higher"
		default:
			return "other: " + err.Error()
		}
	}
	run := func(simulate bool) []string {
		node := newTestNode(t)
		node.SetTransactionSimulationEnabled(simulate)
		key := livenessKey(t)
		livenessFund(t, node, key.PubKey().Address().Bytes(), 1_000_000_000_000, 0)
		held := transferTo(t, key, 0, 10, 1)
		steps := []*types.Transaction{
			held,                         // admitted
			held,                         // an exact duplicate
			transferTo(t, key, 0, 10, 2), // the same fee, another transaction
			transferTo(t, key, 0, 4, 1),  // a lower fee
			transferTo(t, key, 0, 12, 1), // a higher fee: replaces
			held,                         // the replaced one, again: now a lower fee than the held one
		}
		var out []string
		for _, tx := range steps {
			out = append(out, classify(node.AddTransaction(tx)))
		}
		return out
	}
	on, off := run(true), run(false)
	want := []string{"admitted", "duplicate", "fee-not-higher", "fee-not-higher", "admitted", "fee-not-higher"}
	for i := range want {
		if on[i] != want[i] || off[i] != want[i] {
			t.Fatalf("step %d: simulation on %q, off %q, expected %q (all on %v, all off %v)", i, on[i], off[i], want[i], on, off)
		}
	}
}

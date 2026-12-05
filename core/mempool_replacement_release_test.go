package core

import (
	"bytes"
	"math/big"
	"testing"
	"time"

	nhbstate "nhbchain/core/state"
	"nhbchain/core/types"
	"nhbchain/crypto"
)

// PL-EXT-85 (3), from a bug-bounty report: a replacement for a transaction
// already in the mempool (same sender and nonce, a higher fee) swapped the
// transaction in place and tracked the new key, but never released the replaced
// key from the two maps the node keeps per transaction key: pendingNonces and
// posArrival. A key is released when its transaction is committed, dropped or
// evicted, and a replaced transaction is none of those, so one entry stayed for
// every replacement for as long as the process ran.

func signedPOSTransfer(t testing.TB, key *crypto.PrivateKey, nonce uint64, gasPrice int64) *types.Transaction {
	t.Helper()
	tx := &types.Transaction{
		ChainID:      types.NHBChainID(),
		Type:         types.TxTypeTransfer,
		Nonce:        nonce,
		To:           make([]byte, 20),
		Value:        big.NewInt(1),
		GasLimit:     21_000,
		GasPrice:     big.NewInt(gasPrice),
		IntentRef:    bytes.Repeat([]byte{0x77}, 8),
		IntentExpiry: uint64(time.Now().Add(time.Hour).Unix()),
	}
	if err := tx.Sign(key.PrivateKey); err != nil {
		t.Fatalf("sign transaction: %v", err)
	}
	return tx
}

type mempoolBookkeeping struct {
	resident, pending, arrivals, senderNonces int
}

func readMempoolBookkeeping(node *Node) mempoolBookkeeping {
	node.mempoolMu.Lock()
	defer node.mempoolMu.Unlock()
	nonces := 0
	for _, table := range node.senderNonces {
		nonces += len(table)
	}
	return mempoolBookkeeping{
		resident:     len(node.mempool),
		pending:      len(node.pendingNonces),
		arrivals:     len(node.posArrival),
		senderNonces: nonces,
	}
}

// fundAtNonce funds addr and sets its account nonce: the mempool records a
// sender's nonce only above zero, so the nonce records need an account that has
// already sent something.
func fundAtNonce(t testing.TB, node *Node, addr []byte, nonce uint64) {
	t.Helper()
	err := node.WithState(func(m *nhbstate.Manager) error {
		return m.PutAccount(addr, &types.Account{
			BalanceNHB:  big.NewInt(1_000_000_000_000),
			BalanceZNHB: big.NewInt(0),
			Stake:       big.NewInt(0),
			Nonce:       nonce,
		})
	})
	if err != nil {
		t.Fatalf("fund account: %v", err)
	}
}

func TestReplacingATransactionReleasesItsPendingNonceRecord(t *testing.T) {
	node := newTestNode(t)
	node.SetTransactionSimulationEnabled(false)
	key := livenessKey(t)
	fundAtNonce(t, node, key.PubKey().Address().Bytes(), 5)

	const replacements = 40
	var last *types.Transaction
	for price := int64(1); price <= replacements; price++ {
		last = signedTransferWithData(t, key, 5, price, 0)
		if err := node.AddTransaction(last); err != nil {
			t.Fatalf("add at price %d: %v", price, err)
		}
	}
	got := readMempoolBookkeeping(node)
	if got.resident != 1 {
		t.Fatalf("expected the last replacement alone in the mempool, found %d transactions", got.resident)
	}
	if got.pending != 1 {
		t.Fatalf("after %d replacements of one nonce the node tracks %d keys; only the resident transaction's key should remain", replacements, got.pending)
	}

	// What the record is for stays true: the nonce is remembered while the
	// replacement is pending, and forgotten when it leaves.
	if got.senderNonces != 1 {
		t.Fatalf("the sender's nonce must stay recorded while its replacement is pending, found %d records", got.senderNonces)
	}
	node.markTransactionsCommitted([]*types.Transaction{last})
	got = readMempoolBookkeeping(node)
	if got.resident != 0 || got.pending != 0 || got.senderNonces != 0 {
		t.Fatalf("after the replacement is committed nothing should be tracked: %+v", got)
	}
}

// A replaced transaction that is committed anyway (a block from another validator
// carried it before the replacement arrived) must leave nothing behind either.
func TestReplacedTransactionCommittedElsewhereLeavesNothingTracked(t *testing.T) {
	node := newTestNode(t)
	node.SetTransactionSimulationEnabled(false)
	key := livenessKey(t)
	fundAtNonce(t, node, key.PubKey().Address().Bytes(), 5)

	original := signedTransferWithData(t, key, 5, 1, 0)
	replacement := signedTransferWithData(t, key, 5, 2, 0)
	if err := node.AddTransaction(original); err != nil {
		t.Fatalf("add original: %v", err)
	}
	if err := node.AddTransaction(replacement); err != nil {
		t.Fatalf("add replacement: %v", err)
	}
	node.markTransactionsCommitted([]*types.Transaction{original})
	node.dropTransactionsFromMempool([]*types.Transaction{replacement})
	got := readMempoolBookkeeping(node)
	if got.resident != 0 || got.pending != 0 || got.arrivals != 0 || got.senderNonces != 0 {
		t.Fatalf("nothing should be tracked once both are gone: %+v", got)
	}
}

func TestReplacingAPOSTransactionReleasesItsArrivalRecord(t *testing.T) {
	node := newTestNode(t)
	node.SetTransactionSimulationEnabled(false)

	// A sender's next nonce is the only one the mempool admits, so ten senders.
	const senders = 10
	keys := make([]*crypto.PrivateKey, senders)
	for i := range keys {
		keys[i] = livenessKey(t)
		livenessFund(t, node, keys[i].PubKey().Address().Bytes(), 1_000_000_000_000, 0)
		if err := node.AddTransaction(signedPOSTransfer(t, keys[i], 0, 1)); err != nil {
			t.Fatalf("add for sender %d: %v", i, err)
		}
	}
	before := readMempoolBookkeeping(node)
	if before.arrivals != senders {
		t.Fatalf("each point-of-sale transaction should have an arrival record, found %d", before.arrivals)
	}
	var latest []*types.Transaction
	for i := range keys {
		tx := signedPOSTransfer(t, keys[i], 0, 2)
		if err := node.AddTransaction(tx); err != nil {
			t.Fatalf("replace for sender %d: %v", i, err)
		}
		latest = append(latest, tx)
	}
	got := readMempoolBookkeeping(node)
	if got.resident != senders {
		t.Fatalf("expected %d resident transactions, found %d", senders, got.resident)
	}
	if got.pending != senders {
		t.Fatalf("the node tracks %d keys for %d resident transactions", got.pending, senders)
	}
	if got.arrivals != 0 {
		t.Fatalf("the %d replaced transactions left %d arrival records behind (the replacements are not registered, as before)", senders, got.arrivals)
	}
	node.markTransactionsCommitted(latest)
	got = readMempoolBookkeeping(node)
	if got.resident != 0 || got.pending != 0 || got.arrivals != 0 || got.senderNonces != 0 {
		t.Fatalf("nothing should be tracked once every transaction is committed: %+v", got)
	}
}

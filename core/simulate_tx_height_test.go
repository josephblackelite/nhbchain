package core

import (
	"math/big"
	"testing"

	"google.golang.org/protobuf/proto"

	"nhbchain/consensus/codec"
	"nhbchain/core/events"
	nhbstate "nhbchain/core/state"
	"nhbchain/core/types"
	"nhbchain/crypto"
)

// PL-EXT-156 (from a bug-bounty report): Node.SimulateTx, which backs the node's simulate call and the
// receipt and fee quotes of the consensus query service, began its block at the tip's height. The block
// builder, the admission check and the quote all use the height of the NEXT block, the one a transaction
// would really land in, so a simulation made when the tip is one below the height of a rule applied the
// rules of the block before. These tests drive a real buyZNHB through the real simulation, then through a real block.

// simulatedBuyCost returns the NHB the simulated buyZNHB reports it charges.
func simulatedBuyCost(t *testing.T, node *Node, txBytes []byte) *big.Int {
	t.Helper()
	result, err := node.SimulateTx(txBytes)
	if err != nil {
		t.Fatalf("simulate tx: %v", err)
	}
	for _, evt := range result.Events {
		if evt.Type != events.TypeBuyZNHBRecorded {
			continue
		}
		cost, ok := new(big.Int).SetString(evt.Attributes["nhbAmount"], 10)
		if !ok {
			t.Fatalf("the simulated purchase event carries an unreadable cost %q", evt.Attributes["nhbAmount"])
		}
		return cost
	}
	t.Fatalf("the simulation returned no purchase event: %+v", result.Events)
	return nil
}

func TestSimulateTxChargesWhatTheNextBlockCharges(t *testing.T) {
	node := newZNHBRPCTestNode(t)

	buyerKey, err := crypto.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("generate buyer key: %v", err)
	}
	buyerAddr := buyerKey.PubKey().Address().Bytes()
	funding := new(big.Int).Mul(big.NewInt(1_000_000), curveWeiPerToken())
	if err := node.WithState(func(m *nhbstate.Manager) error {
		return m.PutAccount(buyerAddr, &types.Account{BalanceNHB: funding, BalanceZNHB: big.NewInt(0), Stake: big.NewInt(0)})
	}); err != nil {
		t.Fatalf("seed buyer: %v", err)
	}

	amount := new(big.Int).Mul(big.NewInt(1_000), curveWeiPerToken())
	base := baseCostTimes(t, 1, big.NewInt(0), amount)
	scaled := baseCostTimes(t, 10, big.NewInt(0), amount)
	if base.Cmp(scaled) == 0 {
		t.Fatalf("the test needs the scaled and the base cost to differ: both %s", base)
	}
	tx := buyZNHBTx(t, 0, amount, new(big.Int).Mul(scaled, big.NewInt(2)))
	if err := tx.Sign(buyerKey.PrivateKey); err != nil {
		t.Fatalf("sign transaction: %v", err)
	}
	protoTx, err := codec.TransactionToProto(tx)
	if err != nil {
		t.Fatalf("convert tx to proto: %v", err)
	}
	txBytes, err := proto.Marshal(protoTx)
	if err != nil {
		t.Fatalf("marshal proto tx: %v", err)
	}

	next := node.nextBlockHeight()

	// The scale starts with the next block: that is the price the transaction will be charged, so that is what a simulation must report.
	node.SetValidatorRules(ValidatorRules{ZNHBCurveScaleActivationHeight: next, ZNHBCurveScaleFactor: 10})
	if got := simulatedBuyCost(t, node, txBytes); got.Cmp(scaled) != 0 {
		t.Fatalf("the scale starts at the next block (%d): the simulation reported a cost of %s, want the scaled %s (the unscaled cost is %s)", next, got, scaled, base)
	}

	// One block further away the base curve still applies, in the simulation and in the block.
	node.SetValidatorRules(ValidatorRules{ZNHBCurveScaleActivationHeight: next + 1, ZNHBCurveScaleFactor: 10})
	if got := simulatedBuyCost(t, node, txBytes); got.Cmp(base) != 0 {
		t.Fatalf("the scale starts one block after the next (%d): the simulation reported a cost of %s, want the base %s", next+1, got, base)
	}

	// The simulation agrees with the block: put the transaction in the next block while the scale starts there and read what the buyer paid.
	node.SetValidatorRules(ValidatorRules{ZNHBCurveScaleActivationHeight: next, ZNHBCurveScaleFactor: 10})
	simulated := simulatedBuyCost(t, node, txBytes)
	block, err := node.CreateBlock([]*types.Transaction{tx})
	if err != nil {
		t.Fatalf("create block: %v", err)
	}
	if err := node.CommitBlock(block); err != nil {
		t.Fatalf("commit block: %v", err)
	}
	var buyerPost *big.Int
	if err := node.WithState(func(m *nhbstate.Manager) error {
		account, err := m.GetAccount(buyerAddr)
		if err != nil {
			return err
		}
		buyerPost = account.BalanceNHB
		return nil
	}); err != nil {
		t.Fatalf("read buyer balance: %v", err)
	}
	paid := new(big.Int).Sub(funding, buyerPost)
	// The buyer also paid the transaction's fee; the cost the block charged is the purchase event's amount.
	if paid.Cmp(simulated) < 0 {
		t.Fatalf("the buyer paid %s in all, less than the %s the simulation said the purchase costs", paid, simulated)
	}
	if over := new(big.Int).Sub(paid, simulated); over.Cmp(big.NewInt(1_000_000)) > 0 {
		t.Fatalf("the buyer paid %s, which is %s more than the simulated purchase of %s: the block did not charge what the simulation said", paid, over, simulated)
	}
}

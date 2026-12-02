package core

import (
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

// The eighth outside review, item 19: a bridge read says which committed block it looked at, and what it shows must be that
// block's committed state, not whatever the node's working state holds on top of it; and the rules in the answer are those of
// the NEXT block, which the answer now says (effectiveHeight).

// A write that no block carries (the node's own state writes, the migration of a legacy-format account that a read causes)
// must not show in a bridge read: the answer is block H's committed state.
// setEscrowBalance writes a ZNHB balance for the bridge escrow into the node's WORKING state, as a write of the node's own that
// no block carries would.
func setEscrowBalance(t *testing.T, node *Node, amount int64) {
	t.Helper()
	node.stateMu.Lock()
	defer node.stateMu.Unlock()
	acc, err := node.state.getAccount(bridgeEscrowAddress())
	if err != nil {
		t.Fatalf("escrow account: %v", err)
	}
	acc.BalanceZNHB = big.NewInt(amount)
	if err := node.state.setAccount(bridgeEscrowAddress(), acc); err != nil {
		t.Fatalf("write the escrow balance: %v", err)
	}
}

// A read that cannot put its copy back to the committed root fails, and says which block it was after: it never answers from
// the working state it could not correct.
func TestABridgeReadThatCannotReachTheCommittedStateFailsInsteadOfAnswering(t *testing.T) {
	node := newTestNode(t)
	commitEmptyBlock(t, node)
	setEscrowBalance(t, node, 5) // a pending write, so that the copy differs from the head's root and must be reset
	previous := resetReadCopyToRoot
	resetReadCopyToRoot = func(*StateProcessor, common.Hash) error { return errors.New("trie nodes missing") }
	defer func() { resetReadCopyToRoot = previous }()

	view, _, err := node.BridgeStatusAt()
	if err == nil || view != nil || !strings.Contains(err.Error(), "committed state of block") || !strings.Contains(err.Error(), "trie nodes missing") {
		t.Fatalf("a read that could not reach the committed state answered %+v, error %v", view, err)
	}
	// With nothing pending there is nothing to reset, so the same failing reset is never called and the read answers.
	node2 := newTestNode(t)
	commitEmptyBlock(t, node2)
	if _, _, err := node2.BridgeStatusAt(); err != nil {
		t.Fatalf("a read with nothing pending needs no reset: %v", err)
	}
}

func TestABridgeReadShowsTheCommittedStateNotTheNodesPendingWrites(t *testing.T) {
	node := newTestNode(t)
	escrow := bridgeEscrowAddress()
	setEscrow := func(amount int64) { setEscrowBalance(t, node, amount) }

	// The committed state holds a balance of 111 in the escrow: it was in the node's working state when the next block was built,
	// so that block carries it. (A state that is empty would let a read that went back to the wrong root pass.)
	setEscrow(111)
	commitEmptyBlock(t, node)
	before, pointBefore, err := node.BridgeStatusAt()
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if before.EscrowBalanceWei.Cmp(big.NewInt(111)) != 0 {
		t.Fatalf("the committed escrow balance reads %s, want 111", before.EscrowBalanceWei)
	}

	// A write into the node's working state that is in no block.
	setEscrow(424242)

	after, pointAfter, err := node.BridgeStatusAt()
	if err != nil {
		t.Fatalf("status after the pending write: %v", err)
	}
	if pointAfter != pointBefore {
		t.Fatalf("no block was committed but the point moved: %+v then %+v", pointBefore, pointAfter)
	}
	if after.EscrowBalanceWei.Cmp(before.EscrowBalanceWei) != 0 {
		t.Fatalf("the answer shows the escrow at %s, the committed state of block %d has it at %s: a pending write of the node leaked into the read",
			after.EscrowBalanceWei, pointAfter.Height, before.EscrowBalanceWei)
	}

	// The read works on its own copy: the node's working state still holds the write.
	node.stateMu.RLock()
	still, err := node.state.getAccount(escrow)
	node.stateMu.RUnlock()
	if err != nil || still.BalanceZNHB.Cmp(big.NewInt(424242)) != 0 {
		t.Fatalf("the read changed the node's own state: %v %v", still, err)
	}

	// The other reads take the same path.
	if _, _, err := node.BridgeLockAt(1); err != nil {
		t.Fatalf("lock read: %v", err)
	}
	if _, _, _, err := node.BridgeLocksAfterAt(0, 10); err != nil {
		t.Fatalf("locks read: %v", err)
	}
	if _, _, err := node.BridgeReleaseAt([]byte{1, 2, 3}); err != nil {
		t.Fatalf("release read: %v", err)
	}
}

// A node with no chain yet names no block, and its rules are those of height 1.
func TestABridgeReadOfANodeWithNoChainNamesNoBlock(t *testing.T) {
	node := newTestNode(t)
	node.chain = nil
	_, point, err := node.BridgeStatusAt()
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if point.Height != 0 || point.BlockHash != "" || point.EffectiveHeight != 1 {
		t.Fatalf("a node with no chain reads at %+v, want no block and rules of height 1", point)
	}
}

// The answer names the height its rules were evaluated at: the block after the one the state came from.
func TestABridgeReadNamesTheHeightItsRulesWereEvaluatedAt(t *testing.T) {
	node := newTestNode(t)

	_, p0, err := node.BridgeStatusAt()
	if err != nil {
		t.Fatal(err)
	}
	if p0.EffectiveHeight != p0.Height+1 {
		t.Fatalf("on a fresh chain the point is %+v: the rules are those of block %d", p0, p0.Height+1)
	}
	for round := 1; round <= 3; round++ {
		commitEmptyBlock(t, node)
		_, ps, _ := node.BridgeStatusAt()
		_, pl, _ := node.BridgeLockAt(1)
		_, _, pls, _ := node.BridgeLocksAfterAt(0, 10)
		_, pr, _ := node.BridgeReleaseAt([]byte{1})
		for name, p := range map[string]BridgeReadPoint{"status": ps, "lock": pl, "locks": pls, "release": pr} {
			if p.EffectiveHeight != p.Height+1 {
				t.Errorf("round %d: %s says its rules are those of block %d, the state is block %d's", round, name, p.EffectiveHeight, p.Height)
			}
		}
	}

	// A rule that starts at the next block is already in force in the answer, and the answer says which block that is.
	_, head, _ := node.BridgeStatusAt()
	node.SetBridgeAndAmm(
		BridgeSettings{ActivationHeight: head.Height + 1, Params: []BridgeParams{testBridgeParams(head.Height + 1)}, MaxLockWei: big.NewInt(77)},
		AmmSettings{},
	)
	on, point, err := node.BridgeStatusAt()
	if err != nil {
		t.Fatal(err)
	}
	if !on.Active || on.ActivationHeight != point.EffectiveHeight {
		t.Fatalf("a bridge that activates at block %d reads active %v from the state of block %d (effective height %d)", on.ActivationHeight, on.Active, point.Height, point.EffectiveHeight)
	}
}

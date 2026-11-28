package core

import (
	"encoding/hex"
	"strings"
	"testing"
)

// ledger PL-BC-R6-08 and the seventh outside review (RPC provenance, mixed-height reads): a bridge read says which
// committed block it looked at, so a client that makes several reads, or asks several nodes, can see that two answers
// belong to one block or to two.

func headOf(t *testing.T, node *Node) (uint64, string) {
	t.Helper()
	head := node.chain.CurrentHeader()
	if head == nil {
		return 0, ""
	}
	hash, err := head.Hash()
	if err != nil {
		t.Fatalf("head hash: %v", err)
	}
	return head.Height, "0x" + hex.EncodeToString(hash)
}

func TestEveryBridgeReadNamesTheBlockItLookedAt(t *testing.T) {
	node := newTestNode(t)

	// Before any block above the genesis the read point is the genesis block's.
	_, p0, err := node.BridgeStatusAt()
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	h0, hash0 := headOf(t, node)
	if p0.Height != h0 || p0.BlockHash != hash0 {
		t.Fatalf("a read of a fresh chain names block %d %q, the chain head is %d %q", p0.Height, p0.BlockHash, h0, hash0)
	}

	for round := 1; round <= 3; round++ {
		commitEmptyBlock(t, node)
		wantHeight, wantHash := headOf(t, node)
		if wantHeight != uint64(round) || !strings.HasPrefix(wantHash, "0x") || len(wantHash) != 66 {
			t.Fatalf("round %d: the head is %d %q", round, wantHeight, wantHash)
		}
		_, ps, err := node.BridgeStatusAt()
		if err != nil {
			t.Fatalf("round %d: status: %v", round, err)
		}
		_, pl, err := node.BridgeLockAt(1)
		if err != nil {
			t.Fatalf("round %d: lock: %v", round, err)
		}
		_, _, pls, err := node.BridgeLocksAfterAt(0, 10)
		if err != nil {
			t.Fatalf("round %d: locks: %v", round, err)
		}
		_, pr, err := node.BridgeReleaseAt([]byte{1, 2, 3})
		if err != nil {
			t.Fatalf("round %d: release: %v", round, err)
		}
		for name, p := range map[string]BridgeReadPoint{"status": ps, "lock": pl, "locks": pls, "release": pr} {
			if p.Height != wantHeight || p.BlockHash != wantHash {
				t.Errorf("round %d: %s names block %d %q, the chain head is %d %q", round, name, p.Height, p.BlockHash, wantHeight, wantHash)
			}
		}
	}
}

// The plain reads keep answering what they answered.
func TestThePlainBridgeReadsAreUnchanged(t *testing.T) {
	node := newTestNode(t)
	commitEmptyBlock(t, node)
	plain, err := node.BridgeStatus()
	if err != nil {
		t.Fatal(err)
	}
	withPoint, _, err := node.BridgeStatusAt()
	if err != nil {
		t.Fatal(err)
	}
	if plain.NextLockID != withPoint.NextLockID || plain.Active != withPoint.Active || plain.EscrowAddress != withPoint.EscrowAddress {
		t.Fatalf("the plain status %+v differs from the status with a point %+v", plain, withPoint)
	}
	if lock, err := node.BridgeLock(1); err != nil || lock != nil {
		t.Fatalf("the plain lock read of a chain without locks: %v %v", lock, err)
	}
	if locks, last, err := node.BridgeLocksAfter(0, 5); err != nil || len(locks) != 0 || last != 0 {
		t.Fatalf("the plain list of a chain without locks: %v %d %v", locks, last, err)
	}
}

// The point and the state come from one moment: a block committed between two reads moves the point of the second
// read and not of the first, and a point never names a block newer than the state the answer was read from.
func TestAReadPointMovesOnlyWhenABlockIsCommitted(t *testing.T) {
	node := newTestNode(t)
	commitEmptyBlock(t, node)
	_, a, _ := node.BridgeStatusAt()
	_, b, _ := node.BridgeStatusAt()
	if a != b {
		t.Fatalf("two reads with no block between them name different points: %+v and %+v", a, b)
	}
	commitEmptyBlock(t, node)
	_, c, _ := node.BridgeStatusAt()
	if c.Height != a.Height+1 || c.BlockHash == a.BlockHash {
		t.Fatalf("a read after a new block names %+v, the one before named %+v", c, a)
	}
}

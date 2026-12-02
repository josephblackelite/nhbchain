package core

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// Read-only views of the bridge and the native pool for the RPC server (ledger PL-BC-C, PL-BC-B). Each reads a copy of
// the state at the next block's height, so "swaps open" and "bridge active" are what the next block would see, and none
// of them writes anything or takes part in consensus.

func (n *Node) readProcessor() (*StateProcessor, error) {
	sp, _, err := n.readProcessorPoint()
	return sp, err
}

// BridgeReadPoint says which committed block a bridge read looked at: the height of the newest block whose state the
// answer was read from, and that block's header hash as 0x and 64 hex digits (the genesis block is height 0; both are
// empty only for a node with no chain at all). A client that makes several reads, or asks several nodes, compares the points: two answers belong to one
// block exactly when their points are equal (ledger PL-BC-R6-08, the seventh outside review).
type BridgeReadPoint struct {
	Height    uint64
	BlockHash string
	// EffectiveHeight is the height the rules in the answer were evaluated at: the block after the one the state was read from
	// (the answer is what the NEXT block would see, so a rotation that starts at Height+1, the window index of that block and a
	// release that is due in it are already in force; ledger PL-BC-R6-08, the eighth outside review, item 19). It is Height+1
	// whenever there is a chain, and 1 for a node with none.
	EffectiveHeight uint64
}

// resetReadCopyToRoot puts a read's own copy of the state back to a committed root. It is a variable so that a test can make the
// reset fail.
var resetReadCopyToRoot = func(sp *StateProcessor, root common.Hash) error { return sp.ResetToRoot(root) }

// readProcessorPoint copies the state and names the block the copy belongs to. A block is applied to a copy of the state
// and the node's state is replaced, and the chain's head moved, while the state lock is held (commitBlock), so under the
// same lock the copy and the head are one block's: the point is never newer or older than the state read.
func (n *Node) readProcessorPoint() (*StateProcessor, BridgeReadPoint, error) {
	var point BridgeReadPoint
	if n == nil {
		return nil, point, fmt.Errorf("node unavailable")
	}
	n.stateMu.Lock()
	defer n.stateMu.Unlock()
	if n.state == nil || n.state.Trie == nil {
		return nil, point, fmt.Errorf("state unavailable")
	}
	copyOf, err := n.state.Copy()
	if err != nil {
		return nil, point, err
	}
	// With no block yet the read looks at height 1 at the epoch start: a read never needs the machine's clock.
	height, stamp := uint64(1), time.Unix(0, 0).UTC()
	point.EffectiveHeight = 1
	if n.chain != nil {
		if head := n.chain.CurrentHeader(); head != nil {
			hash, err := head.Hash()
			if err != nil {
				return nil, point, fmt.Errorf("hash the head block: %w", err)
			}
			height, stamp = head.Height+1, time.Unix(head.Timestamp, 0).UTC()
			point = BridgeReadPoint{Height: head.Height, BlockHash: "0x" + hex.EncodeToString(hash), EffectiveHeight: head.Height + 1}
			// The node's working state can hold writes that no block carries (the node's own state writes, and the migration of a
			// legacy-format account that a read causes); the node clears them only when it validates or commits another block. The
			// answer is the committed state of the block the point names, so a copy that differs from the head's declared root is
			// put back to that root: the copy is this call's own, the node's state is untouched (ledger PL-BC-R6-08, the eighth
			// outside review, item 19).
			if len(head.StateRoot) > 0 {
				if root := common.BytesToHash(head.StateRoot); copyOf.PendingRoot() != root {
					if err := resetReadCopyToRoot(copyOf, root); err != nil {
						return nil, point, fmt.Errorf("read the committed state of block %d: %w", head.Height, err)
					}
				}
			}
		}
	}
	copyOf.BeginBlock(height, stamp)
	return copyOf, point, nil
}

// BridgeStatus reports the bridge's totals and escrow balance.
func (n *Node) BridgeStatus() (*BridgeStatusView, error) {
	view, _, err := n.BridgeStatusAt()
	return view, err
}

// BridgeStatusAt is BridgeStatus together with the block it was read at.
func (n *Node) BridgeStatusAt() (*BridgeStatusView, BridgeReadPoint, error) {
	sp, point, err := n.readProcessorPoint()
	if err != nil {
		return nil, point, err
	}
	view, err := sp.BridgeStatus()
	if err != nil {
		return nil, point, err
	}
	view.Active = sp.bridgeActive()
	return view, point, nil
}

// AmmPool reports the pool's reserves, shares and settings.
func (n *Node) AmmPool() (*AmmPoolView, error) {
	sp, err := n.readProcessor()
	if err != nil {
		return nil, err
	}
	view, err := sp.AmmPool()
	if err != nil {
		return nil, err
	}
	view.Active = sp.ammActive()
	return view, nil
}

// AmmQuote reports what a swap of amountIn would pay out now.
func (n *Node) AmmQuote(dir uint8, amountIn *big.Int) (*big.Int, error) {
	sp, err := n.readProcessor()
	if err != nil {
		return nil, err
	}
	return sp.AmmQuote(dir, amountIn)
}

// AmmTrades (the newest swaps first, each with its block's time) is in market_data.go.

package core

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"time"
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
}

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
	if n.chain != nil {
		if head := n.chain.CurrentHeader(); head != nil {
			hash, err := head.Hash()
			if err != nil {
				return nil, point, fmt.Errorf("hash the head block: %w", err)
			}
			height, stamp = head.Height+1, time.Unix(head.Timestamp, 0).UTC()
			point = BridgeReadPoint{Height: head.Height, BlockHash: "0x" + hex.EncodeToString(hash)}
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

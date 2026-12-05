package core

import (
	"errors"
	"fmt"

	"nhbchain/consensus/bft"
	"nhbchain/p2p"
)

// bftPeerError is how a refusal by the BFT engine reaches the peer-to-peer layer (ledger PL-EXT-142). A message that no honest
// validator can have sent (the engine marks those with bft.ErrInvalidMessage: no body, no signature, a proposer that is not the
// block's author, a malformed signature, and since PL-EXT-159 a round below zero or above the hard cap, a vote hash longer than a
// header's, a vote of a type other than prevote and precommit, a vote signed with a scheme other than secp256k1) is reported as
// an invalid payload, so the relaying peer is penalised and the message does not count as a valid one. Every other refusal is
// returned as it was: a message from an address this node does not know as a validator yet, a round outside the window (ahead of
// this node's own), a signature that is well formed but names another address (a vote under another binding digest during a
// rolling restart) are things an honest peer can cause, and with two validators no such message may end the link.
func bftPeerError(err error) error {
	if err != nil && errors.Is(err, bft.ErrInvalidMessage) {
		return fmt.Errorf("%w: %w", p2p.ErrInvalidPayload, err)
	}
	return err
}

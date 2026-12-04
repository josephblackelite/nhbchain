package bft

import "errors"

// ErrInvalidMessage marks a refusal of a proposal or a vote that no honest validator on any release of this line can have
// caused: the message is missing its body or its signature, claims a proposer that is not the author of its block, or carries a
// signature whose encoding is malformed (wrong length, not in the canonical low-s form, an unsupported scheme, an
// unrecoverable key). The four checks at the head of HandleVote and the round check at the head of HandleProposal are in the
// same class (ledger PL-EXT-159): a round below zero or above the hard cap (maxRound, which no engine is ever in), a vote hash
// longer than a block header's, a vote that is neither a prevote nor a precommit, a vote signed with a scheme other than
// secp256k1. The peer-to-peer layer treats a peer that relays one as a peer that broke a protocol rule (ledger PL-EXT-142).
//
// It is deliberately narrow. Everything an honest peer can cause stays an ordinary error and is NOT marked: a proposal or
// vote from an address this node does not (yet) know as a validator, a round outside the window (a round ahead of this node's
// own, which is dropped or kept, not the hard cap above), a vote or proposal for another height, a signature that is well
// formed but does not match the address it names (a vote signed under another binding digest during a rolling restart looks
// exactly like that), a block this node cannot validate yet. With two validators every link matters, so none of those may end one.
var ErrInvalidMessage = errors.New("bft: invalid message")

// invalidMessageError keeps the text of the refusal exactly as it was before the mark existed (logs and tests that match its
// words keep working) and answers errors.Is(err, ErrInvalidMessage).
type invalidMessageError struct{ err error }

func (e *invalidMessageError) Error() string { return e.err.Error() }

func (e *invalidMessageError) Unwrap() error { return e.err }

func (e *invalidMessageError) Is(target error) bool { return target == ErrInvalidMessage }

// invalidMessage marks err as an invalid message and returns it with its text unchanged.
func invalidMessage(err error) error {
	if err == nil {
		return nil
	}
	return &invalidMessageError{err: err}
}

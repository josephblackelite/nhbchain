package bft

// A proposal or a vote that no honest validator can have sent is marked as an invalid message, so that the peer-to-peer layer
// penalises the peer that relayed it instead of counting the message as a valid one (ledger PL-EXT-142, reported on 2026-11-29).
// The mark is narrow on purpose: everything an honest peer can cause stays an ordinary error, because with two validators no
// such message may end a link. These tests hold both halves.

import (
	"errors"
	"math/big"
	"strings"
	"testing"

	ethcrypto "github.com/ethereum/go-ethereum/crypto"

	"nhbchain/core/types"
)

func isInvalidMessage(err error) bool { return errors.Is(err, ErrInvalidMessage) }

func TestStructuralRefusalsOfProposalsAndVotesAreMarkedInvalidMessages(t *testing.T) {
	engine, tv := ingressEngine(t)
	block := goodBlock(0, tv.addrs[1], 0x01)

	// A proposal and a vote that are missing their body or their signature.
	signedBad := &Signature{Scheme: SignatureSchemeSecp256k1, Signature: make([]byte, 65)}
	proposalCases := map[string]*SignedProposal{
		"nil proposal":               nil,
		"empty proposal":             {},
		"no body":                    {Proposer: tv.addrs[1], Signature: signedBad},
		"no signature":               {Proposal: &Proposal{Block: block, ValidRound: -1}, Proposer: tv.addrs[1]},
		"no block":                   {Proposal: &Proposal{ValidRound: -1}, Proposer: tv.addrs[1], Signature: signedBad},
		"no block header":            {Proposal: &Proposal{Block: &types.Block{}, ValidRound: -1}, Proposer: tv.addrs[1], Signature: signedBad},
		"proposer is not the author": newSignedProposal(t, tv.keys[1], tv.addrs[1], goodBlock(0, tv.addrs[2], 0x02), 0),
	}
	for name, sp := range proposalCases {
		if err := engine.HandleProposal(sp); !isInvalidMessage(err) {
			t.Errorf("proposal (%s): %v, want an invalid-message refusal", name, err)
		}
	}

	voteCases := map[string]*SignedVote{
		"nil vote":     nil,
		"empty vote":   {},
		"no body":      {Validator: tv.addrs[1], Signature: signedBad},
		"no signature": {Vote: &Vote{Type: Prevote, Height: 1, BlockHash: []byte("x")}, Validator: tv.addrs[1]},
	}
	for name, sv := range voteCases {
		if err := engine.HandleVote(sv); !isInvalidMessage(err) {
			t.Errorf("vote (%s): %v, want an invalid-message refusal", name, err)
		}
	}
}

func TestMalformedSignaturesAreMarkedInvalidMessages(t *testing.T) {
	engine, tv := ingressEngine(t)
	good := signVoteAs(t, tv.keys[1], tv.addrs[1], Prevote, []byte("block"), 0, 1)
	if err := engine.verifySignedVote(good); err != nil {
		t.Fatalf("test setup: the vote should verify: %v", err)
	}

	mutate := func(f func(sig []byte) []byte) *SignedVote {
		sv := *good
		s := *good.Signature
		s.Signature = f(append([]byte{}, good.Signature.Signature...))
		sv.Signature = &s
		return &sv
	}
	n := ethcrypto.S256().Params().N
	cases := map[string]*SignedVote{
		"too short": mutate(func(sig []byte) []byte { return sig[:64] }),
		"too long":  mutate(func(sig []byte) []byte { return append(sig, 0) }),
		"high s": mutate(func(sig []byte) []byte {
			s := new(big.Int).SetBytes(sig[32:64])
			flipped := new(big.Int).Sub(n, s).FillBytes(make([]byte, 32))
			copy(sig[32:64], flipped)
			sig[64] ^= 1
			return sig
		}),
		"bad recovery id": mutate(func(sig []byte) []byte { sig[64] = 9; return sig }),
	}
	for name, sv := range cases {
		if err := engine.verifySignedVote(sv); !isInvalidMessage(err) {
			t.Errorf("vote with a malformed signature (%s): %v, want an invalid-message refusal", name, err)
		}
	}

	odd := *good
	oddSig := *good.Signature
	oddSig.Scheme = "bls"
	odd.Signature = &oddSig
	if err := engine.verifySignedVote(&odd); !isInvalidMessage(err) {
		t.Errorf("vote of an unsupported scheme: %v, want an invalid-message refusal", err)
	}
	ed := *good
	edSig := *good.Signature
	edSig.Scheme = SignatureSchemeEd25519
	edSig.PublicKey = []byte{1, 2, 3}
	ed.Signature = &edSig
	if err := engine.verifySignedVote(&ed); !isInvalidMessage(err) {
		t.Errorf("Ed25519 vote with a short public key: %v, want an invalid-message refusal", err)
	}
	if err := verifySignature(make([]byte, 32), nil, tv.addrs[1]); !isInvalidMessage(err) {
		t.Errorf("a missing signature: %v, want an invalid-message refusal", err)
	}
}

// What an honest peer can cause must stay an ordinary error: it is refused or dropped as before, and it is not marked, so the
// link to that peer is not ended.
func TestRefusalsAnHonestPeerCanCauseAreNotMarkedInvalidMessages(t *testing.T) {
	engine, tv := ingressEngine(t)

	// A well-formed, correctly signed message from a key this node does not know as a validator (a validator that joined a moment
	// ago, or one this node has not heard of yet).
	stranger := newTestValidators(t, 1)
	vote := signVoteAs(t, stranger.keys[0], stranger.addrs[0], Prevote, []byte("block"), 0, 1)
	if err := engine.HandleVote(vote); err == nil || isInvalidMessage(err) {
		t.Errorf("vote from an unknown validator: %v, want an ordinary refusal", err)
	}
	proposal := newSignedProposal(t, stranger.keys[0], stranger.addrs[0], goodBlock(0, stranger.addrs[0], 0x03), 0)
	if err := engine.HandleProposal(proposal); err == nil || isInvalidMessage(err) {
		t.Errorf("proposal from an unknown validator: %v, want an ordinary refusal", err)
	}

	// A well-formed signature that names another address: a vote signed under another binding digest looks exactly like this
	// (the signer recovered is not the one named), and during a rolling restart an honest peer can send one.
	wrongName := signVoteAs(t, tv.keys[1], tv.addrs[2], Prevote, []byte("block"), 0, 1)
	if err := engine.HandleVote(wrongName); err == nil || isInvalidMessage(err) {
		t.Errorf("vote whose signature names another address: %v, want an ordinary refusal", err)
	}
	wrongProposer := newSignedProposal(t, tv.keys[1], tv.addrs[2], goodBlock(0, tv.addrs[2], 0x04), 0)
	if err := engine.HandleProposal(wrongProposer); err == nil || isInvalidMessage(err) {
		t.Errorf("proposal whose signature names another address: %v, want an ordinary refusal", err)
	}

	// A round beyond the hard cap used to be listed here as an ordinary refusal ("the cap is a limit of this node"). It is marked
	// since PL-EXT-159: round_sync.go says a message above the cap is evidence of nothing but a faulty validator, and no engine is
	// ever in such a round (the cap leaves more than a hundred years of rounds). See
	// TestTheFirstChecksOfHandleVoteAndHandleProposalAreMarkedInvalidMessages. A round inside the window that is only ahead of this
	// node's own stays ordinary, and so does a round exactly at the cap:
	ahead := signVoteAs(t, tv.keys[1], tv.addrs[1], Prevote, []byte("x"), maxFutureRounds+3, 1)
	if err := engine.HandleVote(ahead); isInvalidMessage(err) {
		t.Errorf("vote for a round ahead of this node's own: %v, want it never marked", err)
	}
	atCap := signVoteAs(t, tv.keys[1], tv.addrs[1], Prevote, []byte("x"), maxRound, 1)
	if err := engine.HandleVote(atCap); isInvalidMessage(err) {
		t.Errorf("vote for the highest round an engine can be in: %v, want it never marked", err)
	}

	// A valid message from a known validator is taken, as before.
	if err := engine.HandleVote(signVoteAs(t, tv.keys[1], tv.addrs[1], Prevote, []byte("block"), 0, 1)); err != nil {
		t.Errorf("a valid vote: %v", err)
	}
}

// The four checks at the head of HandleVote and the round check at the head of HandleProposal refuse what no honest validator
// sends (ledger PL-EXT-159, from a bug-bounty report). They were added after the mark of PL-EXT-142 and returned plain
// errors, so the peer layer scored such a vote as a valid message. Each refusal is marked now, and keeps its text.
func TestTheFirstChecksOfHandleVoteAndHandleProposalAreMarkedInvalidMessages(t *testing.T) {
	engine, tv := ingressEngine(t)

	odd := signVoteAs(t, tv.keys[1], tv.addrs[1], Prevote, []byte("block"), 0, 1)
	odd.Signature.Scheme = SignatureSchemeEd25519
	voteCases := []struct {
		name string
		vote *SignedVote
		text string
	}{
		{"round above the hard cap", signVoteAs(t, tv.keys[1], tv.addrs[1], Prevote, []byte("x"), maxRound+1, 1), "is outside 0.."},
		{"round below zero", signVoteAs(t, tv.keys[1], tv.addrs[1], Prevote, []byte("x"), -1, 1), "is outside 0.."},
		{"block hash longer than a header hash", signVoteAs(t, tv.keys[1], tv.addrs[1], Prevote, make([]byte, maxVoteHashLen+1), 0, 1), "at most"},
		{"type zero", signVoteAs(t, tv.keys[1], tv.addrs[1], VoteType(0), []byte("x"), 0, 1), "neither a prevote nor a precommit"},
		{"type above precommit", signVoteAs(t, tv.keys[1], tv.addrs[1], VoteType(0x07), []byte("x"), 0, 1), "neither a prevote nor a precommit"},
		{"signature scheme other than secp256k1", odd, "is not accepted"},
	}
	for _, tc := range voteCases {
		err := engine.HandleVote(tc.vote)
		if !isInvalidMessage(err) {
			t.Errorf("vote (%s): %v, want an invalid-message refusal (the peer layer must not score it as a valid message)", tc.name, err)
			continue
		}
		if !strings.Contains(err.Error(), tc.text) {
			t.Errorf("vote (%s): the text of the refusal changed: %q does not contain %q", tc.name, err.Error(), tc.text)
		}
	}

	proposalCases := map[string]*SignedProposal{
		"round above the hard cap": newSignedProposal(t, tv.keys[1], tv.addrs[1], goodBlock(0, tv.addrs[1], 0x05), maxRound+1),
		"round below zero":         newSignedProposal(t, tv.keys[1], tv.addrs[1], goodBlock(0, tv.addrs[1], 0x06), -1),
	}
	for name, sp := range proposalCases {
		err := engine.HandleProposal(sp)
		if !isInvalidMessage(err) {
			t.Errorf("proposal (%s): %v, want an invalid-message refusal", name, err)
			continue
		}
		if !strings.Contains(err.Error(), "is outside 0..") {
			t.Errorf("proposal (%s): the text of the refusal changed: %q", name, err.Error())
		}
	}

	// The checks stop exactly at the edge of what an honest validator sends: the highest round, a precommit, and the longest hash
	// (the size of a header's hash) are not marked, and a vote an honest validator sent is taken.
	for name, sv := range map[string]*SignedVote{
		"the highest round an engine can be in": signVoteAs(t, tv.keys[1], tv.addrs[1], Prevote, []byte("x"), maxRound, 1),
		"a precommit":                           signVoteAs(t, tv.keys[1], tv.addrs[1], Precommit, []byte("x"), 0, 1),
		"a hash of the longest allowed size":    signVoteAs(t, tv.keys[1], tv.addrs[1], Prevote, make([]byte, maxVoteHashLen), 0, 1),
		"a vote for nil (no hash)":              signVoteAs(t, tv.keys[1], tv.addrs[1], Prevote, nil, 0, 1),
	} {
		if err := engine.HandleVote(sv); isInvalidMessage(err) {
			t.Errorf("vote (%s): %v, an honest vote must never be marked", name, err)
		}
	}
}

// The text of a marked refusal is what it was before the mark existed, so logs and callers that match its words keep working.
func TestMarkedRefusalsKeepTheirText(t *testing.T) {
	engine, _ := ingressEngine(t)
	if err := engine.HandleVote(nil); err == nil || err.Error() != "invalid signed vote" || !isInvalidMessage(err) {
		t.Errorf("nil vote: %v, want the text %q and the mark", err, "invalid signed vote")
	}
	if err := engine.HandleProposal(nil); err == nil || err.Error() != "invalid signed proposal" || !isInvalidMessage(err) {
		t.Errorf("nil proposal: %v, want the text %q and the mark", err, "invalid signed proposal")
	}
	if invalidMessage(nil) != nil {
		t.Errorf("marking no error must give no error")
	}
	// The mark answers to its own sentinel and to nothing else, and the cause stays reachable.
	cause := errors.New("some cause")
	marked := invalidMessage(cause)
	if !errors.Is(marked, ErrInvalidMessage) || !errors.Is(marked, cause) {
		t.Errorf("a marked error must answer to the mark and to its cause")
	}
	if errors.Is(marked, errors.New("another error")) || errors.Is(cause, ErrInvalidMessage) {
		t.Errorf("the mark must not answer to anything else, and an unmarked error must not carry it")
	}
}

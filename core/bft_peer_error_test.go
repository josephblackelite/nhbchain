package core

// A proposal or a vote that no honest validator can have sent must reach the peer-to-peer layer as an invalid payload, so that the
// peer that relayed it is penalised and the message is not counted as a valid one (ledger PL-EXT-142). Anything an honest peer can
// cause must not: with two validators, no such message may end a link. The tests drive the node's real message entry point with the
// real engine.

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"testing"

	ethcrypto "github.com/ethereum/go-ethereum/crypto"

	"nhbchain/consensus/bft"
	"nhbchain/core/types"
	"nhbchain/crypto"
	"nhbchain/p2p"
)

func TestBftPeerErrorMarksOnlyInvalidMessages(t *testing.T) {
	if got := bftPeerError(nil); got != nil {
		t.Fatalf("no error must stay no error, got %v", got)
	}
	plain := fmt.Errorf("proposal from non-validator")
	if got := bftPeerError(plain); got != plain || p2p.IsInvalidPayload(got) {
		t.Fatalf("an ordinary refusal must be returned as it was, got %v", got)
	}
	marked := fmt.Errorf("wrapped: %w", bft.ErrInvalidMessage)
	if got := bftPeerError(marked); !p2p.IsInvalidPayload(got) || !errors.Is(got, bft.ErrInvalidMessage) {
		t.Fatalf("an invalid message must reach the peer layer as an invalid payload, got %v", got)
	}
}

func bftPeerHarness(t *testing.T) (*Node, *crypto.PrivateKey, []byte) {
	t.Helper()
	key, err := crypto.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("generate validator key: %v", err)
	}
	addr := key.PubKey().Address().Bytes()
	node := newTestNodeWithKey(t, key)
	node.SetNetworkBroadcaster(&testBroadcaster{})
	engine := bft.NewEngine(&singleValidatorNode{Node: node, set: map[string]*big.Int{string(addr): big.NewInt(1)}}, key, &testBroadcaster{})
	node.SetBftEngine(engine)
	return node, key, addr
}

func signedBftProposal(t *testing.T, key *crypto.PrivateKey, addr []byte, height uint64) *bft.SignedProposal {
	t.Helper()
	block := types.NewBlock(&types.BlockHeader{Height: height, Validator: addr}, nil)
	proposal := &bft.SignedProposal{Proposal: &bft.Proposal{Block: block, Round: 0, ValidRound: -1}, Proposer: addr}
	encoded, err := json.Marshal(proposal.Proposal)
	if err != nil {
		t.Fatalf("encode proposal: %v", err)
	}
	digest := sha256.Sum256(encoded)
	signature, err := ethcrypto.Sign(digest[:], key.PrivateKey)
	if err != nil {
		t.Fatalf("sign proposal: %v", err)
	}
	proposal.Signature = &bft.Signature{Scheme: bft.SignatureSchemeSecp256k1, Signature: signature}
	return proposal
}

func bftMessage(t *testing.T, typ byte, payload any) *p2p.Message {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("encode payload: %v", err)
	}
	return &p2p.Message{Type: typ, Payload: raw}
}

func TestAnInvalidConsensusMessageFromAPeerIsAnInvalidPayload(t *testing.T) {
	node, key, addr := bftPeerHarness(t)

	// A proposal with no signature, a proposal that is JSON null, a vote with no signature, a vote that is JSON null: none of them
	// can come from an honest validator.
	unsigned := signedBftProposal(t, key, addr, 4)
	unsigned.Signature = nil
	cases := map[string]*p2p.Message{
		"unsigned proposal": bftMessage(t, p2p.MsgTypeProposal, unsigned),
		"null proposal":     {Type: p2p.MsgTypeProposal, Payload: []byte("null")},
		"unsigned vote":     bftMessage(t, p2p.MsgTypeVote, &bft.SignedVote{Vote: &bft.Vote{Type: bft.Prevote, Height: 4, BlockHash: []byte("b")}, Validator: addr}),
		"null vote":         {Type: p2p.MsgTypeVote, Payload: []byte("null")},
	}
	for name, msg := range cases {
		if err := node.ProcessNetworkMessage(msg); !p2p.IsInvalidPayload(err) {
			t.Errorf("%s: %v, want an invalid payload (the relaying peer must be penalised)", name, err)
		}
	}

	// A proposal with a malformed signature (a truncated one) is the same.
	short := signedBftProposal(t, key, addr, 4)
	short.Signature.Signature = short.Signature.Signature[:40]
	if err := node.ProcessNetworkMessage(bftMessage(t, p2p.MsgTypeProposal, short)); !p2p.IsInvalidPayload(err) {
		t.Errorf("proposal with a truncated signature: %v, want an invalid payload", err)
	}
}

// The four checks at the head of the engine's vote handler and the round check at the head of its proposal handler refuse what no
// honest validator sends. They returned plain errors, so the peer layer scored such a message as a valid one: a point for the
// sender and a refreshed last-seen (ledger PL-EXT-159). Each must reach the peer layer as an invalid payload.
func TestTheEnginesFirstChecksReachThePeerLayerAsInvalidPayloads(t *testing.T) {
	node, key, addr := bftPeerHarness(t)

	// The checks run before the signature is looked at, so a placeholder signature is enough; what is under test is the mark.
	vote := func(typ bft.VoteType, round int, hash []byte, scheme bft.SignatureScheme) *p2p.Message {
		return bftMessage(t, p2p.MsgTypeVote, &bft.SignedVote{
			Vote:      &bft.Vote{Type: typ, Height: 4, Round: round, BlockHash: hash},
			Validator: addr,
			Signature: &bft.Signature{Scheme: scheme, Signature: make([]byte, 65)},
		})
	}
	farProposal := signedBftProposal(t, key, addr, 4)
	farProposal.Proposal.Round = math.MaxInt32 + 1
	negativeProposal := signedBftProposal(t, key, addr, 4)
	negativeProposal.Proposal.Round = -1

	cases := map[string]*p2p.Message{
		"vote for a round above the hard cap":            vote(bft.Prevote, math.MaxInt32+1, []byte("b"), bft.SignatureSchemeSecp256k1),
		"vote for a negative round":                      vote(bft.Prevote, -1, []byte("b"), bft.SignatureSchemeSecp256k1),
		"vote with a hash longer than a header's":        vote(bft.Prevote, 0, make([]byte, sha256.Size+1), bft.SignatureSchemeSecp256k1),
		"vote that is neither a prevote nor a precommit": vote(bft.VoteType(9), 0, []byte("b"), bft.SignatureSchemeSecp256k1),
		"vote signed with a scheme other than secp256k1": vote(bft.Prevote, 0, []byte("b"), bft.SignatureSchemeEd25519),
		"proposal for a round above the hard cap":        bftMessage(t, p2p.MsgTypeProposal, farProposal),
		"proposal for a negative round":                  bftMessage(t, p2p.MsgTypeProposal, negativeProposal),
	}
	for name, msg := range cases {
		if err := node.ProcessNetworkMessage(msg); !p2p.IsInvalidPayload(err) {
			t.Errorf("%s: %v, want an invalid payload (the relaying peer must be penalised, not credited)", name, err)
		}
	}
}

func TestAnHonestConsensusMessageIsNeverAnInvalidPayload(t *testing.T) {
	node, key, addr := bftPeerHarness(t)

	// A valid proposal from the node's validator is taken.
	if err := node.ProcessNetworkMessage(bftMessage(t, p2p.MsgTypeProposal, signedBftProposal(t, key, addr, 4))); err != nil {
		t.Fatalf("a valid proposal: %v", err)
	}

	// A well-formed, correctly signed proposal from a key this node does not know as a validator is refused, but it is not a
	// protocol violation: a validator that has just joined looks exactly like this.
	stranger, err := crypto.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	strangerAddr := stranger.PubKey().Address().Bytes()
	err = node.ProcessNetworkMessage(bftMessage(t, p2p.MsgTypeProposal, signedBftProposal(t, stranger, strangerAddr, 4)))
	if err == nil {
		t.Fatalf("a proposal from an unknown validator must still be refused")
	}
	if p2p.IsInvalidPayload(err) {
		t.Fatalf("a proposal from an unknown validator must not be scored as an invalid payload: %v", err)
	}

	// A signature that is well formed but names another address (a message under another binding digest during a rolling restart
	// looks like this) is refused and is not a protocol violation either.
	mismatch := signedBftProposal(t, stranger, addr, 4)
	err = node.ProcessNetworkMessage(bftMessage(t, p2p.MsgTypeProposal, mismatch))
	if err == nil {
		t.Fatalf("a signature that names another address must still be refused")
	}
	if p2p.IsInvalidPayload(err) {
		t.Fatalf("a signature that names another address must not be scored as an invalid payload: %v", err)
	}
}

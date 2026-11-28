package bft

import (
	"crypto/ed25519"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	ethcrypto "github.com/ethereum/go-ethereum/crypto"

	"nhbchain/core/types"
)

// The consensus items of the second amendment of the bridge head (owner's delegation of 2026-11-26, after the sixth outside
// review): a vote of an undefined type is refused at ingress (PL-BC-Q item 2), a vote that is not signed with secp256k1 is
// refused at ingress (finding 23), the proposer is never chosen from a partial validator population (PL-BC-Q item 3, M15), and
// a round ends at once when its own propose and prevote committed the height (finding 24, M17).

func ingressEngine(t *testing.T) (*Engine, *testValidators) {
	t.Helper()
	tv := newTestValidators(t, 3)
	node := &signGuardNode{validatorSet: tv.set, self: tv.addrs[0]}
	engine := NewEngine(node, tv.keys[0], &captureBroadcaster{})
	engine.mu.Lock()
	engine.currentState = State{Height: 1, Round: 0}
	engine.mu.Unlock()
	return engine, tv
}

func TestAVoteOfAnUndefinedTypeIsRefusedAtIngress(t *testing.T) {
	engine, tv := ingressEngine(t)
	hash := []byte("block")
	for _, vt := range []VoteType{0x00, 0x03, 0x7f, 0xff} {
		sv := signVoteAs(t, tv.keys[1], tv.addrs[1], vt, hash, 0, 1)
		// The signature is good: only the type is wrong.
		if err := engine.verifySignedVote(sv); err != nil {
			t.Fatalf("test setup: the vote of type %d should carry a valid signature: %v", vt, err)
		}
		err := engine.HandleVote(sv)
		if err == nil || !strings.Contains(err.Error(), "neither a prevote nor a precommit") {
			t.Fatalf("a vote of type %d: %v, want a refusal naming the type", vt, err)
		}
	}
	if len(engine.voteCh) != 0 {
		t.Fatalf("a refused vote reached the vote channel")
	}
	// The two defined types are taken as before.
	for _, vt := range []VoteType{Prevote, Precommit} {
		if err := engine.HandleVote(signVoteAs(t, tv.keys[1], tv.addrs[1], vt, hash, 0, 1)); err != nil {
			t.Fatalf("a vote of type %d: %v", vt, err)
		}
	}
	if len(engine.voteCh) != 2 {
		t.Fatalf("the two defined vote types should be queued, found %d", len(engine.voteCh))
	}
}

func TestAnEd25519VoteIsRefusedAtIngressAndNeverReachesTheTally(t *testing.T) {
	tv := newTestValidators(t, 2)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	// A validator whose address is the Ed25519 key's, which is the only way such a vote could be valid.
	edAddr := ethcrypto.Keccak256(pub)[12:]
	set := map[string]*big.Int{}
	for k, v := range tv.set {
		set[k] = v
	}
	set[string(edAddr)] = big.NewInt(1)
	node := &signGuardNode{validatorSet: set, self: tv.addrs[0]}
	engine := NewEngine(node, tv.keys[0], &captureBroadcaster{})
	engine.mu.Lock()
	engine.currentState = State{Height: 1, Round: 0}
	engine.mu.Unlock()

	vote := &Vote{BlockHash: []byte("block"), Round: 0, Type: Prevote, Height: 1}
	sv := &SignedVote{Vote: vote, Validator: edAddr,
		Signature: &Signature{Scheme: SignatureSchemeEd25519, Signature: ed25519.Sign(priv, sha256Sum(vote.bytes())), PublicKey: pub}}
	if err := engine.verifySignedVote(sv); err != nil {
		t.Fatalf("test setup: the Ed25519 vote should verify as a signature: %v", err)
	}
	err = engine.HandleVote(sv)
	if err == nil || !strings.Contains(err.Error(), "secp256k1") {
		t.Fatalf("an Ed25519 vote: %v, want a refusal naming secp256k1", err)
	}
	if len(engine.voteCh) != 0 {
		t.Fatalf("a refused Ed25519 vote reached the vote channel")
	}
	// A secp256k1 vote from a listed validator is still taken.
	if err := engine.HandleVote(signVoteAs(t, tv.keys[1], tv.addrs[1], Prevote, []byte("block"), 0, 1)); err != nil {
		t.Fatalf("a secp256k1 vote: %v", err)
	}
	// An unknown scheme is refused too, before the signature is looked at.
	odd := signVoteAs(t, tv.keys[1], tv.addrs[1], Prevote, []byte("block"), 0, 1)
	odd.Signature.Scheme = "bls"
	if err := engine.HandleVote(odd); err == nil || !strings.Contains(err.Error(), "not accepted") {
		t.Fatalf("a vote of an unknown scheme: %v", err)
	}
}

// ---- the proposer is never chosen from a partial population

// unreadableAccountNode fails to read the account of one validator and reads the others as the test node does.
type unreadableAccountNode struct {
	*signGuardNode
	bad []byte
}

func (n unreadableAccountNode) GetAccount(addr []byte) (*types.Account, error) {
	if string(addr) == string(n.bad) {
		return nil, errors.New("state unavailable for one account")
	}
	return n.signGuardNode.GetAccount(addr)
}

func TestTheProposerIsNotChosenFromAPartialPopulation(t *testing.T) {
	tv := newTestValidators(t, 3)
	base := &signGuardNode{validatorSet: tv.set, self: tv.addrs[0]}
	whole := NewEngine(base, tv.keys[0], &captureBroadcaster{})
	for round := 0; round < 6; round++ {
		if len(whole.selectProposer(round)) == 0 {
			t.Fatalf("test setup: round %d has no proposer when every account reads", round)
		}
	}
	// With one account unreadable, no round names a proposer, whichever validator it is.
	for i := range tv.addrs {
		partial := NewEngine(unreadableAccountNode{signGuardNode: base, bad: tv.addrs[i]}, tv.keys[0], &captureBroadcaster{})
		for round := 0; round < 6; round++ {
			if got := partial.selectProposer(round); len(got) != 0 {
				t.Fatalf("with validator %d unreadable, round %d named the proposer %x from the others", i, round, got)
			}
		}
	}
}

// ---- a round ends when its own propose and prevote commit the height

func TestARoundEndsAtOnceWhenItsOwnProposeAndPrevoteCommittedTheHeight(t *testing.T) {
	tv := newTestValidators(t, 1) // one validator holds all the power: its own vote reaches every quorum
	node := &signGuardNode{validatorSet: tv.set, self: tv.addrs[0]}
	engine := NewEngine(node, tv.keys[0], &captureBroadcaster{})
	engine.mu.Lock()
	engine.currentState = State{Height: 1, Round: 0}
	engine.mu.Unlock()
	// Far-away timers: the old loop would run on for the whole commit timeout (30 s) with nothing to do.
	engine.proposalTimeout, engine.prevoteTimeout, engine.precommitTimeout = time.Hour, time.Hour, time.Hour
	engine.commitTimeout = 30 * time.Second

	done := make(chan struct{})
	start := time.Now()
	go func() {
		engine.runRound()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("the round kept running after its own propose and prevote committed the height (%s)", time.Since(start))
	}
	node.mu.Lock()
	committed := len(node.committed)
	node.mu.Unlock()
	if committed != 1 {
		t.Fatalf("test setup: the single validator should have committed one block, committed %d", committed)
	}
}

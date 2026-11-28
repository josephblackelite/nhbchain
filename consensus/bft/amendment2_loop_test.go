package bft

import (
	"math/big"
	"testing"
	"time"
)

// The same end of a round when the commit happens inside the loop, in the handling of a proposal: the validator that holds nearly
// all the power prevotes, precommits and commits on its own, and the round must end then and not wait out its timers (sixth
// outside review, finding 24).
func TestARoundEndsAtOnceWhenAProposalIsCommittedByTheValidatorsOwnVotes(t *testing.T) {
	tv := newTestValidators(t, 2)
	// Validator 0 holds 100 of 101: its own votes are a quorum.
	tv.set[string(tv.addrs[0])] = big.NewInt(100)
	node := &signGuardNode{validatorSet: tv.set, self: tv.addrs[0]}
	engine := NewEngine(node, tv.keys[0], &captureBroadcaster{})
	// A round whose proposer is the small validator, so that the round loop receives the proposal instead of making it.
	round := -1
	for r := 1; r < 400; r++ {
		if string(engine.selectProposer(r)) == string(tv.addrs[1]) {
			round = r
			break
		}
	}
	if round < 0 {
		t.Skip("no round with the small validator as proposer in the first 400")
	}
	engine.mu.Lock()
	engine.currentState = State{Height: 1, Round: round - 1}
	engine.mu.Unlock()
	engine.proposalTimeout, engine.prevoteTimeout, engine.precommitTimeout = time.Hour, time.Hour, time.Hour
	engine.commitTimeout = 30 * time.Second

	block := candidateBlock(1, round, tv.addrs[1], 0x41)
	if err := engine.HandleProposal(newSignedProposal(t, tv.keys[1], tv.addrs[1], block, round)); err != nil {
		t.Fatalf("proposal: %v", err)
	}
	done := make(chan struct{})
	go func() {
		engine.runRound()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("the round kept running after the validator's own votes committed the proposal")
	}
	node.mu.Lock()
	committed := len(node.committed)
	node.mu.Unlock()
	if committed != 1 {
		t.Fatalf("test setup: the proposal should have been committed, committed %d", committed)
	}
}

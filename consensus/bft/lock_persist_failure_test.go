package bft

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"nhbchain/core/types"
)

// PL-EXT-98: a lock that could not be written to disk is not kept, and nothing is precommitted
// on it. These tests make the write fail the way a full or read-only disk does: the directory
// the snapshot belongs in cannot be made (a plain file stands where it should be), and make it
// succeed again by removing that file.

// failingSnapshotPath returns a snapshot path whose write fails, and a function that makes it
// work.
func failingSnapshotPath(t *testing.T) (path string, repair func()) {
	t.Helper()
	blocker := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocker, []byte("a file where a directory should be"), 0o600); err != nil {
		t.Fatalf("make the blocker: %v", err)
	}
	return filepath.Join(blocker, "polc_lock.json"), func() {
		if err := os.Remove(blocker); err != nil {
			t.Fatalf("remove the blocker: %v", err)
		}
	}
}

// polkaFor puts the engine at round of height 1 with a proposal for a block of the given salt,
// has it prevote the block, and delivers the prevotes of two more validators: three of four, a
// polka. It returns the block's hash.
func polkaFor(t *testing.T, engine *Engine, tv *testValidators, round int, salt byte) []byte {
	t.Helper()
	return polkaForBlock(t, engine, tv, round, candidateBlock(1, round, tv.addrs[1], salt))
}

// polkaForBlock is polkaFor for a block the caller made, so that a later round can be given the
// block an earlier round locked (a validator that is locked prevotes nothing else).
func polkaForBlock(t *testing.T, engine *Engine, tv *testValidators, round int, block *types.Block) []byte {
	t.Helper()
	engine.mu.Lock()
	engine.currentState = State{Height: 1, Round: round}
	engine.mu.Unlock()
	hash := headerHash(t, block)
	if !engine.acceptProposal(&SignedProposal{Proposal: &Proposal{Block: block, Round: round, ValidRound: -1}, Proposer: tv.addrs[1]}) {
		t.Fatalf("the proposal for round %d must be accepted", round)
	}
	engine.prevote()
	for _, i := range []int{1, 2} {
		engine.addVoteIfRelevant(signVoteAs(t, tv.keys[i], tv.addrs[i], Prevote, hash, round, 1))
	}
	return hash
}

func lockOf(engine *Engine) (round int, hash []byte, unpersisted bool) {
	engine.mu.RLock()
	defer engine.mu.RUnlock()
	return engine.lockedRound, append([]byte(nil), engine.lockedBlockHash...), engine.lockUnpersisted
}

func precommitsOf(br *captureBroadcaster, addr []byte) int {
	return countType(br.votes(addr), Precommit)
}

// With a failing disk the polka is remembered but the lock is not taken and no precommit goes out.
func TestAFailedLockWriteIsNotKeptAndNothingIsPrecommitted(t *testing.T) {
	tv := newTestValidators(t, 4)
	path, _ := failingSnapshotPath(t)
	engine, _, br := newVoter(t, tv, WithLockSnapshotPath(path))

	hash := polkaFor(t, engine, tv, 0, 0x01)
	engine.precommit()

	round, locked, unpersisted := lockOf(engine)
	if round != -1 || len(locked) != 0 {
		t.Fatalf("a lock that could not be written must not be kept: lockedRound=%d lockedHash=%x", round, locked)
	}
	if !unpersisted {
		t.Fatalf("the failed write must be remembered for the round")
	}
	if n := precommitsOf(br, tv.addrs[0]); n != 0 {
		t.Fatalf("no precommit may rest on a lock that is not on disk, %d were sent", n)
	}
	engine.mu.RLock()
	rec, ok := engine.polkaHistory[0]
	validRound := engine.validRound
	valid := engine.validBlock
	engine.mu.RUnlock()
	if !ok || !bytes.Equal(rec.blockHash, hash) || validRound != 0 || valid == nil {
		t.Fatalf("the polka itself must stay remembered so the block can be re-proposed: record=%v validRound=%d", ok, validRound)
	}
}

// When the disk works again within the round, the next precommit attempt writes the lock and then
// precommits, and the written lock is what a restart restores.
func TestTheLockIsWrittenAndPrecommittedOnceTheDiskRecovers(t *testing.T) {
	tv := newTestValidators(t, 4)
	path, repair := failingSnapshotPath(t)
	engine, node, br := newVoter(t, tv, WithLockSnapshotPath(path))

	hash := polkaFor(t, engine, tv, 0, 0x01)
	engine.precommit()
	if n := precommitsOf(br, tv.addrs[0]); n != 0 {
		t.Fatalf("test setup: nothing may be precommitted while the disk fails, %d were", n)
	}

	repair()
	engine.precommit()

	round, locked, unpersisted := lockOf(engine)
	if round != 0 || !bytes.Equal(locked, hash) || unpersisted {
		t.Fatalf("after the disk recovered the lock must be taken: lockedRound=%d lockedHash=%x unpersisted=%v", round, locked, unpersisted)
	}
	votes := br.votes(tv.addrs[0])
	if countType(votes, Precommit) != 1 {
		t.Fatalf("exactly one precommit is expected after the recovery, got %s", describeVotes(votes))
	}
	restarted := NewEngine(node, tv.keys[0], &captureBroadcaster{}, WithLockSnapshotPath(path))
	if r, h, _ := lockOf(restarted); r != 0 || !bytes.Equal(h, hash) {
		t.Fatalf("a restart must find the lock that the precommit rests on: lockedRound=%d lockedHash=%x", r, h)
	}
}

// A failed write puts the lock back to the one the validator held before, which is also what the
// file still says, and sends no precommit for the later polka.
func TestAFailedLockWriteKeepsThePreviousLock(t *testing.T) {
	tv := newTestValidators(t, 4)
	good := filepath.Join(t.TempDir(), "polc_lock.json")
	engine, node, br := newVoter(t, tv, WithLockSnapshotPath(good))

	blockX := candidateBlock(1, 0, tv.addrs[1], 0x01)
	hashX := polkaForBlock(t, engine, tv, 0, blockX)
	engine.precommit()
	if r, h, _ := lockOf(engine); r != 0 || !bytes.Equal(h, hashX) {
		t.Fatalf("test setup: the first lock must be taken: round=%d hash=%x", r, h)
	}
	if n := precommitsOf(br, tv.addrs[0]); n != 1 {
		t.Fatalf("test setup: the first precommit must be sent, %d were", n)
	}

	failing, _ := failingSnapshotPath(t)
	engine.mu.Lock()
	engine.lockSnapshotPath = failing
	engine.mu.Unlock()
	// A later polka for the same block would move the lock to round 1; the file cannot be written.
	engine.startNewRound()
	polkaForBlock(t, engine, tv, 1, blockX)
	engine.precommit()

	round, locked, unpersisted := lockOf(engine)
	if round != 0 || !bytes.Equal(locked, hashX) {
		t.Fatalf("the previous lock must stand when the new one cannot be written: lockedRound=%d lockedHash=%x", round, locked)
	}
	if !unpersisted {
		t.Fatalf("the failed write must be remembered")
	}
	if n := precommitsOf(br, tv.addrs[0]); n != 1 {
		t.Fatalf("no second precommit may be sent, %d precommits in all", n)
	}
	restarted := NewEngine(node, tv.keys[0], &captureBroadcaster{}, WithLockSnapshotPath(good))
	if r, h, _ := lockOf(restarted); r != 0 || !bytes.Equal(h, hashX) {
		t.Fatalf("the file must still describe the lock the validator holds: lockedRound=%d lockedHash=%x", r, h)
	}
}

// The mark belongs to its round: in the next round, with the disk back, a polka is locked and
// precommitted as usual.
func TestAFailedLockWriteDoesNotStopTheNextRound(t *testing.T) {
	tv := newTestValidators(t, 4)
	path, repair := failingSnapshotPath(t)
	engine, _, br := newVoter(t, tv, WithLockSnapshotPath(path))

	polkaFor(t, engine, tv, 0, 0x01)
	engine.precommit()
	if n := precommitsOf(br, tv.addrs[0]); n != 0 {
		t.Fatalf("test setup: nothing may be precommitted in round 0, %d were", n)
	}

	repair()
	engine.startNewRound()
	hashY := polkaFor(t, engine, tv, 1, 0x02)
	engine.precommit()

	round, locked, unpersisted := lockOf(engine)
	if round != 1 || !bytes.Equal(locked, hashY) || unpersisted {
		t.Fatalf("round 1 must lock and precommit normally: lockedRound=%d lockedHash=%x unpersisted=%v", round, locked, unpersisted)
	}
	if n := precommitsOf(br, tv.addrs[0]); n != 1 {
		t.Fatalf("one precommit is expected in round 1, got %d", n)
	}
}

// The retry writes the lock of the polka that the precommit is for and no other: a record of the
// round that belongs to another block neither becomes the lock nor lets a precommit go out.
func TestAPrecommitIsNotSentOnTheLockOfAnotherBlock(t *testing.T) {
	tv := newTestValidators(t, 4)
	path, repair := failingSnapshotPath(t)
	engine, _, br := newVoter(t, tv, WithLockSnapshotPath(path))

	polkaFor(t, engine, tv, 0, 0x01)
	other := candidateBlock(1, 0, tv.addrs[2], 0x7f)
	engine.mu.Lock()
	engine.polkaHistory[0] = polkaRecord{block: other, blockHash: headerHash(t, other)}
	engine.mu.Unlock()

	repair()
	engine.precommit()

	if round, locked, _ := lockOf(engine); round != -1 || len(locked) != 0 {
		t.Fatalf("a record of another block must not become the lock: lockedRound=%d lockedHash=%x", round, locked)
	}
	if n := precommitsOf(br, tv.addrs[0]); n != 0 {
		t.Fatalf("no precommit may be sent on the lock of another block, %d were", n)
	}
}

// Where the validator keeps no snapshot at all there is nothing to fail: it locks and precommits
// as before.
func TestWithoutASnapshotPathTheLockAndPrecommitAreUnchanged(t *testing.T) {
	tv := newTestValidators(t, 4)
	engine, _, br := newVoter(t, tv)

	hash := polkaFor(t, engine, tv, 0, 0x01)
	engine.precommit()

	round, locked, unpersisted := lockOf(engine)
	if round != 0 || !bytes.Equal(locked, hash) || unpersisted {
		t.Fatalf("lockedRound=%d lockedHash=%x unpersisted=%v", round, locked, unpersisted)
	}
	if n := precommitsOf(br, tv.addrs[0]); n != 1 {
		t.Fatalf("one precommit is expected, got %d", n)
	}
}

// A new height clears the mark with the rest of the lock state.
func TestTheMarkOfAFailedWriteIsClearedWithTheHeight(t *testing.T) {
	tv := newTestValidators(t, 4)
	path, _ := failingSnapshotPath(t)
	engine, _, _ := newVoter(t, tv, WithLockSnapshotPath(path))

	polkaFor(t, engine, tv, 0, 0x01)
	if _, _, unpersisted := lockOf(engine); !unpersisted {
		t.Fatalf("test setup: the failed write must be marked")
	}
	engine.mu.Lock()
	engine.resetLockStateLocked()
	engine.mu.Unlock()
	if _, _, unpersisted := lockOf(engine); unpersisted {
		t.Fatalf("the mark must not carry into the next height")
	}
}

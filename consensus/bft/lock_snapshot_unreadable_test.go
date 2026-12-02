package bft

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The eighth outside review, item 17: a lock record that cannot be decoded is not "no lock" in silence. The engine still
// starts (without a lock it could not trust), and says so as a SAFETY error an operator and an alert can see.
func TestAnEngineWithACorruptLockRecordStartsWithoutTheLockAndSaysSo(t *testing.T) {
	f := newFourValidatorFixture(t)
	path := filepath.Join(t.TempDir(), "polc_lock.json")
	if err := os.WriteFile(path, []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(previous)

	node := &trackingNode{validatorSet: f.validator, height: 0}
	engine := NewEngine(node, f.keys[0], &recordingBroadcaster{}, WithLockSnapshotPath(path))
	if engine == nil {
		t.Fatalf("an engine with a corrupt lock record must still start")
	}
	if !strings.Contains(logged.String(), "lock_snapshot_unreadable") || !strings.Contains(logged.String(), "SAFETY") || !strings.Contains(logged.String(), "level=ERROR") {
		t.Fatalf("a corrupt lock record was not reported as a SAFETY error; log: %q", logged.String())
	}
	if len(engine.lockedBlockHash) != 0 {
		t.Fatalf("the engine took a lock from a record it could not decode: %x", engine.lockedBlockHash)
	}

	// A healthy record, and no record at all, say nothing of the kind.
	logged.Reset()
	good := filepath.Join(t.TempDir(), "polc_lock.json")
	if err := writeLockSnapshot(good, lockSnapshot{Height: 0, LockedRound: -1}); err != nil {
		t.Fatal(err)
	}
	NewEngine(&trackingNode{validatorSet: f.validator, height: 0}, f.keys[0], &recordingBroadcaster{}, WithLockSnapshotPath(good))
	NewEngine(&trackingNode{validatorSet: f.validator, height: 0}, f.keys[0], &recordingBroadcaster{}, WithLockSnapshotPath(filepath.Join(t.TempDir(), "none.json")))
	if strings.Contains(logged.String(), "lock_snapshot_unreadable") {
		t.Fatalf("a healthy or missing lock record was reported as unreadable: %q", logged.String())
	}
}

package crypto

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Khasbi Maulana's suggestion on the key store fix (ledger PL-EXT-104, mail of 2026-11-26): stop the process between the steps,
// reopen the key store and check that the key loads and is the one expected. The three steps of replaceFileDurably are the only
// places a crash can matter, so each is made to "kill" the process (a panic that the test recovers, which skips every step after
// it, as a kill does) and the keystore is then opened again. A test of the order of the steps (keystore_durable_test.go) shows the
// directory sync is called; these show what a reader finds after a stop at each point.

type crashed struct{ at string }

// saveThenCrashAt saves a second key over a first one with the named step replaced by a crash, and returns both keys.
func saveThenCrashAt(t *testing.T, step string) (path string, first, second *PrivateKey) {
	t.Helper()
	dir := t.TempDir()
	path = filepath.Join(dir, "validator.keystore")
	var err error
	if first, err = GeneratePrivateKey(); err != nil {
		t.Fatal(err)
	}
	if second, err = GeneratePrivateKey(); err != nil {
		t.Fatal(err)
	}
	if err := SaveToKeystore(path, first, "pass-one"); err != nil {
		t.Fatalf("first save: %v", err)
	}
	oldSync, oldRename, oldDir := syncKeystoreFile, renameKeystore, syncKeystoreDir
	t.Cleanup(func() { syncKeystoreFile, renameKeystore, syncKeystoreDir = oldSync, oldRename, oldDir })
	switch step {
	case "before the file sync":
		// A kill closes the process's open files; the test does it by hand so that the directory can be removed afterwards.
		syncKeystoreFile = func(f *os.File) error { _ = f.Close(); panic(crashed{step}) }
	case "before the rename":
		renameKeystore = func(string, string) error { panic(crashed{step}) }
	case "after the rename, before the directory sync":
		syncKeystoreDir = func(string) { panic(crashed{step}) }
	default:
		t.Fatalf("unknown step %q", step)
	}
	func() {
		defer func() {
			r := recover()
			if c, ok := r.(crashed); !ok || c.at != step {
				t.Fatalf("the save did not stop at %q (recovered %v)", step, r)
			}
		}()
		_ = SaveToKeystore(path, second, "pass-two")
		t.Fatalf("the save went on past the crash at %q", step)
	}()
	// The process is "restarted": the real steps are back for whatever runs next.
	syncKeystoreFile, renameKeystore, syncKeystoreDir = oldSync, oldRename, oldDir
	return path, first, second
}

func TestKeystoreAfterAStopBeforeTheRenameTheOldKeyLoads(t *testing.T) {
	for _, step := range []string{"before the file sync", "before the rename"} {
		path, first, _ := saveThenCrashAt(t, step)
		loaded, err := LoadFromKeystore(path, "pass-one")
		if err != nil {
			t.Fatalf("a stop %s: the old key no longer loads: %v", step, err)
		}
		if !bytes.Equal(loaded.Bytes(), first.Bytes()) {
			t.Fatalf("a stop %s: the key on disk is not the old one", step)
		}
		// What a kill leaves behind is at most hidden temporary files, which a key store scan skips (names starting with a dot).
		for _, name := range listDir(t, filepath.Dir(path)) {
			if name != "validator.keystore" && !strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "keystore-") {
				t.Fatalf("a stop %s left %q in the key directory", step, name)
			}
		}
		// The next start can save again.
		third, err := GeneratePrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		if err := SaveToKeystore(path, third, "pass-three"); err != nil {
			t.Fatalf("a stop %s: the next save failed: %v", step, err)
		}
		if loaded, err := LoadFromKeystore(path, "pass-three"); err != nil || !bytes.Equal(loaded.Bytes(), third.Bytes()) {
			t.Fatalf("a stop %s: the save after it did not take (%v)", step, err)
		}
	}
}

func TestKeystoreAfterAStopBetweenTheRenameAndTheDirectorySyncTheNewKeyLoads(t *testing.T) {
	path, _, second := saveThenCrashAt(t, "after the rename, before the directory sync")
	loaded, err := LoadFromKeystore(path, "pass-two")
	if err != nil {
		t.Fatalf("after a stop between the rename and the directory sync the new key no longer loads: %v", err)
	}
	if !bytes.Equal(loaded.Bytes(), second.Bytes()) {
		t.Fatal("after a stop between the rename and the directory sync the key on disk is not the new one")
	}
	if _, err := LoadFromKeystore(path, "pass-one"); err == nil {
		t.Fatal("the old passphrase still opens the file after the rename: the file is a mixture")
	}
}

// A stop before the destination exists (the first save of a new validator) leaves no half-written key file under its name.
func TestKeystoreAfterAStopOnTheFirstSaveNoKeyFileStandsUnderItsName(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "validator.keystore")
	oldRename := renameKeystore
	t.Cleanup(func() { renameKeystore = oldRename })
	renameKeystore = func(string, string) error { panic(crashed{"before the rename"}) }
	key, err := GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() { _ = recover() }()
		_ = SaveToKeystore(path, key, "pass-one")
	}()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a stop before the rename left a file under the keystore's name (%v)", err)
	}
}

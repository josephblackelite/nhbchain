package crypto

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// These tests pin the way a validator key file is put on disk (ledger
// PL-EXT-104, the key store point of the bug-bounty report of Khasbi Maulana):
// the new bytes are synced before the rename, the old file is never removed
// first, the directory is synced after the rename, and a failure at any step
// leaves the old file whole and no temporary file behind.

// hookSteps replaces the three file-system steps with recorders for one test.
// The returned slice is filled in the order the steps run.
func hookSteps(t *testing.T) *[]string {
	t.Helper()
	oldSync, oldRename, oldDir := syncKeystoreFile, renameKeystore, syncKeystoreDir
	t.Cleanup(func() { syncKeystoreFile, renameKeystore, syncKeystoreDir = oldSync, oldRename, oldDir })
	var steps []string
	syncKeystoreFile = func(f *os.File) error {
		steps = append(steps, "sync-file")
		return oldSync(f)
	}
	renameKeystore = func(from, to string) error {
		steps = append(steps, "rename")
		return oldRename(from, to)
	}
	syncKeystoreDir = func(dir string) {
		steps = append(steps, "sync-dir")
		oldDir(dir)
	}
	return &steps
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestKeystoreReplaceSyncsFileThenRenamesThenSyncsDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "validator.keystore")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	steps := hookSteps(t)
	if err := replaceFileDurably(path, []byte("new content")); err != nil {
		t.Fatalf("replace: %v", err)
	}
	got := strings.Join(*steps, ",")
	if got != "sync-file,rename,sync-dir" {
		t.Fatalf("steps = %q, want sync-file,rename,sync-dir", got)
	}
	b, _ := os.ReadFile(path)
	if string(b) != "new content" {
		t.Fatalf("file = %q, want the new content", b)
	}
	if names := listDir(t, dir); len(names) != 1 || names[0] != "validator.keystore" {
		t.Fatalf("directory holds %v, want only the keystore", names)
	}
}

func TestKeystoreReplaceNeverRemovesTheOldFileBeforeTheRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "validator.keystore")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldRename := renameKeystore
	t.Cleanup(func() { renameKeystore = oldRename })
	sawOldAtRename := false
	renameKeystore = func(from, to string) error {
		b, err := os.ReadFile(to)
		sawOldAtRename = err == nil && string(b) == "old"
		tmp, terr := os.ReadFile(from)
		if terr != nil || string(tmp) != "new content" {
			t.Errorf("temp file at rename = %q (%v), want the new content already written", tmp, terr)
		}
		return oldRename(from, to)
	}
	if err := replaceFileDurably(path, []byte("new content")); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if !sawOldAtRename {
		t.Fatal("the old keystore was gone (or changed) when the rename ran: a crash between the two would have left no key")
	}
}

func TestKeystoreReplaceFailedSyncKeepsTheOldFileAndLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "validator.keystore")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	steps := hookSteps(t)
	boom := errors.New("disk refused the sync")
	syncKeystoreFile = func(*os.File) error { *steps = append(*steps, "sync-file"); return boom }
	err := replaceFileDurably(path, []byte("new content"))
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the sync error", err)
	}
	if got := strings.Join(*steps, ","); got != "sync-file" {
		t.Fatalf("steps = %q: after a failed sync nothing may be renamed or synced", got)
	}
	b, _ := os.ReadFile(path)
	if string(b) != "old" {
		t.Fatalf("file = %q, want the old content untouched", b)
	}
	if names := listDir(t, dir); len(names) != 1 {
		t.Fatalf("directory holds %v, want the keystore alone (no temporary file)", names)
	}
}

func TestKeystoreReplaceFailedRenameKeepsTheOldFileAndLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "validator.keystore")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	steps := hookSteps(t)
	boom := errors.New("rename refused")
	renameKeystore = func(string, string) error { *steps = append(*steps, "rename"); return boom }
	err := replaceFileDurably(path, []byte("new content"))
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the rename error", err)
	}
	if got := strings.Join(*steps, ","); got != "sync-file,rename" {
		t.Fatalf("steps = %q: the directory must not be synced after a failed rename", got)
	}
	b, _ := os.ReadFile(path)
	if string(b) != "old" {
		t.Fatalf("file = %q, want the old content untouched", b)
	}
	if names := listDir(t, dir); len(names) != 1 {
		t.Fatalf("directory holds %v, want the keystore alone (no temporary file)", names)
	}
}

func TestKeystoreReplaceCreatesTheFileWhenThereIsNoOldOne(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fresh.keystore")
	if err := replaceFileDurably(path, []byte("first")); err != nil {
		t.Fatalf("replace: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(b, []byte("first")) {
		t.Fatalf("file = %q (%v), want first", b, err)
	}
}

func TestKeystoreReplaceFileIsPrivateFromTheStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not meaningful on Windows")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "validator.keystore")
	oldRename := renameKeystore
	t.Cleanup(func() { renameKeystore = oldRename })
	renameKeystore = func(from, to string) error {
		fi, err := os.Stat(from)
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("temporary file mode at rename = %v (%v), want 0600", fi.Mode().Perm(), err)
		}
		return oldRename(from, to)
	}
	if err := replaceFileDurably(path, []byte("secret")); err != nil {
		t.Fatalf("replace: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("keystore mode = %v (%v), want 0600", fi.Mode().Perm(), err)
	}
}

func TestSaveToKeystoreWritesThroughTheDurableReplaceAndRoundTrips(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "validator.keystore")
	steps := hookSteps(t)

	first, err := GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveToKeystore(path, first, "pass-one"); err != nil {
		t.Fatalf("save: %v", err)
	}
	if got := strings.Join(*steps, ","); got != "sync-file,rename,sync-dir" {
		t.Fatalf("SaveToKeystore steps = %q, want sync-file,rename,sync-dir", got)
	}
	loaded, err := LoadFromKeystore(path, "pass-one")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !bytes.Equal(loaded.Bytes(), first.Bytes()) {
		t.Fatal("the key read back is not the key saved")
	}

	// A second save over the same path replaces the file in one step.
	second, err := GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	*steps = nil
	if err := SaveToKeystore(path, second, "pass-two"); err != nil {
		t.Fatalf("second save: %v", err)
	}
	if got := strings.Join(*steps, ","); got != "sync-file,rename,sync-dir" {
		t.Fatalf("second save steps = %q, want sync-file,rename,sync-dir", got)
	}
	loaded, err = LoadFromKeystore(path, "pass-two")
	if err != nil {
		t.Fatalf("load second: %v", err)
	}
	if !bytes.Equal(loaded.Bytes(), second.Bytes()) {
		t.Fatal("the second save did not replace the first key")
	}
	if names := listDir(t, filepath.Dir(path)); len(names) != 1 || names[0] != "validator.keystore" {
		t.Fatalf("directory holds %v, want only the keystore (no work directory or temporary file left)", names)
	}
}

func TestSaveToKeystoreFailedSyncKeepsTheOldKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "validator.keystore")
	hookSteps(t)

	first, err := GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveToKeystore(path, first, "pass-one"); err != nil {
		t.Fatalf("save: %v", err)
	}
	boom := errors.New("disk refused the sync")
	syncKeystoreFile = func(*os.File) error { return boom }
	second, err := GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveToKeystore(path, second, "pass-two"); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the sync error", err)
	}
	loaded, err := LoadFromKeystore(path, "pass-one")
	if err != nil {
		t.Fatalf("the old key must still load after a failed save: %v", err)
	}
	if !bytes.Equal(loaded.Bytes(), first.Bytes()) {
		t.Fatal("a failed save changed the key on disk")
	}
}

// The source reading below guards the property the behavioural tests cannot
// see on every platform: the destination is never removed before the rename.
func TestKeystoreSourceNeverRemovesTheDestinationFirst(t *testing.T) {
	b, err := os.ReadFile("keystore.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if strings.Contains(src, "os.Remove(path)") {
		t.Fatal("keystore.go removes the destination before the rename again: a crash between the two leaves no keystore")
	}
	if !strings.Contains(src, "replaceFileDurably(path, data)") {
		t.Fatal("SaveToKeystore no longer writes through replaceFileDurably")
	}
}

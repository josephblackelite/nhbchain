package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// PL-EXT-85 (4), from a bug-bounty report: the report says the snapshot extract checks that the table files of the
// database exist with the length the database records, and not their contents. The extract does both. openChainDB
// compares each table's length with the database's own manifest (TestMissingOrShortTableIsDetected), and before that
// every file the archive holds is held to the sha256 the snapshot manifest lists for it, as it is unpacked. This test
// pins the second check, which no other test reaches: it needs an archive that the manifest's own archive checksum
// describes (so the whole-archive check passes) and whose table has the length the manifest lists but other bytes.
func TestATableThatKeepsItsLengthButChangesItsBytesIsRefusedAtUnpack(t *testing.T) {
	f := newFixture(t)
	entries := f.stagedEntries()

	// Control: the same files, packed again by hand, are accepted. The refusal below is then the work of the
	// changed byte and not of the way the archive was made.
	manifestPath, archivePath := f.hostile("repacked", tarGz(t, entries, nil), nil)
	if err := f.extractFrom(manifestPath, archivePath, filepath.Join(t.TempDir(), "data")); err != nil {
		t.Fatalf("the unchanged files, packed again, were refused: %v", err)
	}

	var table string
	var changed []rawEntry
	for _, e := range entries {
		if table == "" && strings.HasSuffix(e.hdr.Name, ".ldb") && len(e.data) > 0 {
			table = e.hdr.Name
			data := append([]byte(nil), e.data...)
			data[len(data)/2] ^= 0xff
			e = regEntry(e.hdr.Name, data)
			if int64(len(data)) != e.hdr.Size {
				t.Fatalf("the changed table changed its length")
			}
		}
		changed = append(changed, e)
	}
	if table == "" {
		t.Fatal("the fixture has no table file")
	}

	manifestPath, archivePath = f.hostile("changed-table", tarGz(t, changed, nil), nil)
	target := filepath.Join(t.TempDir(), "data")
	err := f.extractFrom(manifestPath, archivePath, target)
	if err == nil || !strings.Contains(err.Error(), "has sha256") || !strings.Contains(err.Error(), table) {
		t.Fatalf("a table with the listed length and other bytes was not refused by its checksum: %v", err)
	}
	mustNotLeaveTraces(t, target)

	// The verify command, which unpacks nothing, refuses it the same way.
	m, err := readManifestFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyArchiveContent(archivePath, m); err == nil || !strings.Contains(err.Error(), "has sha256") {
		t.Fatalf("verify accepted a table with other bytes: %v", err)
	}
}

package hygiene

import (
	"strings"
	"testing"
)

// PL-EXT-126: the two operator deploy scripts pulled whatever main held and ran it as a
// validator, left the plaintext validator key (wallet.key and the converter) on the disk after the
// keystore conversion, and deploy_remote.sh stopped every process with "nhb" in its command line.
// The tests read the scripts, the way the other hygiene tests do.

func scriptLines(t *testing.T, rel string) []string {
	t.Helper()
	return strings.Split(readRepoFile(t, rel), "\n")
}

// indexOfLine returns the index of the first line that contains needle and is not a comment, or -1.
func indexOfLine(lines []string, needle string) int {
	for i, l := range lines {
		trim := strings.TrimSpace(l)
		if strings.HasPrefix(trim, "#") {
			continue
		}
		if strings.Contains(l, needle) {
			return i
		}
	}
	return -1
}

func TestDeployScriptsRunOnlyAPinnedReleaseCommit(t *testing.T) {
	for _, rel := range []string{"deploy_node.sh", "deploy_remote.sh"} {
		lines := scriptLines(t, rel)
		if indexOfLine(lines, "git pull") >= 0 {
			t.Errorf("%s pulls a branch: it must check out the commit the operator names (PL-EXT-126)", rel)
		}
		need := indexOfLine(lines, `grep -Eq '^[0-9a-f]{40}$'`)
		co := indexOfLine(lines, `git checkout --detach "$NHB_RELEASE_COMMIT"`)
		chk := indexOfLine(lines, `git rev-parse HEAD`)
		build := indexOfLine(lines, "build")
		if need < 0 || co < 0 || chk < 0 {
			t.Errorf("%s must require NHB_RELEASE_COMMIT as 40 hex digits (%d), check that commit out (%d) and compare HEAD with it (%d)", rel, need, co, chk)
			continue
		}
		if !(need < co && co < chk) {
			t.Errorf("%s: the order must be: require the id, check it out, compare HEAD", rel)
		}
		if build >= 0 && build < chk {
			t.Errorf("%s builds before the checked-out commit is compared with NHB_RELEASE_COMMIT", rel)
		}
		if indexOfLine(lines, "git verify-commit") < 0 {
			t.Errorf("%s has no optional signature check (NHB_REQUIRE_SIGNED_COMMIT)", rel)
		}
	}
}

func TestDeployNodeScriptLeavesNoPlaintextValidatorKey(t *testing.T) {
	script := readRepoFile(t, "deploy_node.sh")
	lines := strings.Split(script, "\n")
	if !strings.Contains(script, "crypto.LoadFromKeystore(\"validator.keystore\"") {
		t.Error("the converter must read the keystore back before the plaintext key can be removed")
	}
	run := indexOfLine(lines, "go run convert_key.go")
	if run < 0 {
		t.Fatal("deploy_node.sh no longer runs convert_key.go: update this test with the script")
	}
	if !strings.Contains(lines[run], "if ! go run convert_key.go") {
		t.Error("a failed conversion must stop the script before anything is removed: use `if ! go run convert_key.go`")
	}
	rm := indexOfLine(lines, "for f in wallet.key convert_key.go")
	boot := indexOfLine(lines, "nohup ./bin/nhb")
	if rm < 0 {
		t.Fatal("deploy_node.sh does not remove wallet.key and convert_key.go after the conversion (PL-EXT-126)")
	}
	if !(run < rm && rm < boot) {
		t.Errorf("wallet.key and convert_key.go must be removed after the conversion (line %d) and before the node starts (line %d), got line %d", run+1, boot+1, rm+1)
	}
	if indexOfLine(lines, "shred -u") < 0 {
		t.Error("the plaintext key must be shredded where shred exists")
	}
	// Keys of earlier runs may still stake: they are warned about, never deleted by the script.
	// The whole body of the loop over the backups is read, up to its "done".
	bak := indexOfLine(lines, "for f in wallet.key.bak-*")
	if bak < 0 {
		t.Fatal("deploy_node.sh no longer loops over the wallet.key.bak-* copies of earlier keys: update this test with the script")
	}
	for i := bak + 1; i < len(lines) && strings.TrimSpace(lines[i]) != "done"; i++ {
		l := lines[i]
		if strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}
		// The text of the warning itself tells the operator to shred a retired key: it is not a command.
		if idx := strings.Index(l, "WARNING:"); idx >= 0 {
			l = l[:idx]
		}
		if strings.Contains(l, "rm ") || strings.Contains(l, "shred") || strings.Contains(l, "unlink") {
			t.Errorf("deploy_node.sh:%d deletes a backup of an earlier key; it must only warn: %s", i+1, strings.TrimSpace(l))
		}
	}
	if indexOfLine(lines, "WARNING: $f is a plaintext validator key") < 0 {
		t.Error("deploy_node.sh must warn about plaintext copies of earlier keys it leaves")
	}
}

func TestDeployRemoteScriptStopsOnlyTheNodeBinary(t *testing.T) {
	lines := scriptLines(t, "deploy_remote.sh")
	if indexOfLine(lines, "pkill -f") >= 0 {
		t.Error("deploy_remote.sh matches command lines with pkill -f: use the exact process name (PL-EXT-126)")
	}
	if indexOfLine(lines, "pkill -x nhb") < 0 {
		t.Error("deploy_remote.sh must stop the node with pkill -x nhb")
	}
}

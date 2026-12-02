package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Ledger PL-EXT-144: migrate-keystore leaves a copy of the original config beside it so a failed migration can be undone,
// and that copy holds the plaintext validator key until somebody deletes it. The tool now says so, and --remove-backup
// deletes the copy once the migrated config has loaded.

func migrateInTemp(t *testing.T, network string, removeBackup bool) (dir, configPath string, err error) {
	t.Helper()
	dir = t.TempDir()
	configPath = filepath.Join(dir, "config.toml")
	if werr := os.WriteFile(configPath, []byte(legacyConfig(network)), 0o600); werr != nil {
		t.Fatal(werr)
	}
	t.Setenv("TEST_MIGRATE_PASS", "a-passphrase")
	err = migrateKeystoreWith(configPath, filepath.Join(dir, "validator.keystore"), "TEST_MIGRATE_PASS", false, removeBackup)
	return dir, configPath, err
}

func TestNoticeWithoutTheFlagSaysThePlaintextKeyIsLeftBehind(t *testing.T) {
	notice := migrationNotice("/k/validator.keystore", "/c/config.toml", "/c/config.toml.bak-premigrate-X", false, nil)
	for _, want := range []string{"PLAINTEXT validator key", "/c/config.toml.bak-premigrate-X", "--remove-backup"} {
		if !strings.Contains(notice, want) {
			t.Errorf("the notice does not contain %q:\n%s", want, notice)
		}
	}
	if strings.Contains(notice, "overwritten and deleted") {
		t.Errorf("the notice claims a deletion that did not happen:\n%s", notice)
	}
}

func TestNoticeSaysWhenTheCopyWasDeleted(t *testing.T) {
	notice := migrationNotice("/k/validator.keystore", "/c/config.toml", "/c/config.toml.bak-premigrate-X", true, nil)
	if !strings.Contains(notice, "overwritten and deleted") {
		t.Errorf("the notice must say the copy was deleted:\n%s", notice)
	}
	if strings.Contains(notice, "PLAINTEXT") {
		t.Errorf("the notice still warns about a copy that is gone:\n%s", notice)
	}
}

func TestNoticeSaysWhenTheCopyCouldNotBeDeleted(t *testing.T) {
	notice := migrationNotice("/k/validator.keystore", "/c/config.toml", "/c/config.toml.bak-premigrate-X", false, errors.New("permission denied"))
	if !strings.Contains(notice, "could not be deleted") || !strings.Contains(notice, "permission denied") || !strings.Contains(notice, "PLAINTEXT") {
		t.Errorf("the notice must say the copy is still there and why:\n%s", notice)
	}
}

func TestRemoveBackupDeletesTheCopyAfterTheMigratedConfigLoads(t *testing.T) {
	dir, configPath, err := migrateInTemp(t, "testnet", true)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if backups, _ := filepath.Glob(configPath + ".bak-premigrate-*"); len(backups) != 0 {
		t.Fatalf("the copy of the original config is still there: %v", backups)
	}
	got, _ := os.ReadFile(configPath)
	if strings.Contains(string(got), testLegacyKeyHex) {
		t.Fatalf("the plaintext key is still in the migrated config")
	}
	if _, err := os.Stat(filepath.Join(dir, "validator.keystore")); err != nil {
		t.Fatalf("no keystore written: %v", err)
	}
}

func TestWithoutTheFlagTheCopyStaysForTheOperator(t *testing.T) {
	_, configPath, err := migrateInTemp(t, "testnet", false)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if backups, _ := filepath.Glob(configPath + ".bak-premigrate-*"); len(backups) != 1 {
		t.Fatalf("want the copy kept without --remove-backup, found %v", backups)
	}
}

// A failed migration is exactly when the copy is needed: it must survive --remove-backup.
func TestRemoveBackupKeepsTheCopyWhenTheMigratedConfigDoesNotLoad(t *testing.T) {
	_, configPath, err := migrateInTemp(t, "mainnet", true)
	if err == nil || !strings.Contains(err.Error(), "original config was put back") {
		t.Fatalf("want a verification failure that says the original was put back, got %v", err)
	}
	if backups, _ := filepath.Glob(configPath + ".bak-premigrate-*"); len(backups) != 1 {
		t.Fatalf("the copy must survive a failed migration even with --remove-backup, found %v", backups)
	}
}

func TestTheCommandKeepsTheCopyUnlessAskedToRemoveIt(t *testing.T) {
	opts, err := parseMigrateArgs([]string{"--config", "c.toml"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.removeBackup {
		t.Fatal("--remove-backup must be off unless it is given")
	}
	opts, err = parseMigrateArgs([]string{"--config", "c.toml", "--remove-backup"})
	if err != nil || !opts.removeBackup || opts.configPath != "c.toml" {
		t.Fatalf("--remove-backup was not read: %+v %v", opts, err)
	}
	if _, err := parseMigrateArgs([]string{"--no-such-flag"}); err == nil {
		t.Fatal("an unknown flag must be refused")
	}
}

func TestShredBackupDeletesTheFileAndReportsAMissingOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "copy")
	if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := shredBackup(path); err != nil {
		t.Fatalf("shred: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the file is still there: %v", err)
	}
	if err := shredBackup(path); err == nil {
		t.Fatal("a missing file must be reported")
	}
}

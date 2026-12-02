package main

import (
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"nhbchain/config"
	"nhbchain/crypto"
)

const (
	migrateCommand  = "migrate-keystore"
	defaultPassEnv  = "NHB_VALIDATOR_PASS"
	defaultConfig   = "./config.toml"
	defaultKeystore = "validator.keystore"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case migrateCommand:
		runMigrate(os.Args[2:])
	default:
		usage()
		os.Exit(1)
	}
}

type migrateOptions struct {
	configPath, keystorePath, passEnv string
	force, removeBackup               bool
}

// parseMigrateArgs reads the flags of migrate-keystore. --remove-backup is off unless given:
// the copy of the original config is what undoes a failed migration.
func parseMigrateArgs(args []string) (migrateOptions, error) {
	fs := flag.NewFlagSet(migrateCommand, flag.ContinueOnError)
	configPath := fs.String("config", defaultConfig, "Path to the NHB config file")
	keystorePath := fs.String("keystore", "", "Output path for the generated keystore file")
	passEnv := fs.String("pass-env", defaultPassEnv, "Environment variable containing the keystore passphrase")
	force := fs.Bool("force", false, "Overwrite an existing keystore file")
	removeBackup := fs.Bool("remove-backup", false, "Delete the copy of the original config (it holds the plaintext key) once the migrated config has loaded")
	if err := fs.Parse(args); err != nil {
		return migrateOptions{}, err
	}
	return migrateOptions{configPath: *configPath, keystorePath: *keystorePath, passEnv: *passEnv, force: *force, removeBackup: *removeBackup}, nil
}

func runMigrate(args []string) {
	opts, err := parseMigrateArgs(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		os.Exit(2)
	}
	if err := migrateKeystoreWith(opts.configPath, opts.keystorePath, opts.passEnv, opts.force, opts.removeBackup); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

// migrateKeystore moves a plaintext ValidatorKey out of the config into an
// encrypted keystore. It changes ONE line of the config file (the ValidatorKey
// line becomes the ValidatorKeystorePath line) and leaves every other byte as it
// was; it used to decode the file into an eleven-field struct and write that
// back, which dropped every other setting and section (ledger PL-EXT-76). A copy
// of the original is kept beside the config before anything is written, and if
// the finished config does not load, the original is put back.
func migrateKeystore(configPath, keystorePath, passEnv string, force bool) error {
	return migrateKeystoreWith(configPath, keystorePath, passEnv, force, false)
}

// migrateKeystoreWith is migrateKeystore with the choice of deleting the copy of the original
// config once the migrated config has loaded (--remove-backup). The copy holds the plaintext
// key; left in place it is the key at rest, so the tool says so and offers to delete it
// (ledger PL-EXT-144).
func migrateKeystoreWith(configPath, keystorePath, passEnv string, force, removeBackup bool) error {
	rawBytes, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("failed to read config: %w", err)
	}
	raw := string(rawBytes)

	legacyKey, keystoreSet, err := scanTopLevelKeys(raw)
	if err != nil {
		return fmt.Errorf("failed to read config %s: %w", configPath, err)
	}
	if legacyKey == "" {
		return fmt.Errorf("config %s does not contain a ValidatorKey field to migrate", configPath)
	}
	if keystoreSet {
		return fmt.Errorf("config %s already references a keystore", configPath)
	}

	if keystorePath == "" {
		dir := filepath.Dir(configPath)
		if dir == "." || dir == "" {
			keystorePath = defaultKeystore
		} else {
			keystorePath = filepath.Join(dir, defaultKeystore)
		}
	}

	if !force {
		if _, err := os.Stat(keystorePath); err == nil {
			return fmt.Errorf("keystore file %s already exists (use --force to overwrite)", keystorePath)
		} else if !os.IsNotExist(err) {
			return err
		}
	}

	passphrase := ""
	if passEnv != "" {
		val, ok := os.LookupEnv(passEnv)
		if !ok {
			return fmt.Errorf("environment variable %s is not set", passEnv)
		}
		if strings.TrimSpace(val) == "" {
			return fmt.Errorf("environment variable %s must not be empty", passEnv)
		}
		passphrase = val
	}
	if strings.TrimSpace(passphrase) == "" {
		return fmt.Errorf("validator keystore passphrase must be provided via %s", passEnv)
	}

	key, err := parseLegacyKey(legacyKey)
	if err != nil {
		return err
	}

	updated, err := replaceLegacyKeyLine(raw, keystorePath)
	if err != nil {
		return err
	}

	// The copy holds the plaintext key, so it is as private as the key itself.
	backupPath := configPath + ".bak-premigrate-" + time.Now().UTC().Format("20060102T150405Z")
	if err := os.WriteFile(backupPath, rawBytes, 0o600); err != nil {
		return fmt.Errorf("failed to write the backup of the config: %w", err)
	}

	if err := crypto.SaveToKeystore(keystorePath, key, passphrase); err != nil {
		return fmt.Errorf("failed to write keystore: %w", err)
	}

	if err := writeFileKeepingMode(configPath, []byte(updated)); err != nil {
		return fmt.Errorf("failed to write the updated config (the original is intact or is in %s): %w", backupPath, err)
	}

	if _, err := config.Load(configPath, config.WithKeystorePassphrase(passphrase)); err != nil {
		if restoreErr := writeFileKeepingMode(configPath, rawBytes); restoreErr != nil {
			return fmt.Errorf("verification failed after migration (%v) and the original config could not be put back (%v); the original is in %s", err, restoreErr, backupPath)
		}
		return fmt.Errorf("verification failed after migration, the original config was put back (the keystore %s was written; the copy is %s): %w", keystorePath, backupPath, err)
	}

	removed := false
	var removeErr error
	if removeBackup {
		if removeErr = shredBackup(backupPath); removeErr == nil {
			removed = true
		}
	}
	fmt.Print(migrationNotice(keystorePath, configPath, backupPath, removed, removeErr))
	return nil
}

// migrationNotice is what the operator reads after a successful migration. It says what the
// copy of the original config is (the plaintext key, mode 0600) and how to remove it.
func migrationNotice(keystorePath, configPath, backupPath string, removed bool, removeErr error) string {
	out := fmt.Sprintf("Wrote keystore to %s and updated %s (one line changed).\n", keystorePath, configPath)
	switch {
	case removed:
		out += fmt.Sprintf("The copy of the original config (%s) held the plaintext validator key; it was overwritten and deleted. "+
			"A disk that keeps old blocks (a snapshot, a backup, an SSD or a copy-on-write file system) may still hold the old bytes: treat the key as exposed to anyone who could read this folder before now.\n", backupPath)
	case removeErr != nil:
		out += fmt.Sprintf("WARNING: the copy of the original config (%s) holds the PLAINTEXT validator key and could not be deleted (%v). Delete it yourself once you have checked the keystore.\n", backupPath, removeErr)
	default:
		out += fmt.Sprintf("WARNING: the copy of the original config (%s, mode 0600) holds the PLAINTEXT validator key. Check that the node starts with the keystore, then delete it "+
			"(rerun with --remove-backup, or remove the file yourself). Until then the key is at rest in clear in this folder.\n", backupPath)
	}
	return out
}

// shredBackup overwrites the copy with zeros, then deletes it. The overwrite is best effort: it
// does not reach old blocks that the disk or a snapshot keeps.
func shredBackup(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if f, openErr := os.OpenFile(path, os.O_WRONLY, 0); openErr == nil {
		_, _ = f.Write(make([]byte, info.Size()))
		_ = f.Sync()
		_ = f.Close()
	}
	return os.Remove(path)
}

func parseLegacyKey(value string) (*crypto.PrivateKey, error) {
	trimmed := strings.TrimSpace(value)
	trimmed = strings.TrimPrefix(trimmed, "0x")
	if trimmed == "" {
		return nil, fmt.Errorf("validator key is empty")
	}
	bytes, err := hex.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid validator key encoding: %w", err)
	}
	return crypto.PrivateKeyFromBytes(bytes)
}

func usage() {
	fmt.Println("nhbctl <command>")
	fmt.Println()
	fmt.Println("Commands:")
	fmt.Printf("  %s    Convert a plaintext ValidatorKey to an encrypted keystore\n", migrateCommand)
}

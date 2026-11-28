package crypto

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/accounts/keystore"
)

// SaveToKeystore writes the provided private key to an Ethereum v3 keystore file at the given path.
// If the parent directory does not exist it will be created with 0700 permissions.
func SaveToKeystore(path string, key *PrivateKey, passphrase string) error {
	if key == nil {
		return errors.New("crypto: nil private key")
	}
	if path == "" {
		return errors.New("crypto: empty keystore path")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	tmpDir, err := os.MkdirTemp(dir, "keystore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	ks := keystore.NewKeyStore(tmpDir, keystore.StandardScryptN, keystore.StandardScryptP)
	if _, err := ks.ImportECDSA(key.PrivateKey, passphrase); err != nil {
		return err
	}

	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return errors.New("crypto: failed to create keystore file")
	}

	data, err := os.ReadFile(filepath.Join(tmpDir, entries[0].Name()))
	if err != nil {
		return err
	}
	return replaceFileDurably(path, data)
}

// The three file-system steps replaceFileDurably takes are variables so that a
// test can see the order they run in and make each one fail; nothing else
// assigns them.
var (
	syncKeystoreFile = func(f *os.File) error { return f.Sync() }
	renameKeystore   = os.Rename
	syncKeystoreDir  = func(dir string) {
		// Best effort: some platforms cannot open or sync a directory.
		if d, err := os.Open(dir); err == nil {
			_ = d.Sync()
			_ = d.Close()
		}
	}
)

// replaceFileDurably puts data at path so that a crash at any moment leaves
// either the whole old file or the whole new one, and so that, once it returns,
// the new one survives a power cut: the bytes go to a temporary file in the same
// directory, which is synced and closed, renamed over path (a rename replaces an
// existing file in one step, so the old file is NEVER removed first -- a crash
// between a remove and a rename left no keystore at all), and the directory is
// synced afterwards so the rename itself is on disk. The file is 0600 from the
// start (CreateTemp's mode), so the key file is never readable by others, not
// even briefly. A validator key that is lost on a power cut loses the
// validator's identity (ledger PL-EXT-104, the key store point of the report of
// Khasbi Maulana).
func replaceFileDurably(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".keystore-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		return fail(err)
	}
	if err := syncKeystoreFile(tmp); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := renameKeystore(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	syncKeystoreDir(dir)
	return nil
}

// LoadFromKeystore decrypts an Ethereum v3 keystore file using the supplied passphrase.
func LoadFromKeystore(path, passphrase string) (*PrivateKey, error) {
	if path == "" {
		return nil, errors.New("crypto: empty keystore path")
	}

	keyJSON, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	decrypted, err := keystore.DecryptKey(keyJSON, passphrase)
	if err != nil {
		return nil, err
	}

	return &PrivateKey{PrivateKey: decrypted.PrivateKey}, nil
}

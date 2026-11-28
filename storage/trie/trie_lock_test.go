package trie

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"nhbchain/storage"
)

// ledger PL-EXT-113 (bug-bounty report of Juan Alfonsus, 2026-11-27): the node
// reads accounts under a read lock that lets many readers in at once, and a Get on
// the go-ethereum trie writes the trie's cached root while it reads it, so two
// readers raced on that field. The wrapper's methods now go through one lock.

func newLockTestTrie(t *testing.T) *Trie {
	t.Helper()
	db, err := storage.NewLevelDB(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	tr, err := NewTrie(db, nil)
	require.NoError(t, err)
	for i := 0; i < 64; i++ {
		key := crypto.Keccak256Hash([]byte(fmt.Sprintf("key-%d", i)))
		require.NoError(t, tr.Update(key.Bytes(), []byte(fmt.Sprintf("value-%d", i))))
	}
	return tr
}

// Each method waits for the lock: with the lock held by the test, a call does not
// return, and once it is released it does.
func TestEveryMethodTakesTheLock(t *testing.T) {
	key := crypto.Keccak256Hash([]byte("key-1")).Bytes()
	methods := map[string]func(tr *Trie){
		"Get":       func(tr *Trie) { _, _ = tr.Get(key) },
		"TryGet":    func(tr *Trie) { _, _ = tr.TryGet(key) },
		"Update":    func(tr *Trie) { _ = tr.Update(key, []byte("x")) },
		"TryUpdate": func(tr *Trie) { _ = tr.TryUpdate(key, []byte("x")) },
		"Hash":      func(tr *Trie) { _ = tr.Hash() },
		"Root":      func(tr *Trie) { _ = tr.Root() },
		"Reset":     func(tr *Trie) { _ = tr.Reset(common.Hash{}) },
		"Copy":      func(tr *Trie) { _, _ = tr.Copy() },
		"Commit":    func(tr *Trie) { _, _ = tr.Commit(common.Hash{}, 1) },
	}
	for name, call := range methods {
		name, call := name, call
		t.Run(name, func(t *testing.T) {
			tr := newLockTestTrie(t)
			tr.mu.Lock()
			done := make(chan struct{})
			go func() {
				call(tr)
				close(done)
			}()
			select {
			case <-done:
				tr.mu.Unlock()
				t.Fatalf("%s returned while the trie's lock was held by someone else", name)
			case <-time.After(150 * time.Millisecond):
			}
			tr.mu.Unlock()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s did not return after the lock was released", name)
			}
		})
	}
}

// A trie that was committed and reopened has to resolve nodes from the database on
// a read, which is what changed the cached root; many readers at once, with
// writers and hashers among them, all get the right answer.
func TestConcurrentReadsOfAReopenedTrieAgree(t *testing.T) {
	dir := t.TempDir()
	db1, err := storage.NewLevelDB(dir)
	require.NoError(t, err)
	tr, err := NewTrie(db1, nil)
	require.NoError(t, err)
	const entries = 200
	for i := 0; i < entries; i++ {
		key := crypto.Keccak256Hash([]byte(fmt.Sprintf("k-%d", i)))
		require.NoError(t, tr.Update(key.Bytes(), []byte(fmt.Sprintf("v-%d", i))))
	}
	root, err := tr.Commit(common.Hash{}, 0)
	require.NoError(t, err)
	db1.Close()

	db2, err := storage.NewLevelDB(dir)
	require.NoError(t, err)
	defer db2.Close()
	reopened, err := NewTrie(db2, root.Bytes())
	require.NoError(t, err)

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < entries; i++ {
				n := (i*7 + g*13) % entries
				key := crypto.Keccak256Hash([]byte(fmt.Sprintf("k-%d", n)))
				got, err := reopened.Get(key.Bytes())
				if err != nil {
					errs <- err
					return
				}
				if string(got) != fmt.Sprintf("v-%d", n) {
					errs <- fmt.Errorf("goroutine %d: key %d gave %q", g, n, got)
					return
				}
				if g%4 == 0 {
					_ = reopened.Hash()
					_ = reopened.Root()
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// Copy hands back a trie with a lock of its own: holding the original's lock does
// not hold the copy's reads.
func TestACopyHasItsOwnLock(t *testing.T) {
	tr := newLockTestTrie(t)
	cp, err := tr.Copy()
	require.NoError(t, err)

	tr.mu.Lock()
	defer tr.mu.Unlock()
	done := make(chan struct{})
	go func() {
		_, _ = cp.Get(crypto.Keccak256Hash([]byte("key-2")).Bytes())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("a read of the copy waited for the original's lock")
	}
}

// Writers on distinct keys from many goroutines lose nothing: the trie they leave
// has the root the same writes made one after the other give. A lock that is let
// go before the write has run does not hold this.
func TestConcurrentUpdatesLoseNothing(t *testing.T) {
	const writers, perWriter = 16, 80
	keyOf := func(w, i int) []byte { return crypto.Keccak256Hash([]byte(fmt.Sprintf("w%d-%d", w, i))).Bytes() }

	sequential := newLockTestTrie(t)
	for w := 0; w < writers; w++ {
		for i := 0; i < perWriter; i++ {
			require.NoError(t, sequential.Update(keyOf(w, i), []byte(fmt.Sprintf("v%d-%d", w, i))))
		}
	}
	want := sequential.Hash()

	shared := newLockTestTrie(t)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			for i := 0; i < perWriter; i++ {
				if w%2 == 0 {
					_ = shared.Update(keyOf(w, i), []byte(fmt.Sprintf("v%d-%d", w, i)))
				} else {
					_ = shared.TryUpdate(keyOf(w, i), []byte(fmt.Sprintf("v%d-%d", w, i)))
				}
				if i%9 == 0 {
					_, _ = shared.Get(keyOf(w, i))
				}
			}
		}(w)
	}
	close(start)
	wg.Wait()
	require.Equal(t, want, shared.Hash(), "writers on distinct keys lost an update")
	for w := 0; w < writers; w++ {
		got, err := shared.Get(keyOf(w, perWriter-1))
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("v%d-%d", w, perWriter-1), string(got))
	}
}

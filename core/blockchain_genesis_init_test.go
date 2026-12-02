package core

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/ethdb"

	"nhbchain/storage"
)

// The eighth outside review, item 20: only a genesis key that is NOT THERE starts a new chain. A read that fails for another
// reason says nothing about the key, and going on would write the genesis block's tip and height over a stored chain.

type faultyGenesisDB struct {
	storage.Database
	failGetKey []byte
	failWrite  bool
}

func (f *faultyGenesisDB) Get(key []byte) ([]byte, error) {
	if f.failGetKey != nil && bytes.Equal(key, f.failGetKey) {
		return nil, errors.New("input/output error")
	}
	return f.Database.Get(key)
}

func (f *faultyGenesisDB) NewBatch() ethdb.Batch {
	b := f.Database.NewBatch()
	if f.failWrite {
		return &failingBatch{Batch: b}
	}
	return b
}

// failingBatch takes its puts and refuses the write, as a full disk would.
type failingBatch struct{ ethdb.Batch }

func (b *failingBatch) Write() error { return errors.New("disk full") }

func TestAGenesisKeyThatCannotBeReadDoesNotStartANewChain(t *testing.T) {
	db := storage.NewMemDB()
	first, err := NewBlockchain(db, "", true)
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	tipBefore, err := db.Get(tipKey)
	if err != nil {
		t.Fatalf("tip: %v", err)
	}
	genesisBefore, err := db.Get(genesisKey)
	if err != nil {
		t.Fatalf("genesis key: %v", err)
	}
	if first == nil || len(tipBefore) == 0 {
		t.Fatalf("no chain was started")
	}

	// The same store, but the genesis key cannot be read: the start is refused and nothing is written.
	if bc, err := NewBlockchain(&faultyGenesisDB{Database: db, failGetKey: genesisKey}, "", true); err == nil || bc != nil || !strings.Contains(err.Error(), "read the genesis key") {
		t.Fatalf("a genesis key that cannot be read must stop the start, got %v %v", bc, err)
	}
	tipAfter, _ := db.Get(tipKey)
	genesisAfter, _ := db.Get(genesisKey)
	if !bytes.Equal(tipAfter, tipBefore) || !bytes.Equal(genesisAfter, genesisBefore) {
		t.Fatalf("the refused start changed the stored chain: tip %x -> %x, genesis %x -> %x", tipBefore, tipAfter, genesisBefore, genesisAfter)
	}

	// And the store itself is still a good chain: the start that can read it finds the same genesis and tip.
	again, err := NewBlockchain(db, "", true)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	if !bytes.Equal(again.tip, tipBefore) {
		t.Fatalf("the restarted chain is at %x, want %x", again.tip, tipBefore)
	}
}

// The key that is really not there starts a chain, on both stores (their "not found" errors are not the same text).
func TestAGenesisKeyThatIsNotThereStartsAChainOnBothStores(t *testing.T) {
	ldb, err := storage.NewLevelDB(t.TempDir())
	if err != nil {
		t.Fatalf("open leveldb: %v", err)
	}
	defer ldb.Close()
	for name, db := range map[string]storage.Database{"memory": storage.NewMemDB(), "leveldb": ldb} {
		bc, err := NewBlockchain(db, "", true)
		if err != nil || bc == nil {
			t.Fatalf("%s: an empty store must start a chain: %v", name, err)
		}
		if got, err := db.Get(genesisKey); err != nil || len(got) == 0 {
			t.Fatalf("%s: the genesis key was not written: %v", name, err)
		}
	}
	if !isKeyNotFound(errors.New("leveldb: not found")) || !isKeyNotFound(errors.New("not found")) || isKeyNotFound(errors.New("input/output error")) || isKeyNotFound(nil) {
		t.Fatalf("isKeyNotFound misreads an error")
	}
}

// The genesis block, its key, the tip, the height and the indexes go in one batch: a write that fails leaves nothing behind.
func TestTheGenesisBlockIsWrittenAllOrNothing(t *testing.T) {
	db := storage.NewMemDB()
	if _, err := NewBlockchain(&faultyGenesisDB{Database: db, failWrite: true}, "", true); err == nil {
		t.Fatalf("a failed write must fail the start")
	}
	for name, key := range map[string][]byte{"genesis key": genesisKey, "tip": tipKey, "height": heightKeyName, "height index": heightKey(0)} {
		if got, err := db.Get(key); err == nil {
			t.Errorf("the %s was written (%x) although the batch failed", name, got)
		}
	}
}

package core

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	gethtypes "github.com/ethereum/go-ethereum/core/types"

	"nhbchain/core/genesis"
	"nhbchain/core/state"
	"nhbchain/core/types"
	"nhbchain/storage"
	"nhbchain/storage/trie"
)

// Blockchain manages the collection of blocks.
type Blockchain struct {
	db                     storage.Database // Uses the generic Database interface
	tip                    []byte
	height                 uint64
	heights                map[uint64][]byte
	mu                     sync.RWMutex
	chainID                uint64
	genesis                []byte
	lastTimestamp          int64
	adminWallet            [20]byte
	hasAdminWallet         bool
	buybackSigners         [][20]byte
	buybackSignerThreshold uint32
	hasBuybackSigners      bool
}

var (
	tipKey           = []byte("tip")
	genesisKey       = []byte("genesis")
	heightKeyName    = []byte("height")
	heightPrefix     = []byte("height:")
	hashPrefix       = []byte("hash:")
	lastTimestampKey = []byte("lastTimestamp")
	// txHashPrefix keys the transaction-hash index (see AddBlock and
	// FindTransactionHeight): a side-index mapping a transaction's hash to
	// the height of the block that contains it, living in bc.db exactly
	// like hashPrefix's block-hash-to-height index above -- not the state
	// trie, so it's never hashed into the state root and carries no
	// consensus weight. It only exists to make nhb_getTransaction and
	// nhb_getTransactionReceipt (rpc/http.go's findTransaction) O(1)
	// instead of an O(chain height) scan.
	txHashPrefix = []byte("txhash:")
	// txIndexBackfillDoneKey marks that BackfillTransactionIndex has
	// already populated the index for every block that existed before this
	// index existed. Blocks added via AddBlock after that point are always
	// indexed as they commit, so this is a one-time, idempotent flag.
	txIndexBackfillDoneKey = []byte("txHashIndexBackfillDone")
	// explorerMetaPrefix namespaces small, non-consensus derived-state blobs
	// the RPC layer wants persisted alongside chain data (e.g. the all-time
	// explorer payment-activity index's running totals + watermark, see
	// rpc/explorer_activity_index.go). Distinct from every other prefix in
	// this file so these keys can never collide with anything consensus
	// relevant -- this data carries no weight in the state root or block
	// hash, and any node can always safely recompute it from its own block
	// history if it's ever lost or corrupted.
	explorerMetaPrefix = []byte("explorermeta:")
	// buyZNHBCostMetaPrefix namespaces the per-transaction NHB cost record
	// for a committed TxTypeBuyZNHB transaction (see BuyZNHBCostMetaKey and
	// Node.commitBlock in core/node.go). Stored as a name under
	// explorerMetaPrefix via PutExplorerMeta/GetExplorerMeta -- not a new
	// storage subsystem, just a distinct name prefix within the existing
	// non-consensus blob store -- so it inherits every guarantee documented
	// on explorerMetaPrefix above: never hashed into the state root or block
	// hash, never touched by trie Commit/PendingRoot, safe to lose or omit.
	buyZNHBCostMetaPrefix = "buyznhbcost:"
)

// BuyZNHBCostMetaKey builds the GetExplorerMeta/PutExplorerMeta name for the
// NHB cost record of the BuyZNHB transaction identified by txHash. Strips an
// optional leading "0x"/"0X" and lowercases the remaining hex before keying,
// so a writer and reader that disagree on hash formatting (one passing
// "0xabc...", the other "abc...") still land on the same key rather than
// silently missing each other.
func BuyZNHBCostMetaKey(txHash string) string {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(txHash, "0x"), "0X")
	return buyZNHBCostMetaPrefix + strings.ToLower(trimmed)
}

func txHashKey(hash []byte) []byte {
	key := make([]byte, len(txHashPrefix)+len(hash))
	copy(key, txHashPrefix)
	copy(key[len(txHashPrefix):], hash)
	return key
}

func explorerMetaKey(name string) []byte {
	key := make([]byte, len(explorerMetaPrefix)+len(name))
	copy(key, explorerMetaPrefix)
	copy(key[len(explorerMetaPrefix):], name)
	return key
}

// GetExplorerMeta and PutExplorerMeta let the RPC layer persist small,
// opaque, non-consensus blobs in the same on-disk store as chain data
// (see explorerMetaPrefix above), without needing a separate file or
// database of its own. GetExplorerMeta returns (nil, nil) -- not an error
// -- when the key has never been written, matching storage.Database's own
// not-found convention for a missing key so callers can treat "never
// written" and "written as empty" the same way callers of bc.db.Get
// already do elsewhere in this file.
func (bc *Blockchain) GetExplorerMeta(name string) ([]byte, error) {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	value, err := bc.db.Get(explorerMetaKey(name))
	if err != nil {
		return nil, nil
	}
	return value, nil
}

func (bc *Blockchain) PutExplorerMeta(name string, value []byte) error {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	return bc.db.Put(explorerMetaKey(name), value)
}

func encodeUint64(v uint64) []byte {
	buf := make([]byte, 8)
	binary.BigEndian.PutUint64(buf, v)
	return buf
}

func decodeUint64(b []byte) uint64 {
	return binary.BigEndian.Uint64(b)
}

func encodeInt64(v int64) []byte {
	buf := make([]byte, 8)
	binary.BigEndian.PutUint64(buf, uint64(v))
	return buf
}

func decodeInt64(b []byte) int64 {
	return int64(binary.BigEndian.Uint64(b))
}

func heightKey(height uint64) []byte {
	key := make([]byte, len(heightPrefix)+8)
	copy(key, heightPrefix)
	binary.BigEndian.PutUint64(key[len(heightPrefix):], height)
	return key
}

func hashKey(hash []byte) []byte {
	key := make([]byte, len(hashPrefix)+len(hash))
	copy(key, hashPrefix)
	copy(key[len(hashPrefix):], hash)
	return key
}

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	return cp
}

// NewBlockchain creates a new blockchain using the provided Database interface.
func NewBlockchain(db storage.Database, genesisPath string, allowAutogenesis bool) (*Blockchain, error) {
	bc := &Blockchain{
		db:      db,
		heights: make(map[uint64][]byte),
	}

	genesisHash, err := db.Get(genesisKey)
	if err != nil {
		// Only a key that is not there starts a new chain. Any other error (an I/O fault, a closed or damaged store) says nothing
		// about whether the key exists, and going on would write the genesis block's tip and height over a chain that is stored
		// there (ledger PL-BC-R6-08, the eighth outside review, item 20).
		if !isKeyNotFound(err) {
			return nil, fmt.Errorf("read the genesis key: %w", err)
		}
		trimmedPath := strings.TrimSpace(genesisPath)
		genesis, spec, loadErr := genesisFromSource(trimmedPath, allowAutogenesis, db)
		if loadErr != nil {
			return nil, loadErr
		}

		genesisHash, err = persistGenesisBlock(db, genesis)
		if err != nil {
			return nil, err
		}

		if len(genesisHash) < 8 {
			return nil, fmt.Errorf("genesis hash too short: %d", len(genesisHash))
		}
		bc.tip = cloneBytes(genesisHash)
		bc.height = 0
		bc.heights[0] = cloneBytes(genesisHash)
		bc.genesis = cloneBytes(genesisHash)
		bc.chainID = binary.BigEndian.Uint64(genesisHash[:8])
		if spec != nil {
			fmt.Printf("Loaded genesis from %s  hash=0x%x  chainID=%d  accounts=%d  validators=%d\n",
				trimmedPath, genesisHash, bc.chainID, len(spec.Alloc), len(spec.Validators))
			if addr, ok := spec.AdminWalletAddress(); ok {
				bc.adminWallet = addr
				bc.hasAdminWallet = true
			}
			if signers, threshold, ok := spec.BuybackSignerConfig(); ok {
				bc.buybackSigners = signers
				bc.buybackSignerThreshold = threshold
				bc.hasBuybackSigners = true
			}
		}
		if genesis != nil && genesis.Header != nil {
			bc.lastTimestamp = genesis.Header.Timestamp
		}
		return bc, nil
	}

	// Existing chain: load tip, height, and the height index.
	fmt.Println("Found existing genesis block.")
	tipHash, err := db.Get(tipKey)
	if err != nil {
		return nil, fmt.Errorf("load tip: %w", err)
	}
	bc.tip = cloneBytes(tipHash)

	heightBytes, err := db.Get(heightKeyName)
	if err != nil {
		return nil, fmt.Errorf("load height: %w", err)
	}
	bc.height = decodeUint64(heightBytes)

	for i := uint64(0); i <= bc.height; i++ {
		hashBytes, err := db.Get(heightKey(i))
		if err != nil {
			return nil, fmt.Errorf("load height index %d: %w", i, err)
		}
		bc.heights[i] = cloneBytes(hashBytes)
	}

	// NHB-AUDIT-R1: cross-check the separately-loaded tip against the
	// height index's own entry for bc.height. Now that AddBlock commits
	// both in one atomic batch, a mismatch here can only mean corruption
	// or a crash from before this fix existed -- fail loudly, the same
	// way a missing height-index entry above already does, rather than
	// silently trusting whichever value happened to load.
	if tipAtHeight, ok := bc.heights[bc.height]; !ok || !bytes.Equal(tipAtHeight, bc.tip) {
		return nil, fmt.Errorf("crash-recovery integrity check failed: tip %x does not match height-index entry for height %d (%x)", bc.tip, bc.height, tipAtHeight)
	}

	genesisHash, ok := bc.heights[0]
	if !ok {
		return nil, fmt.Errorf("missing genesis hash in height index")
	}
	if len(genesisHash) < 8 {
		return nil, fmt.Errorf("genesis hash too short: %d", len(genesisHash))
	}
	bc.genesis = cloneBytes(genesisHash)
	bc.chainID = binary.BigEndian.Uint64(genesisHash[:8])

	// The admin wallet isn't persisted separately -- it's read-only metadata
	// re-derived from the genesis file on every startup, same source of
	// truth as a fresh genesis creation above. This is a pure parse+validate
	// (genesis.LoadGenesisSpec), not a re-application of genesis state, so
	// it's safe to call against an already-initialized chain.
	if trimmedPath := strings.TrimSpace(genesisPath); trimmedPath != "" {
		if spec, specErr := genesis.LoadGenesisSpec(trimmedPath); specErr == nil {
			if addr, ok := spec.AdminWalletAddress(); ok {
				bc.adminWallet = addr
				bc.hasAdminWallet = true
			}
			if signers, threshold, ok := spec.BuybackSignerConfig(); ok {
				bc.buybackSigners = signers
				bc.buybackSignerThreshold = threshold
				bc.hasBuybackSigners = true
			}
		}
	}

	if raw, err := db.Get(lastTimestampKey); err == nil {
		bc.lastTimestamp = decodeInt64(raw)
	} else if header := bc.CurrentHeader(); header != nil {
		bc.lastTimestamp = header.Timestamp
	}

	return bc, nil
}

// AdminWallet returns the genesis-declared admin/treasury wallet address, if
// the loaded genesis file configured one. Fee routing, the ZNHB sale flow,
// and other admin-wallet-dependent code should call this instead of relying
// on separately-configured addresses that can drift out of sync with
// genesis.
func (bc *Blockchain) AdminWallet() ([20]byte, bool) {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	return bc.adminWallet, bc.hasAdminWallet
}

// SetAdminWalletForTests sets the admin wallet outside of genesis loading --
// only for tests exercising code that reads AdminWallet() (e.g. RPC history
// building) against a node built via the ephemeral autogenesis path, which
// never populates this field the way a real genesis file does. Production
// code must never call this; use a genesis file's admin_wallet field
// instead.
func (bc *Blockchain) SetAdminWalletForTests(addr [20]byte) {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	bc.adminWallet = addr
	bc.hasAdminWallet = true
}

// BuybackSigners returns the genesis-configured M-of-N reference-price signer
// quorum for the treasury buyback engine, if one was configured at genesis.
// This set is intentionally immutable after genesis: unlike admin-wallet or
// reward-schedule configuration, it is never re-derived from governance state,
// so a captured governance vote can never redirect buyback authority.
func (bc *Blockchain) BuybackSigners() ([][20]byte, uint32, bool) {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	if !bc.hasBuybackSigners {
		return nil, 0, false
	}
	signers := make([][20]byte, len(bc.buybackSigners))
	copy(signers, bc.buybackSigners)
	return signers, bc.buybackSignerThreshold, true
}

// errBlockPrevHashMismatch is what AddBlock returns for a block that does not
// extend the current tip. It is a verdict on the block, which a caller can tell
// from a failure of the database.
var errBlockPrevHashMismatch = errors.New("block prevhash mismatch")

// AddBlock validates a new block and adds it to the chain.
func (bc *Blockchain) AddBlock(b *types.Block) error {
	bc.mu.Lock()
	defer bc.mu.Unlock()

	if b == nil {
		return fmt.Errorf("block cannot be nil")
	}
	if b.Header == nil {
		return fmt.Errorf("block header missing")
	}
	if b.Header.Height == 0 {
		return fmt.Errorf("block height must be greater than zero")
	}
	expectedHeight := bc.height + 1
	if b.Header.Height != expectedHeight {
		return fmt.Errorf("block height mismatch: got %d want %d", b.Header.Height, expectedHeight)
	}

	// Basic linkage check: parent hash must match current tip.
	if !bytes.Equal(b.Header.PrevHash, bc.tip) {
		return errBlockPrevHashMismatch
	}

	// Verify TxRoot against the computed root for this block's tx list.
	expectedTxRoot, err := ComputeTxRoot(b.Transactions)
	if err != nil {
		return fmt.Errorf("compute tx root: %w", err)
	}
	if !bytes.Equal(expectedTxRoot, b.Header.TxRoot) {
		return fmt.Errorf("transaction root mismatch")
	}

	// Persist block
	blockBytes, err := json.Marshal(b)
	if err != nil {
		return fmt.Errorf("marshal block: %w", err)
	}
	blockHash, err := b.Header.Hash()
	if err != nil {
		return fmt.Errorf("hash block: %w", err)
	}

	newHeight := bc.height + 1

	// NHB-AUDIT-R1: every write below used to be a separate sequential
	// db.Put call. A crash between any two of them (classically: after
	// the tip write but before the height-counter write) left the
	// database durably reporting the NEW tip while still reporting the
	// OLD height on restart -- silently undetected, since nothing
	// cross-checked the two against each other. A single atomic batch
	// write makes this block's entire commit all-or-nothing.
	batch := bc.db.NewBatch()
	if err := batch.Put(blockHash, blockBytes); err != nil {
		return fmt.Errorf("store block: %w", err)
	}
	if err := batch.Put(tipKey, blockHash); err != nil {
		return fmt.Errorf("store tip: %w", err)
	}
	if err := batch.Put(heightKeyName, encodeUint64(newHeight)); err != nil {
		return fmt.Errorf("store height: %w", err)
	}
	if err := batch.Put(heightKey(newHeight), blockHash); err != nil {
		return fmt.Errorf("store height index: %w", err)
	}
	if err := batch.Put(hashKey(blockHash), encodeUint64(newHeight)); err != nil {
		return fmt.Errorf("store hash index: %w", err)
	}
	if err := batch.Put(lastTimestampKey, encodeInt64(b.Header.Timestamp)); err != nil {
		return fmt.Errorf("store last timestamp: %w", err)
	}
	// Index every transaction in this block by hash -> height, in the same
	// batch as everything else above. Best-effort: a transaction whose
	// hash computation fails is skipped rather than failing the whole
	// block commit over an indexing concern unrelated to consensus --
	// findTransaction's bounded fallback scan still covers it if that
	// ever happens.
	for _, tx := range b.Transactions {
		if tx == nil {
			continue
		}
		txHashBytes, hashErr := tx.Hash()
		if hashErr != nil {
			continue
		}
		if err := batch.Put(txHashKey(txHashBytes), encodeUint64(newHeight)); err != nil {
			return fmt.Errorf("store transaction hash index: %w", err)
		}
	}
	if err := batch.Write(); err != nil {
		return fmt.Errorf("commit block batch: %w", err)
	}

	// Update in-memory pointers after successful persistence.
	bc.tip = cloneBytes(blockHash)
	bc.height = newHeight
	bc.heights[newHeight] = cloneBytes(blockHash)
	bc.lastTimestamp = b.Header.Timestamp

	fmt.Printf("Added new block! Height: %d, Hash: %x\n", bc.height, blockHash)
	return nil
}

// GetBlockByHash retrieves a block from the database by its hash.
func (bc *Blockchain) GetBlockByHash(hash []byte) (*types.Block, error) {
	blockBytes, err := bc.db.Get(hash)
	if err != nil {
		return nil, err
	}
	var block types.Block
	if err := json.Unmarshal(blockBytes, &block); err != nil {
		return nil, err
	}
	return &block, nil
}

// GetBlockByHeight retrieves a block by its height.
func (bc *Blockchain) GetBlockByHeight(height uint64) (*types.Block, error) {
	bc.mu.RLock()
	hash, ok := bc.heights[height]
	bc.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("block at height %d not found", height)
	}
	return bc.GetBlockByHash(hash)
}

// GetBlocks retrieves a sequence of blocks from a starting height.
func (bc *Blockchain) GetBlocks(fromHeight uint64) ([]*types.Block, error) {
	bc.mu.RLock()
	currentHeight := bc.height
	bc.mu.RUnlock()

	var blocks []*types.Block
	for i := fromHeight; i <= currentHeight; i++ {
		block, err := bc.GetBlockByHeight(i)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, block)
	}
	return blocks, nil
}

func (bc *Blockchain) GetHeight() uint64 {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	return bc.height
}

// FindTransactionHeight looks up a transaction's containing block height via
// the hash index AddBlock maintains. The second return value is false (with
// a nil error) when the hash simply isn't indexed -- either it genuinely
// doesn't exist, or it predates BackfillTransactionIndex ever having run on
// this node; callers should treat that the same as "not found via the fast
// path" and fall back to a direct scan rather than treating it as an error.
func (bc *Blockchain) FindTransactionHeight(txHash []byte) (uint64, bool, error) {
	raw, err := bc.db.Get(txHashKey(txHash))
	if err != nil {
		return 0, false, nil
	}
	if len(raw) != 8 {
		return 0, false, fmt.Errorf("corrupt transaction hash index entry: %d bytes", len(raw))
	}
	return decodeUint64(raw), true, nil
}

// BackfillTransactionIndex populates the transaction-hash index (see
// AddBlock) for every block that was committed before the index existed.
// Idempotent and safe to call on every node startup: it checks
// txIndexBackfillDoneKey first and returns immediately once already done,
// so this only does real work exactly once per node, the first time it
// starts running this code. If it's interrupted (crash, restart) before
// completing, the done marker was never written, so the next startup
// simply redoes the whole scan from height 1 -- individual entries are
// idempotent to rewrite, so this is wasted work, not incorrect work, and
// at this chain's current size that's a low single-digit-seconds cost, not
// a real concern. Returns the number of transactions indexed (0 if it had
// already run) for startup logging.
func (bc *Blockchain) BackfillTransactionIndex() (int, error) {
	bc.mu.Lock()
	defer bc.mu.Unlock()

	if done, err := bc.db.Get(txIndexBackfillDoneKey); err == nil && len(done) > 0 {
		return 0, nil
	}

	indexed := 0
	for height := uint64(1); height <= bc.height; height++ {
		hash, ok := bc.heights[height]
		if !ok {
			continue
		}
		block, err := bc.GetBlockByHash(hash)
		if err != nil || block == nil {
			continue
		}
		for _, tx := range block.Transactions {
			if tx == nil {
				continue
			}
			txHashBytes, hashErr := tx.Hash()
			if hashErr != nil {
				continue
			}
			if err := bc.db.Put(txHashKey(txHashBytes), encodeUint64(height)); err != nil {
				return indexed, fmt.Errorf("backfill transaction hash index at height %d: %w", height, err)
			}
			indexed++
		}
	}

	if err := bc.db.Put(txIndexBackfillDoneKey, []byte{1}); err != nil {
		return indexed, fmt.Errorf("mark transaction hash index backfill done: %w", err)
	}
	return indexed, nil
}

func (bc *Blockchain) Tip() []byte {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	return cloneBytes(bc.tip)
}

// LastTimestamp returns the timestamp recorded for the most recently persisted block.
func (bc *Blockchain) LastTimestamp() int64 {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	return bc.lastTimestamp
}

// GenesisHash returns a copy of the canonical genesis block hash.
func (bc *Blockchain) GenesisHash() []byte {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	return cloneBytes(bc.genesis)
}

// PatchTipStateRoot rewrites the current tip block's declared StateRoot and
// re-persists it under the resulting new hash. This is an operator recovery
// primitive: it lets an intentional, already-applied state correction (for
// example Node.ReplaceValidatorSet) become the canonical baseline that
// Node.ensurePendingStateMatchesCommittedHeadLocked's startup check compares
// pending state against, instead of being treated as drift and silently
// reverted on the node's next restart. (A live-running node no longer needs
// this to fold the correction into its own very next self-proposed block --
// Node.resetDriftUnlessSelfProposedLocked lets a node's own pending state
// flow into a block it proposes itself. This primitive still matters when
// the correction was made with the node stopped, e.g. via a one-off
// recovery binary, and needs to survive the following restart, since
// startup has no "self-proposed" block to compare against.) It only ever
// touches the current tip block; it does not rewrite chain history below
// the tip, and the old block bytes are left in place under their original
// hash (unreferenced, harmless) rather than deleted.
func (bc *Blockchain) PatchTipStateRoot(newStateRoot []byte) error {
	bc.mu.Lock()
	defer bc.mu.Unlock()

	if bc.height == 0 {
		return fmt.Errorf("cannot patch the genesis block")
	}

	oldHash := cloneBytes(bc.tip)
	blockBytes, err := bc.db.Get(oldHash)
	if err != nil {
		return fmt.Errorf("load tip block: %w", err)
	}
	var block types.Block
	if err := json.Unmarshal(blockBytes, &block); err != nil {
		return fmt.Errorf("decode tip block: %w", err)
	}
	if block.Header == nil {
		return fmt.Errorf("tip block missing header")
	}

	block.Header.StateRoot = cloneBytes(newStateRoot)
	newHash, err := block.Header.Hash()
	if err != nil {
		return fmt.Errorf("hash patched block: %w", err)
	}
	newBlockBytes, err := json.Marshal(&block)
	if err != nil {
		return fmt.Errorf("marshal patched block: %w", err)
	}

	height := bc.height
	if err := bc.db.Put(newHash, newBlockBytes); err != nil {
		return fmt.Errorf("store patched block: %w", err)
	}
	if err := bc.db.Put(tipKey, newHash); err != nil {
		return fmt.Errorf("store tip: %w", err)
	}
	if err := bc.db.Put(heightKey(height), newHash); err != nil {
		return fmt.Errorf("store height index: %w", err)
	}
	if err := bc.db.Put(hashKey(newHash), encodeUint64(height)); err != nil {
		return fmt.Errorf("store hash index: %w", err)
	}

	bc.tip = cloneBytes(newHash)
	bc.heights[height] = cloneBytes(newHash)

	fmt.Printf("Patched tip block header at height %d. Old hash: %x New hash: %x\n", height, oldHash, newHash)
	return nil
}

func createGenesisBlock(db storage.Database) (*types.Block, error) {
	if db == nil {
		return nil, fmt.Errorf("create genesis block: database must not be nil")
	}

	header := &types.BlockHeader{
		Height:    0,
		Timestamp: 1672531200,
		PrevHash:  []byte{},
		TxRoot:    gethtypes.EmptyRootHash.Bytes(),
	}
	stateTrie, err := trie.NewTrie(db, nil)
	if err != nil {
		return nil, fmt.Errorf("init state trie: %w", err)
	}
	manager := state.NewManager(stateTrie)
	if err := manager.SetStateVersion(state.StateVersion); err != nil {
		return nil, fmt.Errorf("set state version: %w", err)
	}

	parentRoot := stateTrie.Root()
	newRoot, err := stateTrie.Commit(parentRoot, header.Height)
	if err != nil {
		return nil, fmt.Errorf("commit state trie: %w", err)
	}
	header.StateRoot = newRoot.Bytes()

	return types.NewBlock(header, []*types.Transaction{}), nil
}

func genesisFromSource(path string, allowAutogenesis bool, db storage.Database) (*types.Block, *genesis.GenesisSpec, error) {
	if path != "" {
		fmt.Printf("No genesis block found. Loading from %s.\n", path)
		spec, err := genesis.LoadGenesisSpec(path)
		if err != nil {
			return nil, nil, err
		}
		block, finalize, err := genesis.BuildGenesisFromSpec(spec, db)
		if err != nil {
			return nil, nil, err
		}
		hash, err := block.Header.Hash()
		if err != nil {
			return nil, nil, fmt.Errorf("hash genesis: %w", err)
		}
		if len(hash) < 8 {
			return nil, nil, fmt.Errorf("genesis hash too short: %d", len(hash))
		}
		derivedID := binary.BigEndian.Uint64(hash[:8])
		if spec.ChainID != nil && *spec.ChainID != derivedID {
			return nil, nil, fmt.Errorf("chainId mismatch: spec=%d derived=%d", *spec.ChainID, derivedID)
		}
		if finalize != nil {
			if err := finalize(); err != nil {
				return nil, nil, err
			}
		}
		return block, spec, nil
	}

	if !allowAutogenesis {
		fmt.Println("No genesis configuration found and autogenesis disabled; refusing to create an unsafe default genesis.")
		return nil, nil, fmt.Errorf("genesis is required; provide a vetted genesis file or enable the autogenesis override for development use only")
	}

	fmt.Println("Autogenesis override enabled (dev mode); creating ephemeral genesis block.")
	block, err := createGenesisBlock(db)
	if err != nil {
		return nil, nil, err
	}
	return block, nil, nil
}

func rebuildGenesisState(db storage.Database, genesisPath string) error {
	trimmed := strings.TrimSpace(genesisPath)
	if trimmed == "" {
		return fmt.Errorf("cannot rebuild genesis state without a genesis file path")
	}

	spec, err := genesis.LoadGenesisSpec(trimmed)
	if err != nil {
		return fmt.Errorf("load genesis spec: %w", err)
	}

	block, finalize, err := genesis.BuildGenesisFromSpec(spec, db)
	if err != nil {
		return fmt.Errorf("rebuild genesis block: %w", err)
	}
	if finalize != nil {
		if err := finalize(); err != nil {
			return fmt.Errorf("commit rebuilt genesis state: %w", err)
		}
	}

	storedHash, err := db.Get(genesisKey)
	if err != nil {
		return fmt.Errorf("load stored genesis hash: %w", err)
	}
	rebuiltHash, err := block.Header.Hash()
	if err != nil {
		return fmt.Errorf("hash rebuilt genesis block: %w", err)
	}
	if !bytes.Equal(storedHash, rebuiltHash) {
		return fmt.Errorf("rebuilt genesis hash mismatch: stored=%x rebuilt=%x", storedHash, rebuiltHash)
	}
	return nil
}

// isKeyNotFound says whether a store's Get failed because the key is not there. The two stores report it with their own
// errors ("leveldb: not found" and "not found"), neither exported in a form both can be tested against, so the text is what
// is compared; any other failure is a fault and is never taken for an empty store.
func isKeyNotFound(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "not found")
}

func persistGenesisBlock(db storage.Database, genesis *types.Block) ([]byte, error) {
	if genesis == nil {
		return nil, fmt.Errorf("genesis block is nil")
	}
	if genesis.Header == nil {
		return nil, fmt.Errorf("genesis block missing header")
	}

	genesisBytes, err := json.Marshal(genesis)
	if err != nil {
		return nil, fmt.Errorf("marshal genesis: %w", err)
	}

	genesisHash, err := genesis.Header.Hash()
	if err != nil {
		return nil, fmt.Errorf("hash genesis: %w", err)
	}

	// One batch: the genesis block, its key, the tip, the height and the indexes are written together or not at all, so a fault
	// part-way cannot leave a tip without a height (ledger PL-BC-R6-08, the eighth outside review, item 20).
	batch := db.NewBatch()
	puts := []struct {
		what  string
		key   []byte
		value []byte
	}{
		{"genesis block", genesisHash, genesisBytes},
		{"genesis hash", genesisKey, genesisHash},
		{"tip", tipKey, genesisHash},
		{"height", heightKeyName, encodeUint64(0)},
		{"height index", heightKey(0), genesisHash},
		{"hash index", hashKey(genesisHash), encodeUint64(0)},
		{"genesis timestamp", lastTimestampKey, encodeInt64(genesis.Header.Timestamp)},
	}
	for _, p := range puts {
		if err := batch.Put(p.key, p.value); err != nil {
			return nil, fmt.Errorf("store %s: %w", p.what, err)
		}
	}
	if err := batch.Write(); err != nil {
		return nil, fmt.Errorf("store the genesis block: %w", err)
	}

	return genesisHash, nil
}

func (bc *Blockchain) CurrentHeader() *types.BlockHeader {
	bc.mu.RLock()
	defer bc.mu.RUnlock()

	// A more robust implementation would handle the case where tip is nil
	block, _ := bc.GetBlockByHash(bc.tip)
	if block != nil {
		return block.Header
	}
	return nil
}

// ChainID returns the identifier derived from the genesis block hash.
func (bc *Blockchain) ChainID() uint64 {
	return bc.chainID
}

// Height returns the last committed block height.
func (bc *Blockchain) Height() uint64 {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	return bc.height
}

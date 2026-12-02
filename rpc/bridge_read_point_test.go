package rpc

import (
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"regexp"
	"testing"
)

// ledger PL-BC-R6-08 and the seventh outside review: every bridge read says which committed block it was read from, so a
// client that makes several reads, or asks several nodes, can tell whether two answers belong to one block.

var blockHashShape = regexp.MustCompile(`^0x[0-9a-f]{64}$`)

func commitOneBlock(t *testing.T, env *testEnv) (uint64, string) {
	t.Helper()
	block, err := env.node.CreateBlock(nil)
	if err != nil {
		t.Fatalf("CreateBlock: %v", err)
	}
	if err := env.node.CommitBlock(block); err != nil {
		t.Fatalf("CommitBlock: %v", err)
	}
	hash, err := block.Header.Hash()
	if err != nil {
		t.Fatalf("block hash: %v", err)
	}
	return block.Header.Height, "0x" + hex.EncodeToString(hash)
}

type readPointFields struct {
	ReadHeight    *uint64 `json:"readHeight"`
	ReadBlockHash *string `json:"readBlockHash"`
}

func decodeReadPoint(t *testing.T, name string, raw json.RawMessage) (uint64, string) {
	t.Helper()
	var p readPointFields
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("%s: %v (%s)", name, err, raw)
	}
	if p.ReadHeight == nil || p.ReadBlockHash == nil {
		t.Fatalf("%s carries no readHeight or readBlockHash: %s", name, raw)
	}
	return *p.ReadHeight, *p.ReadBlockHash
}

// headOfEnv is the committed head of the test node: its height and its header hash in the form the reads use.
func headOfEnv(t *testing.T, env *testEnv) (uint64, string) {
	t.Helper()
	head := env.node.Chain().CurrentHeader()
	if head == nil {
		t.Fatalf("a test node has no head")
	}
	hash, err := head.Hash()
	if err != nil {
		t.Fatalf("head hash: %v", err)
	}
	return head.Height, "0x" + hex.EncodeToString(hash)
}

// bridgeReadsWithoutLocks makes the three reads that need no stored lock and commits nothing.
func bridgeReadsWithoutLocks(t *testing.T, env *testEnv) map[string]json.RawMessage {
	t.Helper()
	out := map[string]json.RawMessage{}
	status, rpcErr := callRPC(t, env, func(w *httptest.ResponseRecorder, req *RPCRequest) {
		env.server.handleBridgeStatus(w, env.newRequest(), req)
	})
	if rpcErr != nil {
		t.Fatalf("bridge_getStatus: %+v", rpcErr)
	}
	out["bridge_getStatus"] = status
	list, rpcErr := bridgeCall(t, env, "bridge_listLocks")
	if rpcErr != nil {
		t.Fatalf("bridge_listLocks: %+v", rpcErr)
	}
	out["bridge_listLocks"] = list
	release, rpcErr := bridgeCall(t, env, "bridge_getRelease", raw(`"aabb"`))
	if rpcErr != nil {
		t.Fatalf("bridge_getRelease: %+v", rpcErr)
	}
	out["bridge_getRelease"] = release
	return out
}

// allFourBridgeReads stores two locks in a committed block first (a bridge read shows the committed state of a block, not
// what the node holds on top of it, so a seeded lock is read only after a block carries it) and then makes the four reads,
// all of them at the head that block made.
func allFourBridgeReads(t *testing.T, env *testEnv) map[string]json.RawMessage {
	t.Helper()
	seedBridgeLocks(t, env, 2)
	out := bridgeReadsWithoutLocks(t, env)
	lock, rpcErr := bridgeCall(t, env, "bridge_getLock", raw(`1`))
	if rpcErr != nil {
		t.Fatalf("bridge_getLock: %+v", rpcErr)
	}
	out["bridge_getLock"] = lock
	return out
}

// The eighth outside review, item 19: every answer also says the height its rules were evaluated at, the block after the one its
// state was read from, as a number that is present (not absent) in all four.
func TestEveryBridgeReadNamesTheHeightOfItsRules(t *testing.T) {
	env := newTestEnv(t)
	for round := 0; round <= 2; round++ {
		if round > 0 {
			commitOneBlock(t, env)
		}
		for name, result := range allFourBridgeReads(t, env) {
			var p struct {
				ReadHeight      *uint64 `json:"readHeight"`
				EffectiveHeight *uint64 `json:"effectiveHeight"`
			}
			if err := json.Unmarshal(result, &p); err != nil {
				t.Fatalf("%s: %v (%s)", name, err, result)
			}
			if p.ReadHeight == nil || p.EffectiveHeight == nil {
				t.Fatalf("round %d: %s carries no readHeight or no effectiveHeight: %s", round, name, result)
			}
			if *p.EffectiveHeight != *p.ReadHeight+1 {
				t.Errorf("round %d: %s: effectiveHeight %d, readHeight %d: the rules are those of the next block", round, name, *p.EffectiveHeight, *p.ReadHeight)
			}
		}
	}
}

func TestEveryBridgeReadNamesTheCommittedBlock(t *testing.T) {
	env := newTestEnv(t)
	for round := 1; round <= 2; round++ {
		commitOneBlock(t, env)
		reads := allFourBridgeReads(t, env)
		wantHeight, wantHash := headOfEnv(t, env)
		if !blockHashShape.MatchString(wantHash) || wantHeight < uint64(round) {
			t.Fatalf("round %d: the head is %d %q", round, wantHeight, wantHash)
		}
		for name, result := range reads {
			h, hash := decodeReadPoint(t, name, result)
			if h != wantHeight || hash != wantHash {
				t.Errorf("round %d: %s names block %d %s, the chain head is %d %s", round, name, h, hash, wantHeight, wantHash)
			}
		}
	}
}

// Before any block above the genesis the point is the genesis block: height 0 and its hash, present, not absent.
func TestTheReadPointIsTheGenesisBlockBeforeTheFirstBlock(t *testing.T) {
	env := newTestEnv(t)
	head := env.node.Chain().CurrentHeader()
	if head == nil {
		t.Fatalf("a test node has no head")
	}
	hash, err := head.Hash()
	if err != nil {
		t.Fatal(err)
	}
	want := "0x" + hex.EncodeToString(hash)
	for name, result := range bridgeReadsWithoutLocks(t, env) {
		h, got := decodeReadPoint(t, name, result)
		if h != 0 || got != want || !blockHashShape.MatchString(got) {
			t.Errorf("%s before any block names %d %q, want 0 and the genesis hash %s", name, h, got, want)
		}
	}
}

// The original fields of every answer are still there.
func TestTheOriginalFieldsOfTheBridgeReadsAreUnchanged(t *testing.T) {
	env := newTestEnv(t)
	commitOneBlock(t, env)
	reads := allFourBridgeReads(t, env)
	for name, keys := range map[string][]string{
		"bridge_getStatus":  {"active", "activationHeight", "escrowAddress", "lockedWei", "nextLockId", "maxLockWei", "destinations", "lockSenders"},
		"bridge_getLock":    {"id", "sender", "amountWei", "destChain", "dest", "height", "token"},
		"bridge_listLocks":  {"locks", "lastLockId"},
		"bridge_getRelease": {"burnId", "status", "recipient", "amountWei", "height", "executableAt"},
	} {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(reads[name], &m); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, k := range keys {
			if _, ok := m[k]; !ok {
				t.Errorf("%s lost the field %q: %s", name, k, reads[name])
			}
		}
	}
}

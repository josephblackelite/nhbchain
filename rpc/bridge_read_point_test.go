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

func allFourBridgeReads(t *testing.T, env *testEnv) map[string]json.RawMessage {
	t.Helper()
	out := map[string]json.RawMessage{}
	status, rpcErr := callRPC(t, env, func(w *httptest.ResponseRecorder, req *RPCRequest) {
		env.server.handleBridgeStatus(w, env.newRequest(), req)
	})
	if rpcErr != nil {
		t.Fatalf("bridge_getStatus: %+v", rpcErr)
	}
	out["bridge_getStatus"] = status
	seedBridgeLocks(t, env, 2)
	lock, rpcErr := bridgeCall(t, env, "bridge_getLock", raw(`1`))
	if rpcErr != nil {
		t.Fatalf("bridge_getLock: %+v", rpcErr)
	}
	out["bridge_getLock"] = lock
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

func TestEveryBridgeReadNamesTheCommittedBlock(t *testing.T) {
	env := newTestEnv(t)
	for round := 1; round <= 2; round++ {
		wantHeight, wantHash := commitOneBlock(t, env)
		if !blockHashShape.MatchString(wantHash) {
			t.Fatalf("round %d: block hash %q", round, wantHash)
		}
		for name, result := range allFourBridgeReads(t, env) {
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
	for name, result := range allFourBridgeReads(t, env) {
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

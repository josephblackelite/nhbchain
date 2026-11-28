package rpc

import (
	"encoding/json"
	"math/big"
	"net/http/httptest"
	"strings"
	"testing"

	"nhbchain/core"
)

// bridgeStatusJSON installs the settings on the test node and returns the raw answer of bridge_getStatus.
func bridgeStatusJSON(t *testing.T, params core.BridgeParams, maxLock *big.Int) []byte {
	t.Helper()
	env := newTestEnv(t)
	params.FromHeight, params.Threshold = 1, 2
	params.MaxReleaseWei, params.WindowBlocks, params.WindowCapWei = big.NewInt(1_000), 1_000, big.NewInt(5_000)
	params.Signers = [][20]byte{{1}, {2}, {3}}
	params.Guardian[19] = 0x99
	params.Destinations = []core.BridgeDestination{{Chain: "eip155:8453", Token: [20]byte{0x22}}}
	env.node.SetBridgeAndAmm(core.BridgeSettings{ActivationHeight: 1, MaxLockWei: maxLock, Params: []core.BridgeParams{params}}, core.AmmSettings{})
	result, rpcErr := callRPC(t, env, func(w *httptest.ResponseRecorder, req *RPCRequest) {
		env.server.handleBridgeStatus(w, env.newRequest(), req)
	})
	if rpcErr != nil {
		t.Fatalf("bridge_getStatus: %+v", rpcErr)
	}
	return result
}

// The status carries the lock senders in force and whether the bridge is open to every address (owner's order of 2026-11-26),
// and reads "" for no per-lock cap, never "0": a cap of zero refuses every lock and must not read like no cap.
func TestBridgeGetStatusListsTheLockSendersAndTheLockCap(t *testing.T) {
	listed := core.BridgeParams{LockSenders: [][20]byte{{0xA1}, {0xB2}}}
	var got bridgeStatusResult
	raw := bridgeStatusJSON(t, listed, nil)
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.AnyLockSender || len(got.LockSenders) != 2 || got.LockSenders[0] == "" || got.LockSenders[0] == got.LockSenders[1] {
		t.Fatalf("the status shows lockSenders %v anyLockSender %v, want two addresses and not open", got.LockSenders, got.AnyLockSender)
	}
	if !strings.HasPrefix(got.LockSenders[0], "nhb1") {
		t.Fatalf("a lock sender reads %q, want an nhb1 address like the signers", got.LockSenders[0])
	}
	if !strings.Contains(string(raw), `"anyLockSender":false`) || !strings.Contains(string(raw), `"lockSenders":["nhb1`) {
		t.Fatalf("the JSON does not carry the list: %s", raw)
	}
	if got.MaxLockWei != "" || !strings.Contains(string(raw), `"maxLockWei":""`) {
		t.Fatalf("no cap reads %q in %s, want an empty string", got.MaxLockWei, raw)
	}

	open := bridgeStatusJSON(t, core.BridgeParams{AnyLockSender: true}, big.NewInt(0))
	got = bridgeStatusResult{}
	if err := json.Unmarshal(open, &got); err != nil {
		t.Fatal(err)
	}
	if !got.AnyLockSender || got.LockSenders == nil || len(got.LockSenders) != 0 || !strings.Contains(string(open), `"lockSenders":[]`) {
		t.Fatalf("an open bridge shows lockSenders %v anyLockSender %v in %s, want an empty list and true", got.LockSenders, got.AnyLockSender, open)
	}
	if got.MaxLockWei != "0" {
		t.Fatalf("a cap of zero reads %q, want \"0\" (it refuses every lock, which is not the same as no cap)", got.MaxLockWei)
	}

	capped := bridgeStatusJSON(t, core.BridgeParams{AnyLockSender: true}, big.NewInt(77))
	got = bridgeStatusResult{}
	if err := json.Unmarshal(capped, &got); err != nil || got.MaxLockWei != "77" {
		t.Fatalf("a cap of 77 reads %q (%v)", got.MaxLockWei, err)
	}
}

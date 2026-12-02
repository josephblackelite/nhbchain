package rpc

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"nhbchain/core"
)

// Read-only views of single bridge locks and release records (ledger PL-BC-C): bridge_getLock, bridge_listLocks and
// bridge_getRelease. Anonymous like bridge_getStatus: they report what the chain holds, change nothing and add no
// setting. A client learns from them what was locked and what became of a burn id.

type bridgeLockResult struct {
	ID        uint64 `json:"id"`
	Sender    string `json:"sender"`
	AmountWei string `json:"amountWei"`
	DestChain string `json:"destChain"`
	Dest      string `json:"dest"`
	Height    uint64 `json:"height"`
	// Token is the token contract on destChain the lock was made for ("" for a record written without one).
	Token string `json:"token"`
}

// bridgeReadPointResult says which committed block an answer was read from: the height of the newest block whose state the
// answer reflects, and its header hash (0x and 64 hex digits; the genesis block is height 0). Two answers belong to one block
// exactly when both fields are equal (ledger PL-BC-R6-08, the seventh outside review). It is part of every bridge read.
//
// EffectiveHeight is the height the RULES of the answer were evaluated at, readHeight + 1: the state is block readHeight's
// committed state, but which rotation is in force, the window and its usage, "active", "paused" and "due" are what the next
// block would see (ledger PL-BC-R6-08, the eighth outside review, item 19).
type bridgeReadPointResult struct {
	ReadHeight      uint64 `json:"readHeight"`
	ReadBlockHash   string `json:"readBlockHash"`
	EffectiveHeight uint64 `json:"effectiveHeight"`
}

func readPointResult(p core.BridgeReadPoint) bridgeReadPointResult {
	return bridgeReadPointResult{ReadHeight: p.Height, ReadBlockHash: p.BlockHash, EffectiveHeight: p.EffectiveHeight}
}

// bridgeLockReadResult is one lock with the block it was read at (a lock inside a listing carries no point of its own: the
// listing has one).
type bridgeLockReadResult struct {
	bridgeLockResult
	bridgeReadPointResult
}

type bridgeLocksResult struct {
	Locks []bridgeLockResult `json:"locks"`
	// LastLockID is the id of the newest lock (0 when there is none): more are waiting when the last one listed is below it.
	LastLockID uint64 `json:"lastLockId"`
	bridgeReadPointResult
}

type bridgeReleaseResult struct {
	BurnID       string `json:"burnId"`
	Status       string `json:"status"`
	Recipient    string `json:"recipient"`
	AmountWei    string `json:"amountWei"`
	Height       uint64 `json:"height"`
	ExecutableAt uint64 `json:"executableAt"`
	bridgeReadPointResult
}

func bridgeLockToResult(v core.BridgeLockView) bridgeLockResult {
	return bridgeLockResult{ID: v.ID, Sender: v.Sender, AmountWei: weiOrZero(v.AmountWei), DestChain: v.DestChain, Dest: v.Dest, Height: v.Height, Token: v.Token}
}

// bridgeUintParam reads one JSON number or decimal string as an unsigned integer (an id or a count).
func bridgeUintParam(raw json.RawMessage) (uint64, error) {
	text := strings.TrimSpace(string(raw))
	if strings.HasPrefix(text, `"`) {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return 0, err
		}
		text = strings.TrimSpace(s)
	}
	if text == "" {
		return 0, errors.New("empty")
	}
	return strconv.ParseUint(text, 10, 64)
}

func (s *Server) handleBridgeGetLock(w http.ResponseWriter, _ *http.Request, req *RPCRequest) {
	if len(req.Params) != 1 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "expected [lockId]", nil)
		return
	}
	id, err := bridgeUintParam(req.Params[0])
	if err != nil || id == 0 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "lockId must be a positive integer", nil)
		return
	}
	view, point, err := s.node.BridgeLockAt(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "failed to read the lock", err.Error())
		return
	}
	if view == nil {
		writeError(w, http.StatusNotFound, req.ID, codeInvalidParams, "no such lock", nil)
		return
	}
	writeResult(w, req.ID, bridgeLockReadResult{bridgeLockResult: bridgeLockToResult(*view), bridgeReadPointResult: readPointResult(point)})
}

// handleBridgeListLocks answers bridge_listLocks: params [] or [afterId] or [afterId, limit].
func (s *Server) handleBridgeListLocks(w http.ResponseWriter, _ *http.Request, req *RPCRequest) {
	if len(req.Params) > 2 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "expected [afterId, limit]", nil)
		return
	}
	var after uint64
	limit := 0
	if len(req.Params) >= 1 {
		v, err := bridgeUintParam(req.Params[0])
		if err != nil {
			writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "afterId must be a non-negative integer", nil)
			return
		}
		after = v
	}
	if len(req.Params) == 2 {
		v, err := bridgeUintParam(req.Params[1])
		if err != nil || v == 0 {
			writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "limit must be a positive integer", nil)
			return
		}
		if v > core.BridgeListLocksMax {
			v = core.BridgeListLocksMax
		}
		limit = int(v)
	}
	locks, last, point, err := s.node.BridgeLocksAfterAt(after, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "failed to list the locks", err.Error())
		return
	}
	out := bridgeLocksResult{Locks: make([]bridgeLockResult, 0, len(locks)), LastLockID: last, bridgeReadPointResult: readPointResult(point)}
	for _, l := range locks {
		out.Locks = append(out.Locks, bridgeLockToResult(l))
	}
	writeResult(w, req.ID, out)
}

// handleBridgeGetRelease answers bridge_getRelease: params [burnIdHex], with or without a 0x prefix.
func (s *Server) handleBridgeGetRelease(w http.ResponseWriter, _ *http.Request, req *RPCRequest) {
	if len(req.Params) != 1 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "expected [burnIdHex]", nil)
		return
	}
	var text string
	if json.Unmarshal(req.Params[0], &text) != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "burnId must be a hex string", nil)
		return
	}
	text = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(text), "0x"), "0X")
	id, err := hex.DecodeString(text)
	if err != nil || len(id) == 0 || len(id) > 64 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "burnId must be 1 to 64 bytes of hex", nil)
		return
	}
	view, point, err := s.node.BridgeReleaseAt(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "failed to read the release", err.Error())
		return
	}
	writeResult(w, req.ID, bridgeReleaseResult{
		BurnID: view.BurnID, Status: view.Status, Recipient: view.Recipient, AmountWei: weiOrZero(view.AmountWei),
		Height: view.Height, ExecutableAt: view.ExecutableAt, bridgeReadPointResult: readPointResult(point),
	})
}

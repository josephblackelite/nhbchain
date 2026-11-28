package rpc

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"nhbchain/crypto"
	"nhbchain/storage"

	"nhbchain/core"
)

// Ledger PL-EXT-107 (bug-bounty report of Fauzi Susanto, 2026-11-26): the public
// method nhb_getSlashingEvents deep-copied every event the node's log holds
// (up to 120,000) for each call and filtered afterwards, so the cost of a call
// followed the size of the log while the answer was usually empty. The fix reads
// through Node.EventsMatching, which filters first. What these tests pin: the
// answer's shape on a node with no penalty events is what it always was, and
// the handler never goes back to the copy-everything call.

func TestGetSlashingEventsOnANodeWithNoPenaltiesAnswersTheEmptyShape(t *testing.T) {
	db := storage.NewMemDB()
	t.Cleanup(func() { db.Close() })
	key, err := crypto.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	node, err := core.NewNode(db, key, "", true, false)
	if err != nil {
		t.Fatalf("new node: %v", err)
	}
	server := newTestServer(t, node, nil, ServerConfig{})

	recorder := httptest.NewRecorder()
	server.handleGetSlashingEvents(recorder, httptest.NewRequest(http.MethodPost, "/", nil), &RPCRequest{ID: 1})
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	var resp struct {
		Result struct {
			Events     []map[string]string `json:"events"`
			TotalCount int                 `json:"totalCount"`
		} `json:"result"`
		Error *RPCError `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Error != nil {
		t.Fatalf("rpc error: %+v", resp.Error)
	}
	if resp.Result.Events == nil || len(resp.Result.Events) != 0 || resp.Result.TotalCount != 0 {
		t.Fatalf("answer = %+v, want events [] and totalCount 0 (an empty list, not null)", resp.Result)
	}
	if !strings.Contains(recorder.Body.String(), `"events":[]`) {
		t.Fatalf("body = %s, want the events list written as []", recorder.Body.String())
	}
}

// The handler must read the log through the filter-first call, and no public
// read in this package may go back to Node.Events(), the copy of the whole log.
func TestSlashingEventsHandlerNeverCopiesTheWholeEventLog(t *testing.T) {
	src, err := os.ReadFile("explorer_handlers.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	start := strings.Index(text, "func (s *Server) handleGetSlashingEvents(")
	if start < 0 {
		t.Fatal("handleGetSlashingEvents not found")
	}
	end := strings.Index(text[start:], "\n}\n")
	if end < 0 {
		t.Fatal("end of handleGetSlashingEvents not found")
	}
	body := text[start : start+end]
	if !strings.Contains(body, "s.node.EventsMatching(events.TypePotsoPenaltyApplied, math.MaxInt)") {
		t.Fatal("the handler no longer reads every penalty event through EventsMatching with the penalty type (a smaller limit would drop events from the answer)")
	}
	if strings.Contains(body, ".Events()") {
		t.Fatal("the handler copies the whole log again through Events()")
	}
	if !strings.Contains(body, "evt.Type != events.TypePotsoPenaltyApplied") {
		t.Fatal("the exact type check is gone: the prefix match alone also admits longer type names")
	}

	callsEvents := regexp.MustCompile(`\.Events\(\)`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "//") {
				continue
			}
			if callsEvents.MatchString(line) && strings.Contains(line, "node.Events()") {
				t.Fatalf("%s:%d reads the whole event log with node.Events(): filter first with EventsMatching", f, i+1)
			}
		}
	}
}

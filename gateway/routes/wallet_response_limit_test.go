package routes

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// PL-EXT-182: the node's answer to the escrow lookup was read to its end with no
// limit and then decoded. It is now read up to walletResponseLimit: an answer of
// exactly that size is used, one byte more is refused (the caller gets a server
// error, none of the answer).

// escrowAnswerOfSize is the JSON-RPC answer to escrow_get, padded to exactly size bytes.
func escrowAnswerOfSize(id int64, size int) string {
	head := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"id":"escrow-1","payer":"nhb1payer","payee":"nhb1payee","status":"funded","token":"NHB","amount":"10","pad":"`, id)
	tail := `"}}`
	return head + strings.Repeat("a", size-len(head)-len(tail)) + tail
}

func wallLimitRouter(t *testing.T, escrowAnswer func(id int64) string) http.Handler {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req walletRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if req.Method == "escrow_get" {
			_, _ = w.Write([]byte(escrowAnswer(req.ID)))
			return
		}
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"alias":"alice","aliasId":"alias-1"}}`, req.ID)
	}))
	t.Cleanup(up.Close)
	target, err := url.Parse(up.URL)
	if err != nil {
		t.Fatalf("parse upstream url: %v", err)
	}
	wr, err := newWalletRoutes(target)
	if err != nil {
		t.Fatalf("newWalletRoutes: %v", err)
	}
	router := chi.NewRouter()
	wr.mount(router)
	return router
}

func TestEscrowAnswerAtTheLimitIsUsedAndOneByteOverIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(id int64) string
		ok     bool
	}{
		{"exactly the limit", func(id int64) string { return escrowAnswerOfSize(id, walletResponseLimit) }, true},
		{"one byte over", func(id int64) string { return escrowAnswerOfSize(id, walletResponseLimit+1) }, false},
		{"ten times the limit", func(id int64) string { return escrowAnswerOfSize(id, 10*walletResponseLimit) }, false},
		// A complete answer followed by spaces past the limit is cut where the limit is and would still
		// be whole JSON: it is refused for its size, not for what is left of it.
		{"a complete answer followed by spaces past the limit", func(id int64) string {
			return escrowAnswerOfSize(id, 300) + strings.Repeat(" ", walletResponseLimit)
		}, false},
	} {
		router := wallLimitRouter(t, tc.answer)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/wallet/escrows/escrow-1", nil))
		if tc.ok {
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"payer":"nhb1payer"`) {
				t.Fatalf("%s: status %d, body %.200s", tc.name, rec.Code, rec.Body.String())
			}
			continue
		}
		if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "aaaa") {
			t.Fatalf("%s: status %d (want 500), body %.200s", tc.name, rec.Code, rec.Body.String())
		}
	}
}

// The limit is what the gateway promises whoever runs it. The test above sizes its answers by the constant, so a raised constant
// would make it grow with it and pass: the value is written down here, and a change of the limit means changing this test on purpose.
func TestTheEscrowAnswerLimitIsOneMiB(t *testing.T) {
	if walletResponseLimit != 1<<20 {
		t.Fatalf("walletResponseLimit is %d, the documented limit is 1 MiB", walletResponseLimit)
	}
}

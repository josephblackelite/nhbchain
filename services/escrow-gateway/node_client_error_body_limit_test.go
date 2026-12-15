package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// PL-EXT-182: a failed answer of the node was read to its end with no limit and the whole of it was put
// into the error that is logged and returned to the caller. Only its first nodeErrorBodyLimit bytes are
// read now, and the error still names the method and the status.
func TestAFailedNodeAnswerIsReadOnlyUpToTheLimit(t *testing.T) {
	const marker = "TAIL-MARKER-"
	// keep is the size the error may carry of the answer. It is written here and not taken from
	// nodeErrorBodyLimit: a test that sizes its answer by the constant it checks cannot see the constant raised.
	const keep = 4 << 10
	// twice the size that may be kept as "a", then a marker, then six megabytes more
	body := strings.Repeat("a", 2*keep) + marker + strings.Repeat("b", 6<<20)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(node.Close)

	client := NewRPCNodeClient(node.URL, "")
	var out interface{}
	err := client.call(context.Background(), "nhb_getBalance", []interface{}{"x"}, &out)
	if err == nil {
		t.Fatalf("a failed answer was not reported as an error")
	}
	text := err.Error()
	if !strings.Contains(text, "nhb_getBalance") || !strings.Contains(text, "status=500") {
		t.Fatalf("the error lost the method or the status: %.200s", text)
	}
	if strings.Contains(text, marker) || len(text) > keep+200 {
		t.Fatalf("the error carries more of the answer than the limit allows (%d bytes)", len(text))
	}
	// the start of the answer is kept, up to the limit (a limit far below it is a change of the limit)
	if !strings.Contains(text, strings.Repeat("a", keep-100)) {
		t.Fatalf("the error carries less of the start of the answer than the limit allows (%d bytes)", len(text))
	}
}

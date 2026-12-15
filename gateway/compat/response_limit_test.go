package compat

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// PL-EXT-182: the answer of a service behind /rpc was read to its end with no limit,
// once for each call of a batch. It is now read up to maxUpstreamResponseBytes: an
// answer of exactly that size is relayed, one byte more is refused with a JSON-RPC
// error, and the gateway never holds more than the limit plus one byte of it.

// jsonStringOf returns a JSON string (valid JSON on its own) of exactly size bytes.
func jsonStringOf(size int) string {
	return `"` + strings.Repeat("a", size-2) + `"`
}

func dispatcherFor(t *testing.T, answer string) *Dispatcher {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(up.Close)
	base, err := url.Parse(up.URL)
	if err != nil {
		t.Fatalf("parse upstream: %v", err)
	}
	return NewDispatcher([]*Service{{Name: "lendingd", BaseURL: base}}, DefaultMappings)
}

const poolsCall = `{"jsonrpc":"2.0","id":7,"method":"lend_getPools","params":[]}`

func call(d *Dispatcher, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	d.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/rpc", strings.NewReader(body)))
	return rec
}

func TestAnswerAtTheLimitIsRelayedAndOneByteOverIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name    string
		size    int
		relayed bool
	}{
		{"a small answer", 100, true},
		{"exactly the limit", maxUpstreamResponseBytes, true},
		{"one byte over the limit", maxUpstreamResponseBytes + 1, false},
		{"four times the limit", 4 * maxUpstreamResponseBytes, false},
	} {
		rec := call(dispatcherFor(t, jsonStringOf(tc.size)), poolsCall)
		body := rec.Body.String()
		if tc.relayed {
			if !strings.Contains(body, `"result":"aaaa`) || strings.Contains(body, `"error"`) {
				t.Fatalf("%s: the answer was not relayed: %.200s", tc.name, body)
			}
			continue
		}
		if !strings.Contains(body, `"code":-32003`) || !strings.Contains(body, "larger than") || strings.Contains(body, "aaaa") {
			t.Fatalf("%s: expected a read error and none of the answer, got %.200s", tc.name, body)
		}
		if len(body) > 1024 {
			t.Fatalf("%s: the refusal is %d bytes long", tc.name, len(body))
		}
	}
}

// Each call of a batch is held to the limit on its own.
func TestEachCallOfABatchIsHeldToTheLimit(t *testing.T) {
	d := dispatcherFor(t, jsonStringOf(maxUpstreamResponseBytes+1))
	rec := call(d, "["+poolsCall+","+poolsCall+"]")
	body := rec.Body.String()
	if strings.Count(body, `"code":-32003`) != 2 || strings.Contains(body, "aaaa") {
		t.Fatalf("expected two read errors and none of the answers, got %.300s", body)
	}
}

// The limit is what the gateway promises whoever runs it. The tests above size their answers by the constant, so a raised constant
// would make them grow with it and pass: the value is written down here, and a change of the limit means changing this test on purpose.
func TestTheUpstreamAnswerLimitIsEightMiB(t *testing.T) {
	if maxUpstreamResponseBytes != 8<<20 {
		t.Fatalf("maxUpstreamResponseBytes is %d, the documented limit is 8 MiB", maxUpstreamResponseBytes)
	}
}

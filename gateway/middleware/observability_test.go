package middleware

import (
	"bytes"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
)

// PL-EXT-179: the observability middleware runs on the root of the router, ahead of
// the authenticator, and used to put the HTTP method of the request in a metric
// label as it came. The server accepts any token as a method, so a caller with no
// token could add a series to the request counter and the duration histogram for
// every method it made up, each one holding the whole method (up to the size of the
// header block), for the life of the process. The label now takes one of the nine
// standard methods or "OTHER".

func observabilityFixture(t *testing.T, logs *bytes.Buffer) (*Observability, http.Handler) {
	t.Helper()
	var logger *log.Logger
	if logs != nil {
		logger = log.New(logs, "", 0)
	}
	obs := NewObservability(ObservabilityConfig{Enabled: true, LogRequests: logs != nil}, logger)
	handler := obs.Middleware("root")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	return obs, handler
}

// methodLabels returns, for each of the two metrics the middleware keeps, the set of
// values the method label has taken.
func methodLabels(t *testing.T, obs *Observability) map[string][]string {
	t.Helper()
	families, err := obs.registry.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	out := map[string][]string{}
	for _, family := range families {
		seen := map[string]struct{}{}
		for _, metric := range family.GetMetric() {
			for _, pair := range metric.GetLabel() {
				if pair.GetName() == "method" {
					seen[pair.GetValue()] = struct{}{}
				}
			}
		}
		for value := range seen {
			out[family.GetName()] = append(out[family.GetName()], value)
		}
		sort.Strings(out[family.GetName()])
	}
	return out
}

func serve(handler http.Handler, method string) {
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Method = method // httptest.NewRequest refuses a made-up token, a server does not
	handler.ServeHTTP(httptest.NewRecorder(), req)
}

func TestMadeUpHTTPMethodsShareOneMetricSeries(t *testing.T) {
	obs, handler := observabilityFixture(t, nil)

	const madeUp = 500
	for i := 0; i < madeUp; i++ {
		serve(handler, fmt.Sprintf("VERB%d", i))
	}
	// The method of a request is case sensitive: a lower-case name is not a standard method.
	serve(handler, "get")
	serve(handler, strings.Repeat("M", 100_000))

	labels := methodLabels(t, obs)
	if len(labels) != 2 {
		t.Fatalf("expected the request counter and the duration histogram, got %v", labels)
	}
	for name, values := range labels {
		if len(values) != 1 || values[0] != otherMethod {
			t.Fatalf("%s: %d requests with %d different made-up methods produced %d method label values %q, want just %q", name, madeUp+2, madeUp+2, len(values), shortList(values), otherMethod)
		}
	}
}

func TestStandardHTTPMethodsKeepTheirLabel(t *testing.T) {
	obs, handler := observabilityFixture(t, nil)
	standard := []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "CONNECT", "OPTIONS", "TRACE"}
	for _, method := range standard {
		serve(handler, method)
	}
	for name, values := range methodLabels(t, obs) {
		if strings.Join(values, ",") != strings.Join(sorted(standard), ",") {
			t.Fatalf("%s: the method labels are %v, want exactly the nine standard methods", name, values)
		}
	}
}

// The request log line takes the same bounded method: a caller that sends a method of a
// megabyte must not get a line of a megabyte written for it.
func TestLogLineDoesNotCarryAMadeUpMethod(t *testing.T) {
	var logs bytes.Buffer
	_, handler := observabilityFixture(t, &logs)
	serve(handler, "ATTACK"+strings.Repeat("Z", 5000))
	serve(handler, http.MethodPost)

	text := logs.String()
	if strings.Contains(text, "ATTACK") {
		t.Fatalf("the request log carries the made-up method: %.80q", text)
	}
	if !strings.Contains(text, "OTHER /x -> 204") || !strings.Contains(text, "POST /x -> 204") {
		t.Fatalf("the request log lost the lines it should keep: %q", text)
	}
}

func sorted(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func shortList(values []string) []string {
	if len(values) > 4 {
		return append(append([]string(nil), values[:4]...), "...")
	}
	return values
}

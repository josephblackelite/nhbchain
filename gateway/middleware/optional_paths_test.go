package middleware

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Ledger PL-EXT-104 point 18 (bug-bounty report of Khasbi Maulana, 2026-11-26): the optional-path test was a plain string
// prefix, so the entry /v1/lending/markets also let /v1/lending/marketsXYZ through without a token. An entry now covers the
// path itself and what lies below it on a path-segment boundary.

func TestPathUnderEntry(t *testing.T) {
	tests := []struct {
		path, entry string
		want        bool
	}{
		{"/v1/lending/markets", "/v1/lending/markets", true},
		{"/v1/lending/markets/", "/v1/lending/markets", true},
		{"/v1/lending/markets/get", "/v1/lending/markets", true},
		{"/v1/lending/markets/get/more", "/v1/lending/markets", true},
		{"/v1/lending/marketsXYZ", "/v1/lending/markets", false},
		{"/v1/lending/markets-evil", "/v1/lending/markets", false},
		{"/v1/lending/markets.json", "/v1/lending/markets", false},
		{"/v1/lending", "/v1/lending/markets", false},
		{"/v1/lending/accounts", "/v1/lending/markets", false},
		{"/v1/lendingXYZ", "/v1/lending", false},
		{"/v1/lending/x", "/v1/lending", true},
		{"/v1/lending/", "/v1/lending/", true},
		{"/v1/lending/x", "/v1/lending/", true},
		{"/v1/lendingXYZ", "/v1/lending/", false},
		{"/anything", "/", true},
		{"/anything", "", false},
		{"", "", false},
	}
	for _, tc := range tests {
		if got := pathUnderEntry(tc.path, tc.entry); got != tc.want {
			t.Fatalf("pathUnderEntry(%q, %q) = %v, want %v", tc.path, tc.entry, got, tc.want)
		}
	}
}

// Through the real middleware: only the listed path and what lies below it pass without a token.
func TestMiddlewareExemptsOnlyTheListedPathsAndWhatLiesBelowThem(t *testing.T) {
	cfg := AuthConfig{
		Enabled:        true,
		HMACSecret:     authTestSecret,
		AllowAnonymous: true,
		OptionalPaths:  []string{"/v1/lending/markets", "/v1/lending/markets/get"},
	}
	auth := NewAuthenticator(cfg, log.New(io.Discard, "", 0))
	handler := auth.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	status := func(path string) int {
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, path, nil))
		return res.Code
	}
	for _, path := range []string{"/v1/lending/markets", "/v1/lending/markets/get", "/v1/lending/markets/get/1"} {
		if got := status(path); got != http.StatusOK {
			t.Fatalf("%s without a token = %d, want 200 (listed)", path, got)
		}
	}
	for _, path := range []string{"/v1/lending/marketsXYZ", "/v1/lending/markets-evil", "/v1/lending/accounts", "/v1/lending"} {
		if got := status(path); got != http.StatusUnauthorized {
			t.Fatalf("%s without a token = %d, want 401 (not listed)", path, got)
		}
	}
}

// Every entry counts, not only the first: an unrelated second entry exempts its own path and nothing longer.
func TestMiddlewareReadsEveryOptionalEntry(t *testing.T) {
	cfg := AuthConfig{
		Enabled:        true,
		HMACSecret:     authTestSecret,
		AllowAnonymous: true,
		OptionalPaths:  []string{"/v1/lending/markets", "/v1/gov/params"},
	}
	auth := NewAuthenticator(cfg, log.New(io.Discard, "", 0))
	handler := auth.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	status := func(path string) int {
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, path, nil))
		return res.Code
	}
	if got := status("/v1/gov/params"); got != http.StatusOK {
		t.Fatalf("/v1/gov/params without a token = %d, want 200 (the second entry)", got)
	}
	if got := status("/v1/gov/paramsX"); got != http.StatusUnauthorized {
		t.Fatalf("/v1/gov/paramsX without a token = %d, want 401", got)
	}
}

package identitygateway

import (
	"os"
	"strings"
	"testing"
	"time"
)

// Ledger PL-EXT-104 point 14 (bug-bounty report of Khasbi Maulana, 2026-11-26): a signed request to the identity gateway has
// no nonce, so it can be replayed until its timestamp leaves the allowed window, and the window came from the environment
// with no upper limit; the listener serves plain HTTP on every interface unless told otherwise. The entry point now caps the
// window at its default and says at start-up when the listener is reachable from other hosts.

func TestClampTimestampSkew(t *testing.T) {
	tests := []struct {
		in, want time.Duration
	}{
		{0, defaultSkew},
		{-time.Minute, defaultSkew},
		{time.Second, time.Second},
		{time.Minute, time.Minute},
		{MaxTimestampSkew, MaxTimestampSkew},
		{MaxTimestampSkew + time.Nanosecond, MaxTimestampSkew},
		{time.Hour, MaxTimestampSkew},
		{24 * time.Hour, MaxTimestampSkew},
	}
	for _, tc := range tests {
		if got := ClampTimestampSkew(tc.in); got != tc.want {
			t.Fatalf("ClampTimestampSkew(%s) = %s, want %s", tc.in, got, tc.want)
		}
	}
	if MaxTimestampSkew != 5*time.Minute {
		t.Fatalf("MaxTimestampSkew = %s, want 5m (the default window)", MaxTimestampSkew)
	}
}

func TestPlainHTTPWarning(t *testing.T) {
	quiet := []string{"127.0.0.1:8095", "localhost:8095", "[::1]:8095", "127.5.5.5:1", "localhost"}
	for _, addr := range quiet {
		if got := PlainHTTPWarning(addr); got != "" {
			t.Fatalf("PlainHTTPWarning(%q) = %q, want no warning for a loopback address", addr, got)
		}
	}
	loud := []string{":8095", "0.0.0.0:8095", "[::]:8095", "10.0.0.7:8095", "203.0.113.9:80", "gateway.internal:8095", ""}
	for _, addr := range loud {
		got := PlainHTTPWarning(addr)
		if got == "" {
			t.Fatalf("PlainHTTPWarning(%q) gave no warning for an address other hosts can reach", addr)
		}
		if !strings.Contains(got, "plain HTTP") || !strings.Contains(got, "TLS") {
			t.Fatalf("PlainHTTPWarning(%q) = %q does not say it is plain HTTP and that TLS must be terminated in front", addr, got)
		}
	}
	if got := PlainHTTPWarning(":8095"); !strings.Contains(got, "all interfaces") {
		t.Fatalf("the warning for ':8095' does not say all interfaces: %q", got)
	}
}

// The entry point has no tests of its own; its source is read so that the two calls cannot be dropped, and so that the
// skew is not read from the environment without them.
func TestEntryPointUsesTheClampAndTheWarning(t *testing.T) {
	raw, err := os.ReadFile("cmd/identity-gateway/main.go")
	if err != nil {
		t.Fatalf("read the entry point: %v", err)
	}
	src := string(raw)
	if !strings.Contains(src, "identitygateway.ClampTimestampSkew(requestedSkew)") {
		t.Fatal("main.go does not pass the configured skew through ClampTimestampSkew")
	}
	if !strings.Contains(src, "TimestampSkew:    timestampSkew,") {
		t.Fatal("main.go does not hand the clamped skew to the server")
	}
	if !strings.Contains(src, "identitygateway.PlainHTTPWarning(listenAddr)") {
		t.Fatal("main.go does not print the plain-HTTP warning")
	}
}

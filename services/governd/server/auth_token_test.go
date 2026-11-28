package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"os"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"nhbchain/services/governd/config"
)

// Ledger PL-EXT-104 point 18 (bug-bounty report of Khasbi Maulana, 2026-11-26): the governance daemon looked an API token up in
// a plain map, which compares as it goes. These tests pin that the exact token is accepted and nothing else is, that no token
// list authenticates nobody, and that the comparison stays constant-time (the source is read for that: timing cannot be tested).

func govTokenContext(header, token string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs(header, token))
}

func TestGovdTokenCheckAcceptsTheExactTokenOnly(t *testing.T) {
	a := newAuthenticator(config.AuthConfig{APITokens: []string{"alpha-token-123456", " beta-token-7890123 "}})
	for _, ok := range []string{"alpha-token-123456", "beta-token-7890123"} {
		if !a.authenticateByToken(govTokenContext("authorization", "Bearer "+ok)) {
			t.Fatalf("the configured token %q was refused as a bearer token", ok)
		}
		if !a.authenticateByToken(govTokenContext("x-api-token", ok)) {
			t.Fatalf("the configured token %q was refused as x-api-token", ok)
		}
		if _, err := a.authenticate(govTokenContext("x-api-token", ok)); err != nil {
			t.Fatalf("authenticate refused the configured token %q: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"alpha-token-123457",  // same length, last byte differs
		"alpha-token-12345",   // a prefix
		"alpha-token-1234567", // longer
		"Alpha-token-123456",  // first byte differs
		"beta-token-78901234", // longer than a configured token
		"x",
	} {
		if a.authenticateByToken(govTokenContext("authorization", "Bearer "+bad)) {
			t.Fatalf("the token %q was accepted as a bearer token", bad)
		}
		if a.authenticateByToken(govTokenContext("x-api-token", bad)) {
			t.Fatalf("the token %q was accepted as x-api-token", bad)
		}
		if _, err := a.authenticate(govTokenContext("x-api-token", bad)); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("authenticate(%q) = %v, want Unauthenticated", bad, err)
		}
	}
	if a.authenticateByToken(metadata.NewIncomingContext(context.Background(), metadata.MD{})) {
		t.Fatal("a call with no credentials was accepted")
	}
	if (&authenticator{}).tokenKnown("anything") {
		t.Fatal("an authenticator with no tokens accepts a token")
	}
}

func TestGovdNoCredentialsConfiguredAuthenticatesNobody(t *testing.T) {
	a := newAuthenticator(config.AuthConfig{})
	if _, err := a.authenticate(govTokenContext("x-api-token", "anything")); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("authenticate with nothing configured = %v, want PermissionDenied", err)
	}
	// a client CA with no allowed names must authenticate nobody either (the lending daemon's PL-EXT-102 lesson)
	cert := &x509.Certificate{Subject: pkix.Name{CommonName: "anyone-the-client-ca-signed"}}
	state := tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}, VerifiedChains: [][]*x509.Certificate{{cert}}}
	ctx := peer.NewContext(context.Background(), &peer.Peer{AuthInfo: credentials.TLSInfo{State: state}})
	if a.authenticateByMTLS(ctx) {
		t.Fatal("a certificate was accepted although no common name is allowed")
	}
}

func TestGovdTokensAreComparedInConstantTime(t *testing.T) {
	raw, err := os.ReadFile("auth.go")
	if err != nil {
		t.Fatalf("read auth.go: %v", err)
	}
	src := string(raw)
	if !strings.Contains(src, "subtle.ConstantTimeCompare") {
		t.Fatal("auth.go does not use subtle.ConstantTimeCompare for API tokens")
	}
	if strings.Contains(src, "a.tokens[") {
		t.Fatal("auth.go looks an API token up in the map again (a.tokens[...]): the comparison must run over every token in constant time")
	}
}

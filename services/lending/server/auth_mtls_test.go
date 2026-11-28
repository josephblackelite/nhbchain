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
)

// Ledger PL-EXT-102 (bug-bounty report of Khasbi Maulana, 2026-11-26): with mutual TLS on and no allowed common names, any
// certificate from the client CA used to be accepted for every lending call, and API tokens were looked up in a plain map.
// These tests pin that a certificate authorizes nobody unless its common name is on the list, and that tokens are compared
// in constant time.

func noEnvToken(t *testing.T) {
	t.Helper()
	old, had := os.LookupEnv(envAPIToken)
	_ = os.Unsetenv(envAPIToken)
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(envAPIToken, old)
		}
	})
}

// peerWithCert is a context whose peer presented a TLS client certificate with the given common name (verified chain or not).
func peerWithCert(commonName string, verified bool) context.Context {
	cert := &x509.Certificate{Subject: pkix.Name{CommonName: commonName}}
	state := tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}
	if verified {
		state.VerifiedChains = [][]*x509.Certificate{{cert}}
	}
	return peer.NewContext(context.Background(), &peer.Peer{AuthInfo: credentials.TLSInfo{State: state}})
}

func TestMTLSWithNoAllowedNamesAuthenticatesNobody(t *testing.T) {
	noEnvToken(t)
	a := newAuthenticator(AuthConfig{MTLSRequired: true})
	for _, verified := range []bool{true, false} {
		ctx := peerWithCert("anyone-the-client-ca-signed", verified)
		if a.authenticateByMTLS(ctx) {
			t.Fatalf("verified=%v: a certificate was accepted although no common name is allowed", verified)
		}
		if _, err := a.authenticate(ctx); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("verified=%v: authenticate = %v, want Unauthenticated", verified, err)
		}
	}
	if a.commonNameAllowed("anything") {
		t.Fatal("commonNameAllowed accepts a name when the list is empty")
	}
}

func TestMTLSAcceptsOnlyTheNamedClients(t *testing.T) {
	noEnvToken(t)
	a := newAuthenticator(AuthConfig{MTLSRequired: true, AllowedClientCNs: []string{" client-a ", "client-b"}})
	for _, verified := range []bool{true, false} {
		if !a.authenticateByMTLS(peerWithCert("client-a", verified)) {
			t.Fatalf("verified=%v: the named client client-a was refused (names are compared trimmed)", verified)
		}
		if !a.authenticateByMTLS(peerWithCert("client-b", verified)) {
			t.Fatalf("verified=%v: the named client client-b was refused", verified)
		}
		for _, other := range []string{"client-c", "", "client-", "client-a-evil"} {
			if a.authenticateByMTLS(peerWithCert(other, verified)) {
				t.Fatalf("verified=%v: the unnamed client %q was accepted", verified, other)
			}
		}
	}
	if a.authenticateByMTLS(context.Background()) {
		t.Fatal("a call with no peer was accepted")
	}
}

func tokenContext(header, token string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs(header, token))
}

func TestTokenCheckAcceptsTheExactTokenOnly(t *testing.T) {
	noEnvToken(t)
	a := newAuthenticator(AuthConfig{APITokens: []string{"alpha-token-123456", " beta-token-7890123 "}})
	for _, ok := range []string{"alpha-token-123456", "beta-token-7890123"} {
		if !a.authenticateByToken(tokenContext("authorization", "Bearer "+ok)) {
			t.Fatalf("the configured token %q was refused as a bearer token", ok)
		}
		if !a.authenticateByToken(tokenContext("x-api-token", ok)) {
			t.Fatalf("the configured token %q was refused as x-api-token", ok)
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
		if a.authenticateByToken(tokenContext("authorization", "Bearer "+bad)) {
			t.Fatalf("the token %q was accepted as a bearer token", bad)
		}
		if a.authenticateByToken(tokenContext("x-api-token", bad)) {
			t.Fatalf("the token %q was accepted as x-api-token", bad)
		}
	}
	if a.authenticateByToken(metadata.NewIncomingContext(context.Background(), metadata.MD{})) {
		t.Fatal("a call with no credentials was accepted")
	}
	if (&authenticator{}).tokenKnown("anything") {
		t.Fatal("an authenticator with no tokens accepts a token")
	}
}

// The comparison cannot be tested for its timing; the source is read instead so that a return to a map lookup is caught.
func TestTokensAreComparedInConstantTime(t *testing.T) {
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

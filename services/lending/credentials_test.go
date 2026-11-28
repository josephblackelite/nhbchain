package main

import (
	"context"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	lendingv1 "nhbchain/proto/lending/v1"
	lendingserver "nhbchain/services/lending/server"
)

// Ledger PL-EXT-100: the secret lendingd presents to the node (LEND_SHARED_SECRET) used to be appended to the tokens its own
// clients may present, so one value opened both doors. These tests pin that the node secret is not a client token and that a
// configuration that reuses a value for both is refused.

func TestTheNodeSecretIsNotAcceptedAsAClientToken(t *testing.T) {
	cfg := Config{SharedSecretValue: "node-secret", NodeRPCToken: "node-bearer", AllowInsecure: true}
	srvCfg := serverConfigFor(cfg, nil)
	if len(srvCfg.APITokens) != 0 {
		t.Fatalf("the server configuration carries API tokens %v, want none: the clients' token comes from LEND_API_TOKEN only", srvCfg.APITokens)
	}

	t.Setenv("LEND_API_TOKEN", "client-token")
	unaryAuth, streamAuth := lendingserver.NewAuthInterceptors(lendingserver.AuthConfig{
		APITokens: srvCfg.APITokens, AllowedClientCNs: srvCfg.AllowedClientCNs, MTLSRequired: srvCfg.MTLSRequired,
	})
	grpcServer := grpc.NewServer(grpc.ChainUnaryInterceptor(unaryAuth), grpc.ChainStreamInterceptor(streamAuth))
	lendingv1.RegisterLendingServiceServer(grpcServer, lendingv1.UnimplementedLendingServiceServer{})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer lis.Close()
	go func() { _ = grpcServer.Serve(lis) }()
	defer grpcServer.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := grpc.DialContext(ctx, lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	client := lendingv1.NewLendingServiceClient(conn)

	call := func(token string) codes.Code {
		callCtx := ctx
		if token != "" {
			callCtx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
		}
		_, err := client.SupplyAsset(callCtx, &lendingv1.SupplyAssetRequest{})
		return status.Code(err)
	}
	if code := call("node-secret"); code != codes.Unauthenticated {
		t.Fatalf("the node shared secret as a client token: %v, want Unauthenticated", code)
	}
	if code := call("node-bearer"); code != codes.Unauthenticated {
		t.Fatalf("the node bearer token as a client token: %v, want Unauthenticated", code)
	}
	if code := call(""); code != codes.Unauthenticated {
		t.Fatalf("no token: %v, want Unauthenticated", code)
	}
	if code := call("client-token"); code != codes.Unimplemented {
		t.Fatalf("the client token: %v, want to pass authentication and reach the handler (Unimplemented)", code)
	}
}

func TestACredentialUsedForTwoJobsIsRefused(t *testing.T) {
	cfg := Config{SharedSecretValue: "node-secret", NodeRPCToken: "node-bearer"}
	for name, tc := range map[string]struct {
		token string
		want  string // "" = accepted
	}{
		"a separate client token":                       {"client-token", ""},
		"no client token (mTLS only)":                   {"", ""},
		"only spaces":                                   {"   ", ""},
		"the client token equals the shared secret":     {"node-secret", "LEND_SHARED_SECRET"},
		"the client token equals it with whitespace":    {"  node-secret\n", "LEND_SHARED_SECRET"},
		"the client token equals the node bearer token": {"node-bearer", "LEND_NODE_RPC_TOKEN"},
	} {
		err := credentialSeparation(cfg, tc.token)
		switch {
		case tc.want == "" && err != nil:
			t.Fatalf("%s: refused: %v", name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Fatalf("%s: got %v, want an error naming %s", name, err, tc.want)
		}
	}
	// A secret given on the command line is not trimmed by the loader, so the comparison must ignore its whitespace too.
	if err := credentialSeparation(Config{SharedSecretValue: "  node-secret 	", NodeRPCToken: " node-bearer "}, "node-secret"); err == nil {
		t.Fatalf("a shared secret with surrounding whitespace was not recognised as the client token")
	}
	if err := credentialSeparation(Config{NodeRPCToken: " node-bearer "}, "node-bearer"); err == nil {
		t.Fatalf("a node bearer token with surrounding whitespace was not recognised as the client token")
	}
	// Nothing configured on the node side cannot clash with anything.
	if err := credentialSeparation(Config{}, "client-token"); err != nil {
		t.Fatalf("a client token with no node credentials: %v", err)
	}
	if err := credentialSeparation(Config{}, ""); err != nil {
		t.Fatalf("no credentials at all: %v", err)
	}
}

// main cannot be run in a test, so its wiring is pinned by reading its source: it must build the server configuration through
// serverConfigFor, refuse a clashing credential before it starts, and never append a node credential to the client tokens.
func TestMainKeepsTheTwoCredentialsApart(t *testing.T) {
	raw, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	for _, want := range []string{"credentialSeparation(cfg, apiToken)", "serverConfigFor(cfg, logger)", `os.Getenv("LEND_API_TOKEN")`} {
		if !strings.Contains(src, want) {
			t.Fatalf("main.go no longer contains %q", want)
		}
	}
	for _, banned := range []string{"APITokens = append", "SharedSecretValue); token", "APITokens:"} {
		if strings.Contains(src, banned) {
			t.Fatalf("main.go contains %q: a node credential must not become a client token", banned)
		}
	}
}

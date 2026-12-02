package rpcclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// The insecure mode switches the node's certificate check off, so any endpoint that presents any certificate is
// accepted as the node and receives the daemon's bearer token and shared secret. It is accepted only for a loopback
// node address unless the second switch is set (ledger PL-EXT-148).

func TestInsecureModeRefusesARemoteNodeAddress(t *testing.T) {
	remote := []string{
		"https://node.example.com:8081",
		"https://203.0.113.7:8081",
		"https://[2001:db8::1]:8081",
		// names that only look like loopback
		"https://127.0.0.1.evil.example:8081",
		"https://localhost.evil.example:8081",
		"https://evil.example/127.0.0.1",
		"https://user@node.example.com:8081",
		// an address the client cannot read is not one it can vouch for
		"node-without-scheme:8081",
		"https:///no-host",
		"://bad",
	}
	for _, base := range remote {
		if _, err := NewClient(Config{BaseURL: base, AllowInsecure: true}); err == nil {
			t.Fatalf("insecure mode accepted the node address %q; it must refuse a non-loopback address", base)
		}
	}
}

func TestInsecureModeAcceptsALoopbackNodeAddress(t *testing.T) {
	loopback := []string{
		"https://127.0.0.1:8081",
		"https://127.0.0.2:8081",
		"https://localhost:8081",
		"https://LOCALHOST:8081",
		"https://[::1]:8081",
		"http://127.0.0.1:8081",
	}
	for _, base := range loopback {
		if _, err := NewClient(Config{BaseURL: base, AllowInsecure: true}); err != nil {
			t.Fatalf("insecure mode refused the loopback node address %q: %v", base, err)
		}
	}
}

func TestInsecureModeWithTheSecondSwitchAcceptsARemoteNodeAddress(t *testing.T) {
	if _, err := NewClient(Config{BaseURL: "https://node.example.com:8081", AllowInsecure: true, AllowInsecureRemoteNode: true}); err != nil {
		t.Fatalf("the explicit second switch must allow a remote node address: %v", err)
	}
}

func TestTheSecondSwitchAloneChangesNothing(t *testing.T) {
	// Verification stays on when AllowInsecure is not set, whatever the second switch says.
	client, err := NewClient(Config{BaseURL: "https://node.example.com:8081", AllowInsecureRemoteNode: true})
	if err != nil {
		t.Fatalf("a remote node address with verification on must be accepted: %v", err)
	}
	if client.http.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify {
		t.Fatal("the second switch alone turned certificate verification off")
	}
}

func TestRemoteNodeAddressIsAcceptedWhenVerificationIsOn(t *testing.T) {
	client, err := NewClient(Config{BaseURL: "https://node.example.com:8081"})
	if err != nil {
		t.Fatalf("verification on must accept a remote node address: %v", err)
	}
	if client.http.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify {
		t.Fatal("verification was off without AllowInsecure")
	}
}

func TestMissingNodeAddressIsStillReportedAsMissing(t *testing.T) {
	_, err := NewClient(Config{BaseURL: "  ", AllowInsecure: true})
	if err == nil || !strings.Contains(err.Error(), "base url is required") {
		t.Fatalf("want the missing-address error, got %v", err)
	}
}

func TestRefusalNamesTheHostAndTheSwitchNotTheCredentials(t *testing.T) {
	_, err := NewClient(Config{
		BaseURL:            "https://node.example.com:8081",
		AllowInsecure:      true,
		BearerToken:        "bearer-token-value",
		SharedSecretValue:  "shared-secret-value",
		SharedSecretHeader: "X-NHB-Shared-Secret",
	})
	if err == nil {
		t.Fatal("want a refusal")
	}
	msg := err.Error()
	if !strings.Contains(msg, "node.example.com") || !strings.Contains(msg, "allow_insecure_remote_node") {
		t.Fatalf("the refusal must name the host and the switch: %v", msg)
	}
	if strings.Contains(msg, "bearer-token-value") || strings.Contains(msg, "shared-secret-value") {
		t.Fatalf("the refusal leaked a credential: %v", msg)
	}
}

// The reporter's own control: against an endpoint with a self-signed certificate, verification on rejects it before any
// request is sent, so the daemon's credentials never leave the client; the insecure mode on a loopback address is the
// development case and still works.
func TestSelfSignedNodeIsRejectedWithVerificationAndAcceptedInTheLoopbackDevelopmentCase(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": "ok"})
	}))
	defer server.Close() // listens on 127.0.0.1

	secure, err := NewClient(Config{BaseURL: server.URL, BearerToken: "bearer-token-value"})
	if err != nil {
		t.Fatalf("new secure client: %v", err)
	}
	var out string
	if err := secure.Call(context.Background(), "ping", nil, &out); err == nil {
		t.Fatal("verification on accepted a self-signed node certificate")
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("the endpoint received %d request(s) although its certificate is not trusted", got)
	}

	insecure, err := NewClient(Config{BaseURL: server.URL, BearerToken: "bearer-token-value", AllowInsecure: true})
	if err != nil {
		t.Fatalf("new insecure client on a loopback address: %v", err)
	}
	if err := insecure.Call(context.Background(), "ping", nil, &out); err != nil {
		t.Fatalf("the loopback development case must still work: %v", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("want one request through the insecure client, got %d", got)
	}
}

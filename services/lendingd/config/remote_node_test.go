package config

import (
	"os"
	"path/filepath"
	"testing"
)

// allow_insecure also switches the node certificate check off; the second key is the explicit permission to combine it
// with a node address that is not loopback, and it is off unless the file says so (ledger PL-EXT-148).
func TestAllowInsecureRemoteNodeIsOffUnlessTheFileSetsIt(t *testing.T) {
	load := func(tls string) Config {
		t.Helper()
		path := filepath.Join(t.TempDir(), "lendingd.yaml")
		body := "listen: \"127.0.0.1:50053\"\nnode_rpc_url: \"https://node.example.com:8081\"\ntls:\n  allow_insecure: true\n" + tls + "auth:\n  api_tokens:\n    - \"token\"\n"
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		return cfg
	}
	if load("").TLS.AllowInsecureRemoteNode {
		t.Fatal("allow_insecure_remote_node must be off when the file does not set it")
	}
	if !load("  allow_insecure_remote_node: true\n").TLS.AllowInsecureRemoteNode {
		t.Fatal("allow_insecure_remote_node: true was not read")
	}
}

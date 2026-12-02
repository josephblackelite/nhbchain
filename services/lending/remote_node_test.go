package main

import "testing"

// LEND_ALLOW_INSECURE also switches the node certificate check off; LEND_ALLOW_INSECURE_REMOTE_NODE is the explicit
// permission to combine it with a node address that is not loopback, and it is off unless the environment sets it
// (ledger PL-EXT-148).
func TestAllowInsecureRemoteNodeIsOffUnlessTheEnvironmentSetsIt(t *testing.T) {
	t.Setenv(envAllowInsecureNode, "")
	if LoadConfigFromEnv().AllowInsecureRemoteNode {
		t.Fatal("LEND_ALLOW_INSECURE_REMOTE_NODE must be off when unset")
	}
	t.Setenv(envAllowInsecure, "true")
	if LoadConfigFromEnv().AllowInsecureRemoteNode {
		t.Fatal("LEND_ALLOW_INSECURE alone must not turn the remote-node permission on")
	}
	t.Setenv(envAllowInsecureNode, "true")
	if !LoadConfigFromEnv().AllowInsecureRemoteNode {
		t.Fatal("LEND_ALLOW_INSECURE_REMOTE_NODE=true was not read")
	}
}

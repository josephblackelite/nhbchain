package main

import "testing"

// Ledger PL-EXT-102: a client CA only proves who signed a certificate. With mutual TLS required and no allowed common
// names, any certificate from that CA would have opened every lending call; the configuration is now refused.

func TestMutualTLSWithoutAllowedNamesIsRefused(t *testing.T) {
	base := Config{AllowInsecure: true, TLSClientCAFile: "client-ca.pem", MTLSRequired: true}
	if err := base.Validate(); err == nil {
		t.Fatal("mtls required with no allowed common names was accepted")
	}

	named := base
	named.AllowedClientCNs = []string{"lending-client"}
	if err := named.Validate(); err != nil {
		t.Fatalf("mtls required with a named client was refused: %v", err)
	}

	off := base
	off.MTLSRequired = false
	if err := off.Validate(); err != nil {
		t.Fatalf("a configuration with mtls off was refused: %v", err)
	}

	noCA := named
	noCA.TLSClientCAFile = ""
	if err := noCA.Validate(); err == nil {
		t.Fatal("mtls required with no client CA file was accepted")
	}
}

package config

import "testing"

// Ledger PL-EXT-102: setting tls.client_ca turns mutual TLS on, and a certificate from that CA only proves who signed it.
// Without allowed common names any holder of such a certificate would have opened every lending call, so the
// configuration is refused.

func TestClientCAWithoutAllowedNamesIsRefused(t *testing.T) {
	path := writeConfig(t, `
listen: ":50053"
tls:
  cert: "server.crt"
  key: "server.key"
  client_ca: "client-ca.pem"
auth:
  api_tokens:
    - token
`)
	if _, err := Load(path); err == nil {
		t.Fatal("expected an error: a client CA is set and no common name is allowed")
	}
}

func TestClientCAWithAllowedNamesLoads(t *testing.T) {
	path := writeConfig(t, `
listen: ":50053"
tls:
  cert: "server.crt"
  key: "server.key"
  client_ca: "client-ca.pem"
auth:
  api_tokens:
    - token
  mtls:
    allowed_common_names: [lending-client]
`)
	if _, err := Load(path); err != nil {
		t.Fatalf("a client CA with a named client was refused: %v", err)
	}
}

func TestTokensOnlyConfigurationStillLoads(t *testing.T) {
	path := writeConfig(t, `
listen: ":50053"
tls:
  cert: "server.crt"
  key: "server.key"
auth:
  api_tokens:
    - token
`)
	if _, err := Load(path); err != nil {
		t.Fatalf("a configuration with tokens and no client CA was refused: %v", err)
	}
}

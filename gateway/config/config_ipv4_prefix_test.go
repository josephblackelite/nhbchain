package config

import (
	"strings"
	"testing"
)

// PL-EXT-64: the gateway limits an IPv4 client by the network of ipv4RateLimitPrefix
// bits (a /24 when the key is left out), so one rented /24 does not hold 256 times
// the allowance of one address.

func TestLoadDefaultsTheIPv4RateLimitPrefixToA24(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if got := cfg.RateLimitIPv4Prefix(); got != 24 {
		t.Fatalf("default IPv4 rate limit prefix is %d, want 24", got)
	}
	fromFile, err := Load(writeConfig(t, "auth:\n  enabled: true\n"))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if got := fromFile.RateLimitIPv4Prefix(); got != 24 {
		t.Fatalf("a file without the key gives %d, want 24", got)
	}
}

func TestLoadReadsTheIPv4RateLimitPrefix(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  int
	}{{"16", 16}, {"28", 28}, {"32", 32}, {"0", 24}} {
		cfg, err := Load(writeConfig(t, "ipv4RateLimitPrefix: "+tc.value+"\n"))
		if err != nil {
			t.Fatalf("ipv4RateLimitPrefix %s: %v", tc.value, err)
		}
		if got := cfg.RateLimitIPv4Prefix(); got != tc.want {
			t.Fatalf("ipv4RateLimitPrefix %s gives %d, want %d", tc.value, got, tc.want)
		}
	}
}

func TestLoadRefusesAnIPv4RateLimitPrefixOutOfRange(t *testing.T) {
	for _, value := range []string{"-8", "1", "8", "15", "33", "64"} {
		_, err := Load(writeConfig(t, "ipv4RateLimitPrefix: "+value+"\n"))
		if err == nil {
			t.Fatalf("ipv4RateLimitPrefix %s was accepted", value)
		}
		if !strings.Contains(err.Error(), "ipv4RateLimitPrefix") {
			t.Fatalf("ipv4RateLimitPrefix %s: error %q does not name the setting", value, err)
		}
	}
}

package middleware

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// PL-EXT-64: an IPv4 client was limited under its exact address while an IPv6
// client stood for its /64, so one rented /24 held 256 times the allowance.

func TestClientIDMasksIPv4ToItsNetwork(t *testing.T) {
	limiter := NewRateLimiter(nil, nil, WithIPv4Prefix(24))
	a := limiter.clientID(requestFrom("192.0.2.1:4000", nil))
	b := limiter.clientID(requestFrom("192.0.2.254:4000", nil))
	c := limiter.clientID(requestFrom("192.0.3.1:4000", nil))
	if a != b {
		t.Fatalf("two addresses of one /24 got %q and %q, want one identity", a, b)
	}
	if a == c {
		t.Fatalf("addresses of different /24 networks share the identity %q", a)
	}
	if a != "192.0.2.0/24" {
		t.Fatalf("the identity of 192.0.2.1 is %q, want 192.0.2.0/24", a)
	}
	// An IPv4-mapped IPv6 address is the IPv4 client it stands for.
	if mapped := limiter.clientID(requestFrom("[::ffff:192.0.2.77]:4000", nil)); mapped != a {
		t.Fatalf("an IPv4-mapped address got %q, want %q", mapped, a)
	}
	// The IPv6 rule is unchanged by the IPv4 setting.
	if v6 := limiter.clientID(requestFrom("[2001:db8:1:2::1]:4000", nil)); v6 != "2001:db8:1:2::/64" {
		t.Fatalf("an IPv6 client got %q, want its /64", v6)
	}
}

func TestClientIDMasksTheRelayedIPv4ClientToo(t *testing.T) {
	limiter := NewRateLimiter(nil, nil, WithTrustedProxies(mustParseProxies(t, "10.0.0.0/24")), WithIPv4Prefix(24))
	one := limiter.clientID(requestFrom("10.0.0.5:5000", map[string]string{"X-Forwarded-For": "198.51.100.1"}))
	two := limiter.clientID(requestFrom("10.0.0.5:5000", map[string]string{"X-Forwarded-For": "198.51.100.200"}))
	other := limiter.clientID(requestFrom("10.0.0.5:5000", map[string]string{"X-Forwarded-For": "198.51.101.1"}))
	if one != two || one != "198.51.100.0/24" {
		t.Fatalf("two clients of one /24 behind a proxy got %q and %q, want one identity 198.51.100.0/24", one, two)
	}
	if one == other {
		t.Fatalf("clients of different /24 networks behind a proxy share the identity %q", one)
	}
}

func TestClientIDKeepsTheExactIPv4AddressByDefault(t *testing.T) {
	// The limiter's own default is the exact address: the gateway's /24 default
	// is the binary's setting, not the library's.
	limiter := NewRateLimiter(nil, nil)
	if a, b := limiter.clientID(requestFrom("192.0.2.1:4000", nil)), limiter.clientID(requestFrom("192.0.2.2:4000", nil)); a == b || a != "192.0.2.1" {
		t.Fatalf("with no prefix set the identities are %q and %q, want the exact addresses", a, b)
	}
	exact := NewRateLimiter(nil, nil, WithIPv4Prefix(32))
	if got := exact.clientID(requestFrom("192.0.2.9:4000", nil)); got != "192.0.2.9" {
		t.Fatalf("a /32 setting gave %q, want the exact address", got)
	}
}

func TestClientIDMasksIPv4ToAWiderNetwork(t *testing.T) {
	limiter := NewRateLimiter(nil, nil, WithIPv4Prefix(16))
	a := limiter.clientID(requestFrom("192.0.2.1:4000", nil))
	b := limiter.clientID(requestFrom("192.0.77.9:4000", nil))
	c := limiter.clientID(requestFrom("192.1.2.1:4000", nil))
	if a != b || a != "192.0.0.0/16" {
		t.Fatalf("two addresses of one /16 got %q and %q, want one identity 192.0.0.0/16", a, b)
	}
	if a == c {
		t.Fatalf("addresses of different /16 networks share the identity %q", a)
	}
}

func TestWithIPv4PrefixIgnoresValuesOutOfRange(t *testing.T) {
	for _, bits := range []int{-1, 0, 1, 8, 15, 33, 128} {
		limiter := NewRateLimiter(nil, nil, WithIPv4Prefix(bits))
		if got := limiter.clientID(requestFrom("192.0.2.1:4000", nil)); got != "192.0.2.1" {
			t.Fatalf("a prefix of %d was accepted: identity %q, want the exact address kept", bits, got)
		}
	}
	// A bad later value does not undo a good earlier one.
	for _, bad := range []int{8, 15, 33, 128} {
		limiter := NewRateLimiter(nil, nil, WithIPv4Prefix(24), WithIPv4Prefix(bad))
		if got := limiter.clientID(requestFrom("192.0.2.1:4000", nil)); got != "192.0.2.0/24" {
			t.Fatalf("a refused value %d replaced the earlier /24: identity %q", bad, got)
		}
	}
}

func TestRateLimiterSharesBucketAcrossAnIPv4Network(t *testing.T) {
	limiter := NewRateLimiter(map[string]RateLimit{
		"lending": {RatePerSecond: 0.001, Burst: 2},
	}, nil, WithIPv4Prefix(24))
	limiter.clockNow = func() time.Time { return time.Unix(1700000000, 0) }
	handler := limiter.Middleware("lending")(okHandler())

	allowed := 0
	for i := 1; i <= 250; i++ {
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, requestFrom(fmt.Sprintf("192.0.2.%d:4000", i), nil))
		if res.Code == http.StatusOK {
			allowed++
		}
	}
	if allowed != 2 {
		t.Fatalf("%d requests from the addresses of one /24 were allowed, want the burst of 2", allowed)
	}

	// A client of another /24 has a bucket of its own.
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, requestFrom("192.0.3.1:4000", nil))
	if res.Code != http.StatusOK {
		t.Fatalf("a client of another /24: HTTP %d, want its own bucket", res.Code)
	}
}

func TestRateLimiterWithTheExactAddressStillGivesEachAddressItsOwnBucket(t *testing.T) {
	limiter := NewRateLimiter(map[string]RateLimit{
		"lending": {RatePerSecond: 0.001, Burst: 1},
	}, nil, WithIPv4Prefix(32))
	limiter.clockNow = func() time.Time { return time.Unix(1700000000, 0) }
	handler := limiter.Middleware("lending")(okHandler())

	for i := 1; i <= 20; i++ {
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, requestFrom(fmt.Sprintf("192.0.2.%d:4000", i), nil))
		if res.Code != http.StatusOK {
			t.Fatalf("address %d of the /24: HTTP %d, want its own bucket under a /32 setting", i, res.Code)
		}
	}
}

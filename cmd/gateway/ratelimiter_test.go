package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"nhbchain/gateway/config"
	"nhbchain/gateway/middleware"
)

// PL-EXT-64: the gateway binary builds its limiter from the configured IPv4
// prefix, a /24 when the setting is left out.

func hitFrom(handler http.Handler, remote string) int {
	req := httptest.NewRequest(http.MethodGet, "/v1/lending/positions", nil)
	req.RemoteAddr = remote
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	return res.Code
}

func okOnly() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
}

func allowedFromOneNetwork(t *testing.T, cfg config.Config) int {
	t.Helper()
	limits := map[string]middleware.RateLimit{"lending": {RatePerSecond: 0.001, Burst: 2}}
	handler := newRateLimiter(limits, nil, nil, cfg).Middleware("lending")(okOnly())
	allowed := 0
	for i := 1; i <= 200; i++ {
		if hitFrom(handler, fmt.Sprintf("192.0.2.%d:4000", i)) == http.StatusOK {
			allowed++
		}
	}
	return allowed
}

func TestGatewayLimiterGroupsAnIPv4NetworkByDefault(t *testing.T) {
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if got := allowedFromOneNetwork(t, cfg); got != 2 {
		t.Fatalf("%d requests from the addresses of one /24 were allowed under the default setting, want the burst of 2", got)
	}
}

func TestGatewayLimiterHonoursAnExactAddressSetting(t *testing.T) {
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cfg.IPv4RateLimitPrefix = 32
	if got := allowedFromOneNetwork(t, cfg); got != 200 {
		t.Fatalf("%d requests were allowed with the setting at 32, want one from each of the 200 addresses (each has its own bucket)", got)
	}
}

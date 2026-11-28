package identitygateway

import (
	"fmt"
	"net"
	"strings"
	"time"
)

// MaxTimestampSkew is the largest clock skew the request signature check may be configured with. It equals the default:
// a signed request carries no nonce, so a request can be replayed until its timestamp leaves the window, and the
// environment value used to be taken as given (ledger PL-EXT-104 point 14, bug-bounty report of Khasbi Maulana).
const MaxTimestampSkew = defaultSkew

// ClampTimestampSkew returns the skew the server should run with for a configured value: the value itself up to
// MaxTimestampSkew, MaxTimestampSkew above it, and the default for a value that is not positive.
func ClampTimestampSkew(configured time.Duration) time.Duration {
	if configured <= 0 {
		return defaultSkew
	}
	if configured > MaxTimestampSkew {
		return MaxTimestampSkew
	}
	return configured
}

// PlainHTTPWarning returns the warning to print at start-up for a listen address that other hosts can reach, or "" for a
// loopback address. The listener serves plain HTTP, so the HMAC-signed requests and the single-use bind tokens cross the
// network in clear text unless a proxy in front terminates TLS (ledger PL-EXT-104 point 14).
func PlainHTTPWarning(listen string) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(listen))
	if err != nil {
		host = strings.TrimSpace(listen)
	}
	if host == "localhost" {
		return ""
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return ""
	}
	shown := host
	if shown == "" {
		shown = "all interfaces"
	}
	return fmt.Sprintf("listening on %s serves plain HTTP: signed requests and bind tokens cross the network in clear text unless a proxy in front terminates TLS; bind to a loopback address behind such a proxy", shown)
}

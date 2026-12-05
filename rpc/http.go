package rpc

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"nhbchain/consensus/codec"
	"nhbchain/core"
	"nhbchain/core/epoch"
	"nhbchain/core/events"
	"nhbchain/core/tokenomics/curve"
	"nhbchain/core/types"
	"nhbchain/crypto"
	gatewayauth "nhbchain/gateway/auth"
	"nhbchain/native/pos"
	"nhbchain/observability"
	"nhbchain/p2p"
	posv1 "nhbchain/proto/pos"
	"nhbchain/rpc/modules"
	"nhbchain/stablequote"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"golang.org/x/time/rate"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/golang-jwt/jwt/v5"
)

const (
	jsonRPCVersion                = "2.0"
	maxRequestBytes               = 1 << 20 // 1 MiB
	defaultRateLimitWindow        = time.Minute
	defaultMaxTxPerWindow         = 5
	txSeenTTL                     = 15 * time.Minute
	rateLimiterMaxEntries         = 2048
	rateLimiterEvictBatch         = rateLimiterMaxEntries / 16
	rateLimiterFullSweepEvery     = time.Second
	rateLimiterStaleMultiple      = 10
	maxForwardedForAddrs          = 5
	maxTrustedProxyEntries        = 32
	limiterScopeIP                = "ip"
	limiterScopeIdentity          = "identity"
	limiterScopeChain             = "chain"
	limiterScopeIdentityChain     = "identity_chain"
	limiterKeyPrefixIP            = "ip:"
	limiterKeyPrefixIdentity      = "identity:"
	limiterKeyPrefixChain         = "chain:"
	limiterKeyPrefixIdentityChain = "identity_chain:"
	limiterMethodWildcard         = "*"

	swapMaxTimestampSkew  = 2 * time.Minute
	swapDefaultTimestamp  = swapMaxTimestampSkew
	swapMaxNonceTTL       = 10 * time.Minute
	swapDefaultNonceTTL   = swapMaxNonceTTL
	swapDefaultNonceCache = 4096
	swapMaxNonceCache     = 65536
)

const (
	codeParseError              = -32700
	codeInvalidRequest          = -32600
	codeMethodNotFound          = -32601
	codeInvalidParams           = -32602
	codeUnauthorized            = -32001
	codeOperatorOnly            = -32002
	codeServerError             = -32000
	codeDuplicateTx             = -32010
	codeRateLimited             = -32020
	codeMempoolFull             = -32030
	codeInvalidPolicyInvariants = -32040
	codeModulePaused            = -32050
	codeMethodDisabled          = -32060
)

type rateLimiter struct {
	count       int
	windowStart time.Time

	// limiter is a golang.org/x/time/rate token-bucket limiter, built the
	// same way gateway/middleware/ratelimit.go builds its own per-key
	// limiter: rate.NewLimiter(limit/window tokens per second, limit burst).
	// allowSourceWithRetryAfter uses it instead of count/windowStart so
	// bursts are smoothed across a rolling window rather than reset hard at
	// fixed window boundaries. It is nil for a scope with no configured
	// limit. The swap-partner limiter below still uses count/windowStart for
	// its own, unrelated fixed-window quota.
	limiter *rate.Limiter

	lastSeen time.Time
}

type txSeenEntry struct {
	hash   string
	seenAt time.Time
}

// SwapAuthConfig configures API key authentication and per-partner quotas for swap requests.
type SwapAuthConfig struct {
	Secrets              map[string]string
	AllowedTimestampSkew time.Duration
	NonceTTL             time.Duration
	NonceCapacity        int
	RateLimitWindow      time.Duration
	PartnerRateLimits    map[string]int
	// PartnerProviders names, for each partner API key, the providers whose
	// vouchers that partner may read back with swap_voucher_get, swap_voucher_list
	// and swap_voucher_export. Provider names are compared trimmed and in lower
	// case; "*" lets the key read every provider. A key with no entry reads no
	// voucher at all.
	PartnerProviders map[string][]string
	Now              func() time.Time
	Persistence      gatewayauth.NoncePersistence
}

// RouteRateLimitConfig captures optional per-method quota overrides for JSON-RPC handlers.
type RouteRateLimitConfig struct {
	MaxTxPerWindow        int
	MaxTxPerIP            int
	MaxTxPerIdentity      int
	MaxTxPerChain         int
	MaxTxPerIdentityChain int
}

// ProxyHeaderMode defines how the server treats reverse proxy headers that can
// influence client IP resolution.
type ProxyHeaderMode string

const (
	// ProxyHeaderModeIgnore instructs the server to reject requests that
	// attempt to supply the corresponding header.
	ProxyHeaderModeIgnore ProxyHeaderMode = "ignore"
	// ProxyHeaderModeSingle trusts the header only when a single client
	// address is provided.
	ProxyHeaderModeSingle ProxyHeaderMode = "single"
)

// ProxyHeadersConfig captures header handling policies for reverse proxy
// metadata that can influence client attribution.
type ProxyHeadersConfig struct {
	XForwardedFor ProxyHeaderMode
	XRealIP       ProxyHeaderMode
}

// JWTConfig configures bearer token validation for RPC requests.
type JWTConfig struct {
	Enable           bool
	Alg              string
	HSSecretEnv      string
	RSAPublicKeyFile string
	Issuer           string
	Audience         []string
	MaxSkewSeconds   int64
}

// ServerConfig controls optional behaviours of the RPC server.
type ServerConfig struct {
	// SwapOperatorNoHMAC makes nhb_swapMint, nhb_swapBurn and
	// swap_voucher_get/list/export need the operator role when the node has no partner
	// HMAC secrets configured (PL-R5T-84). Those methods are exempt from the operator
	// gate on the ground that the partner HMAC check is a stronger control, but that
	// check runs only when secrets exist: without them the effective requirement is any
	// valid bearer token. false (the default) keeps the exemption as it was.
	SwapOperatorNoHMAC bool
	// TrustProxyHeaders states that the server runs behind a reverse proxy. It
	// does not widen who is trusted: proxy forwarding headers such as
	// X-Forwarded-For are honoured only from a caller listed in TrustedProxies,
	// never regardless of the caller's remote address -- the forwarded address
	// becomes the client identity that rate limits and AllowlistCIDRs are
	// applied to, so trusting every caller would let any client choose it.
	// Setting it while TrustedProxies is empty therefore trusts nobody (the
	// server says so at start-up); list the proxy's address (127.0.0.1 for a
	// proxy on the same host) in TrustedProxies.
	TrustProxyHeaders bool
	// TrustedProxies enumerates remote addresses that are authorised to relay
	// client requests. When a request originates from one of these proxies the
	// server will honour X-Forwarded-For headers.
	TrustedProxies []string
	// AllowlistCIDRs enumerates client IP ranges permitted to access the RPC
	// server. When empty, all clients are allowed.
	AllowlistCIDRs []string
	// WebSocketOrigins lists the host patterns (matched case-insensitively with
	// path.Match) of the browser origins that may open the WebSocket streams in
	// addition to the request's own host. Like AllowlistCIDRs, an empty list
	// allows any origin; clients that send no Origin header are not affected.
	WebSocketOrigins []string
	// WebSocketMaxConnections caps the WebSocket streams open at once and
	// WebSocketMaxPerIP those open per client address. Zero selects the
	// defaults (defaultWebSocketMaxConnections, defaultWebSocketMaxPerIP).
	WebSocketMaxConnections int
	WebSocketMaxPerIP       int
	// ProxyHeaders configures handling of reverse proxy headers such as
	// X-Forwarded-For and X-Real-IP.
	ProxyHeaders ProxyHeadersConfig
	// JWT configures bearer token authentication for RPC requests.
	JWT JWTConfig
	// ReadHeaderTimeout specifies how long the server waits for headers.
	ReadHeaderTimeout time.Duration
	// ReadTimeout bounds the duration permitted to read the full request.
	ReadTimeout time.Duration
	// WriteTimeout bounds how long a handler may take to write a response.
	WriteTimeout time.Duration
	// IdleTimeout defines how long to keep idle connections open.
	IdleTimeout time.Duration
	// MaxTxPerWindow defines the default maximum number of transactions that a
	// single source may submit within the configured rate limit window. Zero
	// disables the override and falls back to the default.
	MaxTxPerWindow int
	// MaxTxPerIP overrides the per-IP submission quota. Zero falls back to the
	// default limit.
	MaxTxPerIP int
	// MaxTxPerIdentity overrides the per-identity submission quota. Zero falls
	// back to the default limit.
	MaxTxPerIdentity int
	// MaxTxPerChain overrides the per-chain submission quota. Zero falls back
	// to the default limit.
	MaxTxPerChain int
	// MaxTxPerIdentityChain overrides the per identity+chain submission quota.
	// Zero falls back to the tighter of the identity or chain limits when
	// configured, or the default limit otherwise.
	MaxTxPerIdentityChain int
	// RateLimitWindow controls the duration of the sliding window used for the
	// per-source transaction quota. Zero disables the override and falls back to
	// the default window.
	RateLimitWindow time.Duration
	// TLSCertFile is the path to a PEM-encoded certificate chain.
	TLSCertFile string
	// TLSKeyFile is the path to the PEM-encoded private key for TLSCertFile.
	TLSKeyFile string
	// TLSClientCAFile enables mutual TLS by providing the path to a PEM-encoded
	// certificate authority bundle used to verify client certificates.
	TLSClientCAFile string
	// OperatorClientCertOU, when set, marks a verified mTLS client certificate
	// as operator-scoped if any of its Subject OrganizationalUnit values
	// case-insensitively match it. Every other verified certificate -- which,
	// as of this change, is every certificate the node sees today, since no
	// deployed config sets TLSClientCAFile -- authenticates the caller but
	// never grants the operator role. Leave this empty (the default) to never
	// treat mTLS as a source of the operator role; see requireOperatorInto.
	OperatorClientCertOU string
	// AllowInsecure permits plaintext HTTP when running on loopback interfaces.
	// This should only be enabled for local development.
	AllowInsecure bool
	// AllowInsecureUnspecified treats unspecified listener addresses (0.0.0.0 or
	// ::) as loopback when AllowInsecure is enabled. This override exists solely
	// for tightly controlled lab setups such as container port-forwarding.
	AllowInsecureUnspecified bool
	// SwapAuth configures API authentication and rate limiting for swap RPC methods.
	SwapAuth SwapAuthConfig
	// CallerMetadataMaxTTL bounds the expiry horizon permitted for caller metadata.
	CallerMetadataMaxTTL time.Duration
	// RouteRateLimits enumerates optional per-method rate limit overrides. Keys are
	// JSON-RPC method names (e.g. "nhb_sendTransaction"). Values mirror the global
	// MaxTxPer* knobs but apply only to the corresponding method.
	RouteRateLimits map[string]RouteRateLimitConfig
	// MethodCosts gives a method a weight: a call to it takes that many tokens from
	// every limiter it passes through instead of one, so a full-scan read does not
	// cost a caller the same as a balance lookup (PL-DC-48). Keys are JSON-RPC method
	// names; a value below 1 is ignored; a value above a limiter's size is clamped to
	// that size, so one call per window always works. Empty (the default) leaves every
	// call at one token. Node-local: it affects only which calls this node refuses.
	MethodCosts map[string]int
	// The public read queries that are not cheap (see isGatedQueryMethod and
	// query_gate.go) share a small pool so they can never take the CPU that block
	// production needs. QueryMaxConcurrent caps how many hold a slot at once (zero
	// selects half the CPUs, at least 1 and at most 2), QueryMaxPerClient how many
	// one client may have in flight (zero selects 1), QueryQueueDepth how many may
	// wait for a slot (zero selects 8) and QueryQueueWait how long one waits before
	// it is refused with the rate-limit error and a retry hint (zero selects
	// 100ms). QueryTimeout bounds one such query from start to answer (zero selects
	// 10s). The defaults need no configuration.
	QueryMaxConcurrent int
	QueryMaxPerClient  int
	QueryQueueDepth    int
	QueryQueueWait     time.Duration
	QueryTimeout       time.Duration
	// DisableExplorerLoop stops the background work that keeps the explorer
	// current: the loop that rebuilds the default explorer snapshot after every
	// block and streams it to /ws/explorer, the advance of the all-time payment
	// index that goes with it, and the warm-up of the lending read index. It is
	// for a node that serves no public RPC. Nothing else changes: a snapshot that
	// is asked for is built on demand (and cached per window and chain height),
	// advancing the payment index as it does, and /ws/explorer refuses
	// connections. The zero value keeps the loop running.
	DisableExplorerLoop bool
}

// NetworkService abstracts the network control plane used by RPC handlers to
// interrogate the peer-to-peer daemon.
type NetworkService interface {
	NetworkView(ctx context.Context) (p2p.NetworkView, []string, error)
	NetworkPeers(ctx context.Context) ([]p2p.PeerNetInfo, error)
	Dial(ctx context.Context, target string) error
	Ban(ctx context.Context, nodeID string, duration time.Duration) error
}

type Server struct {
	node *core.Node
	net  NetworkService

	mu                       sync.Mutex
	txSeen                   map[string]time.Time
	txSeenQueue              []txSeenEntry
	rateLimiters             map[string]*rateLimiter
	rateLimiterSweep         time.Time
	potsoEvidence            *modules.PotsoEvidenceModule
	transactions             *modules.TransactionsModule
	escrow                   *modules.EscrowModule
	lending                  *modules.LendingModule
	trustedProxies           map[string]struct{}
	readHeaderTimeout        time.Duration
	readTimeout              time.Duration
	writeTimeout             time.Duration
	idleTimeout              time.Duration
	tlsCertFile              string
	tlsKeyFile               string
	clientCAFile             string
	requireClientCert        bool
	operatorClientCertOU     string
	allowInsecure            bool
	allowInsecureUnspecified bool
	proxyPolicy              proxyPolicy
	allowlist                []*net.IPNet
	jwtVerifier              *jwtVerifier
	jwtVerifierErr           error

	swapAuth                *gatewayauth.Authenticator
	swapOperatorNoHMAC      bool
	swapPartnerLimits       map[string]int
	swapPartnerProviders    map[string]map[string]struct{}
	swapRateWindow          time.Duration
	swapRateCounters        map[string]*rateLimiter
	swapRateMu              sync.Mutex
	rateLimitMax            map[string]map[string]int
	methodCosts             map[string]int
	rateLimitWindow         time.Duration
	rateLimiterStaleAfter   time.Duration
	rateLimiterSweepBackoff time.Duration
	swapNowFn               func() time.Time

	swapStableMu sync.RWMutex
	swapStable   struct {
		engine stablequote.Engine
		limits stablequote.Limits
		assets map[string]stablequote.Asset
		now    func() time.Time
	}

	callerNonceMu sync.Mutex
	callerNonces  map[string]callerNonceState
	// callerMetadataMaxTTL caps the maximum expiry accepted for caller metadata.
	callerMetadataMaxTTL time.Duration

	serverMu    sync.Mutex
	httpServer  *http.Server
	grpcServer  *grpc.Server
	posRealtime *FinalityStream

	explorerRealtime *ExplorerStream
	explorerMu       sync.RWMutex
	explorerSnapshot *ExplorerSnapshotResult
	explorerHeight   uint64
	explorerWindow   int

	// WebSocket streams: allowed origins and how many are open, in total and
	// per client address.
	wsOrigins  []string
	wsMu       sync.Mutex
	wsOpen     int
	wsOpenByIP map[string]int
	wsMaxOpen  int
	wsMaxPerIP int

	activityMu     sync.RWMutex
	activityTotals explorerActivityTotals

	txWindowStatsMu    sync.Mutex
	txWindowStatsCache map[int64]*txWindowStatsCacheEntry

	// Heavy-read admission and the caches that keep most reads light.
	queryGate       *queryGate
	queryTimeout    time.Duration
	explorerLoopOff bool
	blockSummaries  blockSummaryCache
	digests         blockDigestCache
	snapshotCache   explorerSnapshotCache
}

type proxyPolicy struct {
	xForwardedFor ProxyHeaderMode
	xRealIP       ProxyHeaderMode
}

type jwtVerifier struct {
	method   jwt.SigningMethod
	key      interface{}
	issuer   string
	audience []string
	leeway   time.Duration
	now      func() time.Time
}

// rpcClaims extends the standard registered JWT claims with an optional
// 'role' claim. A credential is operator-scoped only when this claim is
// present and case-insensitively equal to "operator" (see operatorRoleClaim);
// any other value, or its absence -- true of every credential minted by
// generate_jwt.go, update_env.go and services/gov-keeper/main.go's mintJWT
// as of this change -- defaults to non-operator. See requireOperatorInto.
type rpcClaims struct {
	jwt.RegisteredClaims
	Role string `json:"role,omitempty"`
}

type contextKey string

const clientIPContextKey contextKey = "rpc_client_ip"
const clientIdentityContextKey contextKey = "rpc_client_identity"
const clientRoleContextKey contextKey = "rpc_client_role"

// operatorRoleClaim is the 'role' JWT claim value (and the clientRoleContextKey
// value derived from a qualifying mTLS certificate) that marks a credential as
// operator-scoped. See requireOperatorInto and OperatorOnlyMethods.
const operatorRoleClaim = "operator"

// limiterKeyContextKey carries the key that rate limits and the query pool
// are applied to. It is the client address for a public caller (an IPv6
// address stands for its /64, see limiterAddressKey) and, for a local service
// that called through a trusted proxy address and proved who it is, that
// service's own key (see limiterKeyFor).
const limiterKeyContextKey contextKey = "rpc_limiter_key"

// limiterSharedContextKey marks a limiter key that many callers share (see
// limiterKeyFor), so the query pool does not treat it as one client.
const limiterSharedContextKey contextKey = "rpc_limiter_shared"

// limiterServicePrefix starts the limiter key of a credentialed local service.
// No address contains a slash, so it cannot collide with one.
const limiterServicePrefix = "svc/"

func normalizeProxyMode(mode ProxyHeaderMode) ProxyHeaderMode {
	switch strings.ToLower(string(mode)) {
	case "", string(ProxyHeaderModeIgnore):
		return ProxyHeaderModeIgnore
	case string(ProxyHeaderModeSingle):
		return ProxyHeaderModeSingle
	default:
		return ProxyHeaderModeIgnore
	}
}

func NewServer(node *core.Node, netClient NetworkService, cfg ServerConfig) (*Server, error) {
	trusted := make(map[string]struct{}, len(cfg.TrustedProxies))
	count := 0
	for _, entry := range cfg.TrustedProxies {
		if count >= maxTrustedProxyEntries {
			break
		}
		trimmed := canonicalHost(entry)
		if trimmed == "" {
			continue
		}
		trusted[trimmed] = struct{}{}
		count++
	}
	if cfg.TrustProxyHeaders && len(trusted) == 0 {
		slog.Warn("rpc: TrustProxyHeaders is set but TrustedProxies is empty; forwarded client addresses are honoured only from listed proxies, so none will be honoured until the proxy's address is listed")
	}
	policy := proxyPolicy{
		xForwardedFor: normalizeProxyMode(cfg.ProxyHeaders.XForwardedFor),
		xRealIP:       normalizeProxyMode(cfg.ProxyHeaders.XRealIP),
	}
	allowlist := make([]*net.IPNet, 0, len(cfg.AllowlistCIDRs))
	for _, entry := range cfg.AllowlistCIDRs {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		if strings.Contains(trimmed, "/") {
			if _, network, err := net.ParseCIDR(trimmed); err == nil {
				allowlist = append(allowlist, network)
			}
			continue
		}
		ip := net.ParseIP(trimmed)
		if ip == nil {
			continue
		}
		bits := 128
		if v4 := ip.To4(); v4 != nil {
			ip = v4
			bits = 32
		}
		allowlist = append(allowlist, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
	}
	var jwtVerifier *jwtVerifier
	var jwtErr error
	clientCAPath := strings.TrimSpace(cfg.TLSClientCAFile)
	requireClientCert := clientCAPath != ""
	if cfg.JWT.Enable {
		jwtVerifier, jwtErr = newJWTVerifier(cfg.JWT)
		if jwtErr != nil {
			// A verifier that cannot be built (an empty secret variable, a missing
			// issuer or audience, an unreadable key file) used to be remembered and
			// reported as a 401 on the first protected call, so the node started with
			// its authentication silently broken (PL-DC-32). Refuse to start, unless
			// mutual TLS is configured: then client certificates are the
			// authentication and the broken verifier only affects token callers.
			if !requireClientCert {
				return nil, fmt.Errorf("rpc: JWT authentication is enabled but its verifier cannot be built: %w", jwtErr)
			}
			slog.Warn("rpc: the JWT verifier cannot be built; only callers with a verified client certificate are accepted", "error", jwtErr.Error())
		}
	} else if !requireClientCert {
		return nil, fmt.Errorf("JWT authentication must be enabled unless mutual TLS is configured")
	}
	var swapAuth *gatewayauth.Authenticator
	swapLimits := make(map[string]int)
	swapWindow := cfg.SwapAuth.RateLimitWindow
	swapNow := cfg.SwapAuth.Now
	if swapNow == nil {
		swapNow = time.Now
	}
	if swapWindow <= 0 {
		swapWindow = time.Minute
	}
	if len(cfg.SwapAuth.Secrets) > 0 {
		secrets := make(map[string]string, len(cfg.SwapAuth.Secrets))
		for key, secret := range cfg.SwapAuth.Secrets {
			trimmedKey := strings.TrimSpace(key)
			trimmedSecret := strings.TrimSpace(secret)
			if trimmedKey == "" || trimmedSecret == "" {
				continue
			}
			secrets[trimmedKey] = trimmedSecret
		}
		if len(secrets) > 0 {
			if cfg.SwapAuth.Persistence == nil {
				return nil, fmt.Errorf("swap auth persistence required when API secrets are configured")
			}
			allowedSkew := cfg.SwapAuth.AllowedTimestampSkew
			if allowedSkew <= 0 {
				allowedSkew = swapDefaultTimestamp
			}
			if allowedSkew > swapMaxTimestampSkew {
				allowedSkew = swapMaxTimestampSkew
			}
			nonceTTL := cfg.SwapAuth.NonceTTL
			if nonceTTL <= 0 {
				nonceTTL = swapDefaultNonceTTL
			}
			if nonceTTL > swapMaxNonceTTL {
				nonceTTL = swapMaxNonceTTL
			}
			nonceCapacity := cfg.SwapAuth.NonceCapacity
			if nonceCapacity <= 0 {
				nonceCapacity = swapDefaultNonceCache
			}
			if nonceCapacity > swapMaxNonceCache {
				nonceCapacity = swapMaxNonceCache
			}
			swapAuth = gatewayauth.NewAuthenticator(secrets, allowedSkew, nonceTTL, nonceCapacity, swapNow, cfg.SwapAuth.Persistence)
			now := swapNow()
			cutoff := now.Add(-nonceTTL)
			if err := cfg.SwapAuth.Persistence.PruneNonces(context.Background(), cutoff); err != nil {
				return nil, fmt.Errorf("prune swap nonces: %w", err)
			}
			if err := swapAuth.HydrateNonces(context.Background(), cutoff); err != nil {
				return nil, fmt.Errorf("hydrate swap nonces: %w", err)
			}
		}
	}
	if len(cfg.SwapAuth.PartnerRateLimits) > 0 {
		for key, limit := range cfg.SwapAuth.PartnerRateLimits {
			trimmedKey := strings.TrimSpace(key)
			if trimmedKey == "" || limit <= 0 {
				continue
			}
			swapLimits[trimmedKey] = limit
		}
	}
	maxTx := cfg.MaxTxPerWindow
	if maxTx <= 0 {
		maxTx = defaultMaxTxPerWindow
	}
	fallbackLimit := func(value int) int {
		if value <= 0 {
			return maxTx
		}
		return value
	}
	maxIP := fallbackLimit(cfg.MaxTxPerIP)
	maxIdentity := fallbackLimit(cfg.MaxTxPerIdentity)
	maxChain := fallbackLimit(cfg.MaxTxPerChain)
	identityChainDefault := maxTx
	if maxIdentity > 0 && (identityChainDefault <= 0 || maxIdentity < identityChainDefault) {
		identityChainDefault = maxIdentity
	}
	if maxChain > 0 && (identityChainDefault <= 0 || maxChain < identityChainDefault) {
		identityChainDefault = maxChain
	}
	maxIdentityChain := cfg.MaxTxPerIdentityChain
	if maxIdentityChain <= 0 {
		maxIdentityChain = identityChainDefault
		if maxIdentityChain <= 0 {
			maxIdentityChain = maxTx
		}
	}
	rateLimits := map[string]map[string]int{
		limiterScopeIP:            {"": maxIP},
		limiterScopeIdentity:      {"": maxIdentity},
		limiterScopeChain:         {"": maxChain},
		limiterScopeIdentityChain: {"": maxIdentityChain},
	}
	for method, override := range cfg.RouteRateLimits {
		trimmedMethod := strings.TrimSpace(method)
		if trimmedMethod == "" {
			continue
		}
		routeMax := override.MaxTxPerWindow
		if routeMax <= 0 {
			routeMax = maxTx
		}
		routeFallback := func(value int) int {
			if value <= 0 {
				return routeMax
			}
			return value
		}
		routeIP := routeFallback(override.MaxTxPerIP)
		routeIdentity := routeFallback(override.MaxTxPerIdentity)
		routeChain := routeFallback(override.MaxTxPerChain)
		identityChainDefault := routeMax
		if routeIdentity > 0 && (identityChainDefault <= 0 || routeIdentity < identityChainDefault) {
			identityChainDefault = routeIdentity
		}
		if routeChain > 0 && (identityChainDefault <= 0 || routeChain < identityChainDefault) {
			identityChainDefault = routeChain
		}
		routeIdentityChain := override.MaxTxPerIdentityChain
		if routeIdentityChain <= 0 {
			routeIdentityChain = identityChainDefault
			if routeIdentityChain <= 0 {
				routeIdentityChain = routeMax
			}
		}
		if limits := rateLimits[limiterScopeIP]; limits != nil {
			limits[trimmedMethod] = routeIP
		}
		if limits := rateLimits[limiterScopeIdentity]; limits != nil {
			limits[trimmedMethod] = routeIdentity
		}
		if limits := rateLimits[limiterScopeChain]; limits != nil {
			limits[trimmedMethod] = routeChain
		}
		if limits := rateLimits[limiterScopeIdentityChain]; limits != nil {
			limits[trimmedMethod] = routeIdentityChain
		}
	}
	rateWindow := cfg.RateLimitWindow
	if rateWindow <= 0 {
		rateWindow = defaultRateLimitWindow
	}
	staleAfter := time.Duration(rateLimiterStaleMultiple) * rateWindow
	maxCallerTTL := cfg.CallerMetadataMaxTTL
	if maxCallerTTL < 0 {
		maxCallerTTL = 0
	}
	srv := &Server{
		node:                     node,
		net:                      netClient,
		txSeen:                   make(map[string]time.Time),
		rateLimiters:             make(map[string]*rateLimiter),
		potsoEvidence:            modules.NewPotsoEvidenceModule(node),
		transactions:             modules.NewTransactionsModule(node),
		escrow:                   modules.NewEscrowModule(node),
		lending:                  modules.NewLendingModule(node),
		trustedProxies:           trusted,
		readHeaderTimeout:        cfg.ReadHeaderTimeout,
		readTimeout:              cfg.ReadTimeout,
		writeTimeout:             cfg.WriteTimeout,
		idleTimeout:              cfg.IdleTimeout,
		tlsCertFile:              strings.TrimSpace(cfg.TLSCertFile),
		tlsKeyFile:               strings.TrimSpace(cfg.TLSKeyFile),
		clientCAFile:             clientCAPath,
		requireClientCert:        requireClientCert,
		operatorClientCertOU:     strings.TrimSpace(cfg.OperatorClientCertOU),
		allowInsecure:            cfg.AllowInsecure,
		allowInsecureUnspecified: cfg.AllowInsecureUnspecified,
		proxyPolicy:              policy,
		allowlist:                allowlist,
		jwtVerifier:              jwtVerifier,
		jwtVerifierErr:           jwtErr,
		swapAuth:                 swapAuth,
		swapOperatorNoHMAC:       cfg.SwapOperatorNoHMAC,
		swapPartnerLimits:        swapLimits,
		swapPartnerProviders:     normalisePartnerProviders(cfg.SwapAuth.PartnerProviders),
		swapRateWindow:           swapWindow,
		swapRateCounters:         make(map[string]*rateLimiter),
		swapNowFn:                swapNow,
		callerNonces:             make(map[string]callerNonceState),
		rateLimitMax:             rateLimits,
		methodCosts:              normalizeMethodCosts(cfg.MethodCosts),
		callerMetadataMaxTTL:     maxCallerTTL,
		rateLimitWindow:          rateWindow,
		rateLimiterStaleAfter:    staleAfter,
		rateLimiterSweepBackoff:  rateWindow,
		wsOrigins:                trimmedNonEmpty(cfg.WebSocketOrigins),
		wsOpenByIP:               make(map[string]int),
		wsMaxOpen:                cfg.WebSocketMaxConnections,
		wsMaxPerIP:               cfg.WebSocketMaxPerIP,
		queryGate:                newQueryGate(cfg.QueryMaxConcurrent, cfg.QueryMaxPerClient, cfg.QueryQueueDepth, cfg.QueryQueueWait),
		queryTimeout:             cfg.QueryTimeout,
		explorerLoopOff:          cfg.DisableExplorerLoop,
	}
	if srv.queryTimeout <= 0 {
		srv.queryTimeout = defaultQueryTimeout
	}
	if srv.wsMaxOpen <= 0 {
		srv.wsMaxOpen = defaultWebSocketMaxConnections
	}
	if srv.wsMaxPerIP <= 0 {
		srv.wsMaxPerIP = defaultWebSocketMaxPerIP
	}
	srv.swapStable.assets = make(map[string]stablequote.Asset)
	srv.swapStable.now = time.Now
	if node != nil {
		srv.posRealtime = NewFinalityStream(node)
		srv.explorerWindow = explorerDefaultRecentBlocks
		srv.explorerRealtime = NewExplorerStream()
		srv.loadExplorerActivityTotals()
		if srv.explorerLoopOff {
			slog.Info("rpc: the explorer snapshot loop is disabled by configuration; snapshots are built when asked for")
		} else {
			srv.startExplorerSnapshotLoop()
			// The public lending reads need to know which blocks hold a lending
			// transaction; find out in the background, gently, so that the first
			// read after a restart does not have to (see lending_replay_index.go).
			go srv.lending.WarmReplayIndex(context.Background())
		}
	}
	return srv, nil
}

func newJWTVerifier(cfg JWTConfig) (*jwtVerifier, error) {
	method := strings.ToUpper(strings.TrimSpace(cfg.Alg))
	if method == "" {
		method = jwt.SigningMethodHS256.Alg()
	}

	issuer := strings.TrimSpace(cfg.Issuer)
	if issuer == "" {
		return nil, errors.New("JWT issuer is required")
	}
	audiences := make([]string, 0, len(cfg.Audience))
	for _, aud := range cfg.Audience {
		trimmed := strings.TrimSpace(aud)
		if trimmed != "" {
			audiences = append(audiences, trimmed)
		}
	}
	if len(audiences) == 0 {
		return nil, errors.New("at least one JWT audience is required")
	}

	var signingMethod jwt.SigningMethod
	var key interface{}
	switch method {
	case jwt.SigningMethodHS256.Alg():
		envKey := strings.TrimSpace(cfg.HSSecretEnv)
		if envKey == "" {
			return nil, errors.New("HS256 requires HSSecretEnv to be set")
		}
		secret := strings.TrimSpace(os.Getenv(envKey))
		if secret == "" {
			return nil, fmt.Errorf("JWT secret environment variable %s is empty", envKey)
		}
		signingMethod = jwt.SigningMethodHS256
		key = []byte(secret)
	case jwt.SigningMethodRS256.Alg():
		path := strings.TrimSpace(cfg.RSAPublicKeyFile)
		if path == "" {
			return nil, errors.New("RS256 requires RSAPublicKeyFile to be set")
		}
		pemData, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read RSA public key: %w", err)
		}
		rsaKey, err := parseRSAPublicKey(pemData)
		if err != nil {
			return nil, err
		}
		signingMethod = jwt.SigningMethodRS256
		key = rsaKey
	default:
		return nil, fmt.Errorf("unsupported JWT algorithm %q", method)
	}

	leeway := time.Duration(cfg.MaxSkewSeconds) * time.Second
	if cfg.MaxSkewSeconds <= 0 {
		leeway = 30 * time.Second
	}
	verifier := &jwtVerifier{
		method:   signingMethod,
		key:      key,
		issuer:   issuer,
		audience: audiences,
		leeway:   leeway,
		now:      time.Now,
	}
	return verifier, nil
}

func parseRSAPublicKey(data []byte) (*rsa.PublicKey, error) {
	for {
		block, rest := pem.Decode(data)
		if block == nil {
			break
		}
		data = rest
		switch block.Type {
		case "PUBLIC KEY":
			pub, err := x509.ParsePKIXPublicKey(block.Bytes)
			if err != nil {
				return nil, fmt.Errorf("parse RSA public key: %w", err)
			}
			rsaKey, ok := pub.(*rsa.PublicKey)
			if !ok {
				return nil, errors.New("parsed public key is not RSA")
			}
			return rsaKey, nil
		case "RSA PUBLIC KEY":
			rsaKey, err := x509.ParsePKCS1PublicKey(block.Bytes)
			if err != nil {
				return nil, fmt.Errorf("parse PKCS1 RSA public key: %w", err)
			}
			return rsaKey, nil
		}
	}
	return nil, errors.New("no RSA public key found in PEM data")
}

func (v *jwtVerifier) Verify(token string) (*rpcClaims, error) {
	if v == nil {
		return nil, errors.New("JWT verifier not configured")
	}
	opts := []jwt.ParserOption{
		jwt.WithValidMethods([]string{v.method.Alg()}),
		jwt.WithIssuer(v.issuer),
		// A token with no expiry would never lapse, so exp must be present.
		jwt.WithExpirationRequired(),
	}
	if v.leeway > 0 {
		opts = append(opts, jwt.WithLeeway(v.leeway))
	}
	if v.now != nil {
		opts = append(opts, jwt.WithTimeFunc(func() time.Time { return v.now() }))
	}
	claims := &rpcClaims{}
	parsed, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (interface{}, error) {
		return v.key, nil
	}, opts...)
	if err != nil {
		return nil, err
	}
	if !parsed.Valid {
		return nil, errors.New("token validation failed")
	}
	if len(v.audience) > 0 {
		if claims, ok := parsed.Claims.(*rpcClaims); ok {
			matched := false
			for _, aud := range v.audience {
				for _, claimAud := range claims.Audience {
					if strings.EqualFold(claimAud, aud) {
						matched = true
						break
					}
				}
				if matched {
					break
				}
			}
			if !matched {
				return nil, errors.New("token audience mismatch")
			}
		}
	}
	return claims, nil
}

// ConfigureStableEngine wires a stable-quote engine into the RPC surface --
// a stablequote.HTTPClient calling out to a standalone quote service, or any
// other stablequote.Engine (see the stablequote package doc comment).
// engine must never be a
// typed nil (e.g. a nil *stablequote.HTTPClient) -- pass a genuinely
// nil interface value (don't call this at all) if there's no engine to
// wire up, or the nil checks in swap_stable_handlers.go will see a
// non-nil interface wrapping a nil pointer and panic on first use.
func (s *Server) ConfigureStableEngine(engine stablequote.Engine, limits stablequote.Limits, assets []stablequote.Asset, now func() time.Time) {
	if s == nil {
		return
	}
	s.swapStableMu.Lock()
	defer s.swapStableMu.Unlock()
	s.swapStable.engine = engine
	s.swapStable.limits = limits
	if s.swapStable.assets == nil {
		s.swapStable.assets = make(map[string]stablequote.Asset)
	} else {
		for k := range s.swapStable.assets {
			delete(s.swapStable.assets, k)
		}
	}
	for _, asset := range assets {
		symbol := strings.ToUpper(strings.TrimSpace(asset.Symbol))
		if symbol == "" {
			continue
		}
		s.swapStable.assets[symbol] = asset
	}
	if now != nil {
		s.swapStable.now = now
	} else {
		s.swapStable.now = time.Now
	}
}

func (s *Server) Start(addr string) error {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	fmt.Printf("Starting JSON-RPC server on %s\n", listener.Addr())
	return s.Serve(listener)
}

// Serve runs the RPC server using the provided listener. The listener is
// closed when Serve returns.
func (s *Server) Serve(listener net.Listener) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handle)
	mux.HandleFunc("/ws/pos/finality", s.handlePOSFinalityWS)
	mux.HandleFunc("/ws/explorer", s.handleExplorerWS)

	grpcServer := grpc.NewServer()
	if s.posRealtime != nil {
		posv1.RegisterRealtimeServer(grpcServer, s.posRealtime)
	}

	// NHB-AUDIT-S3, RETIRED 2026-09-18: the POS Tx and Registry gRPC
	// services (AuthorizePayment/CapturePayment/VoidPayment and
	// RegisterMerchant/RegisterDevice/PauseMerchant/ResumeMerchant/
	// RevokeDevice/RestoreDevice) are no longer registered on this server.
	// Every one of those methods -- Registry included, despite an earlier
	// comment here calling it "read-only": it is not, RegisterMerchant/
	// PauseMerchant/etc. are all mutations -- routed through the same
	// submitPayload helper (rpc/pos_grpc.go), which can never produce a
	// genuinely authorized transaction: core/state_pos.go's
	// applyPOSAuthorize (and its siblings) require the signer to equal the
	// message's own payer/merchant field, but these proto messages carry no
	// signature field for a real caller to supply one, and a server-held
	// signer would make the validator itself the on-chain payer/merchant --
	// moving the validator's own funds, not fixing the gap. There is no
	// server-side change that makes this service produce a real
	// authorization; the working pattern (used by the gateway's own POS
	// feature today) signs TxTypePOSAuthorize/Capture/Void client-side with
	// the payer's own wallet key and submits via standard
	// nhb_sendTransaction, exactly like any other wallet transaction. This
	// was a formal retirement decision, not an oversight: rather than leave
	// a permanently-erroring service reachable on the RPC port indefinitely,
	// it is unregistered here. The implementation (posServer in
	// pos_grpc.go) is left in place, unregistered, as a reference for a
	// future real client-signed-envelope submission path if one is ever
	// built with an actual signature field on the wire messages.

	baseHandler := s.grpcHandler(grpcServer, mux)
	srv := &http.Server{
		Addr:              listener.Addr().String(),
		Handler:           baseHandler,
		ReadHeaderTimeout: s.readHeaderTimeout,
		ReadTimeout:       s.readTimeout,
		WriteTimeout:      s.writeTimeout,
		IdleTimeout:       s.idleTimeout,
	}

	tlsConfig, err := s.buildTLSConfig()
	if err != nil {
		_ = listener.Close()
		return err
	}
	if tlsConfig != nil {
		srv.TLSConfig = tlsConfig
		if err := http2.ConfigureServer(srv, &http2.Server{}); err != nil {
			_ = listener.Close()
			return fmt.Errorf("configure http2: %w", err)
		}
	} else {
		if !s.allowInsecure {
			_ = listener.Close()
			return errors.New("TLS is required for RPC server; configure certificates or enable AllowInsecure")
		}
		loopback := isLoopback(listener.Addr(), s.allowInsecureUnspecified)
		observability.Security().RecordInsecureBind("rpc", loopback)
		tcpAddr, _ := listener.Addr().(*net.TCPAddr)
		var ip net.IP
		if tcpAddr != nil {
			ip = tcpAddr.IP
		}
		unspecified := ip == nil || ip.IsUnspecified()
		if !loopback {
			fmt.Printf("AllowInsecure enabled but plaintext RPC attempted on non-loopback address %s; refusing to start\n", listener.Addr())
			if unspecified && !s.allowInsecureUnspecified {
				fmt.Printf("Hint: leave RPCAllowInsecureUnspecified=false in production. Set it to true only for controlled lab port-forwarding.\n")
			}
			_ = listener.Close()
			return errors.New("plaintext RPC is only permitted on loopback interfaces")
		}
		if unspecified && s.allowInsecureUnspecified {
			fmt.Printf("AllowInsecure enabled; treating unspecified bind %s as loopback via RPCAllowInsecureUnspecified override\n", listener.Addr())
		} else {
			fmt.Printf("AllowInsecure enabled; plaintext RPC bound to loopback interface %s\n", listener.Addr())
		}
		srv.Handler = h2c.NewHandler(baseHandler, &http2.Server{})
	}

	s.serverMu.Lock()
	s.httpServer = srv
	s.grpcServer = grpcServer
	s.serverMu.Unlock()

	defer func() {
		// Stop, not GracefulStop: the streams are served through net/http
		// (grpcHandler), and GracefulStop calls Drain on every registered
		// transport, which that transport does not implement; it panics with a
		// stream open (ledger PL-EXT-152).
		grpcServer.Stop()
		s.serverMu.Lock()
		s.httpServer = nil
		s.grpcServer = nil
		s.serverMu.Unlock()
	}()

	if tlsConfig != nil {
		return srv.Serve(tls.NewListener(listener, tlsConfig))
	}
	return srv.Serve(listener)
}

// Shutdown gracefully terminates the RPC server if it is running.
func (s *Server) Shutdown(ctx context.Context) error {
	s.serverMu.Lock()
	srv := s.httpServer
	grpcSrv := s.grpcServer
	s.serverMu.Unlock()

	if grpcSrv != nil {
		// Stop ends every open finality stream (a client reconnects with its
		// cursor). GracefulStop is not usable here: the streams are served
		// through net/http, and it panics "Drain() is not implemented" while
		// one is open, in a goroutine, which takes the whole process down
		// (ledger PL-EXT-152).
		grpcSrv.Stop()
	}

	if srv == nil {
		return nil
	}
	return srv.Shutdown(ctx)
}

// grpcHandler sends the gRPC POS services to grpcServer and everything else to
// other. The finality stream is public like the WebSocket streams, so it is
// admitted the same way: the client address must resolve, be on the allowlist
// and fit under the stream caps, and it holds its slot until the stream ends.
func (s *Server) grpcHandler(grpcServer *grpc.Server, other http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.Contains(r.Header.Get("Content-Type"), "application/grpc") {
			// Only intercept registered POS services, forward others to the proxy
			if strings.HasPrefix(r.URL.Path, "/pos.v1.") {
				release, ok := s.admitGRPCStream(w, r)
				if !ok {
					return
				}
				defer release()
				grpcServer.ServeHTTP(w, r)
				return
			}
		}
		other.ServeHTTP(w, r)
	})
}

func (s *Server) buildTLSConfig() (*tls.Config, error) {
	certPath := strings.TrimSpace(s.tlsCertFile)
	keyPath := strings.TrimSpace(s.tlsKeyFile)
	if certPath == "" && keyPath == "" {
		return nil, nil
	}
	if certPath == "" || keyPath == "" {
		return nil, fmt.Errorf("both TLS certificate and key paths must be provided")
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("load TLS key pair: %w", err)
	}
	config := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	if s.clientCAFile != "" {
		caPEM, err := os.ReadFile(s.clientCAFile)
		if err != nil {
			return nil, fmt.Errorf("read TLS client CA file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("failed to parse TLS client CA file")
		}
		config.ClientCAs = pool
		config.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return config, nil
}

func isLoopback(addr net.Addr, allowUnspecified bool) bool {
	tcpAddr, ok := addr.(*net.TCPAddr)
	if !ok {
		return false
	}
	ip := tcpAddr.IP
	if ip == nil {
		return allowUnspecified
	}
	if ip.IsUnspecified() {
		return allowUnspecified
	}
	if ip.IsLoopback() {
		return true
	}
	return false
}

type RPCRequest struct {
	JSONRPC string            `json:"jsonrpc"`
	Method  string            `json:"method"`
	Params  []json.RawMessage `json:"params"`
	// ID is the request id as it came (an int, a string or a json.Number), and
	// is echoed in the response; see RPCRequest.UnmarshalJSON.
	ID interface{} `json:"id"`
}

type RPCResponse struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      interface{} `json:"id"`
	Result  interface{} `json:"result,omitempty"`
	Error   *RPCError   `json:"error,omitempty"`
}

type rpcResultEnvelope struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      interface{} `json:"id"`
	Result  interface{} `json:"result"`
}

type rpcResponseRecorder struct {
	http.ResponseWriter
	status int
	// throttle names why a 429 was written when it was not the rate limiter (see
	// writeQueryFailure); empty means the rate limiter.
	throttle string
}

func (r *rpcResponseRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

type RPCError struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

func writeError(w http.ResponseWriter, status int, id interface{}, code int, message string, data interface{}) {
	if status <= 0 {
		status = http.StatusBadRequest
	}
	if status != http.StatusOK {
		w.WriteHeader(status)
	}
	errObj := &RPCError{Code: code, Message: message}
	if data != nil && !shouldScrubErrorDetails(status, code) {
		errObj.Data = data
	}
	resp := RPCResponse{JSONRPC: jsonRPCVersion, ID: id, Error: errObj}
	_ = json.NewEncoder(w).Encode(resp)
}

func shouldScrubErrorDetails(status int, code int) bool {
	if status >= http.StatusInternalServerError {
		return true
	}
	return code == codeServerError
}

func writeResult(w http.ResponseWriter, id interface{}, result interface{}) {
	resp := RPCResponse{JSONRPC: jsonRPCVersion, ID: id, Result: result}
	_ = json.NewEncoder(w).Encode(resp)
}

func writeResultAllowNil(w http.ResponseWriter, id interface{}, result interface{}) {
	resp := rpcResultEnvelope{JSONRPC: jsonRPCVersion, ID: id, Result: result}
	_ = json.NewEncoder(w).Encode(resp)
}

func moduleAndMethod(method string) (string, string) {
	trimmed := strings.TrimSpace(method)
	if trimmed == "" {
		return "", ""
	}
	if idx := strings.Index(trimmed, "_"); idx > 0 {
		module := trimmed[:idx]
		action := trimmed[idx+1:]
		if action == "" {
			action = "call"
		}
		return module, action
	}
	return trimmed, "call"
}

func isPublicSwapMethod(method string) bool {
	switch strings.TrimSpace(method) {
	case "swap_submitVoucher", "swap_voucher_get", "swap_voucher_list", "swap_voucher_export",
		"nhb_requestSwapApproval", "nhb_swapMint", "nhb_swapBurn", "nhb_getSwapStatus",
		"nhb_getSwapQuote", "nhb_checkSwapAllowance", "nhb_getOraclePrice",
		"swap_getRiskParams", "swap_getRedemptionFeeParams":
		return true
	default:
		return false
	}
}

// swapMethodExemptFromOperatorGate reports whether method is exempt from the
// operator-role gate because it is a public swap method. The exemption rests on the
// per-partner HMAC check being the stronger control, but that check runs only when the
// node has partner secrets (s.swapAuth != nil); without them the effective requirement
// for nhb_swapMint, nhb_swapBurn and swap_voucher_get/list/export is any valid bearer
// token. With swapOperatorNoHMAC set, those methods lose the
// exemption when there is no partner check to stand in for the operator role
// (PL-R5T-84). swap_submitVoucher keeps it either way: its own control is the on-chain
// voucher signature, as mint_with_sig's is.
func (s *Server) swapMethodExemptFromOperatorGate(method string) bool {
	if !isPublicSwapMethod(method) {
		return false
	}
	if !s.swapOperatorNoHMAC || s.swapAuth != nil {
		return true
	}
	return strings.TrimSpace(method) == "swap_submitVoucher"
}

// isSelfAuthenticatedMintMethod reports whether method is exempt from the
// operator-role gate for the same reason isPublicSwapMethod's methods are:
// it already carries its own, independent, longer-standing authorization
// control that is at least as strong as the shared operator role. It is kept
// separate from isPublicSwapMethod -- rather than folded into that switch --
// because isPublicSwapMethod is also used above (where s.swapAuth != nil) to
// REQUIRE the per-partner swap HMAC check via authenticateSwapRequest.
// mint_with_sig does not carry, and must not be made to carry, an HMAC swap
// credential: its independent control is an on-chain secp256k1 voucher
// signature, checked by handleMintWithSig/MintWithSignature and then by
// applyMintTransaction's requirement that the recovered signer hold
// MINTER_NHB (core/state_transition.go). Requiring an operator-role JWT on
// top would not tighten anything -- a forged or stolen voucher signature
// already fails independently of any JWT -- and would instead break every
// legitimate off-chain caller of mint_with_sig, which presents the
// voucher signature itself and carries no
// bearer credential.
func isSelfAuthenticatedMintMethod(method string) bool {
	switch strings.TrimSpace(method) {
	case "mint_with_sig":
		return true
	default:
		return false
	}
}

// isSignatureThresholdAuthorizedMethod reports whether method is exempt from
// the operator-role gate for a related but narrower reason than
// isSelfAuthenticatedMintMethod's: unlike mint_with_sig, buyback_submitRefPrice
// and lending_submitRefPrice's case arms in handle() already call
// requireAuthInto themselves (and have since before any operator-role concept
// existed here), so they already require a validly-authenticated credential.
// What this exemption removes is only the ADDITIONAL operator-role
// requirement layered on top of that pre-existing check -- it does not, and
// must not, make either method reachable with no credential at all.
//
// Both methods' real, independent authorization is an M-of-N signature
// threshold against a genesis-declared signer quorum, verified on-chain
// (core/buyback_tx.go's applyBuybackRefPrice and core/lending_tx.go's
// applyLendingRefPriceTransaction, via AddTransaction's synchronous
// simulation -- see core/buyback_submission_test.go's
// TestSubmitBuybackRefPrice_InsufficientSignaturesRejected and
// TestSubmitBuybackRefPrice_WrongEpochRejected for that pre-existing control,
// unrelated to this branch). This handler layer does no cryptographic
// verification itself; it only decodes the request and forwards it.
//
// An off-chain reference-price submitter
// authenticates to both endpoints today with a credential that does not, and
// should not, carry the operator role: requiring one would not tighten
// anything (a forged or below-threshold signature bundle already fails
// independently of any JWT role), and would instead force a narrow-purpose
// price-feed submitter to be issued a blanket operator-role credential it
// doesn't need and shouldn't have -- operator role also grants net_ban,
// sync_snapshot_import, and every other operator-only method, which is real
// privilege creep for this caller.
func isSignatureThresholdAuthorizedMethod(method string) bool {
	switch strings.TrimSpace(method) {
	case "buyback_submitRefPrice", "lending_submitRefPrice":
		return true
	default:
		return false
	}
}

// retiredRPCMethods is every operator-only method whose dispatch case does no
// work for any caller: its handler is a bare codeMethodDisabled reply (HTTP 410
// Gone), or, for potso_submitEvidence, it has no dispatch case at all and
// answers 404 (unknown method). See each handler's own doc comment
// (posSweepRPCDisabledMessage, potsoRewardClaimRPCDisabledMessage,
// reputationRPCDisabledMessage, syncSnapshotRPCDisabledMessage,
// sponsorshipToggleRPCDisabledMessage, milestoneRPCDisabledMessage, and the
// lending, stake, loyalty, creator, identity, claimable, escrow and p2p
// equivalents) for why each one was retired instead of just gated.
//
// Only a name whose handler really does nothing may be listed: the operator
// gate is skipped for these, so a handler that starts doing work again must be
// taken off this list in the same change (rpc/retired_methods_gate_test.go
// fails if one is left on it). creator_payouts, escrow_milestoneGet and
// sync_status are NOT retired -- they still have a live read path.
//
// Names are matched exactly, as the dispatch switch matches them.
var retiredRPCMethods = map[string]struct{}{
	// Removed from the dispatch switch altogether.
	"potso_submitEvidence": {},

	// State-writing RPCs and snapshot methods answered with 410.
	"pos_sweepVoids":           {},
	"potso_reward_claim":       {},
	"reputation_verifySkill":   {},
	"sync_snapshot_export":     {},
	"sync_snapshot_import":     {},
	"tx_setSponsorshipEnabled": {},

	// Milestone escrow writers.
	"escrow_milestoneCreate":             {},
	"escrow_milestoneFund":               {},
	"escrow_milestoneRelease":            {},
	"escrow_milestoneCancel":             {},
	"escrow_milestoneSubscriptionUpdate": {},

	// Legacy direct-state writers.
	"lending_supplyNHB":        {},
	"lending_withdrawNHB":      {},
	"lending_depositZNHB":      {},
	"lending_withdrawZNHB":     {},
	"lending_borrowNHB":        {},
	"lending_borrowNHBWithFee": {},
	"lending_repayNHB":         {},
	"lending_liquidate":        {},
	"stake_delegate":           {},
	"stake_undelegate":         {},
	"stake_claim":              {},
	"stake_claimRewards":       {},
	"loyalty_createBusiness":   {},
	"loyalty_setPaymaster":     {},
	"loyalty_addMerchant":      {},
	"loyalty_removeMerchant":   {},
	"loyalty_createProgram":    {},
	"loyalty_updateProgram":    {},
	"loyalty_pauseProgram":     {},
	"loyalty_resumeProgram":    {},
	"creator_publish":          {},
	"creator_tip":              {},
	"creator_stake":            {},
	"creator_unstake":          {},
	"identity_setAlias":        {},
	"identity_setAvatar":       {},
	"identity_addAddress":      {},
	"identity_removeAddress":   {},
	"identity_setPrimary":      {},
	"identity_rename":          {},
	"identity_createClaimable": {},
	"identity_claim":           {},
	"claimable_create":         {},
	"claimable_claim":          {},
	"claimable_cancel":         {},
	"escrow_create":            {},
	"escrow_fund":              {},
	"escrow_release":           {},
	"escrow_refund":            {},
	"escrow_dispute":           {},
	"escrow_expire":            {},
	"escrow_resolve":           {},
	"p2p_createTrade":          {},
	"p2p_settle":               {},
	"p2p_dispute":              {},
	"p2p_resolve":              {},
}

// isRetiredMethod reports whether method is in retiredRPCMethods, i.e. its
// handler does no work for any caller (it answers 410 Gone via
// codeMethodDisabled, or 404 when it has no dispatch case) rather than doing
// anything a credential could unlock. All of these are listed in
// OperatorOnlyMethods or covered by its "sync_" prefix for the reason explained
// in rpc/operator_methods.go's comments -- this exemption is what keeps the
// operator gate from intercepting them before they reach their own answer, the
// same shape as isPublicSwapMethod/isSelfAuthenticatedMintMethod/
// isSignatureThresholdAuthorizedMethod above, except these need no credential
// at all rather than a different one.
//
// The match is exact (no trimming): the dispatch switch matches req.Method
// exactly, so a padded or otherwise decorated spelling reaches no handler and
// must stay behind the gate like any other caller of an operator-only name.
func isRetiredMethod(method string) bool {
	_, ok := retiredRPCMethods[method]
	return ok
}

type BalanceResponse struct {
	Address               string                `json:"address"`
	BalanceNHB            *big.Int              `json:"balanceNHB"`
	BalanceZNHB           *big.Int              `json:"balanceZNHB"`
	Stake                 *big.Int              `json:"stake"`
	LockedZNHB            *big.Int              `json:"lockedZNHB"`
	DelegatedValidator    string                `json:"delegatedValidator,omitempty"`
	PendingUnbonds        []StakeUnbondResponse `json:"pendingUnbonds,omitempty"`
	UnbondingCompletesAt  uint64                `json:"unbondingCompletesAt,omitempty"`
	PendingStakingRewards *big.Int              `json:"pendingStakingRewards,omitempty"`
	Username              string                `json:"username"`
	Nonce                 uint64                `json:"nonce"`
	EngagementScore       uint64                `json:"engagementScore"`
	ValidatorRegistered   bool                  `json:"validatorRegistered"`
	ValidatorRegisteredAt uint64                `json:"validatorRegisteredAt,omitempty"`
}

type StakeUnbondResponse struct {
	ID          uint64   `json:"id"`
	Validator   string   `json:"validator"`
	Amount      *big.Int `json:"amount"`
	ReleaseTime uint64   `json:"releaseTime"`
}

// POSAuthorizationResult is the JSON shape returned by pos_getAuthorization
// and pos_getAuthorizationByIntentRef.
type POSAuthorizationResult struct {
	ID             string `json:"id"`
	Payer          string `json:"payer"`
	Merchant       string `json:"merchant"`
	Amount         string `json:"amount"`
	CapturedAmount string `json:"capturedAmount"`
	RefundedAmount string `json:"refundedAmount"`
	Expiry         uint64 `json:"expiry"`
	IntentRef      string `json:"intentRef,omitempty"`
	Status         string `json:"status"`
	CreatedAt      uint64 `json:"createdAt"`
	UpdatedAt      uint64 `json:"updatedAt"`
	VoidReason     string `json:"voidReason,omitempty"`
	// TxHash is a best-effort, RPC-only nicety sourced from this
	// validator's in-memory POS finality cache (core/pos_stream.go's
	// PosIntentTxHash) -- absent (omitted, not an error) if this
	// validator's process has restarted since, or never saw, this intent.
	// Never authoritative; no reconciliation logic may depend on it.
	TxHash string `json:"txHash,omitempty"`
}

func decodeHexParam(value string) ([]byte, error) {
	trimmed := strings.TrimSpace(value)
	trimmed = strings.TrimPrefix(trimmed, "0x")
	trimmed = strings.TrimPrefix(trimmed, "0X")
	return hex.DecodeString(trimmed)
}

func posAuthorizationStatusLabel(status pos.AuthorizationStatus) string {
	switch status {
	case pos.AuthorizationStatusPending:
		return "pending"
	case pos.AuthorizationStatusCaptured:
		return "captured"
	case pos.AuthorizationStatusVoided:
		return "voided"
	case pos.AuthorizationStatusExpired:
		return "expired"
	default:
		return "unknown"
	}
}

func buildPOSAuthorizationResult(auth *pos.Authorization, txHash []byte) *POSAuthorizationResult {
	if auth == nil {
		return nil
	}
	amount := "0"
	if auth.Amount != nil {
		amount = auth.Amount.String()
	}
	captured := "0"
	if auth.CapturedAmount != nil {
		captured = auth.CapturedAmount.String()
	}
	refunded := "0"
	if auth.RefundedAmount != nil {
		refunded = auth.RefundedAmount.String()
	}
	result := &POSAuthorizationResult{
		ID:             ensureHexPrefix(hex.EncodeToString(auth.ID[:])),
		Payer:          crypto.MustNewAddress(crypto.NHBPrefix, auth.Payer[:]).String(),
		Merchant:       crypto.MustNewAddress(crypto.NHBPrefix, auth.Merchant[:]).String(),
		Amount:         amount,
		CapturedAmount: captured,
		RefundedAmount: refunded,
		Expiry:         auth.Expiry,
		Status:         posAuthorizationStatusLabel(auth.Status),
		CreatedAt:      auth.CreatedAt,
		UpdatedAt:      auth.UpdatedAt,
		VoidReason:     auth.VoidReason,
	}
	if len(auth.IntentRef) > 0 {
		result.IntentRef = ensureHexPrefix(hex.EncodeToString(auth.IntentRef))
	}
	if len(txHash) > 0 {
		result.TxHash = ensureHexPrefix(hex.EncodeToString(txHash))
	}
	return result
}

func (s *Server) handlePOSGetAuthorization(w http.ResponseWriter, _ *http.Request, req *RPCRequest) {
	if s.node == nil {
		writeError(w, http.StatusServiceUnavailable, req.ID, codeServerError, "node unavailable", nil)
		return
	}
	if len(req.Params) != 1 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "exactly one parameter expected", nil)
		return
	}
	var idHex string
	if err := json.Unmarshal(req.Params[0], &idHex); err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "authorization id must be a hex string", err.Error())
		return
	}
	decoded, err := decodeHexParam(idHex)
	if err != nil || len(decoded) != 32 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "authorization id must be a 32-byte hex string", nil)
		return
	}
	var id [32]byte
	copy(id[:], decoded)
	auth, err := s.node.GetPOSAuthorization(id)
	if err != nil {
		if pos.IsNotFound(err) {
			writeResultAllowNil(w, req.ID, nil)
			return
		}
		slog.Error("rpc: get POS authorization failed", slog.String("id", idHex), slog.Any("error", err))
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "failed to load authorization", nil)
		return
	}
	txHash, _ := s.node.PosIntentTxHash(auth.IntentRef)
	writeResult(w, req.ID, buildPOSAuthorizationResult(auth, txHash))
}

func (s *Server) handlePOSGetAuthorizationByIntentRef(w http.ResponseWriter, _ *http.Request, req *RPCRequest) {
	if s.node == nil {
		writeError(w, http.StatusServiceUnavailable, req.ID, codeServerError, "node unavailable", nil)
		return
	}
	if len(req.Params) != 1 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "exactly one parameter expected", nil)
		return
	}
	var refHex string
	if err := json.Unmarshal(req.Params[0], &refHex); err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "intentRef must be a hex string", err.Error())
		return
	}
	decoded, err := decodeHexParam(refHex)
	if err != nil || len(decoded) == 0 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "intentRef must be a non-empty hex string", nil)
		return
	}
	auth, err := s.node.GetPOSAuthorizationByIntentRef(decoded)
	if err != nil {
		if pos.IsNotFound(err) {
			writeResultAllowNil(w, req.ID, nil)
			return
		}
		slog.Error("rpc: get POS authorization by intent ref failed", slog.String("intentRef", refHex), slog.Any("error", err))
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "failed to load authorization", nil)
		return
	}
	txHash, _ := s.node.PosIntentTxHash(auth.IntentRef)
	writeResult(w, req.ID, buildPOSAuthorizationResult(auth, txHash))
}

type EpochSummaryResult struct {
	Epoch                  uint64   `json:"epoch"`
	Height                 uint64   `json:"height"`
	FinalizedAt            int64    `json:"finalizedAt"`
	TotalWeight            string   `json:"totalWeight"`
	ActiveValidators       []string `json:"activeValidators"`
	EligibleValidatorCount int      `json:"eligibleValidatorCount"`
}

type EpochWeightResult struct {
	Address    string `json:"address"`
	Stake      string `json:"stake"`
	Engagement uint64 `json:"engagement"`
	Composite  string `json:"compositeWeight"`
}

type EpochSnapshotResult struct {
	Epoch       uint64              `json:"epoch"`
	Height      uint64              `json:"height"`
	FinalizedAt int64               `json:"finalizedAt"`
	TotalWeight string              `json:"totalWeight"`
	Weights     []EpochWeightResult `json:"weights"`
	Selected    []string            `json:"selectedValidators"`
}

func parseEpochParam(raw json.RawMessage) (uint64, bool, error) {
	if raw == nil {
		return 0, false, nil
	}

	var direct uint64
	if err := json.Unmarshal(raw, &direct); err == nil {
		return direct, true, nil
	}

	var wrapper struct {
		Epoch *uint64 `json:"epoch"`
	}
	if err := json.Unmarshal(raw, &wrapper); err == nil && wrapper.Epoch != nil {
		return *wrapper.Epoch, true, nil
	}

	return 0, false, fmt.Errorf("invalid epoch parameter")
}

// handle is the main request handler that routes to specific handlers.
func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	reader := http.MaxBytesReader(w, r.Body, maxRequestBytes)
	defer func() {
		_ = reader.Close()
	}()

	w.Header().Set("Content-Type", "application/json")

	client, err := s.resolveClient(r)
	if err != nil {
		writeError(w, http.StatusForbidden, nil, codeUnauthorized, "invalid client address", err.Error())
		return
	}
	clientIP := client.ip
	if !s.isClientAllowed(clientIP) {
		writeError(w, http.StatusForbidden, nil, codeUnauthorized, "client address not allowed", nil)
		return
	}
	ctx := context.WithValue(r.Context(), clientIPContextKey, clientIP)
	limiterKey := s.limiterKeyFor(r, client)
	ctx = context.WithValue(ctx, limiterKeyContextKey, limiterKey)
	ctx = context.WithValue(ctx, limiterSharedContextKey, client.unattributed)
	r = r.WithContext(ctx)

	body, err := io.ReadAll(reader)
	if err != nil {
		status := http.StatusBadRequest
		message := "failed to read request body"
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			status = http.StatusRequestEntityTooLarge
			message = fmt.Sprintf("request body exceeds %d bytes", maxRequestBytes)
		}
		writeError(w, status, nil, codeInvalidRequest, message, err.Error())
		return
	}
	if len(bytes.TrimSpace(body)) == 0 {
		writeError(w, http.StatusBadRequest, nil, codeInvalidRequest, "request body required", nil)
		return
	}
	// A number of more than types.MaxDecimalDigits digits is refused before anything
	// reads it: turning a decimal into a big integer takes time quadratic in its
	// length, so one body at the size limit cost about a second of a core, and the
	// per-source limiter below only counts a request after it has been read
	// (ledger PL-EXT-85, claim 2). This covers a number written bare; a number in a
	// string is bounded where the string is read (types.ParseDecimal).
	if err := types.CheckJSONNumbers(body); err != nil {
		writeError(w, http.StatusBadRequest, nil, codeInvalidRequest, "a number in the request has too many digits", nil)
		return
	}

	req := &RPCRequest{}
	if err := json.Unmarshal(body, req); err != nil {
		writeError(w, http.StatusBadRequest, nil, codeParseError, "invalid JSON payload", err.Error())
		return
	}
	if req.JSONRPC != "" && req.JSONRPC != jsonRPCVersion {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidRequest, "unsupported jsonrpc version", req.JSONRPC)
		return
	}
	if req.Method == "" {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidRequest, "method required", nil)
		return
	}

	moduleName, methodName := metricModuleAndMethod(req.Method)
	recorder := &rpcResponseRecorder{ResponseWriter: w, status: http.StatusOK}
	start := time.Now()
	defer func() {
		if moduleName == "" {
			return
		}
		metrics := observability.ModuleMetrics()
		metrics.Observe(moduleName, methodName, recorder.status, time.Since(start))
		if recorder.status == http.StatusTooManyRequests {
			reason := recorder.throttle
			if reason == "" {
				reason = "rate_limit"
			}
			metrics.RecordThrottle(moduleName, reason)
		}
	}()

	if s.swapAuth != nil && isPublicSwapMethod(req.Method) {
		principal, err := s.authenticateSwapRequest(r, body)
		if err != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, codeUnauthorized, err.Error(), nil)
			return
		}
		if allowed, retryAfter := s.allowSwapPrincipalWithRetryAfter(principal.APIKey, s.swapNow()); !allowed {
			recorder.Header().Set("Retry-After", strconv.FormatInt(retryAfterSeconds(retryAfter), 10))
			writeError(recorder, http.StatusTooManyRequests, req.ID, codeRateLimited, "swap partner rate limit exceeded", nil)
			return
		}
		// The handlers of the voucher ledger reads need to know WHICH partner this
		// is, not only that it is one (PL-EXT-32).
		r = r.WithContext(context.WithValue(r.Context(), swapPartnerContextKey, principal.APIKey))
	}

	if req.Method != "nhb_sendTransaction" {
		source := s.clientSource(r)
		// The identity the per-identity quotas are counted under is the subject of a
		// valid bearer token, read HERE, before the limiter: the only place that puts
		// an identity into the request context is requireAuth, which runs later and
		// only inside the methods that ask for it, so on this path the identity used
		// to be empty for every call and MaxTxPerIdentity (and the per-route identity
		// overrides) never applied (PL-EXT-37). A request with no token, or one that
		// does not verify, has no identity and is limited by its address alone, as
		// before; authentication is not made mandatory by this. The value is used
		// only to pick the limiter's key: it is not put into the context, so no
		// handler sees anything it did not see before.
		identity, _ := r.Context().Value(clientIdentityContextKey).(string)
		if identity == "" {
			identity = s.serviceIdentity(r)
		}
		if allowed, retryAfter := s.allowSourceWithRetryAfter(source, identity, "", req.Method, time.Now()); !allowed {
			recorder.Header().Set("Retry-After", strconv.FormatInt(retryAfterSeconds(retryAfter), 10))
			writeError(recorder, http.StatusTooManyRequests, req.ID, codeRateLimited, "RPC rate limit exceeded", source)
			return
		}
	}

	// Node-level operator-only enforcement. This runs for EVERY method in
	// OperatorOnlyMethods / OperatorOnlyMethodPrefixes before any case below
	// gets a chance to run, independent of whether that case also calls
	// requireAuthInto itself (several do, as defense-in-depth; several --
	// e.g. net_info, sync_status, potso_submitEvidence -- previously had no
	// auth check at all here). Without this, the deny-list enforced by
	// the browser-facing gateway was
	// the ONLY thing stopping a caller with a valid-but-non-operator node
	// credential -- e.g. a compromised or buggy off-chain daemon -- from
	// calling any method below directly against this node, bypassing that
	// gateway entirely. See rpc/operator_methods.go and requireOperatorInto.
	//
	// isPublicSwapMethod's methods are deliberately exempt even though
	// several of them (swap_submitVoucher, swap_voucher_get/list/export,
	// nhb_swapMint, nhb_swapBurn) are also in OperatorOnlyMethods: the gateway
	// lists them because a random BROWSER session should never reach them,
	// not because this node treats them as an operator/admin surface. They
	// already carry their own, longer-standing authorization model --
	// authenticateSwapRequest's per-partner HMAC API key, checked just above
	// -- scoped per swap partner, which is a stronger and more specific
	// control than one shared 'operator' role would be. Requiring an
	// operator-role JWT on top would not tighten anything (the HMAC check
	// already rejects every caller without a provisioned partner key); it
	// would only break every legitimate swap partner's traffic, including,
	// an off-chain caller of the swap endpoints
	// whose credential cannot be confirmed from this repo. See
	// rpc/operator_methods.go's package comment for the full rationale.
	//
	// mint_with_sig is exempt for the same shape of reason, via the separate
	// isSelfAuthenticatedMintMethod check (see its doc comment for why it is
	// not simply folded into isPublicSwapMethod above): it already carries
	// its own independent on-chain voucher-signature + MINTER_NHB-role check,
	// and an off-chain submitter calls it with no bearer credential at
	// all, so gating it here too would break that caller rather than
	// add any protection.
	//
	// buyback_submitRefPrice and lending_submitRefPrice are exempt via the
	// separate isSignatureThresholdAuthorizedMethod check, for a related but
	// narrower reason (see its doc comment): their case arms below already
	// call requireAuthInto themselves, so a credential is still required --
	// only the additional operator-role requirement is skipped here. Their
	// real, independent control is an on-chain M-of-N signature-threshold
	// check against a genesis-declared signer quorum, and an
	// off-chain reference-price submitter
	// authenticates to them today with a credential that does not carry the
	// operator role, so adding that requirement here would only force
	// issuing that narrow-purpose caller a blanket operator credential it
	// doesn't need, without tightening any real control.
	//
	// The remaining exemption, isRetiredMethod, is unlike the three above:
	// those methods still do real work for a caller with the right
	// credential, while a retired method's handler does nothing for EVERY
	// caller, credentialed or not (it answers 410 Gone, or 404 for the one
	// name that has no dispatch case). Exempting it here is what lets that
	// answer through instead of this gate's own 401/403 masking the method
	// as merely access-denied rather than retired. See retiredRPCMethods for
	// the full list and why each one was retired instead of just gated.
	if IsOperatorOnlyMethod(req.Method) && !s.swapMethodExemptFromOperatorGate(req.Method) && !isSelfAuthenticatedMintMethod(req.Method) && !isSignatureThresholdAuthorizedMethod(req.Method) && !isRetiredMethod(req.Method) {
		if authErr := s.requireOperatorInto(&r); authErr != nil {
			status := http.StatusUnauthorized
			if authErr.Code == codeOperatorOnly {
				status = http.StatusForbidden
			}
			writeError(recorder, status, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
	}

	// A read that can run heavy work runs under a deadline, stops when its client
	// goes away, and takes a slot in the query pool for the heavy part (see
	// query_gate.go).
	if isGatedQueryMethod(req.Method) && s.queryGate != nil {
		shared, _ := r.Context().Value(limiterSharedContextKey).(bool)
		timeout := s.queryTimeout
		if timeout <= 0 {
			timeout = defaultQueryTimeout
		}
		ticket := &queryTicket{gate: s.queryGate, client: s.clientSource(r), shared: shared}
		ctx, cancel := context.WithTimeout(context.WithValue(r.Context(), queryTicketKey{}, ticket), timeout)
		// The response is held until the slot has been given back (the defers run
		// in reverse), so a client that reads slowly holds its own connection and
		// nothing of the pool.
		held := &bufferedResponse{dst: recorder.ResponseWriter}
		recorder.ResponseWriter = held
		defer held.flush()
		defer cancel()
		defer ticket.finish()
		r = r.WithContext(ctx)
	}

	switch req.Method {
	case "nhb_sendTransaction":
		if authErr := s.requireAuthInto(&r); authErr != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
		s.handleSendTransaction(recorder, r, req)
	case "tx_previewSponsorship":
		s.handleTxPreviewSponsorship(recorder, r, req)
	case "tx_getSponsorshipConfig":
		s.handleTxGetSponsorshipConfig(recorder, r, req)
	case "tx_setSponsorshipEnabled":
		s.handleTxSetSponsorshipEnabled(recorder, r, req)
	case "nhb_getBalance":
		s.handleGetBalance(recorder, r, req)
	case "nhb_getTotalSupply":
		s.handleGetTotalSupply(recorder, r, req)
	case "nhb_getLatestBlocks":
		s.handleGetLatestBlocks(recorder, r, req)
	case "nhb_getLatestTransactions":
		s.handleGetLatestTransactions(recorder, r, req)
	case "nhb_getTransactionHistory":
		s.handleGetTransactionHistory(recorder, r, req)
	case "nhb_getAddressActivity":
		s.handleGetAddressActivity(recorder, r, req)
	case "nhb_getTransaction":
		s.handleGetTransaction(recorder, r, req)
	case "nhb_getTransactionReceipt":
		s.handleGetTransactionReceipt(recorder, r, req)
	case "nhb_searchExplorer":
		s.handleSearchExplorer(recorder, r, req)
	case "nhb_getExplorerSnapshot":
		s.handleGetExplorerSnapshot(recorder, r, req)
	case "nhb_getEpochSummary":
		s.handleGetEpochSummary(recorder, r, req)
	case "nhb_getEpochSnapshot":
		s.handleGetEpochSnapshot(recorder, r, req)
	case "nhb_getRewardEpoch":
		s.handleGetRewardEpoch(recorder, r, req)
	case "nhb_getRewardPayout":
		s.handleGetRewardPayout(recorder, r, req)
	case "nhb_getRewardHistory":
		s.handleGetRewardHistory(recorder, r, req)
	case "mint_with_sig":
		s.handleMintWithSig(recorder, r, req)
	case "mint_getInvoiceStatus":
		s.handleMintGetInvoiceStatus(recorder, r, req)
	case "swap_getRiskParams":
		s.handleSwapGetRiskParams(recorder, r, req)
	case "swap_getRedemptionFeeParams":
		s.handleSwapGetRedemptionFeeParams(recorder, r, req)
	case "swap_submitVoucher":
		s.handleSwapSubmitVoucher(recorder, r, req)
	case "swap_voucher_get":
		if !s.requireSwapLedgerAuth(recorder, &r, req) {
			return
		}
		s.handleSwapVoucherGet(recorder, r, req)
	case "swap_voucher_list":
		if !s.requireSwapLedgerAuth(recorder, &r, req) {
			return
		}
		s.handleSwapVoucherList(recorder, r, req)
	case "swap_voucher_export":
		if !s.requireSwapLedgerAuth(recorder, &r, req) {
			return
		}
		s.handleSwapVoucherExport(recorder, r, req)
	case "nhb_requestSwapApproval", "nhb_getSwapQuote":
		if authErr := s.requireAuthInto(&r); authErr != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
		s.handleStableRequestSwapApproval(recorder, r, req)
	case "nhb_swapMint":
		if authErr := s.requireAuthInto(&r); authErr != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
		s.handleStableSwapMint(recorder, r, req)
	case "nhb_swapBurn":
		if authErr := s.requireAuthInto(&r); authErr != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
		s.handleStableSwapBurn(recorder, r, req)
	case "nhb_getSwapStatus":
		if authErr := s.requireAuthInto(&r); authErr != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
		s.handleStableGetSwapStatus(recorder, r, req)
	case "nhb_checkSwapAllowance":
		if authErr := s.requireAuthInto(&r); authErr != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
		s.handleCheckSwapAllowance(recorder, r, req)
	case "nhb_getLoyaltyBudgetStatus":
		s.handleGetLoyaltyBudgetStatus(recorder, r, req)
	case "nhb_getOwnerWalletStats":
		s.handleGetOwnerWalletStats(recorder, r, req)
	case "nhb_getSlashingEvents":
		s.handleGetSlashingEvents(recorder, r, req)
	case "nhb_getValidatorSet":
		s.handleGetValidatorSet(recorder, r, req)
	case "nhb_getValidatorInfo":
		s.handleGetValidatorInfo(recorder, r, req)
	case "nhb_getNetworkStats":
		s.handleGetNetworkStats(recorder, r, req)
	case "nhb_getOraclePrice":
		s.handleGetOraclePrice(recorder, r, req)
	case "znhb_getTokenomicsState":
		s.handleGetZNHBTokenomicsState(recorder, r, req)
	case "znhb_quoteBuy":
		s.handleZNHBQuoteBuy(recorder, r, req)
	case "buyback_getRefPriceStatus":
		s.handleBuybackGetRefPriceStatus(recorder, r, req)
	case "buyback_submitRefPrice":
		if authErr := s.requireAuthInto(&r); authErr != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
		s.handleBuybackSubmitRefPrice(recorder, r, req)
	case "lending_getRefPriceStatus":
		s.handleLendingGetRefPriceStatus(recorder, r, req)
	case "lending_submitRefPrice":
		if authErr := s.requireAuthInto(&r); authErr != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
		s.handleLendingSubmitRefPrice(recorder, r, req)
	case "fees_listTotals":
		s.handleFeesListTotals(recorder, r, req)
	case "fees_getMonthlyStatus":
		s.handleFeesGetMonthlyStatus(recorder, r, req)
	case "fees_getTransferStatus":
		s.handleFeesGetTransferStatus(recorder, r, req)
	case "fees_getTransferQuote":
		s.handleFeesGetTransferQuote(recorder, r, req)
	case "fees_getTransferSchedule":
		s.handleFeesGetTransferSchedule(recorder, r, req)
	case "subscriptions_getPlan":
		s.handleSubscriptionsGetPlan(recorder, r, req)
	case "subscriptions_listPlansByMerchant":
		s.handleSubscriptionsListPlansByMerchant(recorder, r, req)
	case "subscriptions_getSubscription":
		s.handleSubscriptionsGetSubscription(recorder, r, req)
	case "subscriptions_listByPayer":
		s.handleSubscriptionsListByPayer(recorder, r, req)
	case "subscriptions_listByMerchant":
		s.handleSubscriptionsListByMerchant(recorder, r, req)
	case "subscriptions_listCharges":
		s.handleSubscriptionsListCharges(recorder, r, req)
	case "subscriptions_getConfig":
		s.handleSubscriptionsGetConfig(recorder, r, req)
	case "swap_limits":
		if authErr := s.requireAuthInto(&r); authErr != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
		s.handleSwapLimits(recorder, r, req)
	case "swap_provider_status":
		if authErr := s.requireAuthInto(&r); authErr != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
		s.handleSwapProviderStatus(recorder, r, req)
	case "swap_burn_list":
		if authErr := s.requireAuthInto(&r); authErr != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
		s.handleSwapBurnList(recorder, r, req)
	case "swap_voucher_reverse":
		if authErr := s.requireAuthInto(&r); authErr != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
		s.handleSwapVoucherReverse(recorder, r, req)
	case "swap_markReconciled":
		if authErr := s.requireAuthInto(&r); authErr != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
		s.handleSwapMarkReconciled(recorder, r, req)
	case "swap_setManualQuote":
		if authErr := s.requireAuthInto(&r); authErr != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
		s.handleSwapSetManualQuote(recorder, r, req)
	case "swap_listPendingRedemptions":
		if authErr := s.requireAuthInto(&r); authErr != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
		s.handleSwapListPendingRedemptions(recorder, r, req)
	case "pos_sweepVoids":
		s.handlePOSSweepVoids(recorder, r, req)
	case "pos_getAuthorization":
		s.handlePOSGetAuthorization(recorder, r, req)
	case "pos_getAuthorizationByIntentRef":
		s.handlePOSGetAuthorizationByIntentRef(recorder, r, req)
	case "lending_getMarket":
		s.handleLendingGetMarket(recorder, r, req)
	case "lend_getPools":
		s.handleLendGetPools(recorder, r, req)
	// lend_createPool was removed -- pool creation is now a real signed
	// transaction (TxTypeLendingCreatePool) via nhb_sendTransaction, not a
	// direct state-trie write. See rpc/lending_handlers.go's comment.
	case "lending_getUserAccount":
		s.handleLendingGetUserAccount(recorder, r, req)
	case "lending_getFixedTermLoan":
		s.handleLendingGetFixedTermLoan(recorder, r, req)
	case "lending_getFixedTermDeposit":
		s.handleLendingGetFixedTermDeposit(recorder, r, req)
	case "lending_getRateSchedule":
		s.handleLendingGetRateSchedule(recorder, r, req)
	case "lending_supplyNHB":
		s.handleLendingSupplyNHB(recorder, r, req)
	case "lending_withdrawNHB":
		s.handleLendingWithdrawNHB(recorder, r, req)
	case "lending_depositZNHB":
		s.handleLendingDepositZNHB(recorder, r, req)
	case "lending_withdrawZNHB":
		s.handleLendingWithdrawZNHB(recorder, r, req)
	case "lending_borrowNHB":
		s.handleLendingBorrowNHB(recorder, r, req)
	case "lending_borrowNHBWithFee":
		s.handleLendingBorrowNHBWithFee(recorder, r, req)
	case "lending_repayNHB":
		s.handleLendingRepayNHB(recorder, r, req)
	case "lending_liquidate":
		s.handleLendingLiquidate(recorder, r, req)
	case "market_listOpenListings":
		s.handleMarketListOpenListings(recorder, r, req)
	case "market_getListing":
		s.handleMarketGetListing(recorder, r, req)
	case "market_getMyListings":
		s.handleMarketGetMyListings(recorder, r, req)
	case "market_getMyFills":
		s.handleMarketGetMyFills(recorder, r, req)
	case "market_getFlatFee":
		s.handleMarketGetFlatFee(recorder, r, req)
	case "stake_delegate":
		s.handleStakeDelegate(recorder, r, req)
	case "stake_undelegate":
		s.handleStakeUndelegate(recorder, r, req)
	case "stake_claim":
		s.handleStakeClaim(recorder, r, req)
	case "stake_claimRewards":
		s.handleStakeClaimRewards(recorder, r, req)
	case "stake_getPosition":
		s.handleStakeGetPosition(recorder, r, req)
	case "stake_previewClaim":
		s.handleStakePreviewClaim(recorder, r, req)
	case "loyalty_createBusiness":
		s.handleLoyaltyCreateBusiness(recorder, r, req)
	case "loyalty_setPaymaster":
		s.handleLoyaltySetPaymaster(recorder, r, req)
	case "loyalty_addMerchant":
		s.handleLoyaltyAddMerchant(recorder, r, req)
	case "loyalty_removeMerchant":
		s.handleLoyaltyRemoveMerchant(recorder, r, req)
	case "loyalty_createProgram":
		s.handleLoyaltyCreateProgram(recorder, r, req)
	case "loyalty_updateProgram":
		s.handleLoyaltyUpdateProgram(recorder, r, req)
	case "loyalty_pauseProgram":
		s.handleLoyaltyPauseProgram(recorder, r, req)
	case "loyalty_resumeProgram":
		s.handleLoyaltyResumeProgram(recorder, r, req)
	case "loyalty_getBusiness":
		s.handleLoyaltyGetBusiness(recorder, r, req)
	case "loyalty_listBusinesses":
		s.handleLoyaltyListBusinesses(recorder, r, req)
	case "loyalty_listPrograms":
		s.handleLoyaltyListPrograms(recorder, r, req)
	case "loyalty_programStats":
		s.handleLoyaltyProgramStats(recorder, r, req)
	case "loyalty_listAccruals":
		s.handleLoyaltyListAccruals(recorder, r, req)
	case "loyalty_userDaily":
		s.handleLoyaltyUserDaily(recorder, r, req)
	case "loyalty_paymasterBalance":
		s.handleLoyaltyPaymasterBalance(recorder, r, req)
	case "loyalty_resolveUsername":
		s.handleLoyaltyResolveUsername(recorder, r, req)
	case "loyalty_userQR":
		s.handleLoyaltyUserQR(recorder, r, req)
	case "creator_publish":
		s.handleCreatorPublish(recorder, r, req)
	case "creator_tip":
		s.handleCreatorTip(recorder, r, req)
	case "creator_stake":
		s.handleCreatorStake(recorder, r, req)
	case "creator_unstake":
		s.handleCreatorUnstake(recorder, r, req)
	case "creator_payouts":
		s.handleCreatorPayouts(recorder, r, req)
	case "identity_setAlias":
		s.handleIdentitySetAlias(recorder, r, req)
	case "identity_setAvatar":
		s.handleIdentitySetAvatar(recorder, r, req)
	case "identity_addAddress":
		s.handleIdentityAddAddress(recorder, r, req)
	case "identity_removeAddress":
		s.handleIdentityRemoveAddress(recorder, r, req)
	case "identity_setPrimary":
		s.handleIdentitySetPrimary(recorder, r, req)
	case "identity_rename":
		s.handleIdentityRename(recorder, r, req)
	case "identity_resolve":
		s.handleIdentityResolve(recorder, r, req)
	case "identity_reverse":
		s.handleIdentityReverse(recorder, r, req)
	case "identity_createClaimable":
		s.handleIdentityCreateClaimable(recorder, r, req)
	case "identity_claim":
		s.handleIdentityClaim(recorder, r, req)
	case "claimable_create":
		s.handleClaimableCreate(recorder, r, req)
	case "claimable_claim":
		s.handleClaimableClaim(recorder, r, req)
	case "claimable_cancel":
		s.handleClaimableCancel(recorder, r, req)
	case "claimable_get":
		s.handleClaimableGet(recorder, r, req)
	case "escrow_create":
		s.handleEscrowCreate(recorder, r, req)
	case "escrow_get":
		s.handleEscrowGet(recorder, r, req)
	case "escrow_getRealm":
		s.handleEscrowGetRealm(recorder, r, req)
	case "escrow_getSnapshot":
		s.handleEscrowGetSnapshot(recorder, r, req)
	case "escrow_listEvents":
		s.handleEscrowListEvents(recorder, r, req)
	case "escrow_fund":
		s.handleEscrowFund(recorder, r, req)
	case "escrow_release":
		s.handleEscrowRelease(recorder, r, req)
	case "escrow_refund":
		s.handleEscrowRefund(recorder, r, req)
	case "escrow_expire":
		s.handleEscrowExpire(recorder, r, req)
	case "escrow_dispute":
		s.handleEscrowDispute(recorder, r, req)
	case "escrow_resolve":
		s.handleEscrowResolve(recorder, r, req)
	case "escrow_milestoneCreate":
		s.handleEscrowMilestoneCreate(recorder, r, req)
	case "escrow_milestoneGet":
		s.handleEscrowMilestoneGet(recorder, r, req)
	case "escrow_milestoneFund":
		s.handleEscrowMilestoneFund(recorder, r, req)
	case "escrow_milestoneRelease":
		s.handleEscrowMilestoneRelease(recorder, r, req)
	case "escrow_milestoneCancel":
		s.handleEscrowMilestoneCancel(recorder, r, req)
	case "escrow_milestoneSubscriptionUpdate":
		s.handleEscrowMilestoneSubscriptionUpdate(recorder, r, req)
	case "net_info":
		s.handleNetInfo(recorder, r, req)
	case "net_peers":
		s.handleNetPeers(recorder, r, req)
	case "net_dial":
		s.handleNetDial(recorder, r, req)
	case "net_ban":
		s.handleNetBan(recorder, r, req)
	case "sync_snapshot_export":
		s.handleSyncSnapshotExport(recorder, r, req)
	case "sync_snapshot_import":
		s.handleSyncSnapshotImport(recorder, r, req)
	case "sync_status":
		s.handleSyncStatus(recorder, r, req)
	case "p2p_info":
		s.handleP2PInfo(recorder, r, req)
	case "p2p_peers":
		s.handleP2PPeers(recorder, r, req)
	case "p2p_createTrade":
		s.handleP2PCreateTrade(recorder, r, req)
	case "p2p_getTrade":
		s.handleP2PGetTrade(recorder, r, req)
	case "p2p_settle":
		s.handleP2PSettle(recorder, r, req)
	case "p2p_dispute":
		s.handleP2PDispute(recorder, r, req)
	case "p2p_resolve":
		s.handleP2PResolve(recorder, r, req)
	case "engagement_register_device":
		if authErr := s.requireAuthInto(&r); authErr != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
		s.handleEngagementRegisterDevice(recorder, r, req)
	case "engagement_submit_heartbeat":
		if authErr := s.requireAuthInto(&r); authErr != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
		s.handleEngagementSubmitHeartbeat(recorder, r, req)
	case "potso_heartbeat":
		s.handlePotsoHeartbeat(recorder, r, req)
	case "potso_userMeters":
		s.handlePotsoUserMeters(recorder, r, req)
	case "potso_top":
		s.handlePotsoTop(recorder, r, req)
	case "potso_leaderboard":
		s.handlePotsoLeaderboard(recorder, r, req)
	case "potso_params":
		s.handlePotsoParams(recorder, r, req)
	case "potso_getWeight":
		s.handlePotsoGetWeight(recorder, r, req)
	// potso_stake_lock/unbond/withdraw were removed -- stake actions now go
	// through nhb_sendTransaction like every other signed native
	// transaction type (see rpc/potso_stake_handlers.go's comment).
	case "potso_stake_info":
		if authErr := s.requireAuthInto(&r); authErr != nil {
			writeError(recorder, http.StatusUnauthorized, req.ID, authErr.Code, authErr.Message, authErr.Data)
			return
		}
		s.handlePotsoStakeInfo(recorder, r, req)
	case "potso_epoch_info":
		s.handlePotsoEpochInfo(recorder, r, req)
	case "potso_epoch_payouts":
		s.handlePotsoEpochPayouts(recorder, r, req)
	case "potso_reward_claim":
		s.handlePotsoRewardClaim(recorder, r, req)
	case "potso_rewards_history":
		s.handlePotsoRewardsHistory(recorder, r, req)
	case "potso_rewards_outflow":
		s.handlePotsoRewardsOutflow(recorder, r, req)
	case "nhb_txWindowStats":
		s.handleTxWindowStats(recorder, r, req)
	case "potso_export_epoch":
		s.handlePotsoExportEpoch(recorder, r, req)
	// potso_submitEvidence was removed -- evidence is reported with a signed
	// TxTypeSubmitEvidence transaction sent through nhb_sendTransaction like
	// every other signed native transaction (see
	// rpc/modules/potso_evidence.go). Only the read-only queries remain.
	case "potso_getEvidence":
		s.handlePotsoGetEvidence(recorder, r, req)
	case "potso_listEvidence":
		s.handlePotsoListEvidence(recorder, r, req)
	// gov_propose/gov_vote/gov_finalize/gov_queue/gov_execute were removed --
	// governance writes now go through nhb_sendTransaction like every other
	// signed native transaction type (see rpc/governance_handlers.go).
	case "gov_proposal":
		s.handleGovernanceProposal(recorder, r, req)
	case "gov_list":
		s.handleGovernanceList(recorder, r, req)
	case "gov_params":
		s.handleGovernanceParams(recorder, r, req)
	case "bridge_getStatus":
		s.handleBridgeStatus(recorder, r, req)
	case "bridge_getLock":
		s.handleBridgeGetLock(recorder, r, req)
	case "bridge_listLocks":
		s.handleBridgeListLocks(recorder, r, req)
	case "bridge_getRelease":
		s.handleBridgeGetRelease(recorder, r, req)
	case "amm_getPool":
		s.handleAmmPool(recorder, r, req)
	case "amm_quote":
		s.handleAmmQuote(recorder, r, req)
	case "amm_getTrades":
		s.handleAmmTrades(recorder, r, req)
	case "amm_getTicker":
		s.handleAmmTicker(recorder, r, req)
	case "market_getTicker":
		s.handleMarketTicker(recorder, r, req)
	case "market_getRecentFills":
		s.handleMarketRecentFills(recorder, r, req)
	case "market_getDailyStats":
		s.handleMarketDailyStats(recorder, r, req)
	case "reputation_verifySkill":
		s.handleReputationVerifySkill(recorder, r, req)
	default:
		writeError(recorder, http.StatusNotFound, req.ID, codeMethodNotFound, fmt.Sprintf("unknown method %s", req.Method), nil)
	}
}

// ServeHTTP allows the RPC server to satisfy the http.Handler interface for testing.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handle(w, r)
}

// --- NEW HANDLER: Get Latest Blocks ---
func (s *Server) handleGetLatestBlocks(w http.ResponseWriter, _ *http.Request, req *RPCRequest) {
	count := 10
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params[0], &count); err != nil {
			writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "count must be an integer", err.Error())
			return
		}
	}
	if count <= 0 {
		count = 10
	} else if count > 20 {
		count = 20
	}

	latestHeight := s.node.Chain().GetHeight()
	blocks := make([]*types.Block, 0, count)

	for i := 0; i < count && uint64(i) <= latestHeight; i++ {
		height := latestHeight - uint64(i)
		block, err := s.node.Chain().GetBlockByHeight(height)
		if err != nil {
			break // Stop if we go past the genesis block
		}
		blocks = append(blocks, block)
	}
	writeResult(w, req.ID, blocks)
}

// --- NEW HANDLER: Get Latest Transactions ---
func (s *Server) handleGetLatestTransactions(w http.ResponseWriter, r *http.Request, req *RPCRequest) {
	count := 20
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params[0], &count); err != nil {
			writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "count must be an integer", err.Error())
			return
		}
	}
	if count <= 0 {
		count = 20
	} else if count > 50 {
		count = 50
	}

	latestHeight := s.node.Chain().GetHeight()
	var txs []*types.Transaction

	// Iterate backwards from the latest block until we have enough transactions
	for i := uint64(0); i <= latestHeight && len(txs) < count; i++ {
		height := latestHeight - i
		// The summary says whether the block holds any transaction, so an empty
		// block (nearly all of them) is not read.
		sum, err := s.summaryAt(r.Context(), s.node.Chain(), height)
		if err != nil {
			s.writeQueryFailure(w, req.ID, req.Method, err)
			return
		}
		if !sum.loaded() {
			break
		}
		if sum.txCount == 0 {
			continue
		}
		if err := ticketFrom(r.Context()).chargeBlocks(r.Context(), 1); err != nil {
			s.writeQueryFailure(w, req.ID, req.Method, err)
			return
		}
		block, err := s.node.Chain().GetBlockByHeight(height)
		if err != nil {
			break
		}
		txs = append(txs, block.Transactions...)
	}

	// Ensure we only return the requested number of transactions
	if len(txs) > count {
		txs = txs[:count]
	}
	writeResult(w, req.ID, txs)
}

func (s *Server) handleGetTransaction(w http.ResponseWriter, r *http.Request, req *RPCRequest) {
	if s == nil || s.node == nil {
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "node unavailable", nil)
		return
	}
	if len(req.Params) == 0 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "transaction hash required", nil)
		return
	}
	var hash string
	if err := json.Unmarshal(req.Params[0], &hash); err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "transaction hash must be a string", err.Error())
		return
	}
	tx, canonicalHash, blockHash, blockNumber, err := s.findTransaction(r.Context(), hash)
	if err != nil {
		if s.writeQueryFailure(w, req.ID, req.Method, err) {
			return
		}
		slog.Error("rpc: failed to resolve transaction",
			slog.String("method", "nhb_getTransaction"),
			slog.String("hash", hash),
			slog.Any("error", err))
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "failed to resolve transaction", nil)
		return
	}
	if tx == nil {
		writeResultAllowNil(w, req.ID, nil)
		return
	}
	result, err := buildTransactionResult(tx, canonicalHash, blockHash, blockNumber)
	if err != nil {
		slog.Error("rpc: failed to encode transaction",
			slog.String("method", "nhb_getTransaction"),
			slog.String("hash", canonicalHash),
			slog.Any("error", err))
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "failed to encode transaction", nil)
		return
	}
	writeResult(w, req.ID, result)
}

func (s *Server) handleGetTransactionReceipt(w http.ResponseWriter, r *http.Request, req *RPCRequest) {
	if s == nil || s.node == nil {
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "node unavailable", nil)
		return
	}
	if len(req.Params) == 0 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "transaction hash required", nil)
		return
	}
	var hash string
	if err := json.Unmarshal(req.Params[0], &hash); err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "transaction hash must be a string", err.Error())
		return
	}
	tx, canonicalHash, blockHash, blockNumber, err := s.findTransaction(r.Context(), hash)
	if err != nil {
		if s.writeQueryFailure(w, req.ID, req.Method, err) {
			return
		}
		slog.Error("rpc: failed to resolve transaction",
			slog.String("method", "nhb_getTransactionReceipt"),
			slog.String("hash", hash),
			slog.Any("error", err))
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "failed to resolve transaction", nil)
		return
	}
	if tx == nil {
		writeResultAllowNil(w, req.ID, nil)
		return
	}
	receipt, err := s.buildReceiptResult(r.Context(), tx, canonicalHash, blockHash, blockNumber)
	if err != nil {
		if s.writeQueryFailure(w, req.ID, req.Method, err) {
			return
		}
		slog.Error("rpc: failed to encode receipt",
			slog.String("method", "nhb_getTransactionReceipt"),
			slog.String("hash", canonicalHash),
			slog.Any("error", err))
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "failed to encode receipt", nil)
		return
	}
	writeResult(w, req.ID, receipt)
}

func (s *Server) findTransaction(ctx context.Context, hash string) (*types.Transaction, string, []byte, uint64, error) {
	if s == nil || s.node == nil {
		return nil, "", nil, 0, fmt.Errorf("node unavailable")
	}
	normalized := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(hash), "0x"))
	if normalized == "" {
		return nil, "", nil, 0, nil
	}
	chain := s.node.Chain()
	if chain == nil {
		return nil, "", nil, 0, fmt.Errorf("chain unavailable")
	}
	hashBytes, hashDecodeErr := hex.DecodeString(normalized)
	if hashDecodeErr != nil || len(hashBytes) != sha256.Size {
		// A transaction hash is 32 bytes and a block's transactions are compared
		// by their canonical hex form, so text that is not the hex of 32 bytes is
		// the hash of nothing in the chain. The scan below could only have come
		// back empty.
		return nil, "", nil, 0, nil
	}
	if height, ok, indexErr := chain.FindTransactionHeight(hashBytes); indexErr == nil && ok {
		if tx, canonicalHash, blockHash, found := findTransactionInBlock(chain, height, normalized); found {
			return tx, canonicalHash, blockHash, height, nil
		}
		// Index pointed at a height that doesn't actually contain this
		// hash (shouldn't happen, but the index is a convenience layer,
		// never a source of truth) -- fall through to the scan below.
	} else if indexErr == nil && chain.TransactionIndexComplete() {
		// The index holds every transaction of every block on this node, so a
		// hash it does not know is in none of them: nothing to scan. (Before this
		// check every lookup of an unknown hash read the last 50,000 blocks, which
		// is seconds of CPU on a small host and was open to anyone.)
		return nil, "", nil, 0, nil
	}
	latest := chain.GetHeight()
	// Scans backward from the chain tip, bounded by
	// explorerHistoricalBackfillLimit (shared with the same tradeoff in
	// explorer_query_handlers.go), rather than forward from genesis with
	// no bound at all. A forward, unbounded scan re-reads the entire
	// chain's history on every single lookup regardless of how recent the
	// target transaction is -- with the chain now past 240k blocks this
	// took over 5 minutes and forced a live "transaction confirmation
	// timed out" false negative for a transaction that had actually
	// already landed, since nhb_getTransactionReceipt (the caller most
	// wallets poll right after submitting) is backed by this same
	// function. The overwhelmingly common real case for both
	// nhb_getTransaction and nhb_getTransactionReceipt is confirming
	// something that was JUST submitted, which is always near the tip --
	// a bounded backward scan finds that almost immediately. A genuinely
	// old transaction lookup (e.g. an explorer search for a historical
	// hash) beyond the bound now returns "not found" instead of hanging;
	// a real persistent hash index is the proper fix for that case and is
	// tracked separately, but "not found" is a strict improvement over an
	// indefinite hang that ultimately lies about the outcome. The scan is
	// now only reached on a store whose index is incomplete or stale, and it
	// is charged to the request (query_gate.go), so it stops when the client
	// goes away, when the deadline passes, or when the pool is full.
	ticket := ticketFrom(ctx)
	scanned := 0
	for height := latest; scanned < explorerHistoricalBackfillLimit; height-- {
		if err := ticket.chargeBlocks(ctx, 1); err != nil {
			return nil, "", nil, 0, err
		}
		scanned++
		if tx, canonicalHash, blockHash, found := findTransactionInBlock(chain, height, normalized); found {
			return tx, canonicalHash, blockHash, height, nil
		}
		if height == 0 {
			break
		}
	}
	return nil, "", nil, 0, nil
}

// findTransactionInBlock looks for normalizedHash (lowercase, no 0x prefix)
// among a single block's transactions. Shared by findTransaction's fast
// index-lookup path (which already knows the height and just needs to
// confirm/locate the transaction within it) and its bounded-scan fallback.
func findTransactionInBlock(chain *core.Blockchain, height uint64, normalizedHash string) (*types.Transaction, string, []byte, bool) {
	block, err := chain.GetBlockByHeight(height)
	if err != nil || block == nil || block.Header == nil {
		return nil, "", nil, false
	}
	for _, tx := range block.Transactions {
		if tx == nil {
			continue
		}
		txHashBytes, err := tx.Hash()
		if err != nil {
			continue
		}
		canonical := hex.EncodeToString(txHashBytes)
		if strings.EqualFold(canonical, normalizedHash) {
			// The block hash is only needed for the block that matched (and is
			// no answer at all when it cannot be computed), so it is not worked
			// out for every block the scan passes.
			blockHash, hashErr := block.Header.Hash()
			if hashErr != nil {
				return nil, "", nil, false
			}
			return tx, ensureHexPrefix(canonical), blockHash, true
		}
	}
	return nil, "", nil, false
}

func buildTransactionResult(tx *types.Transaction, txHash string, blockHash []byte, blockNumber uint64) (*TransactionResult, error) {
	if tx == nil {
		return nil, fmt.Errorf("transaction nil")
	}
	result := &TransactionResult{
		Hash:        txHash,
		Type:        formatTxType(tx.Type),
		Asset:       assetLabel(tx.Type),
		BlockNumber: hexString(blockNumber),
		Nonce:       hexString(tx.Nonce),
		GasLimit:    hexString(tx.GasLimit),
		GasPrice:    hexBig(tx.GasPrice),
		Value:       hexBig(tx.Value),
	}
	if len(blockHash) > 0 {
		result.BlockHash = ensureHexPrefix(hex.EncodeToString(blockHash))
	}
	if from, err := tx.From(); err == nil {
		result.From = crypto.MustNewAddress(crypto.NHBPrefix, from).String()
	}
	if len(tx.To) == 20 {
		result.To = crypto.MustNewAddress(crypto.NHBPrefix, tx.To).String()
	}
	if len(tx.Data) > 0 {
		result.Input = "0x" + strings.ToLower(hex.EncodeToString(tx.Data))
	} else {
		result.Input = "0x"
	}
	return result, nil
}

func (s *Server) buildReceiptResult(ctx context.Context, tx *types.Transaction, txHash string, blockHash []byte, blockNumber uint64) (*ReceiptResult, error) {
	if tx == nil {
		return nil, fmt.Errorf("transaction nil")
	}
	// The simulation below holds the node's exclusive state lock while it runs,
	// so it needs a slot in the query pool; a receipt that cannot get one is
	// refused rather than answered from the fallback further down, which would
	// be a different receipt.
	if err := ticketFrom(ctx).require(ctx); err != nil {
		return nil, err
	}
	receipt := &ReceiptResult{
		TransactionHash: txHash,
		BlockNumber:     hexString(blockNumber),
		Status:          "0x1",
		GasUsed:         hexString(0),
		Logs:            []ReceiptLog{},
		Reconstructed:   true,
		StatusBasis:     "included in a block",
		GasUsedBasis:    "none available",
		LogsBasis:       "none available",
	}
	if len(blockHash) > 0 {
		receipt.BlockHash = ensureHexPrefix(hex.EncodeToString(blockHash))
	}
	if sim, err := s.simulateTransaction(tx); err == nil && sim != nil {
		if sim.GasUsed > 0 {
			receipt.GasUsed = hexString(sim.GasUsed)
			receipt.GasUsedBasis = "simulation on the current state"
		}
		receipt.Logs = convertEventsToLogs(sim.Events)
		if len(receipt.Logs) > 0 {
			receipt.LogsBasis = "simulation on the current state"
		}
	} else if tx.GasLimit > 0 {
		receipt.GasUsed = hexString(tx.GasLimit)
		receipt.GasUsedBasis = "transaction gas limit"
	}
	if len(receipt.Logs) == 0 {
		if fallback := buildFallbackTransferLog(tx); fallback != nil {
			receipt.Logs = append(receipt.Logs, fallback)
			receipt.LogsBasis = "synthesized from the transaction fields"
		}
	}
	return receipt, nil
}

func (s *Server) simulateTransaction(tx *types.Transaction) (*core.SimulationResult, error) {
	if s == nil || s.node == nil {
		return nil, fmt.Errorf("node unavailable")
	}
	protoTx, err := codec.TransactionToProto(tx)
	if err != nil {
		return nil, err
	}
	if protoTx == nil {
		return nil, fmt.Errorf("transaction payload unavailable")
	}
	payload, err := proto.Marshal(protoTx)
	if err != nil {
		return nil, err
	}
	return s.node.SimulateTx(payload)
}

func convertEventsToLogs(eventsList []types.Event) []ReceiptLog {
	if len(eventsList) == 0 {
		return nil
	}
	logs := make([]ReceiptLog, 0, len(eventsList))
	for _, evt := range eventsList {
		log := ReceiptLog{"event": eventDisplayName(evt.Type)}
		for key, value := range evt.Attributes {
			switch evt.Type {
			case events.TypeTransfer:
				switch key {
				case "asset":
					log["asset"] = strings.ToUpper(strings.TrimSpace(value))
					continue
				case "amount":
					log["value"] = decimalToHex(value)
					continue
				}
			case events.TypeFeeApplied:
				switch key {
				case "asset":
					log["asset"] = strings.ToUpper(strings.TrimSpace(value))
					continue
				case "payer":
					log["payer"] = ensureHexPrefix(value)
					continue
				case "ownerWallet":
					log["ownerWallet"] = ensureHexPrefix(value)
					continue
				case "grossWei":
					log["gross"] = decimalToHex(value)
					continue
				case "feeWei":
					log["fee"] = decimalToHex(value)
					continue
				case "netWei":
					log["net"] = decimalToHex(value)
					continue
				}
			}
			log[key] = value
		}
		if _, ok := log["asset"]; !ok {
			if asset := strings.TrimSpace(evt.Attributes["asset"]); asset != "" {
				log["asset"] = strings.ToUpper(asset)
			}
		}
		logs = append(logs, log)
	}
	return logs
}

func buildFallbackTransferLog(tx *types.Transaction) ReceiptLog {
	asset := assetLabel(tx.Type)
	if asset == "" {
		return nil
	}
	log := ReceiptLog{"event": "Transfer", "asset": asset}
	if from, err := tx.From(); err == nil {
		log["from"] = crypto.MustNewAddress(crypto.NHBPrefix, from).String()
	}
	if len(tx.To) == 20 {
		log["to"] = crypto.MustNewAddress(crypto.NHBPrefix, tx.To).String()
	}
	log["value"] = hexBig(tx.Value)
	return log
}

func decimalToHex(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "0x0"
	}
	if strings.HasPrefix(trimmed, "0x") || strings.HasPrefix(trimmed, "0X") {
		return trimmed
	}
	if parsed, ok := new(big.Int).SetString(trimmed, 10); ok {
		return fmt.Sprintf("0x%x", parsed)
	}
	return trimmed
}

func eventDisplayName(eventType string) string {
	switch eventType {
	case events.TypeTransfer:
		return "Transfer"
	case events.TypeFeeApplied:
		return "FeeApplied"
	default:
		return eventType
	}
}

func (s *Server) handleGetEpochSummary(w http.ResponseWriter, _ *http.Request, req *RPCRequest) {
	var epochNumber uint64
	var haveEpoch bool
	if len(req.Params) > 0 {
		value, ok, err := parseEpochParam(req.Params[0])
		if err != nil {
			writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, err.Error(), nil)
			return
		}
		if ok {
			epochNumber = value
			haveEpoch = true
		}
	}

	var (
		summary *epoch.Summary
		exists  bool
	)
	if haveEpoch {
		summary, exists = s.node.EpochSummary(epochNumber)
	} else {
		summary, exists = s.node.LatestEpochSummary()
	}
	if !exists || summary == nil {
		writeError(w, http.StatusNotFound, req.ID, codeServerError, "epoch summary not found", nil)
		return
	}

	active := make([]string, len(summary.ActiveValidators))
	for i := range summary.ActiveValidators {
		active[i] = "0x" + hex.EncodeToString(summary.ActiveValidators[i])
	}
	total := big.NewInt(0)
	if summary.TotalWeight != nil {
		total = new(big.Int).Set(summary.TotalWeight)
	}
	result := EpochSummaryResult{
		Epoch:                  summary.Epoch,
		Height:                 summary.Height,
		FinalizedAt:            summary.FinalizedAt,
		TotalWeight:            total.String(),
		ActiveValidators:       active,
		EligibleValidatorCount: summary.EligibleCount,
	}
	writeResult(w, req.ID, result)
}

func (s *Server) handleGetEpochSnapshot(w http.ResponseWriter, _ *http.Request, req *RPCRequest) {
	var epochNumber uint64
	var haveEpoch bool
	if len(req.Params) > 0 {
		value, ok, err := parseEpochParam(req.Params[0])
		if err != nil {
			writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, err.Error(), nil)
			return
		}
		if ok {
			epochNumber = value
			haveEpoch = true
		}
	}

	var (
		snapshot *epoch.Snapshot
		exists   bool
	)
	if haveEpoch {
		snapshot, exists = s.node.EpochSnapshot(epochNumber)
	} else {
		snapshot, exists = s.node.LatestEpochSnapshot()
	}
	if !exists || snapshot == nil {
		writeError(w, http.StatusNotFound, req.ID, codeServerError, "epoch snapshot not found", nil)
		return
	}

	weights := make([]EpochWeightResult, len(snapshot.Weights))
	for i := range snapshot.Weights {
		stake := big.NewInt(0)
		if snapshot.Weights[i].Stake != nil {
			stake = new(big.Int).Set(snapshot.Weights[i].Stake)
		}
		composite := big.NewInt(0)
		if snapshot.Weights[i].Composite != nil {
			composite = new(big.Int).Set(snapshot.Weights[i].Composite)
		}
		weights[i] = EpochWeightResult{
			Address:    "0x" + hex.EncodeToString(snapshot.Weights[i].Address),
			Stake:      stake.String(),
			Engagement: snapshot.Weights[i].Engagement,
			Composite:  composite.String(),
		}
	}

	selected := make([]string, len(snapshot.Selected))
	for i := range snapshot.Selected {
		selected[i] = "0x" + hex.EncodeToString(snapshot.Selected[i])
	}

	total := big.NewInt(0)
	if snapshot.TotalWeight != nil {
		total = new(big.Int).Set(snapshot.TotalWeight)
	}

	result := EpochSnapshotResult{
		Epoch:       snapshot.Epoch,
		Height:      snapshot.Height,
		FinalizedAt: snapshot.FinalizedAt,
		TotalWeight: total.String(),
		Weights:     weights,
		Selected:    selected,
	}
	writeResult(w, req.ID, result)
}

// posSweepRPCDisabledMessage: pos_sweepVoids ran the expiry sweep on the one
// validator that handled the call, at a caller-chosen time, through the live
// state trie and outside block execution. The sweep changes authorization
// records, so it made that validator's pending state differ from every other
// validator's (which never saw the call) and left it to fork the next block
// it proposed. Every block already voids the authorizations that have passed
// their expiry as part of its own execution (StateProcessor.FinalizeBlock), so
// nothing legitimate needs the RPC. pos_getAuthorization and
// pos_getAuthorizationByIntentRef (read-only) are left live.
const posSweepRPCDisabledMessage = "this method is disabled -- it changed validator-local state outside the block pipeline, so one validator could disagree with the others about the next block; expired authorizations are voided automatically by every block"

func (s *Server) handlePOSSweepVoids(w http.ResponseWriter, _ *http.Request, req *RPCRequest) {
	writeError(w, http.StatusGone, req.ID, codeMethodDisabled, posSweepRPCDisabledMessage, nil)
}

func (s *Server) requireAuth(r *http.Request) (*http.Request, *RPCError) {
	if s.requireClientCert && hasVerifiedClientCert(r) {
		if s.operatorClientCertOU != "" && certHasOperatorOU(r, s.operatorClientCertOU) {
			r = r.WithContext(context.WithValue(r.Context(), clientRoleContextKey, operatorRoleClaim))
		}
		return r, nil
	}
	if s.jwtVerifierErr != nil {
		// The cause (it names the secret's environment variable) was logged at
		// start-up; an unauthenticated caller is not told it.
		return nil, &RPCError{Code: codeUnauthorized, Message: "JWT authentication misconfigured"}
	}
	if s.jwtVerifier == nil {
		return nil, &RPCError{Code: codeUnauthorized, Message: "JWT authentication not configured"}
	}
	token, err := extractBearerToken(r.Header.Get("Authorization"))
	if err != nil {
		return nil, &RPCError{Code: codeUnauthorized, Message: err.Error()}
	}
	claims, err := s.jwtVerifier.Verify(token)
	if err != nil {
		return nil, &RPCError{Code: codeUnauthorized, Message: "invalid JWT", Data: err.Error()}
	}
	if claims != nil {
		identity := strings.TrimSpace(claims.Subject)
		if identity != "" {
			r = r.WithContext(context.WithValue(r.Context(), clientIdentityContextKey, identity))
		}
		if strings.EqualFold(strings.TrimSpace(claims.Role), operatorRoleClaim) {
			r = r.WithContext(context.WithValue(r.Context(), clientRoleContextKey, operatorRoleClaim))
		}
	}
	return r, nil
}

func (s *Server) requireAuthInto(r **http.Request) *RPCError {
	if r == nil || *r == nil {
		return &RPCError{Code: codeUnauthorized, Message: "request unavailable"}
	}
	updated, err := s.requireAuth(*r)
	if err != nil {
		return err
	}
	*r = updated
	return nil
}

// requireOperatorInto authenticates the request exactly as requireAuthInto
// does, then additionally requires that the authenticated credential carry
// the operator role (see rpcClaims.Role / OperatorClientCertOU). Use this in
// place of requireAuthInto for any method in OperatorOnlyMethods or under an
// OperatorOnlyMethodPrefixes namespace.
//
// The two failure modes are deliberately distinguished: a missing or invalid
// credential still returns requireAuthInto's codeUnauthorized error, while a
// valid, non-operator credential returns the distinct codeOperatorOnly error
// below -- so a caller (or an operator debugging a daemon) can tell "you're
// not authenticated" apart from "you're authenticated but not allowed to
// call this method" instead of both looking like generic auth failures.
func (s *Server) requireOperatorInto(r **http.Request) *RPCError {
	if authErr := s.requireAuthInto(r); authErr != nil {
		return authErr
	}
	if !callerHasOperatorRole(*r) {
		return &RPCError{
			Code:    codeOperatorOnly,
			Message: "operator role required for this method",
			Data:    "this credential authenticated successfully but does not carry the 'operator' role claim required to call this method",
		}
	}
	return nil
}

// callerHasOperatorRole reports whether r carries the operator role set by a
// prior requireAuth/requireAuthInto call on the same request.
func callerHasOperatorRole(r *http.Request) bool {
	if r == nil {
		return false
	}
	role, _ := r.Context().Value(clientRoleContextKey).(string)
	return strings.EqualFold(strings.TrimSpace(role), operatorRoleClaim)
}

// certHasOperatorOU reports whether r's verified mTLS client certificate
// carries ou (case-insensitive) in its Subject.OrganizationalUnit. It looks
// at the first verified chain's leaf certificate when one is present
// (TLSClientCAFile configured), falling back to the first peer certificate
// otherwise -- mirroring exactly what hasVerifiedClientCert itself treats as
// "verified".
func certHasOperatorOU(r *http.Request, ou string) bool {
	if r == nil || r.TLS == nil {
		return false
	}
	var leaf *x509.Certificate
	if len(r.TLS.VerifiedChains) > 0 && len(r.TLS.VerifiedChains[0]) > 0 {
		leaf = r.TLS.VerifiedChains[0][0]
	} else if len(r.TLS.PeerCertificates) > 0 {
		leaf = r.TLS.PeerCertificates[0]
	}
	if leaf == nil {
		return false
	}
	for _, candidate := range leaf.Subject.OrganizationalUnit {
		if strings.EqualFold(strings.TrimSpace(candidate), ou) {
			return true
		}
	}
	return false
}

func extractBearerToken(header string) (string, error) {
	if header == "" {
		return "", errors.New("missing Authorization header")
	}
	if !strings.HasPrefix(header, "Bearer ") {
		return "", errors.New("Authorization header must use Bearer scheme")
	}
	token := strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
	if token == "" {
		return "", errors.New("missing bearer token")
	}
	return token, nil
}

func hasVerifiedClientCert(r *http.Request) bool {
	if r == nil || r.TLS == nil {
		return false
	}
	if len(r.TLS.VerifiedChains) > 0 {
		return true
	}
	if len(r.TLS.PeerCertificates) > 0 && r.TLS.HandshakeComplete {
		return true
	}
	return false
}

// TestRequireAuth exposes the internal authentication helper for integration tests.
func (s *Server) TestRequireAuth(r *http.Request) *RPCError {
	_, err := s.requireAuth(r)
	return err
}

// TestAuthenticateSwap exposes the swap authenticator for integration tests.
func (s *Server) TestAuthenticateSwap(r *http.Request, body []byte) (*gatewayauth.Principal, error) {
	return s.authenticateSwapRequest(r, body)
}

func (s *Server) authenticateSwapRequest(r *http.Request, body []byte) (*gatewayauth.Principal, error) {
	if s.swapAuth == nil {
		return nil, errors.New("swap authentication not configured")
	}
	return s.swapAuth.Authenticate(r, body)
}

func (s *Server) allowSwapPrincipal(apiKey string, now time.Time) bool {
	allowed, _ := s.allowSwapPrincipalWithRetryAfter(apiKey, now)
	return allowed
}

// allowSwapPrincipalWithRetryAfter is the same fixed-window per-partner swap
// quota allowSwapPrincipal exposes, extended to also report how long the
// caller should wait before its window resets. The returned duration is only
// meaningful when allowed is false.
func (s *Server) allowSwapPrincipalWithRetryAfter(apiKey string, now time.Time) (bool, time.Duration) {
	if len(s.swapPartnerLimits) == 0 {
		return true, 0
	}
	normalized := strings.TrimSpace(apiKey)
	if normalized == "" {
		return true, 0
	}
	limit, ok := s.swapPartnerLimits[normalized]
	if !ok || limit <= 0 {
		return true, 0
	}
	s.swapRateMu.Lock()
	defer s.swapRateMu.Unlock()
	limiter, ok := s.swapRateCounters[normalized]
	if !ok {
		limiter = &rateLimiter{windowStart: now, lastSeen: now}
		s.swapRateCounters[normalized] = limiter
	}
	if now.Sub(limiter.windowStart) >= s.swapRateWindow {
		limiter.windowStart = now
		limiter.count = 0
	}
	if limiter.count >= limit {
		limiter.lastSeen = now
		return false, limiter.windowStart.Add(s.swapRateWindow).Sub(now)
	}
	limiter.count++
	limiter.lastSeen = now
	return true, 0
}

func (s *Server) swapNow() time.Time {
	if s.swapNowFn != nil {
		return s.swapNowFn()
	}
	return time.Now()
}

// allowSource reports whether a request from the given source/identity/chain
// scope is within its configured rate limits. It is a thin wrapper around
// allowSourceWithRetryAfter for callers that don't need the suggested
// Retry-After delay.
func (s *Server) allowSource(source, identity, chainNonce, method string, now time.Time) bool {
	allowed, _ := s.allowSourceWithRetryAfter(source, identity, chainNonce, method, now)
	return allowed
}

// allowSourceWithRetryAfter is the same per-key limiter allowSource exposes,
// extended to also report how long the caller should wait before its next
// request would be let through when the answer is false.
//
// Each limiter key (identity+chain, identity, chain, IP -- same scopes and
// same s.rateLimiters map/eviction mechanism as before) is now backed by a
// golang.org/x/time/rate token bucket instead of a fixed window: tokens are
// capped at the scope's configured limit and refill continuously at
// limit/window tokens per second, rather than being reset to zero in a
// single jump once a fixed window elapses. A fixed window let a caller near
// the end of one window and the start of the next push close to 2x its
// configured limit through in a short span straddling the boundary; a
// continuously-refilling bucket closes that near-instant, zero-delay
// boundary burst. It does not claim a stronger bound than any token bucket
// actually provides: in the worst case -- a full burst immediately followed
// by another full burst once the bucket has refilled, one window later --
// up to 2x the configured limit can still go through, same as any
// token-bucket limiter.
func (s *Server) allowSourceWithRetryAfter(source, identity, chainNonce, method string, now time.Time) (bool, time.Duration) {
	normalized := canonicalHost(source)
	if normalized == "" {
		normalized = "unknown"
	}
	trimmedIdentity := strings.ToLower(strings.TrimSpace(identity))
	trimmedChain := strings.TrimSpace(chainNonce)
	trimmedMethod := strings.TrimSpace(method)
	// A name the server does not serve must not get a limiter entry or a metric
	// label of its own (see limiterRouteFor).
	route := s.limiterRouteFor(trimmedMethod)
	moduleName, _ := moduleAndMethod(route)
	routeLabel := route
	if route == unknownLimiterRoute {
		moduleName, routeLabel = unknownRPCLabel, unknownRPCLabel
	}
	methodKey := strings.ReplaceAll(route, "|", "_")
	if methodKey == "" {
		methodKey = limiterMethodWildcard
	}
	type limiterKey struct {
		key   string
		scope string
	}
	keys := make([]limiterKey, 0, 4)
	if trimmedIdentity != "" && trimmedChain != "" {
		keys = append(keys, limiterKey{
			key:   limiterKeyPrefixIdentityChain + trimmedIdentity + "|" + trimmedChain + "|" + methodKey,
			scope: limiterScopeIdentityChain,
		})
	}
	if trimmedIdentity != "" {
		keys = append(keys, limiterKey{
			key:   limiterKeyPrefixIdentity + trimmedIdentity + "|" + methodKey,
			scope: limiterScopeIdentity,
		})
	}
	if trimmedChain != "" {
		keys = append(keys, limiterKey{
			key:   limiterKeyPrefixChain + trimmedChain + "|" + methodKey,
			scope: limiterScopeChain,
		})
	}
	keys = append(keys, limiterKey{
		key:   limiterKeyPrefixIP + normalized + "|" + methodKey,
		scope: limiterScopeIP,
	})

	s.mu.Lock()
	s.evictRateLimitersLocked(now)
	lookupLimit := func(scope string) int {
		limits := s.rateLimitMax[scope]
		if limits == nil {
			return 0
		}
		if trimmedMethod != "" {
			if limit, ok := limits[trimmedMethod]; ok {
				return limit
			}
		}
		if limit, ok := limits[""]; ok {
			return limit
		}
		return 0
	}
	// The tokens a call to this method takes from a limiter of the given size: its
	// configured weight (PL-DC-48), one when it has none, never more than the limiter
	// holds. Only a name the server serves can have a weight.
	cost := 1
	if route != unknownLimiterRoute {
		if c, ok := s.methodCosts[trimmedMethod]; ok && c > 1 {
			cost = c
		}
	}
	weight := func(limit int) int {
		if cost > limit {
			return limit
		}
		return cost
	}
	type reservation struct {
		limiter *rateLimiter
		limit   int
	}
	reservations := make([]reservation, len(keys))
	for i, descriptor := range keys {
		limit := lookupLimit(descriptor.scope)
		limiter, ok := s.rateLimiters[descriptor.key]
		if !ok {
			if len(s.rateLimiters) >= rateLimiterMaxEntries {
				s.evictOldestLimiterLocked(now)
			}
			limiter = &rateLimiter{lastSeen: now}
			if limit > 0 {
				limiter.limiter = newSourceRateLimiter(limit, s.rateLimitWindow)
			}
			s.rateLimiters[descriptor.key] = limiter
		}
		// Peek (non-destructive) at time now: TokensAt refills the bucket as
		// of now without consuming anything, so every key in this request
		// can be checked before any of them commit a token below.
		if limit > 0 && limiter.limiter.TokensAt(now) < float64(weight(limit)) {
			limiter.lastSeen = now
			retryAfter := rateLimiterRetryAfter(limiter.limiter, now)
			s.mu.Unlock()
			observability.RPC().RecordLimiterHit(descriptor.scope, moduleName, routeLabel)
			return false, retryAfter
		}
		reservations[i] = reservation{limiter: limiter, limit: limit}
	}
	for _, reserved := range reservations {
		if reserved.limit > 0 {
			// Already confirmed available via TokensAt above at this same
			// now, so this commits the token rather than re-deciding.
			reserved.limiter.limiter.AllowN(now, weight(reserved.limit))
		}
		reserved.limiter.lastSeen = now
	}
	s.mu.Unlock()
	return true, 0
}

// normalizeMethodCosts keeps the usable weights: a trimmed, non-empty method name
// with a weight above one (a weight of one is the default and needs no entry).
func normalizeMethodCosts(in map[string]int) map[string]int {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]int, len(in))
	for method, cost := range in {
		name := strings.TrimSpace(method)
		if name == "" || cost <= 1 {
			continue
		}
		out[name] = cost
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// newSourceRateLimiter builds the golang.org/x/time/rate limiter backing a
// single allowSourceWithRetryAfter cache key, the same way
// gateway/middleware/ratelimit.go builds its own per-key limiter: tokens
// refill continuously at limit/window tokens per second and are capped at
// limit, so bursts are smoothed across a rolling window instead of being
// reset hard at a fixed window boundary.
func newSourceRateLimiter(limit int, window time.Duration) *rate.Limiter {
	if window <= 0 {
		window = defaultRateLimitWindow
	}
	return rate.NewLimiter(rate.Limit(float64(limit)/window.Seconds()), limit)
}

// rateLimiterRetryAfter estimates how long until limiter would hold another
// whole token at time now, for use as the rejected caller's Retry-After
// hint.
func rateLimiterRetryAfter(limiter *rate.Limiter, now time.Time) time.Duration {
	ratePerSecond := float64(limiter.Limit())
	if ratePerSecond <= 0 {
		return 0
	}
	missing := 1 - limiter.TokensAt(now)
	if missing <= 0 {
		return 0
	}
	return time.Duration(missing / ratePerSecond * float64(time.Second))
}

// retryAfterSeconds converts a limiter-estimated wait into the whole-second
// delta-seconds value the Retry-After header expects, always at least 1
// second when the caller was in fact throttled.
func retryAfterSeconds(d time.Duration) int64 {
	if d <= 0 {
		return 1
	}
	seconds := int64(d / time.Second)
	if d%time.Second != 0 {
		seconds++
	}
	if seconds < 1 {
		seconds = 1
	}
	return seconds
}

func (s *Server) evictRateLimitersLocked(now time.Time) {
	if len(s.rateLimiters) == 0 {
		return
	}
	if s.rateLimiterSweepBackoff > 0 && !s.rateLimiterSweep.IsZero() {
		sinceSweep := now.Sub(s.rateLimiterSweep)
		// A full table may sweep again early, but at most once per
		// rateLimiterFullSweepEvery: without that bound every request against a
		// full table walked all of it.
		if sinceSweep < s.rateLimiterSweepBackoff && (len(s.rateLimiters) < rateLimiterMaxEntries || sinceSweep < rateLimiterFullSweepEvery) {
			return
		}
	}
	for key, limiter := range s.rateLimiters {
		if limiter.lastSeen.IsZero() {
			continue
		}
		if now.Sub(limiter.lastSeen) > s.rateLimiterStaleAfter {
			delete(s.rateLimiters, key)
		}
	}
	s.rateLimiterSweep = now
}

// limiterIsIdle reports whether dropping l loses nothing: it has no bucket (no
// limit is configured for its scope) or its bucket has refilled to its full
// burst, which is exactly the state a new bucket starts in.
func limiterIsIdle(l *rateLimiter, now time.Time) bool {
	if l == nil || l.limiter == nil {
		return true
	}
	return l.limiter.TokensAt(now) >= float64(l.limiter.Burst())
}

// evictOldestLimiterLocked makes room in a full limiter table. It drops idle
// entries first, a batch at a time and least recently seen first, because an
// idle entry carries no state: a caller whose bucket is still draining or empty
// keeps it, so churning many distinct sources through the table does not hand a
// throttled caller a fresh burst unless every entry in the table is in use at
// the same moment. Only when no entry is idle does it fall back to dropping the
// single least recently seen one, and then a source-address or chain bucket goes
// before an identity bucket (ledger PL-EXT-55): anyone can create source-address
// buckets, so filling the table with them must not be able to evict a caller's own
// drained identity bucket and so hand it a fresh quota. An identity bucket is only
// dropped when the table holds nothing else that is busy.
func (s *Server) evictOldestLimiterLocked(now time.Time) {
	if len(s.rateLimiters) == 0 {
		return
	}
	type idleEntry struct {
		key      string
		lastSeen time.Time
	}
	type candidate struct {
		key      string
		lastSeen time.Time
		found    bool
	}
	consider := func(c *candidate, key string, lastSeen time.Time) {
		if !c.found || lastSeen.Before(c.lastSeen) {
			*c = candidate{key: key, lastSeen: lastSeen, found: true}
		}
	}
	var idle []idleEntry
	var oldestOther, oldestIdentity candidate
	for key, limiter := range s.rateLimiters {
		if limiterIsIdle(limiter, now) {
			idle = append(idle, idleEntry{key: key, lastSeen: limiter.lastSeen})
			continue
		}
		if strings.HasPrefix(key, limiterKeyPrefixIdentity) || strings.HasPrefix(key, limiterKeyPrefixIdentityChain) {
			consider(&oldestIdentity, key, limiter.lastSeen)
			continue
		}
		consider(&oldestOther, key, limiter.lastSeen)
	}
	if len(idle) > 0 {
		sort.Slice(idle, func(i, j int) bool { return idle[i].lastSeen.Before(idle[j].lastSeen) })
		count := len(idle)
		if count > rateLimiterEvictBatch {
			count = rateLimiterEvictBatch
		}
		for _, entry := range idle[:count] {
			delete(s.rateLimiters, entry.key)
		}
		return
	}
	switch {
	case oldestOther.found:
		delete(s.rateLimiters, oldestOther.key)
	case oldestIdentity.found:
		delete(s.rateLimiters, oldestIdentity.key)
	}
}

func (s *Server) rememberTx(hash string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.evictExpiredTxLocked(now)

	if _, exists := s.txSeen[hash]; exists {
		return false
	}
	s.txSeen[hash] = now
	s.txSeenQueue = append(s.txSeenQueue, txSeenEntry{hash: hash, seenAt: now})
	return true
}

func (s *Server) forgetTx(hash string) {
	if s == nil || strings.TrimSpace(hash) == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.txSeen, strings.ToLower(strings.TrimPrefix(strings.TrimSpace(hash), "0x")))
}

// transactionKnownForSender reports whether the transaction matching hash
// (in the mempool or already mined) was actually signed by sender.
//
// NHB-AUDIT-P1: Transaction.Hash() covers only unsigned fields (there is no
// sender/signature component), so two different senders submitting
// field-identical transactions (same recipient/amount/gas/nonce) produce an
// identical hash despite being genuinely different, independently-signed
// transactions. A plain hash-only lookup cannot distinguish "this exact
// sender's transaction is already known" from "some OTHER sender's
// colliding transaction happens to be known" -- treating the latter as a
// duplicate would silently drop this sender's real, validly-signed
// transaction and hand back a receipt that actually belongs to the other
// sender, as if it were this sender's own. Callers must fall through to
// normal processing (which validates against THIS sender's own
// account/nonce) whenever this returns false, rather than short-circuiting.
func (s *Server) transactionKnownForSender(hash string, sender []byte) bool {
	if s == nil || s.node == nil || len(sender) == 0 {
		return false
	}
	if tx, ok := s.node.FindPendingTransactionByHash(hash); ok {
		return transactionSenderMatches(tx, sender)
	}
	tx, _, _, _, err := s.findTransaction(context.Background(), hash)
	if err == nil && tx != nil {
		return transactionSenderMatches(tx, sender)
	}
	return false
}

func transactionSenderMatches(tx *types.Transaction, sender []byte) bool {
	if tx == nil {
		return false
	}
	existing, err := tx.From()
	if err != nil {
		return false
	}
	return bytes.Equal(existing, sender)
}

func (s *Server) evictExpiredTxLocked(now time.Time) {
	if len(s.txSeenQueue) == 0 {
		return
	}

	cutoff := now.Add(-txSeenTTL)
	idx := 0
	for idx < len(s.txSeenQueue) {
		entry := s.txSeenQueue[idx]
		if !entry.seenAt.Before(cutoff) {
			break
		}
		delete(s.txSeen, entry.hash)
		idx++
	}

	if idx == 0 {
		return
	}

	for i := 0; i < idx; i++ {
		s.txSeenQueue[i] = txSeenEntry{}
	}
	s.txSeenQueue = s.txSeenQueue[idx:]
	if len(s.txSeenQueue) == 0 {
		s.txSeenQueue = nil
	}
}

// resolvedClient is who a request is attributed to.
type resolvedClient struct {
	// ip is the address that rate limits and the allowlist apply to: the
	// connecting peer, or the client a listed proxy relayed.
	ip string
	// unattributed is set when the request came from a listed proxy address and
	// carried no client address. That is what a local service calling the node
	// directly looks like, and also what a proxied request looks like when the
	// proxy forwards no address, so on its own it says nothing about who the
	// caller is (see limiterKeyFor).
	unattributed bool
}

func (s *Server) resolveClientIP(r *http.Request) (string, error) {
	client, err := s.resolveClient(r)
	return client.ip, err
}

func (s *Server) resolveClient(r *http.Request) (resolvedClient, error) {
	host := r.RemoteAddr
	if splitHost, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		host = splitHost
	}
	host = canonicalHost(host)
	if host == "" {
		return resolvedClient{}, errors.New("unable to determine remote address")
	}

	// Only a listed proxy may relay a client address; TrustProxyHeaders alone
	// (which used to trust every caller) never does.
	trusted := s.isTrustedProxy(host)
	forwardedValues := r.Header.Values("X-Forwarded-For")
	if len(forwardedValues) > 0 {
		if s.proxyPolicy.xForwardedFor == ProxyHeaderModeIgnore {
			return resolvedClient{}, errors.New("X-Forwarded-For header is not permitted")
		}
		if !trusted {
			return resolvedClient{}, fmt.Errorf("X-Forwarded-For header received from untrusted peer %s", host)
		}
		parts := parseForwardedFor(forwardedValues)
		if len(parts) == 0 {
			return resolvedClient{}, errors.New("X-Forwarded-For header did not contain any addresses")
		}
		if s.proxyPolicy.xForwardedFor == ProxyHeaderModeSingle && len(parts) != 1 {
			return resolvedClient{}, errors.New("X-Forwarded-For must contain exactly one address")
		}
		if len(parts) > maxForwardedForAddrs {
			return resolvedClient{}, fmt.Errorf("X-Forwarded-For contains more than %d addresses", maxForwardedForAddrs)
		}
		candidate := parseClientAddr(parts[0])
		if candidate == "" {
			return resolvedClient{}, errors.New("X-Forwarded-For contained an invalid address")
		}
		return resolvedClient{ip: candidate}, nil
	}

	realIP := strings.TrimSpace(r.Header.Get("X-Real-IP"))
	if realIP != "" {
		if s.proxyPolicy.xRealIP == ProxyHeaderModeIgnore {
			return resolvedClient{}, errors.New("X-Real-IP header is not permitted")
		}
		if !trusted {
			return resolvedClient{}, fmt.Errorf("X-Real-IP header received from untrusted peer %s", host)
		}
		if strings.Contains(realIP, ",") {
			return resolvedClient{}, errors.New("X-Real-IP header must not contain multiple addresses")
		}
		candidate := parseClientAddr(realIP)
		if candidate == "" {
			return resolvedClient{}, errors.New("X-Real-IP contained an invalid address")
		}
		return resolvedClient{ip: candidate}, nil
	}

	return resolvedClient{ip: host, unattributed: trusted}, nil
}

// parseClientAddr returns the canonical form of an IP address that a proxy
// relayed as the client, with or without a port, and "" for anything that is
// not one. The address becomes the key that rate limits and the allowlist are
// applied to, so text that is merely accepted as one (a name, garbage) would
// give a client a fresh key of its own for every request it chose to send.
func parseClientAddr(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(trimmed); err == nil {
		trimmed = host
	}
	trimmed = strings.TrimSuffix(strings.TrimPrefix(trimmed, "["), "]")
	ip := net.ParseIP(trimmed)
	if ip == nil {
		return ""
	}
	return ip.String()
}

// limiterAddressKey is the key a client address is limited under. An IPv4
// address is its own key. Whoever holds an IPv6 network holds at least a /64 of
// addresses and can send from a different one each time, so an IPv6 address
// stands for its /64.
func limiterAddressKey(ip string) string {
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() != nil {
		return ip
	}
	return parsed.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// limiterKeyFor decides what a request is rate limited and admitted to the
// query pool as. A public caller is its address. A request that came from a
// listed proxy address with no client address is either a local service calling
// the node directly or an anonymous request relayed by a proxy that forwards no
// address, and the two cannot be told apart by address: left alone they share
// the proxy's own address, so anonymous traffic can spend a local service's
// quota. A local service that presents a valid bearer token is told apart by
// it and limited under a key of its own (its token's subject), which anonymous
// traffic cannot reach; everything else keeps the shared address key.
func (s *Server) limiterKeyFor(r *http.Request, client resolvedClient) string {
	if client.unattributed {
		if identity := s.serviceIdentity(r); identity != "" {
			return limiterServicePrefix + identity
		}
	}
	return limiterAddressKey(client.ip)
}

// serviceIdentity returns the subject of the valid bearer token on the request,
// or "" when there is none or it does not verify.
func (s *Server) serviceIdentity(r *http.Request) string {
	if s.jwtVerifier == nil || s.jwtVerifierErr != nil {
		return ""
	}
	header := r.Header.Get("Authorization")
	if header == "" {
		return ""
	}
	token, err := extractBearerToken(header)
	if err != nil {
		return ""
	}
	claims, err := s.jwtVerifier.Verify(token)
	if err != nil || claims == nil {
		return ""
	}
	identity := strings.ToLower(strings.TrimSpace(claims.Subject))
	if len(identity) > 128 {
		identity = identity[:128]
	}
	return identity
}

func parseForwardedFor(values []string) []string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		segments := strings.Split(value, ",")
		for _, segment := range segments {
			trimmed := strings.TrimSpace(segment)
			if trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
	}
	return parts
}

func (s *Server) clientSource(r *http.Request) string {
	if value, ok := r.Context().Value(limiterKeyContextKey).(string); ok && value != "" {
		return value
	}
	if value, ok := r.Context().Value(clientIPContextKey).(string); ok && value != "" {
		return limiterAddressKey(value)
	}
	source, err := s.resolveClientIP(r)
	if err != nil {
		return ""
	}
	return limiterAddressKey(source)
}

func (s *Server) isClientAllowed(ip string) bool {
	if len(s.allowlist) == 0 {
		return true
	}
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false
	}
	for _, network := range s.allowlist {
		if network.Contains(parsed) {
			return true
		}
	}
	return false
}

func (s *Server) isTrustedProxy(host string) bool {
	if len(s.trustedProxies) == 0 {
		return false
	}
	normalized := canonicalHost(host)
	if normalized == "" {
		return false
	}
	_, ok := s.trustedProxies[normalized]
	return ok
}

func canonicalHost(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(trimmed); err == nil {
		trimmed = host
	}
	if ip := net.ParseIP(trimmed); ip != nil {
		return ip.String()
	}
	return strings.ToLower(trimmed)
}

// --- Existing Handlers ---
func (s *Server) handleSendTransaction(w http.ResponseWriter, r *http.Request, req *RPCRequest) {
	if len(req.Params) == 0 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "transaction parameter required", nil)
		return
	}

	// We use a custom DTO to accept strings/hex because Javascript proxies (web front ends)
	// will lose precision if 256-bit integers are parsed as unquoted JSON Numbers.
	type txDTO struct {
		ChainID      json.RawMessage `json:"chainId"`
		Type         types.TxType    `json:"type"`
		Nonce        json.RawMessage `json:"nonce"`
		To           []byte          `json:"to"`
		Value        json.RawMessage `json:"value"`
		Data         []byte          `json:"data"`
		GasLimit     json.RawMessage `json:"gasLimit"`
		GasPrice     json.RawMessage `json:"gasPrice"`
		Paymaster    []byte          `json:"paymaster,omitempty"`
		IntentRef    []byte          `json:"intentRef,omitempty"`
		IntentExpiry json.RawMessage `json:"intentExpiry,omitempty"`
		MerchantAddr string          `json:"merchantAddr,omitempty"`
		DeviceID     string          `json:"deviceId,omitempty"`
		RefundOf     string          `json:"refundOf,omitempty"`
		R            json.RawMessage `json:"r"`
		S            json.RawMessage `json:"s"`
		V            json.RawMessage `json:"v"`
		PaymasterR   json.RawMessage `json:"paymasterR,omitempty"`
		PaymasterS   json.RawMessage `json:"paymasterS,omitempty"`
		PaymasterV   json.RawMessage `json:"paymasterV,omitempty"`
	}

	var dto txDTO
	if err := json.Unmarshal(req.Params[0], &dto); err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "invalid transaction format", err.Error())
		return
	}

	parseNumericString := func(val json.RawMessage, name string) (string, int, error) {
		raw := strings.TrimSpace(string(val))
		if raw == "" || strings.EqualFold(raw, "null") {
			return "", 10, nil
		}
		if strings.HasPrefix(raw, "\"") {
			var s string
			if err := json.Unmarshal(val, &s); err != nil {
				return "", 10, fmt.Errorf("invalid %s string format", name)
			}
			raw = strings.TrimSpace(s)
		}
		base := 10
		if strings.HasPrefix(raw, "0x") || strings.HasPrefix(raw, "0X") {
			raw = raw[2:]
			base = 16
		}
		if raw == "" {
			return "", 10, fmt.Errorf("invalid %s string format", name)
		}
		return raw, base, nil
	}

	parseBigInt := func(val json.RawMessage, name string) (*big.Int, error) {
		if len(val) == 0 {
			return nil, nil // some fields are perfectly fine as nil initially
		}
		raw, base, err := parseNumericString(val, name)
		if err != nil || raw == "" {
			return nil, err
		}
		// A decimal string is read in time quadratic in its length (a hexadecimal one
		// in linear time), so its length is bounded before it is read (PL-EXT-85).
		if base == 10 && len(raw) > types.MaxDecimalDigits {
			return nil, fmt.Errorf("%s has too many digits", name)
		}
		b, ok := new(big.Int).SetString(raw, base)
		if !ok {
			return nil, fmt.Errorf("invalid %s string format", name)
		}
		return b, nil
	}

	parseUint64 := func(val json.RawMessage, name string) (uint64, error) {
		if len(val) == 0 {
			return 0, nil
		}
		raw, base, err := parseNumericString(val, name)
		if err != nil || raw == "" {
			return 0, err
		}
		if base == 10 && len(raw) > types.MaxDecimalDigits {
			return 0, fmt.Errorf("%s has too many digits", name)
		}
		b, ok := new(big.Int).SetString(raw, base)
		if !ok {
			return 0, fmt.Errorf("invalid %s string format", name)
		}
		if !b.IsUint64() {
			return 0, fmt.Errorf("%s exceeds uint64 range", name)
		}
		return b.Uint64(), nil
	}

	cid, err := parseBigInt(dto.ChainID, "chainId")
	if err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, err.Error(), nil)
		return
	}
	nonce, err := parseUint64(dto.Nonce, "nonce")
	if err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, err.Error(), nil)
		return
	}
	gasLimit, err := parseUint64(dto.GasLimit, "gasLimit")
	if err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, err.Error(), nil)
		return
	}
	gasPrice, err := parseBigInt(dto.GasPrice, "gasPrice")
	if err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, err.Error(), nil)
		return
	}
	val, err := parseBigInt(dto.Value, "value")
	if err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, err.Error(), nil)
		return
	}
	intentExp, err := parseUint64(dto.IntentExpiry, "intentExpiry")
	if err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, err.Error(), nil)
		return
	}
	sigR, err := parseBigInt(dto.R, "r")
	if err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, err.Error(), nil)
		return
	}
	sigS, err := parseBigInt(dto.S, "s")
	if err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, err.Error(), nil)
		return
	}
	sigV, err := parseBigInt(dto.V, "v")
	if err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, err.Error(), nil)
		return
	}
	pr, _ := parseBigInt(dto.PaymasterR, "paymasterR")
	ps, _ := parseBigInt(dto.PaymasterS, "paymasterS")
	pv, _ := parseBigInt(dto.PaymasterV, "paymasterV")

	tx := types.Transaction{
		ChainID:         cid,
		Type:            dto.Type,
		Nonce:           nonce,
		To:              dto.To,
		Value:           val,
		Data:            dto.Data,
		GasLimit:        gasLimit,
		GasPrice:        gasPrice,
		Paymaster:       dto.Paymaster,
		IntentRef:       dto.IntentRef,
		IntentExpiry:    intentExp,
		MerchantAddress: dto.MerchantAddr,
		DeviceID:        dto.DeviceID,
		RefundOf:        dto.RefundOf,
		R:               sigR,
		S:               sigS,
		V:               sigV,
		PaymasterR:      pr,
		PaymasterS:      ps,
		PaymasterV:      pv,
	}

	if !s.node.TxChainIDAcceptedForNextBlock(tx.ChainID) {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "transaction chainId does not match NHBCoin network", tx.ChainID)
		return
	}
	if tx.GasLimit == 0 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "gasLimit must be greater than zero", nil)
		return
	}
	if tx.GasPrice == nil || tx.GasPrice.Sign() <= 0 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "gasPrice must be greater than zero", nil)
		return
	}
	if err := tx.ValidateBasic(); err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, err.Error(), nil)
		return
	}

	from, err := tx.From()
	if err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "invalid transaction signature", err.Error())
		return
	}

	senderHex := hex.EncodeToString(from)
	account, err := s.node.GetAccount(from)
	if err != nil {
		slog.Error("rpc: failed to load sender account",
			slog.String("method", "nhb_sendTransaction"),
			slog.String("sender", senderHex),
			slog.Uint64("nonce", tx.Nonce),
			slog.Any("error", err))
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "failed to load sender account", nil)
		return
	}
	if tx.Nonce < account.Nonce {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, fmt.Sprintf("nonce %d has already been used; current account nonce is %d", tx.Nonce, account.Nonce), nil)
		return
	}

	now := time.Now()
	source := s.clientSource(r)
	identity, _ := r.Context().Value(clientIdentityContextKey).(string)
	// The chain scope and the identity-chain scope are keyed by the chain alone.
	// They used to be keyed by "chain:nonce", which gave every nonce its own
	// bucket, so the per-chain cap never accumulated (ledger PL-EXT-79).
	chainKey := transactionLimiterChainKey(&tx)
	if allowed, retryAfter := s.allowSourceWithRetryAfter(source, identity, chainKey, req.Method, now); !allowed {
		w.Header().Set("Retry-After", strconv.FormatInt(retryAfterSeconds(retryAfter), 10))
		writeError(w, http.StatusTooManyRequests, req.ID, codeRateLimited, "transaction rate limit exceeded", source)
		return
	}

	hashBytes, err := tx.Hash()
	if err != nil {
		slog.Error("rpc: failed to hash transaction",
			slog.String("method", "nhb_sendTransaction"),
			slog.String("sender", senderHex),
			slog.Uint64("nonce", tx.Nonce),
			slog.Any("error", err))
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "failed to hash transaction", nil)
		return
	}
	hash := hex.EncodeToString(hashBytes)
	if !s.rememberTx(hash, now) {
		// NHB-AUDIT-P1: a cache hit on hash alone is not proof this exact
		// sender's transaction is the one already known -- see
		// transactionKnownForSender's own doc comment. Only short-circuit
		// when the matched transaction was genuinely signed by THIS
		// sender; a hash collision from a different sender falls through
		// to normal processing below instead, exactly as if the cache
		// entry belonged to someone else's unrelated transaction (which
		// it does).
		if s.transactionKnownForSender(hash, from) {
			writeResult(w, req.ID, "0x"+hash)
			return
		}
		s.forgetTx(hash)
		if !s.rememberTx(hash, now) {
			if s.transactionKnownForSender(hash, from) {
				writeResult(w, req.ID, "0x"+hash)
				return
			}
		}
	}

	if err := s.node.AddTransaction(&tx); err != nil {
		switch {
		case errors.Is(err, core.ErrInvalidTransaction):
			writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "invalid transaction", err.Error())
			return
		case errors.Is(err, core.ErrMempoolFull):
			writeError(w, http.StatusServiceUnavailable, req.ID, codeMempoolFull, "mempool full", nil)
			return
		default:
			slog.Error("rpc: failed to add transaction",
				slog.String("method", "nhb_sendTransaction"),
				slog.String("hash", hash),
				slog.Any("error", err))
			writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "failed to add transaction", nil)
			return
		}
	}
	writeResult(w, req.ID, "0x"+hash)
}

func (s *Server) handleEscrowGetRealm(w http.ResponseWriter, _ *http.Request, req *RPCRequest) {
	if len(req.Params) != 1 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "parameter object required", nil)
		return
	}
	if s.escrow == nil {
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "escrow module unavailable", nil)
		return
	}
	result, modErr := s.escrow.GetRealm(req.Params[0])
	if modErr != nil {
		writeModuleError(w, req.ID, modErr)
		return
	}
	writeResult(w, req.ID, result)
}

func (s *Server) handleEscrowGetSnapshot(w http.ResponseWriter, _ *http.Request, req *RPCRequest) {
	if len(req.Params) != 1 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "parameter object required", nil)
		return
	}
	if s.escrow == nil {
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "escrow module unavailable", nil)
		return
	}
	result, modErr := s.escrow.GetSnapshot(req.Params[0])
	if modErr != nil {
		writeModuleError(w, req.ID, modErr)
		return
	}
	writeResult(w, req.ID, result)
}

func (s *Server) handleEscrowListEvents(w http.ResponseWriter, _ *http.Request, req *RPCRequest) {
	if len(req.Params) > 1 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "too many parameters", nil)
		return
	}
	if s.escrow == nil {
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "escrow module unavailable", nil)
		return
	}
	var raw json.RawMessage
	if len(req.Params) == 1 {
		raw = req.Params[0]
	}
	result, modErr := s.escrow.ListEvents(raw)
	if modErr != nil {
		writeModuleError(w, req.ID, modErr)
		return
	}
	writeResult(w, req.ID, result)
}

func (s *Server) handleTxPreviewSponsorship(w http.ResponseWriter, _ *http.Request, req *RPCRequest) {
	if len(req.Params) == 0 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "transaction parameter required", nil)
		return
	}
	if s.transactions == nil {
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "transactions module unavailable", nil)
		return
	}
	result, modErr := s.transactions.PreviewSponsorship(req.Params[0])
	if modErr != nil {
		writeModuleError(w, req.ID, modErr)
		return
	}
	writeResult(w, req.ID, result)
}

// sponsorshipToggleRPCDisabledMessage: tx_setSponsorshipEnabled took a
// "caller" address from the request body on trust -- nothing proved the
// requester held that key, so anyone able to reach the method who knew a
// ROLE_PAYMASTER_ADMIN holder's address (public chain state) could use it --
// and flipped an in-memory flag on the one validator that handled the call.
// That flag decides whether a sponsored transaction is valid at all (a
// disabled module makes every sponsored transfer fail), so flipping it on one
// validator changes which blocks that validator accepts, and it reset on
// restart. Disabled, like the other RPC mutators that acted on an unsigned
// caller (see escrowRPCDisabledMessage and stakeRPCDisabledMessage).
// Sponsorship stays enabled on every node; tx_getSponsorshipConfig (read-only)
// and tx_previewSponsorship are left live.
const sponsorshipToggleRPCDisabledMessage = "this method is disabled -- it trusted an unsigned caller address and flipped a validator-local flag that decides whether sponsored transactions are valid, so validators could disagree on which blocks are acceptable; sponsorship stays enabled on every node"

func (s *Server) handleTxSetSponsorshipEnabled(w http.ResponseWriter, _ *http.Request, req *RPCRequest) {
	writeError(w, http.StatusGone, req.ID, codeMethodDisabled, sponsorshipToggleRPCDisabledMessage, nil)
}

func (s *Server) handleTxGetSponsorshipConfig(w http.ResponseWriter, _ *http.Request, req *RPCRequest) {
	if len(req.Params) != 0 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "no parameters expected", nil)
		return
	}
	if s.transactions == nil {
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "transactions module unavailable", nil)
		return
	}
	result, modErr := s.transactions.SponsorshipConfig()
	if modErr != nil {
		writeModuleError(w, req.ID, modErr)
		return
	}
	writeResult(w, req.ID, result)
}

func balanceResponseFromAccount(addr string, account *types.Account) BalanceResponse {
	resp := BalanceResponse{
		Address:               addr,
		BalanceNHB:            account.BalanceNHB,
		BalanceZNHB:           account.BalanceZNHB,
		Stake:                 account.Stake,
		Username:              account.Username,
		Nonce:                 account.Nonce,
		EngagementScore:       account.EngagementScore,
		ValidatorRegistered:   account.ValidatorRegistered,
		ValidatorRegisteredAt: account.ValidatorRegisteredAt,
	}
	if account.LockedZNHB != nil {
		resp.LockedZNHB = account.LockedZNHB
	}
	if len(account.DelegatedValidator) > 0 {
		resp.DelegatedValidator = crypto.MustNewAddress(crypto.NHBPrefix, account.DelegatedValidator).String()
	}
	if len(account.PendingUnbonds) > 0 {
		resp.PendingUnbonds = make([]StakeUnbondResponse, len(account.PendingUnbonds))
		for i, entry := range account.PendingUnbonds {
			validator := ""
			if len(entry.Validator) > 0 {
				validator = crypto.MustNewAddress(crypto.NHBPrefix, entry.Validator).String()
			}
			amount := big.NewInt(0)
			if entry.Amount != nil {
				amount = new(big.Int).Set(entry.Amount)
			}
			resp.PendingUnbonds[i] = StakeUnbondResponse{
				ID:          entry.ID,
				Validator:   validator,
				Amount:      amount,
				ReleaseTime: entry.ReleaseTime,
			}
			if entry.ReleaseTime > resp.UnbondingCompletesAt {
				resp.UnbondingCompletesAt = entry.ReleaseTime
			}
		}
	}

	resp.PendingStakingRewards = big.NewInt(0)
	return resp
}

func attachPendingStakingRewards(node *core.Node, addr string, resp *BalanceResponse) {
	if node == nil || resp == nil {
		return
	}
	resp.PendingStakingRewards = big.NewInt(0)
	if decoded, err := crypto.DecodeAddress(addr); err == nil {
		var stakeAddr [20]byte
		copy(stakeAddr[:], decoded.Bytes())
		if preview, _, previewErr := node.StakePreviewClaim(stakeAddr, time.Now().UTC()); previewErr == nil && preview != nil {
			resp.PendingStakingRewards = preview
		}
	}
}

func (s *Server) handleGetBalance(w http.ResponseWriter, _ *http.Request, req *RPCRequest) {
	if len(req.Params) == 0 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "address parameter required", nil)
		return
	}
	var addrStr string
	if err := json.Unmarshal(req.Params[0], &addrStr); err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "invalid address parameter", err.Error())
		return
	}
	addr, err := crypto.DecodeAddress(addrStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "failed to decode address", err.Error())
		return
	}
	account, err := s.node.GetAccount(addr.Bytes())
	if err != nil {
		slog.Error("rpc: failed to load account",
			slog.String("method", "nhb_getBalance"),
			slog.String("address", addrStr),
			slog.Any("error", err))
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "failed to load account", nil)
		return
	}
	resp := balanceResponseFromAccount(addrStr, account)
	attachPendingStakingRewards(s.node, addrStr, &resp)
	writeResult(w, req.ID, resp)
}

func (s *Server) handleGetZNHBTokenomicsState(w http.ResponseWriter, _ *http.Request, req *RPCRequest) {
	state, err := s.node.GetZNHBTokenomicsState()
	if err != nil {
		slog.Error("rpc: failed to load ZNHB tokenomics state",
			slog.String("method", "znhb_getTokenomicsState"),
			slog.Any("error", err))
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "failed to load tokenomics state", nil)
		return
	}
	writeResult(w, req.ID, state)
}

func (s *Server) handleZNHBQuoteBuy(w http.ResponseWriter, _ *http.Request, req *RPCRequest) {
	if len(req.Params) == 0 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "znhbAmount parameter required", nil)
		return
	}
	var amountStr string
	if err := json.Unmarshal(req.Params[0], &amountStr); err != nil {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "invalid znhbAmount parameter", err.Error())
		return
	}
	znhbAmount, ok := types.ParseDecimal(strings.TrimSpace(amountStr))
	if !ok || znhbAmount.Sign() <= 0 {
		writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "znhbAmount must be a positive decimal integer (attoZNHB)", nil)
		return
	}
	quote, err := s.node.QuoteBuyZNHB(znhbAmount)
	if err != nil {
		if errors.Is(err, curve.ErrExceedsSalePool) {
			writeError(w, http.StatusBadRequest, req.ID, codeInvalidParams, "znhbAmount exceeds the treasury Sale Pool's remaining inventory", nil)
			return
		}
		if errors.Is(err, core.ErrSaleReferenceUnavailable) {
			// PL-BC-D: with the rule on and no fresh outside reference price, sales are paused;
			// the quote says so instead of quoting the curve.
			writeError(w, http.StatusServiceUnavailable, req.ID, codeServerError, "sales are paused: no fresh outside reference price", nil)
			return
		}
		slog.Error("rpc: failed to quote ZNHB purchase",
			slog.String("method", "znhb_quoteBuy"),
			slog.Any("error", err))
		writeError(w, http.StatusInternalServerError, req.ID, codeServerError, "failed to compute quote", nil)
		return
	}
	writeResult(w, req.ID, quote)
}

package p2p

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"nhbchain/crypto"
	"nhbchain/observability/logging"
	"nhbchain/p2p/seeds"
)

const (
	defaultHandshakeTimeout = 5 * time.Second
	outboundQueueSize       = 64

	defaultMaxPeers       = 64
	defaultPeerBan        = 15 * time.Minute
	defaultReadTimeout    = 90 * time.Second
	defaultWriteTimeout   = 5 * time.Second
	defaultMaxMessageSize = 1 << 20
	defaultMsgRate        = 32.0
	defaultBurstRate      = 200.0
	defaultPingInterval   = 30 * time.Second
	defaultPingTimeout    = 2 * time.Minute
	maxDialBackoff        = time.Minute

	malformedPenalty   = -malformedMessagePenaltyDelta
	validMessageReward = heartbeatRewardDelta
	slowPenalty        = 5
	ratePenalty        = -spamPenaltyDelta

	greylistRateMultiplier = 0.25

	invalidRateWindow        = time.Minute
	invalidRateThresholdPerc = 50
	invalidRateSampleSize    = 5
)

// Limits that keep remote peers from making this node hold or do without
// bound. They are node-local resource policies, not protocol rules. Inbound
// connections from loopback, from a host that is not an IP address and from the
// address of a configured persistent peer or bootnode are exempt from the
// per-address ones. A per-address limit counts an IPv4 address on its own and an
// IPv6 address as the /64 network it belongs to (see addrGroup). Slots are also
// kept back for the configured peers (see registerPeer).
const (
	// An address may open handshakeAttemptBurst inbound connections back to back
	// and then one every 1/handshakeAttemptRate seconds; it may have
	// defaultMaxPendingPerIP handshakes in flight and defaultMaxInboundPerIP
	// established inbound connections; defaultMaxPendingHandshakes bounds the
	// handshakes in flight across all addresses.
	handshakeAttemptRate        = 1.0 / 6
	handshakeAttemptBurst       = 10
	defaultMaxPendingPerIP      = 4
	defaultMaxInboundPerIP      = 8
	defaultMaxPendingHandshakes = 64

	// Requests that make this node read and send chain data get their own budget
	// per remote address and one shared by all remote addresses.
	getBlocksRatePerIP    = 4.0
	getBlocksBurstPerIP   = 16.0
	getBlocksRateShared   = 32.0
	getBlocksBurstShared  = 64.0
	getStatusRatePerIP    = 2.0
	getStatusBurstPerIP   = 8.0
	getStatusRateShared   = 64.0
	getStatusBurstShared  = 128.0
	requestLimiterEntries = 8192

	// maxPeerRecords bounds the table of peers seen, and metricsSweepSize is the
	// table size from which per-peer message statistics with an expired window
	// are swept.
	maxPeerRecords   = 4096
	metricsSweepSize = 256

	inboundLogInterval = time.Second
)

var (
	ErrPeerUnknown     = errors.New("p2p: unknown peer")
	ErrPeerBanned      = errors.New("p2p: peer is banned")
	ErrDialTargetEmpty = errors.New("p2p: empty dial target")
	ErrInvalidAddress  = errors.New("p2p: invalid dial address")
)

var errQueueFull = errors.New("peer outbound queue full")

// ErrMessageTooLarge is returned, wrapped, by Peer.Enqueue and Server.Broadcast
// for a message whose frame is larger than MaxMessageBytes. Nothing is sent: a
// frame that size is refused by the receiver as a protocol violation.
var ErrMessageTooLarge = errors.New("p2p: message larger than the frame limit")

// ServerConfig encapsulates runtime settings for the p2p server.
type ServerConfig struct {
	ListenAddress string
	// ExternalAddress is this node's own publicly-dialable host:port, used
	// to self-report a usable ListenAddrs entry in the handshake when
	// ListenAddress is bound to an unspecified address (0.0.0.0) that
	// can't itself be advertised. See config.P2PSection.ExternalAddress.
	ExternalAddress  string
	ChainID          uint64
	GenesisHash      []byte
	ClientVersion    string
	MaxPeers         int
	MaxInbound       int
	MaxOutbound      int
	MinPeers         int
	OutboundPeers    int
	Bootnodes        []string
	PersistentPeers  []string
	Seeds            []string
	SeedOrigins      []SeedOrigin
	SeedRegistry     *seeds.Registry
	SeedResolver     seeds.Resolver
	SeedRefresh      time.Duration
	PeerBanDuration  time.Duration
	ReadTimeout      time.Duration
	WriteTimeout     time.Duration
	MaxMessageBytes  int
	RateMsgsPerSec   float64
	RateBurst        float64
	BanScore         int
	GreyScore        int
	HandshakeTimeout time.Duration
	PingInterval     time.Duration
	PingTimeout      time.Duration
	DialBackoff      time.Duration
	MaxDialBackoff   time.Duration
	EnablePEX        bool
	// HandshakeChallenge sets how this node treats the challenge-response extension of the
	// handshake (PL-R5T-20, PL-DC-25): "auto" (the default, also an empty value) offers it and
	// proves its key to a peer that offers it too, treating any other peer as a v1 peer; "off"
	// behaves exactly like a v1 node; "require" refuses a peer that does not offer it, for use
	// once every peer has upgraded.
	HandshakeChallenge string

	// ConsensusConfigDigest is the root of this node's consensus-settings digest
	// (config.ConsensusDigest.Root), sent in the handshake so that two nodes can
	// tell, from their logs, that they run different settings. Empty sends nothing.
	ConsensusConfigDigest string
}

// SeedOrigin captures the provenance metadata for a seed entry supplied via
// configuration or the on-chain registry.
type SeedOrigin struct {
	NodeID    string
	Address   string
	Source    string
	NotBefore int64
	NotAfter  int64
}

func normalizeSeedOrigins(cfg ServerConfig, logger *slog.Logger) (static []SeedOrigin, dynamic []SeedOrigin) {
	if logger == nil {
		logger = slog.Default().With(slog.String("component", "p2p_server"))
	}
	origins := cfg.SeedOrigins
	if len(origins) == 0 {
		endpoints := parseSeedList(cfg.Seeds, logger)
		static = make([]SeedOrigin, 0, len(endpoints))
		for _, ep := range endpoints {
			static = append(static, SeedOrigin{NodeID: ep.NodeID, Address: ep.Address, Source: "config"})
		}
		return static, nil
	}
	for _, origin := range origins {
		node, addr, err := normalizeSeedComponents(origin.NodeID, origin.Address)
		if err != nil {
			logger.Warn("Ignoring configured seed origin",
				logging.MaskField("seed_id", origin.NodeID),
				logging.MaskField("seed_address", origin.Address),
				slog.Any("error", err))
			continue
		}
		source := strings.TrimSpace(origin.Source)
		if source == "" {
			source = "config"
		}
		normalized := SeedOrigin{
			NodeID:    node,
			Address:   addr,
			Source:    source,
			NotBefore: origin.NotBefore,
			NotAfter:  origin.NotAfter,
		}
		if strings.HasPrefix(strings.ToLower(source), "config") {
			static = append(static, normalized)
		} else {
			dynamic = append(dynamic, normalized)
		}
	}
	return static, dynamic
}

func normalizeSeedComponents(nodeID, address string) (string, string, error) {
	node := normalizeHex(nodeID)
	if node == "" {
		return "", "", fmt.Errorf("missing node ID")
	}
	addr := strings.TrimSpace(address)
	if addr == "" {
		return "", "", fmt.Errorf("missing address")
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return "", "", fmt.Errorf("invalid address: %w", err)
	}
	return node, addr, nil
}

type dialFunc func(context.Context, string) (net.Conn, error)

// Server coordinates peer connections and message dissemination.
type Server struct {
	cfg     ServerConfig
	handler MessageHandler
	privKey *crypto.PrivateKey
	nodeID  string
	genesis []byte

	logger *slog.Logger

	mu                sync.RWMutex
	peers             map[string]*Peer
	inboundCount      int
	outboundCount     int
	metrics           map[string]*peerMetrics
	byAddr            map[string]string
	persistentIDs     map[string]struct{}
	persistentNodeIDs map[string]struct{}
	records           map[string]*PeerRecord
	metricsCollector  *networkMetrics

	listenMu    sync.RWMutex
	listenAddrs []string
	listener    net.Listener

	dialFn           dialFunc
	now              func() time.Time
	globalLimit      *tokenBucket
	ipLimiter        *ipRateLimiter
	reputation       *ReputationManager
	ratePerPeer      float64
	rateBurst        float64
	handshakeTimeout time.Duration
	pingTimeout      time.Duration
	nonceGuard       *nonceGuard
	challengeMode    challengeMode

	peerstore *Peerstore

	// Inbound admission: connections that have not finished the handshake, per
	// remote host and in total, and how often a host may open connections.
	inboundMu            sync.Mutex
	pendingHandshakes    int
	pendingByIP          map[string]int
	handshakeLimiter     *ipRateLimiter
	maxPendingPerIP      int
	maxInboundPerIP      int
	maxPendingHandshakes int
	trustedHosts         map[string]struct{}

	// persistentReserve is the number of connection slots kept back for the
	// configured bootnodes and persistent peers; see registerPeer.
	persistentReserve int

	// Budgets for the requests that make this node read and send chain data.
	getBlocksLimiter *ipRateLimiter
	getBlocksShared  *tokenBucket
	getStatusLimiter *ipRateLimiter
	getStatusShared  *tokenBucket

	logMu   sync.Mutex
	lastLog map[string]time.Time

	dialMu      sync.Mutex
	pendingDial map[string]struct{}
	backoff     map[string]time.Duration
	persistent  map[string]struct{}

	seedMu       sync.RWMutex
	seeds        []seedEndpoint
	seedInfos    []SeedInfo
	staticSeeds  []SeedOrigin
	dynamicSeeds []SeedOrigin
	seedRegistry *seeds.Registry
	seedResolver seeds.Resolver
	seedRefresh  time.Duration
	seedQuit     chan struct{}
	connMgr      *connManager
	connMgrOnce  sync.Once
	stopOnce     sync.Once

	pex *pexManager
}

func cloneSeedOrigins(origins []SeedOrigin) []SeedOrigin {
	if len(origins) == 0 {
		return nil
	}
	out := make([]SeedOrigin, len(origins))
	copy(out, origins)
	return out
}

func seedOriginActive(origin SeedOrigin, now time.Time) bool {
	if origin.NotBefore > 0 && now.Unix() < origin.NotBefore {
		return false
	}
	if origin.NotAfter > 0 && now.Unix() > origin.NotAfter {
		return false
	}
	return true
}

func (s *Server) currentTime() time.Time {
	if s == nil || s.now == nil {
		return time.Now()
	}
	return s.now()
}

func (s *Server) installStaticSeeds(origins []SeedOrigin) {
	if s == nil {
		return
	}
	s.seedMu.Lock()
	s.staticSeeds = cloneSeedOrigins(origins)
	endpoints := s.rebuildSeedsLocked(s.currentTime())
	s.seedMu.Unlock()
	if s.connMgr != nil {
		s.connMgr.updateSeeds(endpoints)
	}
}

func (s *Server) setDynamicSeeds(origins []SeedOrigin) {
	if s == nil {
		return
	}
	s.seedMu.Lock()
	s.dynamicSeeds = cloneSeedOrigins(origins)
	endpoints := s.rebuildSeedsLocked(s.currentTime())
	s.seedMu.Unlock()
	if s.connMgr != nil {
		s.connMgr.updateSeeds(endpoints)
	}
}

func (s *Server) refreshSeedRegistry() error {
	if s == nil || s.seedRegistry == nil {
		return nil
	}
	resolver := s.seedResolver
	if resolver == nil {
		resolver = seeds.DefaultResolver()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resolved, err := s.seedRegistry.Resolve(ctx, s.currentTime(), resolver)
	if len(resolved) > 0 {
		origins := make([]SeedOrigin, 0, len(resolved))
		for _, entry := range resolved {
			origins = append(origins, SeedOrigin{
				NodeID:    entry.NodeID,
				Address:   entry.Address,
				Source:    entry.Source,
				NotBefore: entry.NotBefore,
				NotAfter:  entry.NotAfter,
			})
		}
		s.setDynamicSeeds(origins)
	}
	return err
}

func (s *Server) seedRotationLoop() {
	if s == nil || s.seedRegistry == nil {
		return
	}
	interval := s.seedRefresh
	if interval <= 0 {
		interval = s.seedRegistry.RefreshInterval()
	}
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := s.refreshSeedRegistry(); err != nil {
				s.log().Warn("Seed registry refresh failed",
					slog.Any("error", err))
			}
		case <-s.seedQuit:
			return
		}
	}
}

func (s *Server) rebuildSeedsLocked(now time.Time) []seedEndpoint {
	combined := make([]SeedOrigin, 0, len(s.staticSeeds)+len(s.dynamicSeeds))
	combined = append(combined, s.staticSeeds...)
	combined = append(combined, s.dynamicSeeds...)
	seen := make(map[string]struct{}, len(combined))
	endpoints := make([]seedEndpoint, 0, len(combined))
	infos := make([]SeedInfo, 0, len(combined))
	for _, origin := range combined {
		if !seedOriginActive(origin, now) {
			continue
		}
		ep := seedEndpoint{NodeID: origin.NodeID, Address: origin.Address}
		key := ep.NodeID + "@" + ep.Address
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		endpoints = append(endpoints, ep)
		infos = append(infos, SeedInfo{
			NodeID:    origin.NodeID,
			Address:   origin.Address,
			Source:    origin.Source,
			NotBefore: origin.NotBefore,
			NotAfter:  origin.NotAfter,
		})
	}
	s.seeds = endpoints
	s.seedInfos = infos
	return append([]seedEndpoint(nil), endpoints...)
}

func (s *Server) seedSnapshot() []seedEndpoint {
	if s == nil {
		return nil
	}
	s.seedMu.RLock()
	defer s.seedMu.RUnlock()
	out := make([]seedEndpoint, len(s.seeds))
	copy(out, s.seeds)
	return out
}

func (s *Server) seedInfoSnapshot() []SeedInfo {
	if s == nil {
		return nil
	}
	s.seedMu.RLock()
	defer s.seedMu.RUnlock()
	out := make([]SeedInfo, len(s.seedInfos))
	copy(out, s.seedInfos)
	return out
}

// peerMetrics tracks message quality for a peer.
type peerMetrics struct {
	windowStart time.Time
	total       int
	invalid     int
}

// PeerRecord tracks persistent metadata about a peer.
type PeerRecord struct {
	NodeID    string
	FirstSeen time.Time
	LastSeen  time.Time
	Version   string
	Score     int
}

// PeerInfo captures the public status of a connected peer.
type PeerInfo struct {
	NodeID     string    `json:"nodeId"`
	Direction  string    `json:"dir"`
	Persistent bool      `json:"persistent"`
	RemoteAddr string    `json:"remoteAddr"`
	DialAddr   string    `json:"dialAddr,omitempty"`
	Version    string    `json:"version"`
	Score      int       `json:"score"`
	Greylisted bool      `json:"greylisted"`
	Banned     bool      `json:"banned"`
	FirstSeen  time.Time `json:"firstSeen"`
	LastSeen   time.Time `json:"lastSeen"`
}

// PeerNetInfo captures operational state for observability RPCs.
type PeerNetInfo struct {
	NodeID      string    `json:"nodeId"`
	Address     string    `json:"addr"`
	Direction   string    `json:"direction"`
	State       string    `json:"state"`
	Score       int       `json:"score"`
	LastSeen    time.Time `json:"lastSeen"`
	Fails       int       `json:"fails"`
	BannedUntil time.Time `json:"bannedUntil,omitempty"`
}

// NetworkCounts represents current peer counts.
type NetworkCounts struct {
	Total    int `json:"total"`
	Inbound  int `json:"inbound"`
	Outbound int `json:"outbound"`
}

// NetworkLimits captures configured quotas.
type NetworkLimits struct {
	MaxPeers    int     `json:"maxPeers"`
	MaxInbound  int     `json:"maxInbound"`
	MaxOutbound int     `json:"maxOutbound"`
	Rate        float64 `json:"rateMsgsPerSec"`
	Burst       float64 `json:"burst"`
	BanScore    int     `json:"banScore"`
	GreyScore   int     `json:"greyScore"`
}

// NetworkSelf describes the local node identity.
type NetworkSelf struct {
	NodeID          string `json:"nodeId"`
	ProtocolVersion uint32 `json:"protocolVersion"`
	ClientVersion   string `json:"clientVersion"`
}

// SeedInfo summarises a configured seed endpoint exposed through RPC.
type SeedInfo struct {
	NodeID    string `json:"nodeId"`
	Address   string `json:"address"`
	Source    string `json:"source"`
	NotBefore int64  `json:"notBefore,omitempty"`
	NotAfter  int64  `json:"notAfter,omitempty"`
}

// NetworkView summarizes the current P2P server status.
type NetworkView struct {
	NetworkID  uint64        `json:"networkId"`
	Genesis    string        `json:"genesisHash"`
	Counts     NetworkCounts `json:"counts"`
	Limits     NetworkLimits `json:"limits"`
	Self       NetworkSelf   `json:"self"`
	Bootnodes  []string      `json:"bootnodes"`
	Persistent []string      `json:"persistentPeers"`
	Seeds      []SeedInfo    `json:"seeds"`
}

// NewServer creates a P2P server with authenticated handshakes.
func NewServer(handler MessageHandler, privKey *crypto.PrivateKey, cfg ServerConfig) *Server {
	if cfg.ListenAddress == "" {
		cfg.ListenAddress = ":0"
	}
	// The version goes into every handshake this node sends, and peers refuse a
	// handshake whose version is empty, too long or not printable. A value of
	// this node's own that peers would refuse is replaced by the default, so
	// that it does not cut the node off from all of them.
	rejectedVersionLen := 0
	if !validClientVersion(cfg.ClientVersion) {
		rejectedVersionLen = len(cfg.ClientVersion)
		cfg.ClientVersion = "nhbchain/node"
	}
	if cfg.MaxPeers <= 0 {
		cfg.MaxPeers = defaultMaxPeers
	}
	if cfg.MaxInbound <= 0 || cfg.MaxInbound > cfg.MaxPeers {
		cfg.MaxInbound = cfg.MaxPeers
	}
	if cfg.MaxOutbound <= 0 || cfg.MaxOutbound > cfg.MaxPeers {
		cfg.MaxOutbound = cfg.MaxPeers
	}
	if cfg.MinPeers <= 0 || cfg.MinPeers > cfg.MaxPeers {
		cfg.MinPeers = cfg.MaxPeers / 2
		if cfg.MinPeers <= 0 {
			cfg.MinPeers = 1
		}
	}
	if cfg.OutboundPeers <= 0 || cfg.OutboundPeers > cfg.MaxOutbound {
		cfg.OutboundPeers = cfg.MaxOutbound
	}
	if cfg.PeerBanDuration <= 0 {
		cfg.PeerBanDuration = defaultPeerBan
	}
	if cfg.ReadTimeout <= 0 {
		cfg.ReadTimeout = defaultReadTimeout
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = defaultWriteTimeout
	}
	if cfg.MaxMessageBytes <= 0 {
		cfg.MaxMessageBytes = defaultMaxMessageSize
	}
	if cfg.RateMsgsPerSec <= 0 {
		cfg.RateMsgsPerSec = defaultMsgRate
	}
	if cfg.RateBurst <= 0 {
		cfg.RateBurst = defaultBurstRate
	}
	if cfg.BanScore <= 0 {
		cfg.BanScore = 100
	}
	if cfg.GreyScore <= 0 || cfg.GreyScore >= cfg.BanScore {
		cfg.GreyScore = 50
	}
	if cfg.HandshakeTimeout <= 0 {
		cfg.HandshakeTimeout = defaultHandshakeTimeout
	}
	if cfg.PingInterval <= 0 {
		cfg.PingInterval = defaultPingInterval
	}
	if cfg.PingTimeout <= 0 {
		cfg.PingTimeout = defaultPingTimeout
	}
	if cfg.DialBackoff <= 0 {
		cfg.DialBackoff = time.Second
	}
	if cfg.MaxDialBackoff <= 0 {
		cfg.MaxDialBackoff = maxDialBackoff
	}

	uniqBoot := uniqueStrings(cfg.Bootnodes)
	uniqPersist := uniqueStrings(cfg.PersistentPeers)
	cfg.Bootnodes = append([]string{}, uniqBoot...)
	cfg.PersistentPeers = append([]string{}, uniqPersist...)
	nodeID := deriveNodeID(privKey)

	rep := NewReputationManager(ReputationConfig{
		GreyScore:        cfg.GreyScore,
		BanScore:         cfg.BanScore,
		BanDuration:      cfg.PeerBanDuration,
		GreylistDuration: time.Minute,
	})

	baseLogger := slog.Default().With(slog.String("component", "p2p_server"))
	if rejectedVersionLen > 0 {
		baseLogger.Warn("Configured client version cannot be sent in a handshake; using the default",
			slog.Int("configured_length", rejectedVersionLen),
			slog.Int("max_length", maxClientVersionLen),
			slog.String("client_version", cfg.ClientVersion))
	}

	server := &Server{
		cfg:               cfg,
		handler:           handler,
		privKey:           privKey,
		nodeID:            nodeID,
		genesis:           cloneBytes(cfg.GenesisHash),
		logger:            baseLogger,
		peers:             make(map[string]*Peer),
		metrics:           make(map[string]*peerMetrics),
		byAddr:            make(map[string]string),
		persistentIDs:     make(map[string]struct{}),
		persistentNodeIDs: make(map[string]struct{}),
		records:           make(map[string]*PeerRecord),
		metricsCollector:  newNetworkMetrics(),
		dialFn:            defaultDialer,
		now:               time.Now,
		backoff:           make(map[string]time.Duration),
		pendingDial:       make(map[string]struct{}),
		persistent:        make(map[string]struct{}),
		reputation:        rep,
		ratePerPeer:       cfg.RateMsgsPerSec,
		rateBurst:         cfg.RateBurst,
		handshakeTimeout:  cfg.HandshakeTimeout,
		pingTimeout:       cfg.PingTimeout,
		nonceGuard:        newNonceGuard(handshakeReplayWindow),
		challengeMode:     challengeModeOrAuto(cfg.HandshakeChallenge, baseLogger),
		listenAddrs:       []string{},
		seedResolver:      cfg.SeedResolver,
		seedRegistry:      cfg.SeedRegistry,
		seedRefresh:       cfg.SeedRefresh,
		seedQuit:          make(chan struct{}),
	}

	if server.seedResolver == nil {
		server.seedResolver = seeds.DefaultResolver()
	}
	if server.seedRegistry != nil && server.seedRefresh <= 0 {
		server.seedRefresh = server.seedRegistry.RefreshInterval()
	}

	staticOrigins, dynamicOrigins := normalizeSeedOrigins(cfg, server.log())
	server.installStaticSeeds(staticOrigins)
	if len(dynamicOrigins) > 0 {
		server.setDynamicSeeds(dynamicOrigins)
	}
	if server.seedRegistry != nil && len(dynamicOrigins) == 0 {
		if err := server.refreshSeedRegistry(); err != nil {
			server.log().Warn("Seed registry lookup failed",
				slog.Any("error", err))
		}
	}

	for _, addr := range uniqBoot {
		server.persistent[strings.TrimSpace(addr)] = struct{}{}
	}
	for _, addr := range uniqPersist {
		server.persistent[strings.TrimSpace(addr)] = struct{}{}
	}

	burst := cfg.RateBurst * float64(cfg.MaxPeers)
	if burst < cfg.RateMsgsPerSec {
		burst = cfg.RateMsgsPerSec
	}
	server.globalLimit = newTokenBucket(cfg.RateMsgsPerSec*float64(cfg.MaxPeers), burst)
	server.ipLimiter = newIPRateLimiter(cfg.RateMsgsPerSec, cfg.RateBurst, WithIPRateLimiterMaxEntries(requestLimiterEntries))

	server.pendingByIP = make(map[string]int)
	server.handshakeLimiter = newIPRateLimiter(handshakeAttemptRate, handshakeAttemptBurst, WithIPRateLimiterMaxEntries(requestLimiterEntries))
	server.maxPendingPerIP = defaultMaxPendingPerIP
	server.maxInboundPerIP = defaultMaxInboundPerIP
	server.maxPendingHandshakes = defaultMaxPendingHandshakes
	server.trustedHosts = make(map[string]struct{})
	for _, addr := range append(append([]string{}, uniqBoot...), uniqPersist...) {
		if host := remoteHost(strings.TrimSpace(addr)); net.ParseIP(host) != nil {
			server.trustedHosts[net.ParseIP(host).String()] = struct{}{}
		}
	}
	server.persistentReserve = persistentReserveFor(cfg, len(server.persistent))
	server.getBlocksLimiter = newIPRateLimiter(getBlocksRatePerIP, getBlocksBurstPerIP, WithIPRateLimiterMaxEntries(requestLimiterEntries))
	server.getBlocksShared = newTokenBucket(getBlocksRateShared, getBlocksBurstShared)
	server.getStatusLimiter = newIPRateLimiter(getStatusRatePerIP, getStatusBurstPerIP, WithIPRateLimiterMaxEntries(requestLimiterEntries))
	server.getStatusShared = newTokenBucket(getStatusRateShared, getStatusBurstShared)
	server.lastLog = make(map[string]time.Time)

	if cfg.EnablePEX {
		server.pex = newPexManager(server)
	}

	server.addListenAddress(cfg.ListenAddress)
	server.addListenAddress(cfg.ExternalAddress)

	if server.seedRegistry != nil {
		go server.seedRotationLoop()
	}

	return server
}

// SetPeerstore attaches a persistent peerstore to the server for dial metadata.
func (s *Server) SetPeerstore(store *Peerstore) {
	s.peerstore = store
}

func (s *Server) startConnManager() {
	s.connMgrOnce.Do(func() {
		mgr := newConnManager(s)
		if mgr == nil {
			return
		}
		s.connMgr = mgr
		mgr.start()
	})
}

func defaultDialer(ctx context.Context, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: defaultHandshakeTimeout}
	return d.DialContext(ctx, "tcp", addr)
}

// Start begins listening for inbound peers and negotiating handshakes.
func (s *Server) Start() error {
	ln, err := net.Listen("tcp", s.cfg.ListenAddress)
	if err != nil {
		return err
	}
	s.listenMu.Lock()
	s.listener = ln
	s.listenMu.Unlock()
	defer func() {
		s.listenMu.Lock()
		if s.listener == ln {
			s.listener = nil
		}
		s.listenMu.Unlock()
	}()
	s.log().Info("P2P server listening",
		logging.MaskField("listen_address", ln.Addr().String()),
		slog.Uint64("chain_id", s.cfg.ChainID),
		slog.String("genesis", summarizeHash(s.genesis)),
		logging.MaskField("node_id", s.nodeID),
		slog.String("client_version", s.cfg.ClientVersion),
		slog.Int("reserved_peer_slots", s.persistentReserve))
	s.warnIfNoPeerIsNamed()
	s.addListenAddress(ln.Addr().String())

	s.startConnManager()
	go s.startDialers()

	var backoff time.Duration
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Temporary() {
				// Wait instead of spinning while accept keeps failing, for
				// instance when the process is out of file descriptors.
				if backoff == 0 {
					backoff = 5 * time.Millisecond
				} else if backoff *= 2; backoff > time.Second {
					backoff = time.Second
				}
				time.Sleep(backoff)
				continue
			}
			return err
		}
		backoff = 0
		go s.handleInbound(conn)
	}
}

// Stop shuts down background loops, disconnects peers, and closes the listener.
func (s *Server) Stop() error {
	if s == nil {
		return nil
	}
	var stopErr error
	s.stopOnce.Do(func() {
		if s.connMgr != nil {
			s.connMgr.stop()
		}
		select {
		case <-s.seedQuit:
		default:
			close(s.seedQuit)
		}
		if s.nonceGuard != nil {
			s.nonceGuard.Close()
		}
		s.mu.RLock()
		peers := make([]*Peer, 0, len(s.peers))
		for _, peer := range s.peers {
			peers = append(peers, peer)
		}
		s.mu.RUnlock()
		for _, peer := range peers {
			if peer != nil {
				peer.terminate(false, net.ErrClosed)
			}
		}
		s.listenMu.RLock()
		ln := s.listener
		s.listenMu.RUnlock()
		if ln != nil {
			stopErr = ln.Close()
		}
	})
	return stopErr
}

func (s *Server) handleInbound(conn net.Conn) {
	release, ok := s.admitInbound(conn)
	if !ok {
		conn.Close()
		if s.allowLog("inbound_refused", inboundLogInterval) {
			s.log().Warn("Inbound connection refused: too many connections or handshakes",
				logging.MaskField("peer_address", conn.RemoteAddr().String()))
		}
		return
	}
	err := s.initPeer(conn, true, false, "", "")
	release()
	if err != nil {
		if s.allowLog("inbound_rejected", inboundLogInterval) {
			s.log().Warn("Inbound connection rejected",
				logging.MaskField("peer_address", conn.RemoteAddr().String()),
				slog.Any("error", err))
		}
		conn.Close()
	}
}

// remoteHost returns the host part of a network address. A value that is not
// host:port is returned unchanged.
func remoteHost(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

// addrGroup is the key the per-address limits count by: an IPv4 address on its
// own (an IPv4-mapped IPv6 address as the IPv4 address it stands for) and an
// IPv6 address as its /64 network, because a single host or subscriber is
// normally given a whole /64 and so has as many addresses to connect from as it
// likes. A host that is not an IP address is its own group.
func addrGroup(host string) string {
	ip := net.ParseIP(host)
	if ip == nil {
		return host
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.Mask(net.CIDRMask(64, 128)).String()
}

// isTrustedHost reports whether host is, exactly, the IP address of a configured
// persistent peer or bootnode.
func (s *Server) isTrustedHost(host string) bool {
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	_, trusted := s.trustedHosts[ip.String()]
	return trusted
}

// exemptFromAddressLimits reports whether connections from this host are not
// subject to the per-address inbound limits: loopback, hosts that are not IP
// addresses, and the addresses of configured persistent peers and bootnodes.
func (s *Server) exemptFromAddressLimits(host string) bool {
	ip := net.ParseIP(host)
	if ip == nil || ip.IsLoopback() {
		return true
	}
	_, trusted := s.trustedHosts[ip.String()]
	return trusted
}

// allowLog reports whether a log line of the given kind may be written now, so
// that a flood of refused connections cannot flood the log as well.
func (s *Server) allowLog(kind string, every time.Duration) bool {
	now := s.currentTime()
	s.logMu.Lock()
	defer s.logMu.Unlock()
	if s.lastLog == nil {
		s.lastLog = make(map[string]time.Time)
	}
	if last, ok := s.lastLog[kind]; ok && now.Sub(last) < every {
		return false
	}
	s.lastLog[kind] = now
	return true
}

// admitInbound applies the per-address limits to a new inbound connection before
// anything is read from it, and so before anything can be recorded about the
// peer: how often an address may open connections, how many of its connections
// may be mid-handshake, and how many handshakes may be in flight in total. The
// function it returns ends the handshake slot.
func (s *Server) admitInbound(conn net.Conn) (func(), bool) {
	host := ""
	if addr := conn.RemoteAddr(); addr != nil {
		host = remoteHost(addr.String())
	}
	limited := !s.exemptFromAddressLimits(host)
	group := addrGroup(host)
	if limited && !s.handshakeLimiter.allow(group, s.currentTime()) {
		return nil, false
	}
	s.inboundMu.Lock()
	defer s.inboundMu.Unlock()
	// Addresses that are exempt (configured peers included) are never refused a
	// handshake slot, so that hosts elsewhere cannot crowd them out.
	if limited && s.maxPendingHandshakes > 0 && s.pendingHandshakes >= s.maxPendingHandshakes {
		return nil, false
	}
	if limited && s.maxPendingPerIP > 0 && s.pendingByIP[group] >= s.maxPendingPerIP {
		return nil, false
	}
	s.pendingHandshakes++
	if limited {
		if s.pendingByIP == nil {
			s.pendingByIP = make(map[string]int)
		}
		s.pendingByIP[group]++
	}
	return func() {
		s.inboundMu.Lock()
		defer s.inboundMu.Unlock()
		s.pendingHandshakes--
		if limited {
			if s.pendingByIP[group] <= 1 {
				delete(s.pendingByIP, group)
			} else {
				s.pendingByIP[group]--
			}
		}
	}, true
}

// admitRequest applies the budgets for requests that make this node read and
// send chain data: one per remote address and one shared by all addresses. A
// request over either budget is dropped and the peer is not blamed for it. A
// request costs its sender next to nothing and an honest node can be led into
// sending many (a status report it has no way to check makes it ask for blocks,
// and catching up on a long chain asks for a batch as fast as it can apply
// one), so ending the connection over it would let anybody cost a node its
// peers; a flood far above the message rate limit is ended by that limit.
// Configured persistent peers are not limited. It reports whether the request
// may be handled.
func (s *Server) admitRequest(peer *Peer, msg *Message) bool {
	var perIP *ipRateLimiter
	var shared *tokenBucket
	switch msg.Type {
	case MsgTypeGetBlocks:
		perIP, shared = s.getBlocksLimiter, s.getBlocksShared
	case MsgTypeGetStatus:
		perIP, shared = s.getStatusLimiter, s.getStatusShared
	default:
		return true
	}
	if peer.persistent {
		return true
	}
	now := time.Now()
	if !perIP.allow(addrGroup(remoteHost(peer.remoteAddr)), now) {
		if s.allowLog("request_over_budget", inboundLogInterval) {
			s.log().Warn("Dropping chain data requests from a peer over its budget",
				logging.MaskField("peer_id", peer.id),
				logging.MaskField("peer_address", peer.remoteAddr))
		}
		return false
	}
	return shared.allow(now)
}

// dispatch hands a message that the server does not handle itself to the
// handler, together with the peer it came from when the handler wants that.
func (s *Server) dispatch(peer *Peer, msg *Message) error {
	if h, ok := s.handler.(PeerMessageHandler); ok {
		return h.HandlePeerMessage(peer, msg)
	}
	return s.handler.HandleMessage(msg)
}

// noteOutgoingPexRequest records a peer exchange request this node is about to
// send, so that only the reply to it is accepted.
func (s *Server) noteOutgoingPexRequest(peerID string, msg *Message) {
	if s == nil || s.pex == nil {
		return
	}
	var payload PexRequestPayload
	if err := json.Unmarshal(msg.Payload, &payload); err != nil {
		return
	}
	s.pex.noteRequestSent(peerID, payload.Token)
}

// initPeer completes the handshake on conn and registers the peer. expectedID, when set, is the node ID the
// dial was meant to reach (a seed's configured ID): a node that proves another ID is refused (PL-R5T-60).
func (s *Server) initPeer(conn net.Conn, inbound bool, persistent bool, dialAddr string, expectedID string) (err error) {
	if s.metricsCollector != nil {
		start := s.now()
		defer func() {
			outcome := "success"
			if err != nil {
				outcome = "failure"
			}
			s.metricsCollector.recordHandshake(outcome)
			_ = start
		}()
	}
	reader := bufio.NewReader(conn)
	ctx, cancel := context.WithTimeout(context.Background(), s.handshakeTimeout)
	defer cancel()

	role := roleDialer
	if inbound {
		role = roleListener
	}
	remote, err := s.handshakeAs(ctx, conn, reader, role)
	if err != nil {
		return err
	}
	if remote.nodeID == "" {
		return fmt.Errorf("handshake missing node identity")
	}
	if remote.nodeID == s.nodeID {
		return fmt.Errorf("self connection not allowed")
	}
	if want := normalizeHex(expectedID); want != "" && remote.nodeID != want {
		// Neither ID is held against: the node that answered did nothing wrong, and the ID in the seed
		// list is only a string somebody configured.
		return fmt.Errorf("%w: expected %s, the handshake proved %s", ErrPeerIDMismatch, want, remote.nodeID)
	}
	if s.isBanned(remote.nodeID) {
		return fmt.Errorf("peer %s is currently banned", remote.nodeID)
	}
	if s.bannedInPeerstore(remote.nodeID, persistent) {
		return fmt.Errorf("peer %s is currently banned", remote.nodeID)
	}
	s.checkPeerConfigDigest(remote.nodeID, remote.ConfigDigest)

	trimmedDial := strings.TrimSpace(dialAddr)
	// The addresses a peer advertises are its own claim and the handshake
	// signature does not cover them. Only those at the host the connection came
	// from are used to recognise, store or pass on the peer. When there are none,
	// the address this node dialed stands in for a connection it opened; a peer
	// that connected inbound and advertised only addresses elsewhere is not known
	// by any address, and it stays connected all the same.
	addresses := sourceBoundAddrs(remote.addrs, conn.RemoteAddr())
	if len(addresses) == 0 && trimmedDial != "" {
		addresses = append(addresses, trimmedDial)
	}
	if len(addresses) == 0 && len(remote.addrs) == 0 {
		addresses = append(addresses, conn.RemoteAddr().String())
	}

	now := s.now()
	primaryAddr := ""
	if len(addresses) > 0 {
		primaryAddr = strings.TrimSpace(addresses[0])
	}

	if trimmedDial == "" {
		trimmedDial = primaryAddr
	}
	persistent = persistent || s.isPersistentRemote(remote.nodeID)

	peer := newPeer(remote.nodeID, remote.ClientVersion, conn, reader, s, inbound, persistent, trimmedDial)
	peer.challenged = remote.challenged
	if err := s.registerPeer(peer); err != nil {
		return err
	}

	// Nothing about the peer is recorded or persisted before registerPeer has
	// accepted it: a handshake proves only that the remote holds some key, and a
	// peer that never gets a slot must not leave state behind.
	s.recordPeerHandshake(remote)
	if s.pex != nil {
		for _, addr := range addresses {
			s.pex.recordPeer(remote.nodeID, addr, now)
		}
	}
	if s.peerstore != nil {
		if primaryAddr != "" {
			entry := PeerstoreEntry{Addr: primaryAddr, NodeID: remote.nodeID, Source: peerSourceClaimed}
			switch {
			case persistent:
				entry.Source = peerSourceConfigured
			case !inbound:
				entry.Source = peerSourceDialed
			}
			if !inbound {
				// This node dialed it and the peer proved its identity.
				entry.LastOutbound = now
			}
			if err := s.peerstore.Put(entry); err != nil {
				s.log().Warn("Failed to persist peer entry",
					logging.MaskField("peer_id", remote.nodeID),
					logging.MaskField("peer_address", entry.Addr),
					slog.Any("error", err))
			}
		}
		// A peer stored earlier is credited with the connection even when no
		// address is stored for it now.
		if _, stored := s.peerstore.ByNodeID(remote.nodeID); stored {
			if _, err := s.peerstore.RecordSuccess(remote.nodeID, now); err != nil {
				s.log().Warn("Failed to record peer success",
					logging.MaskField("peer_id", remote.nodeID),
					slog.Any("error", err))
			}
		}
	}
	if peer.persistent {
		s.rememberPersistentPeerID(peer.id)
	}
	s.log().Info("Peer connected",
		logging.MaskField("peer_id", peer.id),
		logging.MaskField("peer_address", peer.remoteAddr),
		slog.String("client_version", remote.ClientVersion),
		slog.Bool("inbound", inbound),
		slog.Bool("handshake_challenge", remote.challenged))
	peer.start()
	return nil
}

func (s *Server) recordPeerHandshake(remote *handshakePacket) {
	if remote == nil {
		return
	}
	seen := s.now()
	score := 0
	if s.reputation != nil {
		score = s.reputation.Score(remote.nodeID, seen)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	rec := s.records[remote.nodeID]
	if rec == nil {
		s.trimRecordsLocked()
		rec = &PeerRecord{NodeID: remote.nodeID, FirstSeen: seen}
		s.records[remote.nodeID] = rec
	}
	if rec.FirstSeen.IsZero() {
		rec.FirstSeen = seen
	}
	rec.Version = remote.ClientVersion
	rec.LastSeen = seen
	rec.Score = score
	if s.metricsCollector != nil {
		s.metricsCollector.observePeerStatus(remote.nodeID, ReputationStatus{Score: score})
	}
}

// trimRecordsLocked makes room for one more peer record by dropping the least
// recently seen records of peers that are not connected.
func (s *Server) trimRecordsLocked() {
	for len(s.records) >= maxPeerRecords {
		victim := ""
		var oldest time.Time
		for id, rec := range s.records {
			if _, connected := s.peers[id]; connected {
				continue
			}
			if victim == "" || rec.LastSeen.Before(oldest) || (rec.LastSeen.Equal(oldest) && id < victim) {
				victim, oldest = id, rec.LastSeen
			}
		}
		if victim == "" {
			return
		}
		delete(s.records, victim)
	}
}

func (s *Server) touchPeer(id string) {
	if id == "" {
		return
	}
	seen := s.now()
	s.mu.Lock()
	if rec, ok := s.records[id]; ok {
		if rec.FirstSeen.IsZero() {
			rec.FirstSeen = seen
		}
		rec.LastSeen = seen
	}
	s.mu.Unlock()
}

func (s *Server) handlePexRequest(peer pexPeer, payload PexRequestPayload) error {
	if s == nil || peer == nil {
		return nil
	}
	if s.pex == nil {
		return nil
	}
	return s.pex.handleRequest(peer, payload)
}

func (s *Server) handlePexAddresses(peer pexPeer, payload PexAddressesPayload) {
	if s == nil || peer == nil {
		return
	}
	if s.pex == nil {
		return
	}
	s.pex.handleAddresses(peer, payload)
}

func (s *Server) updatePeerRecordScore(id string, score int) {
	if id == "" {
		return
	}
	s.mu.Lock()
	if rec, ok := s.records[id]; ok {
		rec.Score = score
	}
	s.mu.Unlock()
}

// persistentReserveFor returns how many connection slots to keep back for the
// configured bootnodes and persistent peers: one for each configured address,
// and at most a quarter of the smallest of MaxPeers, MaxInbound and MaxOutbound,
// so that the reserve leaves most of every limit to everybody else.
func persistentReserveFor(cfg ServerConfig, configured int) int {
	limit := cfg.MaxPeers
	if cfg.MaxInbound < limit {
		limit = cfg.MaxInbound
	}
	if cfg.MaxOutbound < limit {
		limit = cfg.MaxOutbound
	}
	limit /= 4
	if configured < limit {
		return configured
	}
	return limit
}

// warnIfNoPeerIsNamed tells the operator, once at start, when neither Bootnodes nor
// PersistentPeers names a peer: nothing is then reserved for an honest peer, and a
// stranger who fills the inbound slots can cut the node off from every honest peer
// (ledger PL-EXT-105). It reports whether it warned. It changes nothing else.
func (s *Server) warnIfNoPeerIsNamed() bool {
	if len(s.persistent) > 0 {
		return false
	}
	s.log().Warn("No peer is named in Bootnodes or PersistentPeers: nothing is reserved for an honest peer, so a stranger who fills the inbound slots can cut this node off from every honest peer. Name at least one peer you trust (ledger PL-EXT-105).")
	return true
}

// reserveEligible reports whether a peer may take one of the slots kept back for
// configured peers: it is recognised as one by node ID, or the inbound
// connection really comes from the address of a configured peer. The address is
// that of the connection itself, not any address the peer reports for itself, so
// a peer cannot claim eligibility by naming an address in its handshake. The
// address matters because the node IDs of configured peers are learned only
// after this node has connected to them, which a restarted node may not have
// been able to do yet.
func (s *Server) reserveEligible(peer *Peer) bool {
	return peer.persistent || (peer.inbound && s.isTrustedHost(remoteHost(peer.remoteAddr)))
}

func (s *Server) registerPeer(peer *Peer) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.peers[peer.id]; exists {
		return fmt.Errorf("%w: %s", ErrPeerAlreadyConnected, peer.id)
	}
	if banned, until := s.reputation.BanInfo(peer.id, s.now()); banned {
		return fmt.Errorf("peer %s banned until %s", peer.id, until.Format(time.RFC3339))
	}
	// persistentReserve of the slots are kept back for the configured peers, so
	// that hosts which hold the rest of them cannot keep those peers out. A peer
	// takes a reserved slot when it is one of them, by node ID or, for an inbound
	// connection, by the address the connection really comes from, and fewer than
	// persistentReserve reserved slots are held. Reserved slots are not counted
	// against MaxPeers, MaxInbound or MaxOutbound, and every other peer is held to
	// those limits less the reserve, so that none of the limits is ever exceeded.
	reserved := false
	others, othersInbound, othersOutbound := len(s.peers), s.inboundCount, s.outboundCount
	if s.persistentReserve > 0 {
		held := 0
		for _, other := range s.peers {
			if !other.reserved {
				continue
			}
			held++
			others--
			if other.inbound {
				othersInbound--
			} else {
				othersOutbound--
			}
		}
		reserved = held < s.persistentReserve && s.reserveEligible(peer)
	}
	if !reserved {
		if others >= s.cfg.MaxPeers-s.persistentReserve {
			return fmt.Errorf("maximum peers reached")
		}
		if peer.inbound {
			if othersInbound >= s.cfg.MaxInbound-s.persistentReserve {
				return fmt.Errorf("maximum inbound peers reached")
			}
			if s.maxInboundPerIP > 0 && !peer.persistent {
				if host := remoteHost(peer.remoteAddr); !s.exemptFromAddressLimits(host) {
					group := addrGroup(host)
					sameGroup := 0
					for _, other := range s.peers {
						if other.inbound && addrGroup(remoteHost(other.remoteAddr)) == group {
							sameGroup++
						}
					}
					if sameGroup >= s.maxInboundPerIP {
						return fmt.Errorf("maximum inbound peers per address reached")
					}
				}
			}
		} else if othersOutbound >= s.cfg.MaxOutbound-s.persistentReserve {
			return fmt.Errorf("maximum outbound peers reached")
		}
	}
	peer.reserved = reserved
	if peer.inbound {
		s.inboundCount++
	} else {
		s.outboundCount++
	}
	s.peers[peer.id] = peer
	if s.peerstore != nil {
		// A peer we are connected to must survive eviction from the peerstore.
		s.peerstore.Protect(peer.id)
	}
	if peer.dialAddr != "" {
		// An inbound peer's address is not one this node chose, so it never takes
		// the place of an address that is already held by another peer.
		if _, held := s.byAddr[peer.dialAddr]; !held || !peer.inbound {
			s.byAddr[peer.dialAddr] = peer.id
		}
	}
	if peer.persistent {
		s.persistentIDs[peer.id] = struct{}{}
		s.persistentNodeIDs[peer.id] = struct{}{}
	}
	return nil
}

func (s *Server) removePeer(peer *Peer, ban bool, reason error) {
	seen := s.now()
	s.mu.Lock()
	if current, ok := s.peers[peer.id]; ok && current == peer {
		delete(s.peers, peer.id)
		if s.peerstore != nil {
			s.peerstore.Unprotect(peer.id)
		}
		if peer.inbound {
			if s.inboundCount > 0 {
				s.inboundCount--
			}
		} else {
			if s.outboundCount > 0 {
				s.outboundCount--
			}
		}
		if peer.dialAddr != "" && s.byAddr[peer.dialAddr] == peer.id {
			delete(s.byAddr, peer.dialAddr)
		}
		if peer.persistent {
			delete(s.persistentIDs, peer.id)
		}
		if rec, ok := s.records[peer.id]; ok {
			if rec.FirstSeen.IsZero() {
				rec.FirstSeen = seen
			}
			rec.LastSeen = seen
		}
	}
	s.mu.Unlock()

	if s.metricsCollector != nil {
		s.metricsCollector.removePeer(peer.id)
	}

	if s.pex != nil {
		s.pex.forgetPeer(peer.id)
	}

	if ban {
		s.applyBan(peer.id, peer.persistent)
		s.log().Warn("Peer disconnected and banned",
			logging.MaskField("peer_id", peer.id),
			logging.MaskField("peer_address", peer.remoteAddr),
			slog.Any("error", reason))
	} else if reason != nil {
		s.log().Info("Peer disconnected",
			logging.MaskField("peer_id", peer.id),
			logging.MaskField("peer_address", peer.remoteAddr),
			slog.Any("error", reason))
	} else {
		s.log().Info("Peer disconnected",
			logging.MaskField("peer_id", peer.id),
			logging.MaskField("peer_address", peer.remoteAddr))
	}

	if peer.persistent && !peer.inbound {
		s.scheduleReconnect(peer.dialAddr)
	}
}

// Connect dials a remote peer and establishes a secure session.
func (s *Server) Connect(addr string) error {
	return s.ConnectExpecting(addr, "")
}

// ConnectExpecting is Connect for a peer whose node ID is known beforehand (a seed): when the node
// that answers proves another ID in its handshake the connection is refused with ErrPeerIDMismatch
// and nothing is held against either ID. An empty expectedID is no pin.
func (s *Server) ConnectExpecting(addr, expectedID string) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return fmt.Errorf("empty address")
	}
	if s.isConnectedToAddress(addr) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.handshakeTimeout)
	defer cancel()

	conn, err := s.dialFn(ctx, addr)
	if err != nil {
		s.markDialFailure(addr)
		return err
	}

	persistent := s.isPersistent(addr)
	if err := s.initPeer(conn, false, persistent, addr, expectedID); err != nil {
		conn.Close()
		if errors.Is(err, ErrPeerAlreadyConnected) {
			return nil
		}
		s.markDialFailure(addr)
		return fmt.Errorf("handshake with %s failed: %w", addr, err)
	}
	s.log().Info("Outbound connection established",
		logging.MaskField("peer_address", addr))
	s.resetBackoff(addr)
	return nil
}

// Broadcast sends a message to all connected peers with backpressure. A peer
// whose queue has no room for it misses this one message and keeps its
// connection: one slow peer must not be able to cost the node another peer, and
// a peer that stops reading altogether is ended by its own write deadline. A
// message whose frame is larger than MaxMessageBytes is sent to nobody, no peer
// is disconnected over it, and the error returned wraps ErrMessageTooLarge.
func (s *Server) Broadcast(msg *Message) error {
	s.mu.RLock()
	peers := make([]*Peer, 0, len(s.peers))
	for _, peer := range s.peers {
		peers = append(peers, peer)
	}
	s.mu.RUnlock()

	var errs []error
	tooLarge := false
	for _, peer := range peers {
		if err := peer.Enqueue(msg); err != nil {
			if errors.Is(err, ErrMessageTooLarge) {
				// Every peer shares this node's limit, so report it once.
				if !tooLarge {
					tooLarge = true
					msgType := -1
					if msg != nil {
						msgType = int(msg.Type)
					}
					s.log().Error("Message not sent: larger than the frame limit",
						slog.Int("message_type", msgType),
						slog.Int("frame_bytes", frameSize(msg)),
						slog.Int("max_message_bytes", s.cfg.MaxMessageBytes))
					errs = append(errs, err)
				}
				continue
			}
			if errors.Is(err, errQueueFull) {
				if dropped, logNow := peer.noteDrop(); logNow {
					s.log().Warn("Peer send queue full; dropping messages for this peer",
						logging.MaskField("peer_id", peer.id),
						slog.Uint64("dropped", dropped))
				}
				continue
			}
			errs = append(errs, fmt.Errorf("peer %s: %w", peer.id, err))
			peer.terminate(false, err)
		}
	}
	return errors.Join(errs...)
}

// SendTo sends a message to one connected peer and to nobody else. A peer that
// is not connected gets ErrPeerUnknown and the message is dropped, never sent
// to the others instead. Like Broadcast it does not block: a peer whose queue has
// no room for the message misses it and keeps its connection.
func (s *Server) SendTo(peerID string, msg *Message) error {
	s.mu.RLock()
	peer := s.peers[peerID]
	s.mu.RUnlock()
	if peer == nil {
		return fmt.Errorf("%w: %s", ErrPeerUnknown, peerID)
	}
	if err := peer.Enqueue(msg); err != nil {
		if errors.Is(err, errQueueFull) {
			if dropped, logNow := peer.noteDrop(); logNow {
				s.log().Warn("Peer send queue full; dropping messages for this peer",
					logging.MaskField("peer_id", peer.id),
					slog.Uint64("dropped", dropped))
			}
			return nil
		}
		peer.terminate(false, err)
		return fmt.Errorf("peer %s: %w", peer.id, err)
	}
	return nil
}

func (s *Server) allowGlobal(now time.Time) bool {
	return s.globalLimit == nil || s.globalLimit.allow(now)
}

func (s *Server) allowIP(remote string, now time.Time) bool {
	host := remote
	if h, _, err := net.SplitHostPort(remote); err == nil {
		host = h
	}
	return s.ipLimiter == nil || s.ipLimiter.allow(addrGroup(host), now)
}

func (s *Server) updatePeerGreylist(id string, grey bool) {
	s.mu.RLock()
	peer := s.peers[id]
	s.mu.RUnlock()
	if peer != nil {
		peer.setGreylisted(grey)
	}
}

// SnapshotPeers returns the current connected peers with reputation data.
func (s *Server) SnapshotPeers() []PeerInfo {
	now := s.now()
	statuses := make(map[string]ReputationStatus)
	if s.reputation != nil {
		statuses = s.reputation.Snapshot(now)
	}

	s.mu.RLock()
	peers := make([]*Peer, 0, len(s.peers))
	for _, peer := range s.peers {
		peers = append(peers, peer)
	}
	records := make(map[string]PeerRecord, len(s.records))
	for id, rec := range s.records {
		records[id] = *rec
	}
	s.mu.RUnlock()

	results := make([]PeerInfo, 0, len(peers))
	for _, peer := range peers {
		status := statuses[peer.id]
		s.updatePeerRecordScore(peer.id, status.Score)
		rec := records[peer.id]
		version := peer.clientVersion
		firstSeen := now
		lastSeen := now
		if rec.NodeID != "" {
			if !rec.FirstSeen.IsZero() {
				firstSeen = rec.FirstSeen
			}
			if !rec.LastSeen.IsZero() {
				lastSeen = rec.LastSeen
			}
			if rec.Version != "" {
				version = rec.Version
			}
		}
		info := PeerInfo{
			NodeID:     peer.id,
			Direction:  directionForPeer(peer),
			Persistent: peer.persistent,
			RemoteAddr: peer.remoteAddr,
			DialAddr:   peer.dialAddr,
			Version:    version,
			Score:      status.Score,
			Greylisted: status.Greylisted,
			Banned:     status.Banned,
			FirstSeen:  firstSeen,
			LastSeen:   lastSeen,
		}
		results = append(results, info)
	}
	sort.Slice(results, func(i, j int) bool { return results[i].NodeID < results[j].NodeID })
	return results
}

func (s *Server) SnapshotNetwork() NetworkView {
	s.mu.RLock()
	peerCount := len(s.peers)
	inbound := s.inboundCount
	outbound := s.outboundCount
	s.mu.RUnlock()

	view := NetworkView{
		NetworkID: s.cfg.ChainID,
		Genesis:   hex.EncodeToString(s.genesis),
		Counts: NetworkCounts{
			Total:    peerCount,
			Inbound:  inbound,
			Outbound: outbound,
		},
		Limits: NetworkLimits{
			MaxPeers:    s.cfg.MaxPeers,
			MaxInbound:  s.cfg.MaxInbound,
			MaxOutbound: s.cfg.MaxOutbound,
			Rate:        s.ratePerPeer,
			Burst:       s.rateBurst,
			BanScore:    s.cfg.BanScore,
			GreyScore:   s.cfg.GreyScore,
		},
		Self: NetworkSelf{
			NodeID:          s.nodeID,
			ProtocolVersion: protocolVersion,
			ClientVersion:   s.cfg.ClientVersion,
		},
	}
	view.Bootnodes = append([]string{}, s.cfg.Bootnodes...)
	view.Persistent = append([]string{}, s.cfg.PersistentPeers...)
	view.Seeds = s.seedInfoSnapshot()
	return view
}

// ListenAddresses returns the configured and discovered listen addresses.
func (s *Server) ListenAddresses() []string {
	if s == nil {
		return nil
	}
	s.listenMu.RLock()
	defer s.listenMu.RUnlock()
	if len(s.listenAddrs) == 0 {
		return nil
	}
	out := make([]string, len(s.listenAddrs))
	copy(out, s.listenAddrs)
	return out
}

// NodeID exposes the derived node identifier.
func (s *Server) NodeID() string {
	if s == nil {
		return ""
	}
	return s.nodeID
}

// NetPeers returns enriched peer metadata for operator diagnostics.
func (s *Server) NetPeers() []PeerNetInfo {
	if s == nil {
		return nil
	}
	now := s.now()
	statuses := make(map[string]ReputationStatus)
	if s.reputation != nil {
		statuses = s.reputation.Snapshot(now)
	}

	storeEntries := make(map[string]PeerstoreEntry)
	if s.peerstore != nil {
		for _, entry := range s.peerstore.Snapshot() {
			id := normalizeHex(entry.NodeID)
			if id == "" {
				continue
			}
			storeEntries[id] = entry
		}
	}

	s.mu.RLock()
	peers := make([]*Peer, 0, len(s.peers))
	for _, peer := range s.peers {
		peers = append(peers, peer)
	}
	records := make(map[string]PeerRecord, len(s.records))
	for id, rec := range s.records {
		records[id] = *rec
	}
	s.mu.RUnlock()

	s.dialMu.Lock()
	pending := make(map[string]struct{}, len(s.pendingDial))
	for addr := range s.pendingDial {
		pending[strings.TrimSpace(addr)] = struct{}{}
	}
	s.dialMu.Unlock()

	results := make([]PeerNetInfo, 0, len(peers)+len(storeEntries)+len(statuses))
	seen := make(map[string]struct{}, len(peers)+len(storeEntries)+len(statuses))

	for _, peer := range peers {
		id := normalizeHex(peer.id)
		status := statuses[id]
		rec := records[id]

		info := PeerNetInfo{
			NodeID:    id,
			Direction: directionForPeer(peer),
			State:     "connected",
			Score:     status.Score,
			Address:   strings.TrimSpace(peer.remoteAddr),
			LastSeen:  rec.LastSeen,
		}
		if info.Address == "" {
			info.Address = strings.TrimSpace(peer.dialAddr)
		}
		if info.LastSeen.IsZero() {
			info.LastSeen = now
		}
		if status.Banned {
			info.BannedUntil = status.Until
		}
		if rec.Score != 0 && info.Score == 0 {
			info.Score = rec.Score
		}
		if entry, ok := storeEntries[id]; ok {
			info.Fails = entry.Fails
			if entry.Addr != "" && info.Address == "" {
				info.Address = strings.TrimSpace(entry.Addr)
			}
			if entry.LastSeen.After(info.LastSeen) {
				info.LastSeen = entry.LastSeen
			}
			if entry.BannedUntil.After(info.BannedUntil) {
				info.BannedUntil = entry.BannedUntil
			}
			delete(storeEntries, id)
		}
		results = append(results, info)
		seen[id] = struct{}{}
	}

	for id, entry := range storeEntries {
		info := PeerNetInfo{
			NodeID:   id,
			Address:  strings.TrimSpace(entry.Addr),
			Score:    int(math.Round(entry.Score)),
			LastSeen: entry.LastSeen,
			Fails:    entry.Fails,
			State:    "known",
		}
		if status, ok := statuses[id]; ok {
			if status.Score != 0 {
				info.Score = status.Score
			}
			if status.Banned && status.Until.After(info.BannedUntil) {
				info.BannedUntil = status.Until
			}
		}
		if entry.BannedUntil.After(info.BannedUntil) {
			info.BannedUntil = entry.BannedUntil
		}
		if info.BannedUntil.After(now) {
			info.State = "banned"
		}
		if _, ok := pending[info.Address]; ok && info.State != "connected" {
			info.State = "dialing"
		}
		results = append(results, info)
		seen[id] = struct{}{}
	}

	for id, status := range statuses {
		if _, ok := seen[id]; ok {
			continue
		}
		info := PeerNetInfo{NodeID: id, Score: status.Score, State: "tracked"}
		if status.Banned {
			info.State = "banned"
			info.BannedUntil = status.Until
		}
		results = append(results, info)
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].NodeID < results[j].NodeID
	})
	return results
}

// DialPeer queues a manual dial respecting configured backoff and bans.
func (s *Server) DialPeer(target string) error {
	if s == nil {
		return fmt.Errorf("%w", ErrDialTargetEmpty)
	}
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return fmt.Errorf("%w", ErrDialTargetEmpty)
	}

	now := s.now()
	addr := ""
	nodeID := ""

	if looksLikeNodeID(trimmed) {
		nodeID = normalizeHex(trimmed)
		if s.hasPeer(nodeID) {
			return nil
		}
		if s.peerstore != nil {
			if entry, ok := s.peerstore.ByNodeID(nodeID); ok {
				addr = strings.TrimSpace(entry.Addr)
				if entry.BannedUntil.After(now) {
					return fmt.Errorf("%w: banned until %s", ErrPeerBanned, entry.BannedUntil.Format(time.RFC3339))
				}
			}
		}
		if addr == "" {
			for _, seed := range s.seedSnapshot() {
				if normalizeHex(seed.NodeID) == nodeID {
					addr = strings.TrimSpace(seed.Address)
					break
				}
			}
		}
		if addr == "" {
			return fmt.Errorf("%w: %s", ErrPeerUnknown, nodeID)
		}
	} else {
		addr = trimmed
		if _, _, err := net.SplitHostPort(addr); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidAddress, err)
		}
		if s.isConnectedToAddress(addr) {
			return nil
		}
		if s.peerstore != nil {
			if entry, ok := s.peerstore.Get(addr); ok {
				nodeID = normalizeHex(entry.NodeID)
				if entry.BannedUntil.After(now) {
					return fmt.Errorf("%w: banned until %s", ErrPeerBanned, entry.BannedUntil.Format(time.RFC3339))
				}
			}
		}
	}

	if nodeID != "" {
		if s.isBanned(nodeID) {
			until := now.Add(s.cfg.PeerBanDuration)
			if s.reputation != nil {
				if banned, expiry := s.reputation.BanInfo(nodeID, now); banned {
					until = expiry
				}
			}
			return fmt.Errorf("%w: banned until %s", ErrPeerBanned, until.Format(time.RFC3339))
		}
		if s.peerstore != nil && s.peerstore.IsBanned(nodeID, now) {
			return fmt.Errorf("%w: peerstore ban active", ErrPeerBanned)
		}
	}

	addr = strings.TrimSpace(addr)
	if addr == "" {
		return fmt.Errorf("%w", ErrInvalidAddress)
	}

	if s.isConnectedToAddress(addr) {
		return nil
	}

	wait := time.Duration(0)
	if s.peerstore != nil {
		next := s.peerstore.NextDialAt(addr, now)
		if next.After(now) {
			wait = next.Sub(now)
		}
	}

	s.dialMu.Lock()
	if backoff := s.backoff[addr]; backoff > wait {
		wait = backoff
	}
	s.dialMu.Unlock()

	return s.enqueueDial(addr, wait)
}

// BanPeer applies an operator ban and disconnects the peer immediately.
func (s *Server) BanPeer(nodeID string, duration time.Duration) error {
	if s == nil {
		return fmt.Errorf("%w", ErrPeerUnknown)
	}
	normalized := normalizeHex(nodeID)
	if normalized == "" {
		return fmt.Errorf("%w", ErrPeerUnknown)
	}

	now := s.now()
	known := s.hasPeer(normalized)
	var storeEntry *PeerstoreEntry
	if s.peerstore != nil {
		if entry, ok := s.peerstore.ByNodeID(normalized); ok {
			copy := entry
			storeEntry = &copy
			known = true
		}
	}
	if !known {
		for _, seed := range s.seedSnapshot() {
			if normalizeHex(seed.NodeID) == normalized {
				known = true
				break
			}
		}
	}
	if !known {
		return fmt.Errorf("%w: %s", ErrPeerUnknown, normalized)
	}

	if duration <= 0 {
		duration = s.cfg.PeerBanDuration
	}
	until := now.Add(duration)

	persistent := s.isPersistentPeer(normalized)
	s.applyBan(normalized, persistent)
	if s.reputation != nil {
		s.reputation.SetBan(normalized, until, now)
	}
	if storeEntry != nil && s.peerstore != nil {
		if err := s.peerstore.SetBan(normalized, until); err != nil {
			s.log().Warn("Failed to record ban in peerstore",
				logging.MaskField("peer_id", normalized),
				slog.Any("error", err))
		}
	}

	s.mu.RLock()
	peer := s.peers[normalized]
	s.mu.RUnlock()
	if peer != nil {
		peer.terminate(true, fmt.Errorf("peer banned by operator"))
	}
	if storeEntry != nil && storeEntry.Addr != "" {
		s.dialMu.Lock()
		delete(s.pendingDial, strings.TrimSpace(storeEntry.Addr))
		s.dialMu.Unlock()
	}
	return nil
}

func (s *Server) enqueueDial(addr string, wait time.Duration) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return fmt.Errorf("%w", ErrInvalidAddress)
	}

	s.dialMu.Lock()
	if _, pending := s.pendingDial[addr]; pending {
		s.dialMu.Unlock()
		return nil
	}
	s.pendingDial[addr] = struct{}{}
	s.dialMu.Unlock()

	go func(delay time.Duration, target string) {
		if delay > 0 {
			timer := time.NewTimer(delay)
			<-timer.C
		}
		err := s.Connect(target)
		s.dialMu.Lock()
		delete(s.pendingDial, target)
		s.dialMu.Unlock()
		if err != nil {
			s.log().Warn("Manual dial failed",
				logging.MaskField("peer_address", target),
				slog.Any("error", err))
			s.scheduleReconnect(target)
		} else {
			s.resetBackoff(target)
		}
	}(wait, addr)

	return nil
}

func (s *Server) addListenAddress(addr string) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return
	}
	s.listenMu.Lock()
	for _, existing := range s.listenAddrs {
		if existing == addr {
			s.listenMu.Unlock()
			return
		}
	}
	s.listenAddrs = append(s.listenAddrs, addr)
	s.listenMu.Unlock()
}

func looksLikeNodeID(value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return false
	}
	if strings.ContainsAny(trimmed, "@:") {
		return false
	}
	if strings.HasPrefix(trimmed, "0x") || strings.HasPrefix(trimmed, "0X") {
		trimmed = trimmed[2:]
	}
	if trimmed == "" {
		return false
	}
	for _, ch := range trimmed {
		switch {
		case ch >= '0' && ch <= '9':
		case ch >= 'a' && ch <= 'f':
		case ch >= 'A' && ch <= 'F':
		default:
			return false
		}
	}
	return true
}

func (s *Server) handleRateLimit(peer *Peer, global bool) {
	if s.isConfiguredPersistentPeer(peer.id) {
		s.log().Warn("Ignoring generic rate-limit disconnect for configured persistent peer",
			logging.MaskField("peer_id", peer.id),
			slog.Bool("global", global))
		return
	}
	if global {
		s.log().Warn("Global rate cap exceeded",
			logging.MaskField("peer_id", peer.id))
		peer.terminate(false, fmt.Errorf("global rate cap exceeded"))
		return
	}
	if s.reputation != nil {
		status := s.reputation.MarkMisbehavior(peer.id, s.now())
		s.updatePeerRecordScore(peer.id, status.Score)
		if s.metricsCollector != nil {
			s.metricsCollector.observePeerStatus(peer.id, status)
		}
	}
	status := s.adjustScore(peer.id, -ratePenalty)
	s.log().Warn("Peer exceeded rate limit",
		logging.MaskField("peer_id", peer.id),
		slog.Int("score", status.Score))
	peer.terminate(status.Banned, fmt.Errorf("peer rate limit exceeded"))
}

func (s *Server) recordValidMessage(id string) {
	s.touchPeer(id)
	s.updatePeerMetrics(id, true)
	if s.reputation != nil {
		status := s.reputation.MarkUseful(id, s.now())
		s.updatePeerRecordScore(id, status.Score)
		if s.metricsCollector != nil {
			s.metricsCollector.observePeerStatus(id, status)
		}
	}
	if validMessageReward != 0 {
		s.adjustScore(id, validMessageReward)
	}
}

func (s *Server) observeLatency(id string, latency time.Duration) {
	if s == nil || id == "" || latency <= 0 || s.reputation == nil {
		return
	}
	status := s.reputation.ObserveLatency(id, latency, s.now())
	s.updatePeerRecordScore(id, status.Score)
	if s.metricsCollector != nil {
		s.metricsCollector.observePeerStatus(id, status)
	}
}

func (s *Server) recordGossip(direction string, msgType byte) {
	if s == nil || s.metricsCollector == nil {
		return
	}
	s.metricsCollector.recordGossip(direction, msgType)
}

func (s *Server) handleProtocolViolation(peer *Peer, err error) {
	if s.reputation != nil {
		status := s.reputation.MarkMisbehavior(peer.id, s.now())
		s.updatePeerRecordScore(peer.id, status.Score)
		if s.metricsCollector != nil {
			s.metricsCollector.observePeerStatus(peer.id, status)
		}
	}
	if s.updatePeerMetrics(peer.id, false) {
		s.log().Warn("Protocol violation: invalid message rate",
			logging.MaskField("peer_id", peer.id),
			slog.Any("error", err))
		peer.terminate(true, fmt.Errorf("invalid message rate: %w", err))
		return
	}

	status := s.adjustScore(peer.id, -malformedPenalty)
	s.log().Warn("Protocol violation",
		logging.MaskField("peer_id", peer.id),
		slog.Any("error", err),
		slog.Int("score", status.Score),
		slog.Bool("banned", status.Banned))
	peer.terminate(status.Banned, err)
}

func (s *Server) adjustScore(id string, delta int) ReputationStatus {
	if s.reputation == nil {
		return ReputationStatus{}
	}
	persistent := s.isConfiguredPersistentPeer(id)
	status := s.reputation.Adjust(id, delta, s.now(), persistent)
	s.persistBan(id, status)
	s.updatePeerGreylist(id, status.Greylisted)
	s.updatePeerRecordScore(id, status.Score)
	if s.metricsCollector != nil {
		s.metricsCollector.observePeerStatus(id, status)
	}
	return status
}

func (s *Server) updatePeerMetrics(id string, valid bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	metrics := s.metrics[id]
	now := s.now()
	if metrics == nil {
		if len(s.metrics) >= metricsSweepSize {
			// A window that has run out counts for nothing: it is reset on next
			// use anyway, so dropping it changes no decision.
			for other, m := range s.metrics {
				if now.Sub(m.windowStart) > invalidRateWindow {
					delete(s.metrics, other)
				}
			}
		}
		metrics = &peerMetrics{windowStart: now}
		s.metrics[id] = metrics
	}

	if now.Sub(metrics.windowStart) > invalidRateWindow {
		metrics.windowStart = now
		metrics.total = 0
		metrics.invalid = 0
	}

	metrics.total++
	if !valid {
		metrics.invalid++
		if metrics.total >= invalidRateSampleSize && metrics.invalid*100 >= invalidRateThresholdPerc*metrics.total {
			metrics.windowStart = now
			metrics.total = 0
			metrics.invalid = 0
			return true
		}
	}

	return false
}

func (s *Server) isBanned(id string) bool {
	if s.reputation == nil {
		return false
	}
	return s.reputation.IsBanned(id, s.now())
}

// bannedInPeerstore reports whether the peer store holds a ban on the node that
// has not run out. The store keeps bans across a restart and the reputation table
// does not, and a ban that the connection check does not read is lifted by the
// first successful connection (RecordSuccess): so a peer banned before a restart,
// or whose ban was dropped from a full reputation table, connected again and
// cleared its ban (ledger PL-EXT-84 item (b)). A configured persistent peer is
// exempt, as it is from the bans the reputation table gives: it connects, and the
// success lifts a ban that was left over.
func (s *Server) bannedInPeerstore(nodeID string, persistent bool) bool {
	if s == nil || s.peerstore == nil || persistent || s.isPersistentRemote(nodeID) {
		return false
	}
	return s.peerstore.IsBanned(nodeID, s.now())
}

func (s *Server) applyBan(id string, persistent bool) {
	if id == "" {
		return
	}
	if s.reputation == nil {
		return
	}
	status := s.reputation.Adjust(id, -s.cfg.BanScore, s.now(), persistent)
	s.persistBan(id, status)
	s.mu.Lock()
	delete(s.metrics, id)
	s.mu.Unlock()
}

// persistBan keeps a ban the reputation table has just given in the peer store as well,
// with the same expiry. The reputation table lives in memory only, so a ban for flooding or
// for invalid messages was lost when the node restarted and the peer connected again at once
// (ledger PL-EXT-153). The connection check already reads the peer store's ban (PL-EXT-84
// item (b)); this writes the ban it reads. A configured persistent peer is never banned, as
// before; a peer the store does not hold (it was dropped from a full table) cannot carry a
// ban and no record is made for it here, because a record is made only for a peer that was
// accepted; a ban that is already stored with the same or a later expiry is left as it is.
func (s *Server) persistBan(id string, status ReputationStatus) {
	if s == nil || s.peerstore == nil || id == "" || !status.Banned || status.Until.IsZero() {
		return
	}
	if s.isConfiguredPersistentPeer(id) {
		return
	}
	if entry, ok := s.peerstore.ByNodeID(id); ok && !status.Until.After(entry.BannedUntil) {
		return
	}
	if err := s.peerstore.SetBan(id, status.Until); err != nil {
		s.log().Debug("Ban not recorded in peerstore",
			logging.MaskField("peer_id", id),
			slog.Any("error", err))
	}
}

func uniqueStrings(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{})
	for _, v := range values {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	sort.Strings(out)
	return out
}

func (s *Server) isPersistentPeer(id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.persistentIDs[id]
	return ok
}

func (s *Server) rememberPersistentPeerID(id string) {
	if s == nil {
		return
	}
	normalized := normalizeHex(id)
	if normalized == "" {
		return
	}
	s.mu.Lock()
	s.persistentNodeIDs[normalized] = struct{}{}
	s.mu.Unlock()
}

func (s *Server) isConfiguredPersistentPeer(id string) bool {
	if s == nil {
		return false
	}
	normalized := normalizeHex(id)
	if normalized == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, ok := s.persistentIDs[normalized]; ok {
		return true
	}
	_, ok := s.persistentNodeIDs[normalized]
	return ok
}

// isPersistentRemote reports whether a connected peer should be trusted as a
// configured persistent peer. It deliberately checks nodeID only.
//
// A peer's advertised ListenAddrs (and, for inbound connections, the dial
// address derived from them -- see initPeer) are self-reported and unsigned:
// nothing in the handshake binds them to the connection. Matching those
// addresses against the operator's configured Bootnodes/PersistentPeers list
// used to grant any inbound connection full rate-limit exemption, eviction
// immunity, and ban immunity just by claiming to be listening at a trusted
// address -- regardless of its real nodeID. isConfiguredPersistentPeer's
// nodeID check has no such gap: nodeIDs are established either by the
// operator's config or, at runtime, by rememberPersistentPeerID after a
// connection this server itself dialed (via the address it independently
// chose to dial -- see Connect/isPersistent) was confirmed persistent. A
// peer that has never been reached that way, and isn't in the static config,
// gets no persistent trust from an inbound connection alone. Binding
// ListenAddrs into the signed handshake digest would let a genuinely
// address-configured peer be recognized on first inbound contact too, but
// that needs a handshake-version bump and is tracked separately.
func (s *Server) isPersistentRemote(nodeID string) bool {
	if s == nil {
		return false
	}
	normalized := normalizeHex(nodeID)
	if normalized == "" {
		return false
	}
	return s.isConfiguredPersistentPeer(normalized)
}

func directionForPeer(peer *Peer) string {
	if peer == nil {
		return ""
	}
	if peer.inbound {
		return "inbound"
	}
	return "outbound"
}

func summarizeHash(input []byte) string {
	if len(input) == 0 {
		return ""
	}
	if len(input) <= 8 {
		return fmt.Sprintf("%x", input)
	}
	return fmt.Sprintf("%x…%x", input[:4], input[len(input)-4:])
}

func (s *Server) log() *slog.Logger {
	if s == nil {
		return slog.Default().With(slog.String("component", "p2p_server"))
	}
	if s.logger == nil {
		s.logger = slog.Default().With(slog.String("component", "p2p_server"))
	}
	return s.logger
}

func cloneBytes(input []byte) []byte {
	if input == nil {
		return nil
	}
	cp := make([]byte, len(input))
	copy(cp, input)
	return cp
}

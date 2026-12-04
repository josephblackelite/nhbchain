package p2p

import (
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"nhbchain/observability/logging"
)

const (
	defaultConnmgrCheckInterval = 3 * time.Second

	// How often peers not seen for the peerstore's time-to-live are pruned.
	peerstorePruneInterval = time.Hour

	// How long a seed loop waits before it looks at a seed it is connected to
	// again.
	seedRecheckInterval = 5 * time.Second

	// How many outbound connections, counting dials in flight, the connection
	// manager keeps to one address group (see addrGroup) when it fills the
	// outbound slots from the peer store. The store takes the claimed listen
	// addresses of inbound peers, so one host that claims many ports could
	// otherwise be given every outbound slot (ledger PL-EXT-84 item (c),
	// PL-EXT-105). Loopback, hosts that are not IP addresses and the addresses of
	// configured persistent peers and bootnodes are exempt, as they are from the
	// inbound per-address limits.
	defaultMaxOutboundPerGroup = 2

	// And how many to one network (an IPv4 /16, an IPv6 /48; see netGroup): an
	// attacker who holds a block of addresses has many hosts, each of them one
	// address group. A node needs more than one outbound connection to a network
	// that holds many honest nodes (a cloud region), so the limit is a share of
	// the usual outbound target, not one connection as in some other nodes.
	defaultMaxOutboundPerNetwork = 8
)

type connManager struct {
	server         *Server
	seedMu         sync.RWMutex
	seeds          []seedEndpoint
	seedSet        map[string]seedEndpoint
	store          *Peerstore
	now            func() time.Time
	quit           chan struct{}
	minPeers       int
	outboundTarget int
	maxPeers       int
	checkInterval  time.Duration
	logger         *slog.Logger

	// maxOutboundPerGroup is the number of outbound connections to one address
	// group that fillOutbound will have (see defaultMaxOutboundPerGroup).
	maxOutboundPerGroup int
	// maxOutboundPerNetwork is the same for one network (see
	// defaultMaxOutboundPerNetwork).
	maxOutboundPerNetwork int

	// failures is what the manager itself remembers of the dials that failed, per
	// address: a refused address is not dialed again at every check (ledger
	// PL-OPS-01). It is memory only and bounded (see noteDialFailure).
	failMu   sync.Mutex
	failures map[string]dialFailure
}

// dialFailure is the failed dials of one address in a row, and when the next dial
// of it is due.
type dialFailure struct {
	count int
	next  time.Time
	seen  time.Time
}

const (
	// dialFailureBase is the wait after the first failed dial of an address; it
	// doubles with each further one in a row, up to dialFailureMax for an address
	// nobody named and dialFailureMaxConfigured for one in the config (a seed, a
	// bootnode, a persistent peer): the link between the two validators is one of
	// them, and it must be found again within seconds when the other validator
	// comes back. A success clears the count.
	dialFailureBase          = 3 * time.Second
	dialFailureMax           = 30 * time.Minute
	dialFailureMaxConfigured = 10 * time.Second

	// maxTrackedDialFailures bounds the table: the addresses come from the peer
	// store, which remote peers feed.
	maxTrackedDialFailures = 4096
)

// dialBackoff is the wait after the count-th failed dial in a row.
func dialBackoff(count int, configured bool) time.Duration {
	limit := dialFailureMax
	if configured {
		limit = dialFailureMaxConfigured
	}
	wait := dialFailureBase
	for i := 1; i < count; i++ {
		wait *= 2
		if wait >= limit {
			return limit
		}
	}
	if wait > limit {
		return limit
	}
	return wait
}

// dialDue reports whether a dial of addr is allowed now: it has not failed, or its
// wait after the failures in a row has run out.
func (m *connManager) dialDue(addr string) bool {
	m.failMu.Lock()
	defer m.failMu.Unlock()
	f, ok := m.failures[addr]
	return !ok || !m.now().Before(f.next)
}

// noteDialFailure records a failed dial of addr and sets when the next one is due.
func (m *connManager) noteDialFailure(addr string, configured bool) {
	now := m.now()
	m.failMu.Lock()
	defer m.failMu.Unlock()
	if m.failures == nil {
		m.failures = make(map[string]dialFailure)
	}
	f := m.failures[addr]
	f.count++
	f.next = now.Add(dialBackoff(f.count, configured))
	f.seen = now
	m.failures[addr] = f
	if len(m.failures) > maxTrackedDialFailures {
		// Drop what has not been tried for the longest.
		var oldest string
		var oldestSeen time.Time
		for key, entry := range m.failures {
			if key == addr {
				continue
			}
			if oldest == "" || entry.seen.Before(oldestSeen) {
				oldest, oldestSeen = key, entry.seen
			}
		}
		if oldest != "" {
			delete(m.failures, oldest)
		}
	}
}

// clearDialFailure forgets the failures of addr after a connection to it.
func (m *connManager) clearDialFailure(addr string) {
	m.failMu.Lock()
	delete(m.failures, addr)
	m.failMu.Unlock()
}

func newConnManager(server *Server) *connManager {
	if server == nil {
		return nil
	}
	initialSeeds := server.seedSnapshot()
	seedSet := make(map[string]seedEndpoint, len(initialSeeds))
	for _, seed := range initialSeeds {
		seedSet[seedKey(seed)] = seed
	}
	mgr := &connManager{
		server:         server,
		seeds:          append([]seedEndpoint{}, initialSeeds...),
		seedSet:        seedSet,
		store:          server.peerstore,
		now:            server.now,
		quit:           make(chan struct{}),
		minPeers:       server.cfg.MinPeers,
		outboundTarget: server.cfg.OutboundPeers,
		maxPeers:       server.cfg.MaxPeers,
		checkInterval:  defaultConnmgrCheckInterval,
		logger:         slog.Default(),

		maxOutboundPerGroup:   defaultMaxOutboundPerGroup,
		maxOutboundPerNetwork: defaultMaxOutboundPerNetwork,
	}
	if mgr.now == nil {
		mgr.now = time.Now
	}
	if mgr.minPeers <= 0 || mgr.minPeers > mgr.maxPeers {
		mgr.minPeers = mgr.maxPeers / 2
		if mgr.minPeers <= 0 {
			mgr.minPeers = 1
		}
	}
	if mgr.outboundTarget <= 0 || mgr.outboundTarget > server.cfg.MaxOutbound {
		mgr.outboundTarget = server.cfg.MaxOutbound
	}
	if mgr.checkInterval <= 0 {
		mgr.checkInterval = defaultConnmgrCheckInterval
	}
	return mgr
}

func (m *connManager) log() *slog.Logger {
	if m == nil {
		return slog.Default()
	}
	if m.logger == nil {
		m.logger = slog.Default()
	}
	return m.logger
}

func (m *connManager) seedSnapshot() []seedEndpoint {
	m.seedMu.RLock()
	defer m.seedMu.RUnlock()
	out := make([]seedEndpoint, len(m.seeds))
	copy(out, m.seeds)
	return out
}

func (m *connManager) isSeedActive(seed seedEndpoint) bool {
	m.seedMu.RLock()
	defer m.seedMu.RUnlock()
	if m.seedSet == nil {
		return false
	}
	_, ok := m.seedSet[seedKey(seed)]
	return ok
}

func (m *connManager) updateSeeds(seeds []seedEndpoint) {
	if m == nil {
		return
	}
	m.seedMu.Lock()
	oldSet := m.seedSet
	if oldSet == nil {
		oldSet = make(map[string]seedEndpoint)
	}
	newSet := make(map[string]seedEndpoint, len(seeds))
	unique := make([]seedEndpoint, 0, len(seeds))
	for _, seed := range seeds {
		key := seedKey(seed)
		if _, ok := newSet[key]; ok {
			continue
		}
		newSet[key] = seed
		unique = append(unique, seed)
	}
	m.seedSet = newSet
	m.seeds = unique
	m.seedMu.Unlock()
	for key, seed := range newSet {
		if _, exists := oldSet[key]; !exists {
			go m.runSeedLoop(seed)
		}
	}
}

func (m *connManager) start() {
	if m == nil {
		return
	}
	m.logNATStatus()
	go m.run()
	for _, seed := range m.seedSnapshot() {
		seedCopy := seed
		go m.runSeedLoop(seedCopy)
	}
}

func (m *connManager) stop() {
	select {
	case <-m.quit:
	default:
		close(m.quit)
	}
}

func (m *connManager) runSeedLoop(seed seedEndpoint) {
	for {
		if !m.isSeedActive(seed) {
			return
		}
		if !m.ensureReady(seed) {
			return
		}
		if m.server == nil {
			return
		}
		if m.seedConnected(seed) {
			if !m.wait(seedRecheckInterval) {
				return
			}
			continue
		}
		// The seed's configured node ID is passed on: whoever answers at its address must prove it
		// (PL-R5T-60).
		if err := m.server.ConnectExpecting(seed.Address, seed.NodeID); err != nil {
			// m.log().Warn("Seed dial failed",
			// 	logging.MaskField("seed_address", seed.Address),
			// 	logging.MaskField("seed_id", seed.NodeID),
			// 	slog.Any("error", err))
			m.markFailure(seed)
			continue
		}
		// Connect also returns nil when the node it reached is one this node is
		// already connected to, which leaves nothing to find connected above.
		if !m.seedConnected(seed) && !m.wait(seedRecheckInterval) {
			return
		}
	}
}

// seedConnected reports whether this node is connected to the seed, by its
// address or by its node ID. A peer that connected inbound is not necessarily
// known by the address the seed list gives for it.
func (m *connManager) seedConnected(seed seedEndpoint) bool {
	if m.server.isConnectedToAddress(seed.Address) {
		return true
	}
	return seed.NodeID != "" && m.server.hasPeer(normalizeHex(seed.NodeID))
}

func (m *connManager) run() {
	if m.server == nil {
		return
	}
	ticker := time.NewTicker(m.checkInterval)
	defer ticker.Stop()
	var lastPrune time.Time
	for {
		select {
		case <-ticker.C:
			m.enforceLimits()
			m.fillOutbound()
			if now := m.now(); m.store != nil && now.Sub(lastPrune) >= peerstorePruneInterval {
				lastPrune = now
				m.store.Prune(now)
			}
		case <-m.quit:
			return
		}
	}
}

func (m *connManager) ensureReady(seed seedEndpoint) bool {
	for {
		if m.shouldStop() {
			return false
		}
		if m.store != nil {
			entry := PeerstoreEntry{Addr: seed.Address, NodeID: seed.NodeID, Source: peerSourceConfigured}
			if err := m.store.Put(entry); err != nil {
				m.log().Error("Persist seed failed",
					logging.MaskField("seed_address", seed.Address),
					logging.MaskField("seed_id", seed.NodeID),
					slog.Any("error", err))
			}
			now := m.now()
			if m.store.IsBanned(seed.NodeID, now) {
				next := m.store.NextDialAt(seed.Address, now)
				if !m.waitUntil(next) {
					return false
				}
				continue
			}
			next := m.store.NextDialAt(seed.Address, now)
			if next.After(now) {
				if !m.waitUntil(next) {
					return false
				}
				continue
			}
		}
		return true
	}
}

func (m *connManager) markFailure(seed seedEndpoint) {
	if m.store == nil {
		return
	}
	if _, err := m.store.RecordFail(seed.NodeID, m.now()); err != nil {
		m.log().Error("Record seed failure",
			logging.MaskField("seed_id", seed.NodeID),
			slog.Any("error", err))
	}
}

func (m *connManager) waitUntil(target time.Time) bool {
	delay := time.Until(target)
	if delay <= 0 {
		return true
	}
	return m.wait(delay)
}

func (m *connManager) wait(delay time.Duration) bool {
	if delay <= 0 {
		return true
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-m.quit:
		return false
	}
}

func (m *connManager) shouldStop() bool {
	select {
	case <-m.quit:
		return true
	default:
		return false
	}
}

func (m *connManager) enforceLimits() {
	if m.server == nil {
		return
	}
	now := m.now()
	peers := m.snapshotPeers(now)
	if len(peers) <= m.maxPeers || len(peers) == 0 {
		return
	}
	excess := len(peers) - m.maxPeers
	for excess > 0 {
		idx := victimPeerIndex(peers)
		if idx < 0 || idx >= len(peers) {
			return
		}
		peer := peers[idx]
		if peer.peer == nil {
			return
		}
		m.log().Warn("Pruning peer due to connection limits",
			logging.MaskField("peer_id", peer.peer.id),
			slog.Int("score", peer.score),
			slog.String("last_seen", peer.lastSeen.Format(time.RFC3339)))
		peer.peer.terminate(false, fmt.Errorf("pruned by connection manager"))
		peers = append(peers[:idx], peers[idx+1:]...)
		excess--
	}
}

func (m *connManager) fillOutbound() {
	if m.server == nil {
		return
	}
	s := m.server
	s.mu.RLock()
	total := len(s.peers)
	outbound := s.outboundCount
	s.mu.RUnlock()
	if total >= m.maxPeers {
		return
	}
	slots := m.maxPeers - total
	neededOutbound := m.outboundTarget - outbound
	if neededOutbound < 0 {
		neededOutbound = 0
	}
	neededTotal := m.minPeers - total
	if neededTotal < 0 {
		neededTotal = 0
	}
	needed := neededOutbound
	if neededTotal > needed {
		needed = neededTotal
	}
	if needed > slots {
		needed = slots
	}
	if needed <= 0 {
		return
	}
	// The window of candidates is wider than the number of dials needed: those over
	// the caps below are skipped, and a crowd of candidates of one network that rank
	// first must not keep the others from being tried.
	candidates := m.selectDialCandidates(dialCandidateWindow(needed))
	groups := m.outboundGroupCounts()
	count := 0
	for _, entry := range candidates {
		if count >= needed {
			break
		}
		addr := strings.TrimSpace(entry.Addr)
		if addr == "" {
			continue
		}
		host := remoteHost(addr)
		exempt := s.exemptFromAddressLimits(host)
		addrKey, netKey := outboundGroupKeys(host)
		if !exempt {
			if m.maxOutboundPerGroup > 0 && groups[addrKey] >= m.maxOutboundPerGroup {
				continue
			}
			if m.maxOutboundPerNetwork > 0 && groups[netKey] >= m.maxOutboundPerNetwork {
				continue
			}
		}
		if !m.reserveDial(addr) {
			continue
		}
		if !exempt {
			groups[addrKey]++
			groups[netKey]++
		}
		count++
		go m.dialAddress(entry)
	}
}

// outboundGroupKeys are the keys under which an outbound connection to host is
// counted: its address group (see addrGroup) and its network (see netGroup). The
// two kinds of key cannot collide.
func outboundGroupKeys(host string) (addrKey, netKey string) {
	return "addr|" + addrGroup(host), "net|" + netGroup(host)
}

// netGroup is the key the per-network outbound limit counts by: an IPv4 address
// as its /16 network (an IPv4-mapped IPv6 address as the IPv4 address it stands
// for) and an IPv6 address as its /48 network, the size of a site's allocation.
// A host that is not an IP address is its own group.
func netGroup(host string) string {
	ip := net.ParseIP(host)
	if ip == nil {
		return host
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.Mask(net.CIDRMask(16, 32)).String()
	}
	return ip.Mask(net.CIDRMask(48, 128)).String()
}

// outboundGroupCounts counts, per address group, the outbound connections that
// exist and the dials that are in flight.
func (m *connManager) outboundGroupCounts() map[string]int {
	counts := make(map[string]int)
	s := m.server
	if s == nil {
		return counts
	}
	s.mu.RLock()
	for _, peer := range s.peers {
		if peer == nil || peer.inbound {
			continue
		}
		if host := remoteHost(peer.remoteAddr); !s.exemptFromAddressLimits(host) {
			addrKey, netKey := outboundGroupKeys(host)
			counts[addrKey]++
			counts[netKey]++
		}
	}
	s.mu.RUnlock()
	s.dialMu.Lock()
	for addr := range s.pendingDial {
		if host := remoteHost(addr); !s.exemptFromAddressLimits(host) {
			addrKey, netKey := outboundGroupKeys(host)
			counts[addrKey]++
			counts[netKey]++
		}
	}
	s.dialMu.Unlock()
	return counts
}

func (m *connManager) dialAddress(entry PeerstoreEntry) {
	addr := strings.TrimSpace(entry.Addr)
	if addr == "" || m.server == nil {
		return
	}
	defer m.releaseDial(addr)
	// The entry carries the node ID the peer store learned for the address (a seed or peer named in the config, a peer this
	// node reached before, an inbound peer's claimed address): whoever answers must prove it, as at a seed's dial in runSeedLoop
	// (PL-R5T-60). A reassigned address, a hijacked route or a replayed DNS record no longer gives the answerer a slot
	// (PL-EXT-161); a refused answer is counted as a failed dial below. An entry with no ID (a seed configured by address
	// only) has nothing to pin and is dialed as before.
	if err := m.server.ConnectExpecting(addr, entry.NodeID); err != nil {
		m.noteDialFailure(addr, entry.Source == peerSourceConfigured || m.server.isPersistent(addr))
		m.log().Warn("Connection manager dial failed",
			logging.MaskField("peer_address", addr),
			slog.Any("error", err))
		m.server.scheduleReconnect(addr)
		return
	}
	m.clearDialFailure(addr)
}

func (m *connManager) reserveDial(addr string) bool {
	if m.server == nil {
		return false
	}
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return false
	}
	m.server.dialMu.Lock()
	defer m.server.dialMu.Unlock()
	if _, pending := m.server.pendingDial[addr]; pending {
		return false
	}
	m.server.pendingDial[addr] = struct{}{}
	return true
}

func (m *connManager) releaseDial(addr string) {
	if m.server == nil {
		return
	}
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return
	}
	m.server.dialMu.Lock()
	delete(m.server.pendingDial, addr)
	m.server.dialMu.Unlock()
}

func (m *connManager) selectDialCandidates(limit int) []PeerstoreEntry {
	results := make([]PeerstoreEntry, 0, limit)
	if limit <= 0 {
		return results
	}

	now := m.now()
	entries := m.peerstoreEntries()
	// The order of dialing (ledger PL-EXT-105): the anchors, the last peers this
	// node reached by dialing them, then the peers the operator named, then those
	// this node has reached before, and last the addresses that only an inbound
	// peer has claimed. A peer can raise its own score by connecting again and
	// again, so the score only orders peers of the same kind.
	anchors := anchorNodeIDs(entries, dialAnchors)
	sort.Slice(entries, func(i, j int) bool {
		_, ai := anchors[entries[i].NodeID]
		_, aj := anchors[entries[j].NodeID]
		if ai != aj {
			return ai
		}
		if ai && !entries[i].LastOutbound.Equal(entries[j].LastOutbound) {
			// Both are anchors: the one reached last is dialed first.
			return entries[i].LastOutbound.After(entries[j].LastOutbound)
		}
		if ri, rj := peerSourceRank(entries[i].Source), peerSourceRank(entries[j].Source); ri != rj {
			return ri > rj
		}
		if entries[i].Score == entries[j].Score {
			return entries[i].LastSeen.After(entries[j].LastSeen)
		}
		return entries[i].Score > entries[j].Score
	})
	for _, entry := range entries {
		if len(results) >= limit {
			break
		}
		addr := strings.TrimSpace(entry.Addr)
		if addr == "" || entry.NodeID == "" {
			continue
		}
		if m.server.hasPeer(entry.NodeID) {
			continue
		}
		if m.server.isConnectedToAddress(addr) {
			continue
		}
		if m.server.isBanned(entry.NodeID) {
			continue
		}
		// An address that failed lately waits for its turn (PL-OPS-01); it is left
		// out here, so that a crowd of dead addresses does not fill the window and
		// keep the live ones from being tried.
		if !m.dialDue(addr) {
			continue
		}
		if m.store != nil {
			if m.store.IsBanned(entry.NodeID, now) {
				continue
			}
			next := m.store.NextDialAt(addr, now)
			if next.After(now) {
				continue
			}
		}
		results = append(results, entry)
	}
	if len(results) >= limit {
		return results[:limit]
	}
	for _, seed := range m.seedSnapshot() {
		if len(results) >= limit {
			break
		}
		addr := strings.TrimSpace(seed.Address)
		if addr == "" {
			continue
		}
		if m.seedConnected(seed) {
			continue
		}
		if seed.NodeID != "" && m.server.isBanned(seed.NodeID) {
			continue
		}
		if !m.dialDue(addr) {
			continue
		}
		results = append(results, PeerstoreEntry{Addr: addr, NodeID: seed.NodeID, Source: peerSourceConfigured})
	}
	if len(results) > limit {
		return results[:limit]
	}
	return results
}

// minDialCandidateWindow is the least number of candidates fillOutbound looks at in
// one round; the peer store holds at most a few thousand entries, so the look is
// cheap.
const minDialCandidateWindow = 256

// dialCandidateWindow is how many candidates fillOutbound asks for when it needs
// the given number of dials.
func dialCandidateWindow(needed int) int {
	if window := needed * 2; window > minDialCandidateWindow {
		return window
	}
	return minDialCandidateWindow
}

// dialAnchors is how many of the peers last reached by an outbound connection
// are dialed before all others after a restart.
const dialAnchors = 2

// anchorNodeIDs returns the node IDs of the n entries with the latest completed
// outbound connection. Ties go to the lower node ID, so that the choice does not
// depend on map order.
func anchorNodeIDs(entries []PeerstoreEntry, n int) map[string]struct{} {
	out := make(map[string]struct{}, n)
	if n <= 0 {
		return out
	}
	reached := make([]PeerstoreEntry, 0, len(entries))
	for _, entry := range entries {
		if !entry.LastOutbound.IsZero() && entry.NodeID != "" {
			reached = append(reached, entry)
		}
	}
	sort.Slice(reached, func(i, j int) bool {
		if reached[i].LastOutbound.Equal(reached[j].LastOutbound) {
			return reached[i].NodeID < reached[j].NodeID
		}
		return reached[i].LastOutbound.After(reached[j].LastOutbound)
	})
	for i := 0; i < len(reached) && i < n; i++ {
		out[reached[i].NodeID] = struct{}{}
	}
	return out
}

func seedKey(seed seedEndpoint) string {
	return normalizeHex(seed.NodeID) + "@" + strings.TrimSpace(seed.Address)
}

func (m *connManager) snapshotPeers(now time.Time) []connectedPeer {
	if m.server == nil {
		return nil
	}
	statuses := make(map[string]ReputationStatus)
	if m.server.reputation != nil {
		statuses = m.server.reputation.Snapshot(now)
	}
	m.server.mu.RLock()
	peers := make([]*Peer, 0, len(m.server.peers))
	for _, peer := range m.server.peers {
		peers = append(peers, peer)
	}
	records := make(map[string]PeerRecord, len(m.server.records))
	for id, rec := range m.server.records {
		records[id] = *rec
	}
	m.server.mu.RUnlock()
	result := make([]connectedPeer, 0, len(peers))
	for _, peer := range peers {
		if peer == nil {
			continue
		}
		status := statuses[peer.id]
		rec := records[peer.id]
		lastSeen := rec.LastSeen
		if lastSeen.IsZero() {
			lastSeen = now
		}
		result = append(result, connectedPeer{
			peer:     peer,
			lastSeen: lastSeen,
			score:    status.Score,
			inbound:  peer.inbound,
			persist:  peer.persistent,
			latency:  status.LatencyMS,
			useful:   status.Useful,
			badActs:  status.Misbehavior,
		})
	}
	return result
}

func victimPeerIndex(peers []connectedPeer) int {
	idx := -1
	for i := range peers {
		peer := peers[i]
		if peer.peer == nil || peer.persist {
			continue
		}
		if idx == -1 {
			idx = i
			continue
		}
		best := peers[idx]
		if shouldReplaceVictim(peer, best) {
			idx = i
		}
	}
	return idx
}

func shouldReplaceVictim(candidate, current connectedPeer) bool {
	if candidate.badActs != current.badActs {
		return candidate.badActs > current.badActs
	}
	if candidate.score != current.score {
		return candidate.score < current.score
	}
	if candidate.useful != current.useful {
		return candidate.useful < current.useful
	}
	if candidate.latency != current.latency {
		return candidate.latency > current.latency
	}
	if candidate.lastSeen.Before(current.lastSeen) {
		return true
	}
	if candidate.lastSeen.Equal(current.lastSeen) && candidate.inbound && !current.inbound {
		return true
	}
	return false
}

func (m *connManager) peerstoreEntries() []PeerstoreEntry {
	if m.store == nil {
		return nil
	}
	return m.store.Snapshot()
}

func (m *connManager) logNATStatus() {
	if m.server == nil {
		return
	}
	listen := strings.TrimSpace(m.server.cfg.ListenAddress)
	if listen == "" {
		m.log().Info("NAT status unknown: listen address not configured")
		return
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		m.log().Warn("NAT status unknown: failed to parse listen address",
			slog.String("listen", listen),
			slog.Any("error", err))
		return
	}
	host = strings.TrimSpace(host)
	if host == "" {
		m.log().Info("Listening on all interfaces; assuming private network",
			slog.String("port", port))
		m.logUPnPStub(port)
		return
	}
	ip := net.ParseIP(host)
	if ip == nil {
		m.log().Info("NAT status unknown: listen host not an IP",
			slog.String("host", host))
		return
	}
	if ip.IsUnspecified() || ip.IsLoopback() || ip.IsPrivate() {
		m.log().Info("Detected private or unspecified listen address",
			slog.String("listen", listen))
		m.logUPnPStub(port)
		return
	}
	m.log().Info("Detected public listen address", slog.String("listen", listen))
}

func (m *connManager) logUPnPStub(port string) {
	if port == "" {
		port = "26656"
	}
	m.log().Info("=====================================================================================")
	m.log().Info("============================= PUBLIC NODE SETUP REQUIRED ============================")
	m.log().Info("UPnP auto-mapping is NOT supported.")
	m.log().Info("To participate in consensus and earn UptimeWeightBps rewards, you MUST manually")
	m.log().Info(fmt.Sprintf("port-forward your router's external IP to this node's internal IP on port %s.", port))
	m.log().Info("Please ensure TCP traffic is allowed through your firewall to remain reachable.")
	m.log().Info("Failure to be reachable from the outside will drastically lower expected POTSO rewards.")
	m.log().Info("=====================================================================================")
}

type connectedPeer struct {
	peer     *Peer
	lastSeen time.Time
	score    int
	inbound  bool
	persist  bool
	latency  float64
	useful   uint64
	badActs  uint64
}

func (s *Server) startDialers() {
	seen := make(map[string]struct{})
	addresses := append([]string{}, s.cfg.Bootnodes...)
	addresses = append(addresses, s.cfg.PersistentPeers...)
	for _, addr := range addresses {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			continue
		}
		if _, ok := seen[addr]; ok {
			continue
		}
		seen[addr] = struct{}{}
		go func(target string) {
			if err := s.Connect(target); err != nil {
				slog.Default().Warn("Bootstrap dial failed",
					logging.MaskField("peer_address", target),
					slog.Any("error", err))
				s.scheduleReconnect(target)
			}
		}(addr)
	}
}

func (s *Server) scheduleReconnect(addr string) {
	if addr == "" {
		return
	}
	if s.isConnectedToAddress(addr) {
		return
	}
	s.dialMu.Lock()
	if _, pending := s.pendingDial[addr]; pending {
		s.dialMu.Unlock()
		return
	}
	delay := s.backoff[addr]
	base := s.cfg.DialBackoff
	if base <= 0 {
		base = time.Second
	}
	limit := s.cfg.MaxDialBackoff
	if limit <= 0 {
		limit = maxDialBackoff
	}
	if delay == 0 {
		delay = base
	} else {
		delay *= 2
		if delay > limit {
			delay = limit
		}
	}
	s.pendingDial[addr] = struct{}{}
	s.backoff[addr] = delay
	s.dialMu.Unlock()

	go func(wait time.Duration) {
		timer := time.NewTimer(wait)
		<-timer.C
		s.dialMu.Lock()
		delete(s.pendingDial, addr)
		s.dialMu.Unlock()
		if err := s.Connect(addr); err != nil {
			slog.Default().Warn("Reconnect failed",
				logging.MaskField("peer_address", addr),
				slog.Any("error", err))
			s.scheduleReconnect(addr)
		} else {
			s.resetBackoff(addr)
		}
	}(delay)
}

func (s *Server) resetBackoff(addr string) {
	s.dialMu.Lock()
	s.backoff[addr] = 0
	s.dialMu.Unlock()
}

func (s *Server) isPersistent(addr string) bool {
	s.dialMu.Lock()
	defer s.dialMu.Unlock()
	_, ok := s.persistent[strings.TrimSpace(addr)]
	return ok
}

func (s *Server) isConnectedToAddress(addr string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.byAddr[strings.TrimSpace(addr)]
	return ok
}

func (s *Server) hasPeer(id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.peers[strings.TrimSpace(id)]
	return ok
}

func (s *Server) markDialFailure(addr string) {
	if s.peerstore == nil {
		return
	}
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return
	}
	rec, ok := s.peerstore.Get(addr)
	if !ok || rec.NodeID == "" {
		return
	}
	if _, err := s.peerstore.RecordFail(rec.NodeID, s.now()); err != nil {
		slog.Default().Error("Record dial failure",
			logging.MaskField("peer_id", rec.NodeID),
			slog.Any("error", err))
	}
}

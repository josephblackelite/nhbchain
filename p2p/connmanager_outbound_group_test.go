package p2p

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"
)

// The connection manager fills the outbound slots from the peer store, and the
// store takes the claimed listen addresses of inbound peers: one host that claims
// many ports could be given every outbound slot (ledger PL-EXT-84 item (c)). These
// tests are about the cap per address group.

type dialLog struct {
	mu    sync.Mutex
	addrs []string
}

func (d *dialLog) add(addr string) {
	d.mu.Lock()
	d.addrs = append(d.addrs, addr)
	d.mu.Unlock()
}

func (d *dialLog) total() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.addrs)
}

// perGroup counts the dials by address group.
func (d *dialLog) perGroup() map[string]int {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]int)
	for _, addr := range d.addrs {
		out[addrGroup(remoteHost(addr))]++
	}
	return out
}

// outboundFixture is a server whose dials block until the test ends, a peer store
// holding the given addresses and a connection manager that has not been started.
func outboundFixture(t *testing.T, seed byte, addrs []string) (*Server, *connManager, *dialLog) {
	t.Helper()
	cfg := baseConfig(bytes.Repeat([]byte{seed}, 32))
	cfg.MaxPeers = 64
	cfg.MaxInbound = 32
	cfg.MaxOutbound = 30
	cfg.OutboundPeers = 30
	cfg.MinPeers = 30
	server := NewServer(noopHandler{}, mustKey(t), cfg)
	store := newTestPeerstore(t)
	server.SetPeerstore(store)
	// The earlier an address is in the list, the more recently it was seen, so the
	// manager offers it first.
	seen := time.Now()
	for i, addr := range addrs {
		entry := PeerstoreEntry{Addr: addr, NodeID: fmt.Sprintf("0x%064x", i+1), LastSeen: seen.Add(-time.Duration(i) * time.Second)}
		if err := store.Put(entry); err != nil {
			t.Fatalf("put %s: %v", addr, err)
		}
	}
	log := &dialLog{}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	server.dialFn = func(ctx context.Context, addr string) (net.Conn, error) {
		log.add(addr)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil, errors.New("dial blocked")
	}
	return server, newConnManager(server), log
}

// fillSeveralTimes runs the manager's outbound fill as its timer would, waiting
// between rounds for the dials it started to be made.
func fillSeveralTimes(t *testing.T, m *connManager, log *dialLog, rounds int) {
	t.Helper()
	for i := 0; i < rounds; i++ {
		m.fillOutbound()
		// Dials are made by goroutines. Wait a moment for any that were started.
		time.Sleep(60 * time.Millisecond)
	}
}

func hostAddrs(host string, firstPort, n int) []string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, fmt.Sprintf("%s:%d", host, firstPort+i))
	}
	return out
}

func TestOutboundFillKeepsToTwoDialsPerAddressGroup(t *testing.T) {
	var addrs []string
	addrs = append(addrs, hostAddrs("203.0.113.9", 6001, 10)...)
	addrs = append(addrs, "198.51.100.1:6001", "198.51.100.2:6001", "198.51.100.3:6001")
	_, m, log := outboundFixture(t, 0xC1, addrs)

	fillSeveralTimes(t, m, log, 4)

	groups := log.perGroup()
	if got := groups["203.0.113.9"]; got != 2 {
		t.Fatalf("a host that claims ten ports was dialed %d times, expected 2", got)
	}
	for _, host := range []string{"198.51.100.1", "198.51.100.2", "198.51.100.3"} {
		if got := groups[host]; got != 1 {
			t.Fatalf("the single address of %s was dialed %d times, expected 1", host, got)
		}
	}
	if got := log.total(); got != 5 {
		t.Fatalf("%d dials in all, expected 5", got)
	}
}

func TestOutboundFillGroupsAnIPv6HostByItsPrefix(t *testing.T) {
	addrs := []string{
		"[2001:db8:0:1::1]:6001", "[2001:db8:0:1::2]:6001", "[2001:db8:0:1::3]:6001",
		"[2001:db8:0:1::4]:6001", "[2001:db8:0:1::5]:6001",
		"[2001:db8:0:2::1]:6001",
	}
	_, m, log := outboundFixture(t, 0xC2, addrs)

	fillSeveralTimes(t, m, log, 3)

	groups := log.perGroup()
	if got := groups[addrGroup("2001:db8:0:1::1")]; got != 2 {
		t.Fatalf("five addresses of one /64 were dialed %d times, expected 2", got)
	}
	if got := groups[addrGroup("2001:db8:0:2::1")]; got != 1 {
		t.Fatalf("the address of another /64 was dialed %d times, expected 1", got)
	}
}

func TestOutboundFillDoesNotLimitLoopbackOrConfiguredHosts(t *testing.T) {
	var addrs []string
	addrs = append(addrs, hostAddrs("127.0.0.1", 7001, 5)...)
	addrs = append(addrs, hostAddrs("203.0.113.77", 6001, 5)...)
	server, m, log := outboundFixture(t, 0xC3, addrs)
	server.trustedHosts["203.0.113.77"] = struct{}{}

	// One round: exempt dials are not counted by the next round, so a cap that
	// wrongly applied to them would show only within the round.
	fillSeveralTimes(t, m, log, 1)

	groups := log.perGroup()
	if got := groups["127.0.0.1"]; got != 5 {
		t.Fatalf("loopback was dialed %d times, expected 5 (exempt)", got)
	}
	if got := groups["203.0.113.77"]; got != 5 {
		t.Fatalf("the host of a configured peer was dialed %d times, expected 5 (exempt)", got)
	}
}

func TestOutboundFillCountsEstablishedOutboundConnectionsButNotInboundOnes(t *testing.T) {
	var addrs []string
	addrs = append(addrs, hostAddrs("203.0.113.9", 6001, 5)...)
	addrs = append(addrs, hostAddrs("198.51.100.4", 6001, 5)...)
	server, m, log := outboundFixture(t, 0xC4, addrs)

	// One outbound connection to the first host exists already, so one more dial
	// to it is all that is allowed. An inbound connection from the second host
	// is not an outbound connection and does not count.
	if _, err := registerAt(t, server, "existing-outbound", tcpAddr("203.0.113.9", 6100), false, false); err != nil {
		t.Fatalf("register outbound: %v", err)
	}
	if _, err := registerAt(t, server, "existing-inbound", tcpAddr("198.51.100.4", 41000), true, false); err != nil {
		t.Fatalf("register inbound: %v", err)
	}

	fillSeveralTimes(t, m, log, 3)

	groups := log.perGroup()
	if got := groups["203.0.113.9"]; got != 1 {
		t.Fatalf("with one outbound connection to a host, %d more dials were made, expected 1", got)
	}
	if got := groups["198.51.100.4"]; got != 2 {
		t.Fatalf("an inbound connection counted against the cap: %d dials, expected 2", got)
	}
}

func TestOutboundFillCountsDialsInFlight(t *testing.T) {
	addrs := hostAddrs("203.0.113.9", 6001, 6)
	server, m, log := outboundFixture(t, 0xC5, addrs)

	server.dialMu.Lock()
	server.pendingDial["203.0.113.9:5999"] = struct{}{}
	server.dialMu.Unlock()

	fillSeveralTimes(t, m, log, 3)

	if got := log.perGroup()["203.0.113.9"]; got != 1 {
		t.Fatalf("with one dial in flight to a host, %d more were started, expected 1", got)
	}
}

func TestOutboundFillWithoutACapDialsEveryCandidate(t *testing.T) {
	addrs := hostAddrs("203.0.113.9", 6001, 6)
	_, m, log := outboundFixture(t, 0xC6, addrs)
	m.maxOutboundPerGroup = 0

	fillSeveralTimes(t, m, log, 2)

	if got := log.perGroup()["203.0.113.9"]; got != 6 {
		t.Fatalf("with no cap %d of 6 candidates were dialed", got)
	}
}

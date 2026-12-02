package p2p

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"
)

// The connection manager dialed an address that refused it at every check, about
// twice a second for as long as the peer store held it (ledger PL-OPS-01: the
// primary validator logged some 7,800 failed dials an hour). The manager now
// remembers failed dials itself, whatever the source of the address.

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// failingDialFixture is a server whose dials fail at once, a peer store holding
// the given addresses (the earlier in the list, the more recently seen) and a
// connection manager that has not been started and runs on a clock the test sets.
func failingDialFixture(t *testing.T, seed byte, addrs []string, seeds []string) (*Server, *connManager, *dialLog, *fakeClock) {
	t.Helper()
	cfg := baseConfig(bytes.Repeat([]byte{seed}, 32))
	cfg.MaxPeers = 64
	cfg.MaxInbound = 32
	cfg.MaxOutbound = 30
	cfg.OutboundPeers = 30
	cfg.MinPeers = 30
	cfg.Seeds = seeds
	server := NewServer(noopHandler{}, mustKey(t), cfg)
	store := newTestPeerstore(t)
	server.SetPeerstore(store)
	seen := time.Now()
	for i, addr := range addrs {
		entry := PeerstoreEntry{Addr: addr, NodeID: fmt.Sprintf("0x%064x", i+1), LastSeen: seen.Add(-time.Duration(i) * time.Second)}
		if err := store.Put(entry); err != nil {
			t.Fatalf("put %s: %v", addr, err)
		}
	}
	log := &dialLog{}
	server.dialFn = func(ctx context.Context, addr string) (net.Conn, error) {
		log.add(addr)
		return nil, errors.New("connection refused")
	}
	clock := &fakeClock{now: time.Now()}
	m := newConnManager(server)
	m.now = clock.Now
	return server, m, log, clock
}

func settle() { time.Sleep(80 * time.Millisecond) }

func TestDialBackoffDoublesToItsLimit(t *testing.T) {
	cases := []struct {
		count      int
		configured bool
		want       time.Duration
	}{
		{1, false, 3 * time.Second},
		{2, false, 6 * time.Second},
		{3, false, 12 * time.Second},
		{10, false, 1536 * time.Second},
		{11, false, dialFailureMax},
		{1000, false, dialFailureMax},
		{1, true, 3 * time.Second},
		{2, true, 6 * time.Second},
		{3, true, dialFailureMaxConfigured},
		{4, true, dialFailureMaxConfigured},
		{1000, true, dialFailureMaxConfigured},
	}
	for _, tc := range cases {
		if got := dialBackoff(tc.count, tc.configured); got != tc.want {
			t.Errorf("dialBackoff(%d, configured=%v) = %v, want %v", tc.count, tc.configured, got, tc.want)
		}
	}
}

func TestARefusedAddressIsNotDialedAtEveryCheck(t *testing.T) {
	const addr = "203.0.113.9:6001"
	_, m, log, clock := failingDialFixture(t, 0xF1, []string{addr}, nil)

	m.fillOutbound()
	waitUntil(t, 2*time.Second, "the first dial and its failure", func() bool { return log.total() == 1 && !m.dialDue(addr) })

	// Many checks in the same second: no more dials.
	for i := 0; i < 20; i++ {
		m.fillOutbound()
	}
	settle()
	if got := log.total(); got != 1 {
		t.Fatalf("%d dials after twenty checks in the same second, expected 1", got)
	}

	// The first wait is 3 seconds.
	clock.Advance(2 * time.Second)
	m.fillOutbound()
	settle()
	if got := log.total(); got != 1 {
		t.Fatalf("a dial %d after 2 seconds, the wait is 3", got)
	}
	clock.Advance(1100 * time.Millisecond)
	m.fillOutbound()
	waitUntil(t, 2*time.Second, "the second dial", func() bool { return log.total() == 2 })

	// The second wait is 6 seconds.
	waitUntil(t, 2*time.Second, "the second failure to be noted", func() bool { return !m.dialDue(addr) })
	clock.Advance(5 * time.Second)
	m.fillOutbound()
	settle()
	if got := log.total(); got != 2 {
		t.Fatalf("a third dial after 5 seconds, the wait is 6: %d dials", got)
	}
	clock.Advance(1100 * time.Millisecond)
	m.fillOutbound()
	waitUntil(t, 2*time.Second, "the third dial", func() bool { return log.total() == 3 })
}

func TestConfiguredAddressesAreRetriedAtLeastEveryTenSeconds(t *testing.T) {
	_, m, _, clock := failingDialFixture(t, 0xF2, nil, nil)
	const configured, ordinary = "198.51.100.1:6001", "198.51.100.2:6001"
	for i := 0; i < 12; i++ {
		m.noteDialFailure(configured, true)
		m.noteDialFailure(ordinary, false)
	}

	clock.Advance(9 * time.Second)
	if m.dialDue(configured) {
		t.Fatalf("a configured address is due before its wait of ten seconds")
	}
	clock.Advance(2 * time.Second)
	if !m.dialDue(configured) {
		t.Fatalf("a configured address is not due after ten seconds")
	}
	if m.dialDue(ordinary) {
		t.Fatalf("an ordinary address that failed 12 times is due after eleven seconds, its wait is 30 minutes")
	}
	clock.Advance(31 * time.Minute)
	if !m.dialDue(ordinary) {
		t.Fatalf("an ordinary address is not due after 30 minutes")
	}
}

func TestADialDoneForAConfiguredPeerOrSeedKeepsTheShortLimit(t *testing.T) {
	t.Run("a persistent peer", func(t *testing.T) {
		server, m, _, clock := failingDialFixture(t, 0xF3, nil, nil)
		const addr = "198.51.100.3:6001"
		server.dialMu.Lock()
		server.persistent[addr] = struct{}{}
		server.dialMu.Unlock()
		for i := 0; i < 12; i++ {
			if !m.reserveDial(addr) {
				t.Fatalf("could not reserve %s", addr)
			}
			m.dialAddress(PeerstoreEntry{Addr: addr, NodeID: "0xaa"})
			clock.Advance(2 * time.Hour)
		}
		m.reserveDial(addr)
		m.dialAddress(PeerstoreEntry{Addr: addr, NodeID: "0xaa"})
		clock.Advance(11 * time.Second)
		if !m.dialDue(addr) {
			t.Fatalf("a persistent peer is not due ten seconds after its failure")
		}
	})
	t.Run("an entry from the config", func(t *testing.T) {
		_, m, _, clock := failingDialFixture(t, 0xF4, nil, nil)
		const addr = "198.51.100.4:6001"
		for i := 0; i < 12; i++ {
			m.reserveDial(addr)
			m.dialAddress(PeerstoreEntry{Addr: addr, NodeID: "0xbb", Source: peerSourceConfigured})
			clock.Advance(2 * time.Hour)
		}
		m.reserveDial(addr)
		m.dialAddress(PeerstoreEntry{Addr: addr, NodeID: "0xbb", Source: peerSourceConfigured})
		clock.Advance(11 * time.Second)
		if !m.dialDue(addr) {
			t.Fatalf("a configured entry is not due ten seconds after its failure")
		}
	})
	t.Run("an ordinary entry has the long limit", func(t *testing.T) {
		_, m, _, clock := failingDialFixture(t, 0xF5, nil, nil)
		const addr = "198.51.100.5:6001"
		for i := 0; i < 12; i++ {
			m.reserveDial(addr)
			m.dialAddress(PeerstoreEntry{Addr: addr, NodeID: "0xcc", Source: peerSourceClaimed})
			clock.Advance(2 * time.Hour)
		}
		m.reserveDial(addr)
		m.dialAddress(PeerstoreEntry{Addr: addr, NodeID: "0xcc", Source: peerSourceClaimed})
		clock.Advance(11 * time.Second)
		if m.dialDue(addr) {
			t.Fatalf("an ordinary entry that failed 13 times is due eleven seconds after its failure")
		}
	})
}

func TestASeedThatKeepsFailingIsRetriedAtLeastEveryTenSeconds(t *testing.T) {
	const seedAddr = "198.51.100.8:6001"
	seedID := "0x" + string(bytes.Repeat([]byte{'8'}, 64))
	_, m, log, clock := failingDialFixture(t, 0xF6, nil, []string{seedID + "@" + seedAddr})

	for round := 1; round <= 12; round++ {
		m.fillOutbound()
		waitUntil(t, 2*time.Second, fmt.Sprintf("dial %d of the seed", round), func() bool { return log.total() == round && !m.dialDue(seedAddr) })
		// At the next check, in the same second, the seed is not dialed again.
		for i := 0; i < 5; i++ {
			m.fillOutbound()
		}
		settle()
		if got := log.total(); got != round {
			t.Fatalf("round %d: the seed was dialed again at once: %d dials", round, got)
		}
		clock.Advance(11 * time.Second)
	}
	m.fillOutbound()
	waitUntil(t, 2*time.Second, "the thirteenth dial of the seed eleven seconds after the twelfth", func() bool { return log.total() == 13 })
}

func TestACrowdOfDeadAddressesDoesNotKeepLiveOnesFromBeingTried(t *testing.T) {
	// Three hundred dead addresses (all in different networks, so that no cap
	// applies) rank first; three live ones rank last, beyond the window.
	var addrs []string
	for i := 0; i < 300; i++ {
		addrs = append(addrs, fmt.Sprintf("10.%d.%d.1:6001", i/250, i%250))
	}
	live := []string{"192.0.2.1:6001", "192.0.2.2:6001", "192.0.2.3:6001"}
	addrs = append(addrs, live...)
	_, m, log, _ := failingDialFixture(t, 0xF7, addrs, nil)
	for _, dead := range addrs[:300] {
		m.noteDialFailure(dead, false)
	}

	m.fillOutbound()
	waitUntil(t, 2*time.Second, "the live addresses to be dialed", func() bool { return log.total() >= 3 })
	settle()
	if got := log.total(); got != 3 {
		t.Fatalf("%d dials, expected exactly the three live addresses", got)
	}
	got := log.perGroup()
	for _, l := range live {
		if got[addrGroup(remoteHost(l))] != 1 {
			t.Fatalf("live address %s was not dialed once: %v", l, got)
		}
	}
}

func TestASuccessfulConnectionClearsTheFailures(t *testing.T) {
	const addr = "203.0.113.9:6001"
	server, m, _, _ := failingDialFixture(t, 0xF8, nil, nil)
	for i := 0; i < 3; i++ {
		m.noteDialFailure(addr, false)
	}
	if m.dialDue(addr) {
		t.Fatalf("the failures were not noted")
	}

	// A peer this node dialed at the address is connected, so Connect succeeds.
	left, right := net.Pipe()
	t.Cleanup(func() {
		left.Close()
		right.Close()
	})
	conn := addrConn{Conn: left, remote: tcpAddr("203.0.113.9", 6001)}
	peer := newPeer("0xdd", "test/1.0", conn, bufio.NewReader(conn), server, false, false, addr)
	if err := server.registerPeer(peer); err != nil {
		t.Fatalf("register: %v", err)
	}
	m.reserveDial(addr)
	m.dialAddress(PeerstoreEntry{Addr: addr, NodeID: "0xdd"})
	if !m.dialDue(addr) {
		t.Fatalf("a connection to the address did not clear its failures")
	}
}

func TestTheTableOfFailedDialsIsBounded(t *testing.T) {
	_, m, _, clock := failingDialFixture(t, 0xF9, nil, nil)
	const total = maxTrackedDialFailures + 500
	for i := 0; i < total; i++ {
		// Each failure is a moment later than the one before, so that "the oldest"
		// is well defined.
		clock.Advance(time.Millisecond)
		m.noteDialFailure(fmt.Sprintf("192.0.2.%d:%d", i%250, 10000+i), false)
	}
	key := func(i int) string { return fmt.Sprintf("192.0.2.%d:%d", i%250, 10000+i) }
	m.failMu.Lock()
	n := len(m.failures)
	_, newestKept := m.failures[key(total-1)]
	_, nextToNewestKept := m.failures[key(total-2)]
	_, oldestKept := m.failures[key(0)]
	m.failMu.Unlock()
	if n > maxTrackedDialFailures {
		t.Fatalf("%d failed addresses are tracked, the bound is %d", n, maxTrackedDialFailures)
	}
	if !newestKept || !nextToNewestKept {
		t.Fatalf("a recent failure was dropped (newest kept: %v, the one before it: %v)", newestKept, nextToNewestKept)
	}
	if oldestKept {
		t.Fatalf("the oldest failure was kept while the table is over its bound")
	}
}

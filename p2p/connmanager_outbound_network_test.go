package p2p

import (
	"fmt"
	"testing"
)

// The cap per address group stops one host that claims many ports. A block of
// addresses has many hosts, each its own address group, so the manager also keeps
// the outbound connections to one network (an IPv4 /16, an IPv6 /48) within a
// share of the slots (ledger PL-EXT-105).

func singleAddrHosts(prefix string, from, to int) []string {
	out := make([]string, 0, to-from+1)
	for i := from; i <= to; i++ {
		out = append(out, fmt.Sprintf("%s.%d:6001", prefix, i))
	}
	return out
}

// dialsInNetwork counts the dials to hosts whose netGroup is the one of probe.
func dialsInNetwork(log *dialLog, probe string) int {
	want := netGroup(probe)
	log.mu.Lock()
	defer log.mu.Unlock()
	n := 0
	for _, addr := range log.addrs {
		if netGroup(remoteHost(addr)) == want {
			n++
		}
	}
	return n
}

func TestNetGroupKeys(t *testing.T) {
	cases := []struct {
		host string
		want string
	}{
		{"203.0.113.9", "203.0.0.0"},
		{"203.0.200.1", "203.0.0.0"},
		{"203.1.113.9", "203.1.0.0"},
		{"::ffff:203.0.113.9", "203.0.0.0"},
		{"2001:db8:1:5::7", "2001:db8:1::"},
		{"2001:db8:1:ffff::1", "2001:db8:1::"},
		{"2001:db8:2:5::7", "2001:db8:2::"},
		{"validator.example.net", "validator.example.net"},
	}
	for _, tc := range cases {
		if got := netGroup(tc.host); got != tc.want {
			t.Errorf("netGroup(%q) = %q, want %q", tc.host, got, tc.want)
		}
	}
	// A host whose address is its own network's first address has the same group
	// string as its network: the two keys must still differ, or the connection would
	// be counted twice under one key.
	for _, host := range []string{"203.0.113.9", "203.0.0.0", "2001:db8:1::"} {
		addrKey, netKey := outboundGroupKeys(host)
		if addrKey == netKey {
			t.Fatalf("the address key and the network key of %s must not be the same key: %q", host, addrKey)
		}
	}
}

func TestOutboundFillKeepsToEightDialsPerNetwork(t *testing.T) {
	// Twenty single-address hosts of one /16, and three of another.
	addrs := singleAddrHosts("203.0.113", 1, 20)
	addrs = append(addrs, singleAddrHosts("198.51.100", 1, 3)...)
	_, m, log := outboundFixture(t, 0xC7, addrs)

	fillSeveralTimes(t, m, log, 3)

	if got := dialsInNetwork(log, "203.0.113.1"); got != defaultMaxOutboundPerNetwork {
		t.Fatalf("twenty hosts of one /16 were dialed %d times, expected %d", got, defaultMaxOutboundPerNetwork)
	}
	if got := dialsInNetwork(log, "198.51.100.1"); got != 3 {
		t.Fatalf("three hosts of another /16 were dialed %d times, expected 3", got)
	}
}

func TestOutboundFillKeepsToEightDialsPerIPv6Site(t *testing.T) {
	// Twelve /64s of one /48, one /64 of another /48.
	var addrs []string
	for i := 1; i <= 12; i++ {
		addrs = append(addrs, fmt.Sprintf("[2001:db8:1:%d::1]:6001", i))
	}
	addrs = append(addrs, "[2001:db8:2:1::1]:6001")
	_, m, log := outboundFixture(t, 0xC8, addrs)

	fillSeveralTimes(t, m, log, 3)

	if got := dialsInNetwork(log, "2001:db8:1::1"); got != defaultMaxOutboundPerNetwork {
		t.Fatalf("twelve /64s of one /48 were dialed %d times, expected %d", got, defaultMaxOutboundPerNetwork)
	}
	if got := dialsInNetwork(log, "2001:db8:2::1"); got != 1 {
		t.Fatalf("the /64 of another /48 was dialed %d times, expected 1", got)
	}
}

func TestOutboundFillDoesNotLimitConfiguredHostsPerNetwork(t *testing.T) {
	addrs := singleAddrHosts("203.0.113", 1, 12)
	server, m, log := outboundFixture(t, 0xC9, addrs)
	for i := 1; i <= 12; i++ {
		server.trustedHosts[fmt.Sprintf("203.0.113.%d", i)] = struct{}{}
	}

	fillSeveralTimes(t, m, log, 1)

	if got := dialsInNetwork(log, "203.0.113.1"); got != 12 {
		t.Fatalf("twelve configured hosts of one /16 were dialed %d times, expected 12 (exempt)", got)
	}
}

// A configured host is exempt from the caps also when the ordinary hosts of its
// network have already used them up.
func TestOutboundFillStillDialsAConfiguredHostWhenItsNetworkIsFull(t *testing.T) {
	// Twelve ordinary hosts of one /16 come first; the configured host of the same
	// /16 is the last candidate, and so is offered after the cap is reached.
	addrs := singleAddrHosts("203.0.113", 1, 12)
	const configured = "203.0.113.250:6001"
	addrs = append(addrs, configured)
	server, m, log := outboundFixture(t, 0xCC, addrs)
	server.trustedHosts["203.0.113.250"] = struct{}{}

	fillSeveralTimes(t, m, log, 1)

	if got := dialsInNetwork(log, "203.0.113.1"); got != defaultMaxOutboundPerNetwork+1 {
		t.Fatalf("%d dials in the network, expected %d (the cap for ordinary hosts and the configured host)", got, defaultMaxOutboundPerNetwork+1)
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	for _, addr := range log.addrs {
		if addr == configured {
			return
		}
	}
	t.Fatalf("the configured host was not dialed although its network was full of ordinary hosts")
}

func TestOutboundFillCountsConnectionsAndDialsPerNetwork(t *testing.T) {
	addrs := singleAddrHosts("203.0.113", 1, 12)
	server, m, log := outboundFixture(t, 0xCA, addrs)

	// Three outbound connections to hosts of the network exist already, so five
	// more dials are allowed. Two inbound connections from it do not count.
	for i, host := range []string{"203.0.150.1", "203.0.151.1", "203.0.152.1"} {
		if _, err := registerAt(t, server, fmt.Sprintf("existing-outbound-%d", i), tcpAddr(host, 6100), false, false); err != nil {
			t.Fatalf("register outbound: %v", err)
		}
	}
	for i, host := range []string{"203.0.160.1", "203.0.161.1"} {
		if _, err := registerAt(t, server, fmt.Sprintf("existing-inbound-%d", i), tcpAddr(host, 41000), true, false); err != nil {
			t.Fatalf("register inbound: %v", err)
		}
	}

	fillSeveralTimes(t, m, log, 3)

	if got := dialsInNetwork(log, "203.0.113.1"); got != defaultMaxOutboundPerNetwork-3 {
		t.Fatalf("with three outbound connections to the network, %d more dials were made, expected %d", got, defaultMaxOutboundPerNetwork-3)
	}
}

// Candidates over the cap are skipped, so a crowd of one network that ranks first
// must not keep the candidates that rank after it from being tried.
func TestOutboundFillIsNotStarvedByACrowdOfOneNetwork(t *testing.T) {
	// Seventy hosts of one /16 rank first; three hosts of another /16 rank last,
	// beyond twice the number of dials this node needs (30).
	addrs := singleAddrHosts("203.0.113", 1, 70)
	addrs = append(addrs, singleAddrHosts("198.51.100", 1, 3)...)
	_, m, log := outboundFixture(t, 0xCD, addrs)

	fillSeveralTimes(t, m, log, 2)

	if got := dialsInNetwork(log, "203.0.113.1"); got != defaultMaxOutboundPerNetwork {
		t.Fatalf("the crowd was dialed %d times, expected %d", got, defaultMaxOutboundPerNetwork)
	}
	if got := dialsInNetwork(log, "198.51.100.1"); got != 3 {
		t.Fatalf("the three hosts that rank after the crowd were dialed %d times, expected 3", got)
	}
}

func TestDialCandidateWindow(t *testing.T) {
	cases := []struct{ needed, want int }{
		{1, minDialCandidateWindow},
		{30, minDialCandidateWindow},
		{128, minDialCandidateWindow},
		{129, 258},
		{1000, 2000},
	}
	for _, tc := range cases {
		if got := dialCandidateWindow(tc.needed); got != tc.want {
			t.Errorf("dialCandidateWindow(%d) = %d, want %d", tc.needed, got, tc.want)
		}
	}
}

func TestOutboundFillWithoutANetworkCapDialsEveryHost(t *testing.T) {
	addrs := singleAddrHosts("203.0.113", 1, 12)
	_, m, log := outboundFixture(t, 0xCB, addrs)
	m.maxOutboundPerNetwork = 0

	fillSeveralTimes(t, m, log, 2)

	if got := dialsInNetwork(log, "203.0.113.1"); got != 12 {
		t.Fatalf("with no network cap %d of 12 hosts were dialed", got)
	}
}

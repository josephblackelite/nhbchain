package p2p

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"path/filepath"
	"testing"
	"time"
)

// A peer can put an address in the peer store by connecting to the node and
// claiming it as its listen address, and can raise its score by connecting again
// and again. The node therefore remembers where an address came from and dials
// the ones it has itself reached, and the ones the operator named, first; and it
// dials the last two peers it reached after a restart before all others (ledger
// PL-EXT-105). These tests are about that order and about what records it.

func mustPut(t *testing.T, store *Peerstore, entry PeerstoreEntry) {
	t.Helper()
	if err := store.Put(entry); err != nil {
		t.Fatalf("put %s: %v", entry.NodeID, err)
	}
}

func mustGet(t *testing.T, store *Peerstore, nodeID string) PeerstoreEntry {
	t.Helper()
	entry, ok := store.ByNodeID(nodeID)
	if !ok {
		t.Fatalf("no entry for %s", nodeID)
	}
	return entry
}

func TestAPeerstoreSourceIsNeverDemoted(t *testing.T) {
	store := newTestPeerstore(t)
	const id = "node-1"
	addr := "203.0.113.1:6001"
	t1 := time.Now().Add(-time.Minute)
	t0 := t1.Add(-time.Hour)

	mustPut(t, store, PeerstoreEntry{Addr: addr, NodeID: id, Source: peerSourceClaimed})
	if got := mustGet(t, store, id).Source; got != peerSourceClaimed {
		t.Fatalf("source after a claim is %q", got)
	}
	mustPut(t, store, PeerstoreEntry{Addr: addr, NodeID: id})
	if got := mustGet(t, store, id).Source; got != peerSourceClaimed {
		t.Fatalf("a record with no source erased a claim: %q", got)
	}
	mustPut(t, store, PeerstoreEntry{Addr: addr, NodeID: id, Source: peerSourceDialed, LastOutbound: t1})
	if got := mustGet(t, store, id); got.Source != peerSourceDialed || !got.LastOutbound.Equal(t1) {
		t.Fatalf("after a dial: source %q, last outbound %v", got.Source, got.LastOutbound)
	}
	mustPut(t, store, PeerstoreEntry{Addr: addr, NodeID: id, Source: peerSourceClaimed})
	if got := mustGet(t, store, id); got.Source != peerSourceDialed || !got.LastOutbound.Equal(t1) {
		t.Fatalf("a claim demoted a dialed peer or erased its last outbound: source %q, last outbound %v", got.Source, got.LastOutbound)
	}
	mustPut(t, store, PeerstoreEntry{Addr: addr, NodeID: id, Source: peerSourceConfigured})
	if got := mustGet(t, store, id).Source; got != peerSourceConfigured {
		t.Fatalf("a configured peer is %q", got)
	}
	mustPut(t, store, PeerstoreEntry{Addr: addr, NodeID: id, Source: peerSourceDialed, LastOutbound: t0})
	if got := mustGet(t, store, id); got.Source != peerSourceConfigured || !got.LastOutbound.Equal(t1) {
		t.Fatalf("a dial demoted a configured peer or moved its last outbound back: source %q, last outbound %v", got.Source, got.LastOutbound)
	}
	mustPut(t, store, PeerstoreEntry{Addr: addr, NodeID: id})
	if got := mustGet(t, store, id).Source; got != peerSourceConfigured {
		t.Fatalf("a record with no source erased the source: %q", got)
	}
	// A record with no source is taken as it is when nothing is known.
	mustPut(t, store, PeerstoreEntry{Addr: "203.0.113.2:6001", NodeID: "node-2"})
	if got := mustGet(t, store, "node-2").Source; got != "" {
		t.Fatalf("a new record with no source got %q", got)
	}
}

func TestPeerstoreSourceAndLastOutboundSurviveARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peers.db")
	store, err := NewPeerstore(path, time.Second, time.Minute)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	reached := time.Now().Add(-time.Hour).Truncate(time.Second)
	mustPut(t, store, PeerstoreEntry{Addr: "203.0.113.1:6001", NodeID: "node-1", Source: peerSourceDialed, LastOutbound: reached})
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	store, err = NewPeerstore(path, time.Second, time.Minute)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer store.Close()
	got := mustGet(t, store, "node-1")
	if got.Source != peerSourceDialed || !got.LastOutbound.Equal(reached) {
		t.Fatalf("after a restart: source %q, last outbound %v, want %q and %v", got.Source, got.LastOutbound, peerSourceDialed, reached)
	}
}

func TestAPeerstoreRecordWrittenBeforeTheFieldsExistedStillLoads(t *testing.T) {
	var entry PeerstoreEntry
	old := `{"addr":"203.0.113.1:6001","nodeID":"node-1","score":3,"lastSeen":"2026-11-01T00:00:00Z","fails":0,"bannedUntil":"0001-01-01T00:00:00Z"}`
	if err := json.Unmarshal([]byte(old), &entry); err != nil {
		t.Fatalf("an old record does not load: %v", err)
	}
	if entry.Source != "" || !entry.LastOutbound.IsZero() {
		t.Fatalf("an old record gained a source or a last outbound: %+v", entry)
	}
	if peerSourceRank(entry.Source) != peerSourceRank(peerSourceClaimed) {
		t.Fatalf("an old record must rank like a claimed address")
	}
}

func TestPeerSourceRanksFromConfiguredToClaimed(t *testing.T) {
	if !(peerSourceRank(peerSourceConfigured) > peerSourceRank(peerSourceDialed) && peerSourceRank(peerSourceDialed) > peerSourceRank(peerSourceClaimed)) {
		t.Fatalf("the ranks are %d, %d, %d, expected them to fall",
			peerSourceRank(peerSourceConfigured), peerSourceRank(peerSourceDialed), peerSourceRank(peerSourceClaimed))
	}
	if peerSourceRank("") != peerSourceRank(peerSourceClaimed) || peerSourceRank("something else") != peerSourceRank(peerSourceClaimed) {
		t.Fatalf("an empty or unknown source must rank like a claimed address")
	}
}

func candidateIDs(entries []PeerstoreEntry) []string {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry.NodeID)
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestDialOrderPutsClaimedAddressesLastWhateverTheirScore(t *testing.T) {
	server, m, _ := outboundFixture(t, 0xD1, nil)
	store := server.peerstore
	now := time.Now()
	mustPut(t, store, PeerstoreEntry{Addr: "203.0.113.1:6001", NodeID: "claimed-high-score", Source: peerSourceClaimed, Score: 1000, LastSeen: now})
	mustPut(t, store, PeerstoreEntry{Addr: "203.0.113.2:6001", NodeID: "dialed", Source: peerSourceDialed, Score: 1, LastSeen: now.Add(-time.Hour)})
	mustPut(t, store, PeerstoreEntry{Addr: "203.0.113.3:6001", NodeID: "configured", Source: peerSourceConfigured, Score: 0, LastSeen: now.Add(-2 * time.Hour)})
	mustPut(t, store, PeerstoreEntry{Addr: "203.0.113.4:6001", NodeID: "legacy", Score: 500, LastSeen: now})

	got := candidateIDs(m.selectDialCandidates(10))
	want := []string{"configured", "dialed", "claimed-high-score", "legacy"}
	if !equalStrings(got, want) {
		t.Fatalf("dial order %v, want %v", got, want)
	}
}

func TestTheLastTwoPeersReachedAreDialedFirst(t *testing.T) {
	server, m, _ := outboundFixture(t, 0xD2, nil)
	store := server.peerstore
	now := time.Now()
	mustPut(t, store, PeerstoreEntry{Addr: "203.0.113.1:6001", NodeID: "e1", Source: peerSourceClaimed, LastOutbound: now.Add(-10 * time.Second), LastSeen: now})
	mustPut(t, store, PeerstoreEntry{Addr: "203.0.113.2:6001", NodeID: "e2", Source: peerSourceDialed, LastOutbound: now.Add(-5 * time.Second), LastSeen: now})
	mustPut(t, store, PeerstoreEntry{Addr: "203.0.113.3:6001", NodeID: "e3", Source: peerSourceConfigured, LastSeen: now})
	mustPut(t, store, PeerstoreEntry{Addr: "203.0.113.4:6001", NodeID: "e4", Source: peerSourceDialed, LastOutbound: now.Add(-time.Second), LastSeen: now})
	mustPut(t, store, PeerstoreEntry{Addr: "203.0.113.5:6001", NodeID: "e5", Source: peerSourceClaimed, Score: 1000, LastSeen: now})

	got := candidateIDs(m.selectDialCandidates(10))
	// The two latest outbound (e4, e2), then the configured one, then the rest by score.
	want := []string{"e4", "e2", "e3", "e5", "e1"}
	if !equalStrings(got, want) {
		t.Fatalf("dial order %v, want %v", got, want)
	}
}

func TestAnchorNodeIDsChoosesTheLatestAndIsStable(t *testing.T) {
	now := time.Now()
	entries := []PeerstoreEntry{
		{NodeID: "c", LastOutbound: now},
		{NodeID: "a", LastOutbound: now},
		{NodeID: "b", LastOutbound: now},
		{NodeID: "d", LastOutbound: now.Add(-time.Second)},
		{NodeID: "e"},
	}
	for i := 0; i < 20; i++ {
		got := anchorNodeIDs(entries, 2)
		if len(got) != 2 {
			t.Fatalf("%d anchors, expected 2", len(got))
		}
		if _, ok := got["a"]; !ok {
			t.Fatalf("anchors %v: a tie must go to the lower node ID (a, b)", got)
		}
		if _, ok := got["b"]; !ok {
			t.Fatalf("anchors %v: a tie must go to the lower node ID (a, b)", got)
		}
	}
	if got := anchorNodeIDs(entries, 0); len(got) != 0 {
		t.Fatalf("no anchors were asked for, got %v", got)
	}
	if got := anchorNodeIDs([]PeerstoreEntry{{NodeID: "x"}}, 2); len(got) != 0 {
		t.Fatalf("a peer never reached outbound is not an anchor: %v", got)
	}
}

// connectRemoteVia plays the remote against initPeer as connectRemote does, for
// either direction.
func connectRemoteVia(t *testing.T, server, remote *Server, inbound, persistent bool, dialAddr string) error {
	t.Helper()
	left, right := net.Pipe()
	t.Cleanup(func() { right.Close() })

	errc := make(chan error, 1)
	go func() { errc <- server.initPeer(left, inbound, persistent, dialAddr, "") }()

	if _, err := bufio.NewReader(right).ReadBytes('\n'); err != nil {
		t.Fatalf("read local handshake: %v", err)
	}
	packet, err := remote.buildHandshake()
	if err != nil {
		t.Fatalf("build handshake: %v", err)
	}
	data, err := json.Marshal(packet)
	if err != nil {
		t.Fatalf("marshal handshake: %v", err)
	}
	right.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := right.Write(append(data, '\n')); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	select {
	case err := <-errc:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("initPeer did not return")
		return nil
	}
}

func TestTheHandshakeRecordsWhereAnAddressCameFrom(t *testing.T) {
	t.Run("an inbound peer is a claim", func(t *testing.T) {
		local, remote, store := banTestServers(t, 0xD3)
		if err := connectRemoteVia(t, local, remote, true, false, ""); err != nil {
			t.Fatalf("connect: %v", err)
		}
		got := mustGet(t, store, remote.nodeID)
		if got.Source != peerSourceClaimed || !got.LastOutbound.IsZero() {
			t.Fatalf("an inbound peer is recorded as source %q, last outbound %v", got.Source, got.LastOutbound)
		}
	})
	t.Run("a peer this node dialed is a dialed peer and an anchor candidate", func(t *testing.T) {
		local, remote, store := banTestServers(t, 0xD4)
		before := time.Now().Add(-time.Second)
		if err := connectRemoteVia(t, local, remote, false, false, "203.0.113.7:6001"); err != nil {
			t.Fatalf("connect: %v", err)
		}
		got := mustGet(t, store, remote.nodeID)
		if got.Source != peerSourceDialed || !got.LastOutbound.After(before) {
			t.Fatalf("a dialed peer is recorded as source %q, last outbound %v", got.Source, got.LastOutbound)
		}
	})
	t.Run("a configured peer that connects inbound is configured", func(t *testing.T) {
		local, remote, store := banTestServers(t, 0xD5)
		local.rememberPersistentPeerID(remote.nodeID)
		if err := connectRemoteVia(t, local, remote, true, false, ""); err != nil {
			t.Fatalf("connect: %v", err)
		}
		if got := mustGet(t, store, remote.nodeID).Source; got != peerSourceConfigured {
			t.Fatalf("a configured peer is recorded as %q", got)
		}
	})
	t.Run("a peer dialed as persistent is configured", func(t *testing.T) {
		local, remote, store := banTestServers(t, 0xD6)
		if err := connectRemoteVia(t, local, remote, false, true, "203.0.113.8:6001"); err != nil {
			t.Fatalf("connect: %v", err)
		}
		got := mustGet(t, store, remote.nodeID)
		if got.Source != peerSourceConfigured || got.LastOutbound.IsZero() {
			t.Fatalf("a persistent dial is recorded as source %q, last outbound %v", got.Source, got.LastOutbound)
		}
	})
}

func TestASeedIsStoredAsConfigured(t *testing.T) {
	server, m, _ := outboundFixture(t, 0xD7, nil)
	seed := seedEndpoint{NodeID: "0x" + string(bytes.Repeat([]byte{'7'}, 64)), Address: "198.51.100.5:6001"}
	if !m.ensureReady(seed) {
		t.Fatalf("a seed that is not banned and not in backoff must be ready")
	}
	if got := mustGet(t, server.peerstore, seed.NodeID).Source; got != peerSourceConfigured {
		t.Fatalf("a seed is stored as %q", got)
	}
}

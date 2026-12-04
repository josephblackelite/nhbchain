package p2p

import (
	"strings"
	"testing"
	"time"
)

// PL-EXT-161 (from a bug-bounty report; the rest of PL-R5T-60 part 1): the seed loop dials a seed with ConnectExpecting, so
// whoever answers at the seed's address has to prove the node ID the seed was configured with. The connection manager's dial of an
// entry of the peer store, dialAddress, used Connect(addr) and took whoever answered, although the entry carries the node ID the
// store learned (a seed or peer named in the config, a peer this node reached before, an inbound peer's claimed address). A
// reassigned address, a hijacked route or a replayed DNS record gave the answerer a slot. These tests drive the real dial of the
// connection manager against real servers.

// storedPinFixture is a dialer that holds a peer store, a connection manager of its own that has not been started, and a second
// server that answers at an address.
func storedPinFixture(t *testing.T) (dialer *Server, m *connManager, store *Peerstore, answering *Server, answeringAddr string) {
	t.Helper()
	dialer, _ = startChallengeServer(t, "auto")
	answering, answeringAddr = startChallengeServer(t, "auto")
	store = newTestPeerstore(t)
	dialer.SetPeerstore(store)
	m = newConnManager(dialer)
	return dialer, m, store, answering, answeringAddr
}

func TestStoredEntryPin_AnAddressThatAnswersWithAnotherIDIsRefused(t *testing.T) {
	for name, source := range map[string]string{
		"a seed or peer named in the config": peerSourceConfigured,
		"a peer this node reached before":    peerSourceDialed,
		"an address an inbound peer claimed": peerSourceClaimed,
	} {
		t.Run(name, func(t *testing.T) {
			dialer, m, store, answering, addr := storedPinFixture(t)
			stored := "0x" + strings.Repeat("ab", 32) // the ID the store holds for the address; the node that answers has another
			entry := PeerstoreEntry{Addr: addr, NodeID: stored, Source: source}
			if err := store.Put(entry); err != nil {
				t.Fatalf("put: %v", err)
			}
			if !m.reserveDial(addr) {
				t.Fatalf("could not reserve %s", addr)
			}
			m.dialAddress(entry)

			if dialer.hasPeer(answering.nodeID) || dialer.isConnectedToAddress(addr) {
				t.Fatalf("the node that answered at the stored address proved another ID than the entry's and was accepted")
			}
			if m.dialDue(addr) {
				t.Fatalf("the refused dial was not counted as a failure: the address is due again at once")
			}
			// The node that answered did nothing wrong, and the ID in the store is only what was learned: neither is held against.
			requireNothingHeldAgainst(t, dialer, store, answering.nodeID)
			if entry, ok := store.ByNodeID(stored); !ok || entry.BannedUntil.After(time.Now()) {
				t.Fatalf("the stored entry was lost or banned by a refused dial: %+v", entry)
			}
		})
	}
}

func TestStoredEntryPin_TheRightIDConnectsAndClearsTheFailures(t *testing.T) {
	dialer, m, store, answering, addr := storedPinFixture(t)
	entry := PeerstoreEntry{Addr: addr, NodeID: answering.nodeID, Source: peerSourceDialed}
	if err := store.Put(entry); err != nil {
		t.Fatalf("put: %v", err)
	}
	m.noteDialFailure(addr, false) // an earlier failed dial of the address
	if m.dialDue(addr) {
		t.Fatalf("the earlier failure was not noted")
	}
	if !m.reserveDial(addr) {
		t.Fatalf("could not reserve %s", addr)
	}
	m.dialAddress(entry)

	waitUntil(t, 3*time.Second, "the connection to the node the entry names", func() bool { return dialer.hasPeer(answering.nodeID) })
	if !m.dialDue(addr) {
		t.Fatalf("a good connection did not clear the earlier failure")
	}
}

// A seed that is configured by address only has no ID to pin: its entry is dialed as before.
func TestStoredEntryPin_AnEntryWithNoIDIsDialedAsBefore(t *testing.T) {
	dialer, m, _, answering, addr := storedPinFixture(t)
	entry := PeerstoreEntry{Addr: addr, NodeID: "", Source: peerSourceConfigured}
	if !m.reserveDial(addr) {
		t.Fatalf("could not reserve %s", addr)
	}
	m.dialAddress(entry)
	waitUntil(t, 3*time.Second, "the connection to whoever answers", func() bool { return dialer.hasPeer(answering.nodeID) })
}

// The same through the connection manager's own fill: the entry reaches the dial by the way a stored peer does (the candidate
// selection, the caps, the reservation), not by a direct call.
func TestStoredEntryPin_TheFillOfOutboundPeersPinsTheStoredID(t *testing.T) {
	t.Run("another ID answers", func(t *testing.T) {
		dialer, m, store, answering, addr := storedPinFixture(t)
		m.maxPeers, m.minPeers, m.outboundTarget = 10, 2, 2
		if err := store.Put(PeerstoreEntry{Addr: addr, NodeID: "0x" + strings.Repeat("cd", 32), Source: peerSourceDialed}); err != nil {
			t.Fatalf("put: %v", err)
		}
		m.fillOutbound()
		waitUntil(t, 5*time.Second, "the dial to end", func() bool { return dialer.hasPeer(answering.nodeID) || !m.dialDue(addr) })
		settle()
		if dialer.hasPeer(answering.nodeID) {
			t.Fatalf("the fill of outbound peers connected to a node that is not the one the stored entry names")
		}
		if m.dialDue(addr) {
			t.Fatalf("the refused dial was not counted as a failure")
		}
	})
	t.Run("the named node answers", func(t *testing.T) {
		dialer, m, store, answering, addr := storedPinFixture(t)
		m.maxPeers, m.minPeers, m.outboundTarget = 10, 2, 2
		if err := store.Put(PeerstoreEntry{Addr: addr, NodeID: answering.nodeID, Source: peerSourceDialed}); err != nil {
			t.Fatalf("put: %v", err)
		}
		m.fillOutbound()
		waitUntil(t, 5*time.Second, "the connection to the node the entry names", func() bool { return dialer.hasPeer(answering.nodeID) })
	})
}

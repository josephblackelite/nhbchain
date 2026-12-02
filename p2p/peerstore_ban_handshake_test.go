package p2p

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"
)

// A ban is kept in two places: the reputation table, which lives in memory and is
// empty after a restart, and the peer store, which is kept on disk. A connection
// was checked against the first only, and a successful connection lifted the ban
// in the second, so a peer that was banned before a restart came back and cleared
// its ban (ledger PL-EXT-84 item (b)). These tests are about the connection check.

// connectRemote plays the given remote against server's initPeer: it answers the
// server's hello with the remote's own validly signed handshake.
func connectRemote(t *testing.T, server *Server, remote *Server, persistent bool) (net.Conn, error) {
	t.Helper()
	left, right := net.Pipe()
	t.Cleanup(func() { right.Close() })

	errc := make(chan error, 1)
	go func() { errc <- server.initPeer(left, true, persistent, "", "") }()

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
		return right, err
	case <-time.After(5 * time.Second):
		t.Fatalf("initPeer did not return")
		return right, nil
	}
}

func banTestServers(t *testing.T, seed byte) (*Server, *Server, *Peerstore) {
	t.Helper()
	cfg := baseConfig(bytes.Repeat([]byte{seed}, 32))
	local := NewServer(noopHandler{}, mustKey(t), cfg)
	store := newTestPeerstore(t)
	local.SetPeerstore(store)
	remote := NewServer(noopHandler{}, mustKey(t), cfg)
	return local, remote, store
}

func storeEntryFor(t *testing.T, store *Peerstore, nodeID string) {
	t.Helper()
	if err := store.Put(PeerstoreEntry{Addr: "203.0.113.7:6001", NodeID: nodeID}); err != nil {
		t.Fatalf("put: %v", err)
	}
}

func TestAPeerBannedOnlyInThePeerstoreIsRefusedAtTheHandshake(t *testing.T) {
	local, remote, store := banTestServers(t, 0xB1)
	storeEntryFor(t, store, remote.nodeID)
	until := time.Now().Add(time.Hour)
	if err := store.SetBan(remote.nodeID, until); err != nil {
		t.Fatalf("ban: %v", err)
	}
	// The reputation table is empty, as it is after a restart.
	if local.isBanned(remote.nodeID) {
		t.Fatalf("the reputation table should hold no ban")
	}

	for attempt := 1; attempt <= 3; attempt++ {
		conn, err := connectRemote(t, local, remote, false)
		conn.Close()
		if err == nil || !strings.Contains(err.Error(), "banned") {
			t.Fatalf("attempt %d: a peer banned in the peer store was not refused: %v", attempt, err)
		}
		if local.hasPeer(remote.nodeID) {
			t.Fatalf("attempt %d: the banned peer was registered", attempt)
		}
		entry, ok := store.ByNodeID(remote.nodeID)
		if !ok || !entry.BannedUntil.After(time.Now()) {
			t.Fatalf("attempt %d: the ban was lifted by a refused connection: %+v", attempt, entry)
		}
	}
}

func TestAPeerstoreBanThatHasRunOutNoLongerRefusesTheHandshake(t *testing.T) {
	local, remote, store := banTestServers(t, 0xB2)
	storeEntryFor(t, store, remote.nodeID)
	if err := store.SetBan(remote.nodeID, time.Now().Add(400*time.Millisecond)); err != nil {
		t.Fatalf("ban: %v", err)
	}
	conn, err := connectRemote(t, local, remote, false)
	conn.Close()
	if err == nil || !strings.Contains(err.Error(), "banned") {
		t.Fatalf("a peer with an active peer store ban was not refused: %v", err)
	}

	// Read the entry only: IsBanned itself drops a ban that has run out, and the
	// connection check is what is being tested.
	waitUntil(t, 3*time.Second, "the ban to run out", func() bool {
		entry, ok := store.ByNodeID(remote.nodeID)
		return ok && !entry.BannedUntil.After(time.Now())
	})
	conn, err = connectRemote(t, local, remote, false)
	if err != nil {
		t.Fatalf("the peer was refused after its ban ran out: %v", err)
	}
	defer conn.Close()
	if !local.hasPeer(remote.nodeID) {
		t.Fatalf("the peer was not registered after its ban ran out")
	}
}

func TestAPeerThatWasNeverBannedConnectsAsBefore(t *testing.T) {
	local, remote, store := banTestServers(t, 0xB3)
	storeEntryFor(t, store, remote.nodeID)
	conn, err := connectRemote(t, local, remote, false)
	if err != nil {
		t.Fatalf("a peer with no ban was refused: %v", err)
	}
	defer conn.Close()
	if !local.hasPeer(remote.nodeID) {
		t.Fatalf("the peer was not registered")
	}
	// A peer that is not in the store at all connects too.
	other := NewServer(noopHandler{}, mustKey(t), local.cfg)
	conn2, err := connectRemote(t, local, other, false)
	if err != nil {
		t.Fatalf("a peer unknown to the peer store was refused: %v", err)
	}
	defer conn2.Close()
}

// A configured persistent peer is exempt, as it is from the bans of the
// reputation table: a ban that is left over must not lock the node out of the
// peers it is told to keep, and the connection lifts it.
func TestAConfiguredPersistentPeerIsNotRefusedForALeftOverPeerstoreBan(t *testing.T) {
	for _, name := range []string{"configured by node ID", "dialed as persistent"} {
		t.Run(name, func(t *testing.T) {
			local, remote, store := banTestServers(t, 0xB4)
			storeEntryFor(t, store, remote.nodeID)
			if err := store.SetBan(remote.nodeID, time.Now().Add(time.Hour)); err != nil {
				t.Fatalf("ban: %v", err)
			}
			persistentDial := name == "dialed as persistent"
			if !persistentDial {
				local.rememberPersistentPeerID(remote.nodeID)
			}
			conn, err := connectRemote(t, local, remote, persistentDial)
			if err != nil {
				t.Fatalf("a persistent peer was refused for a left-over ban: %v", err)
			}
			defer conn.Close()
			if !local.hasPeer(remote.nodeID) {
				t.Fatalf("the persistent peer was not registered")
			}
			if store.IsBanned(remote.nodeID, time.Now()) {
				t.Fatalf("the connection did not lift the left-over ban")
			}
		})
	}
}

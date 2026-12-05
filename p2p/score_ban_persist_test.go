package p2p

import (
	"strings"
	"testing"
	"time"
)

// The reputation table gives a ban when a peer's score reaches the ban line, and it lives in memory only.
// Before this, such a ban was never written to the peer store, whose own ban the connection check reads
// (ledger PL-EXT-84 item (b)): a peer that was banned for flooding or for invalid messages was accepted
// again the moment the node restarted (ledger PL-EXT-153, from bug-bounty reports,
// 2026-12-04). These tests give the ban the way the node does, then rebuild the reputation table.

// restartedWith returns a server that shares the peer store and nothing else: the reputation table is empty, as after a restart.
func restartedWith(t *testing.T, old *Server, store *Peerstore) *Server {
	t.Helper()
	restarted := NewServer(noopHandler{}, mustKey(t), old.cfg)
	restarted.SetPeerstore(store)
	return restarted
}

func TestABanGivenByScoreIsKeptInThePeerstoreAndSurvivesARestart(t *testing.T) {
	cases := []struct {
		name string
		give func(s *Server, id string) ReputationStatus
	}{
		{"a score that reaches the ban line", func(s *Server, id string) ReputationStatus { return s.adjustScore(id, -s.cfg.BanScore) }},
		{"a peer removed with the ban flag", func(s *Server, id string) ReputationStatus {
			s.applyBan(id, false)
			return s.reputation.Adjust(id, 0, s.now(), false)
		}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			local, remote, store := banTestServers(t, byte(0xC0+i))
			storeEntryFor(t, store, remote.nodeID)

			before := time.Now()
			status := tc.give(local, remote.nodeID)
			if !status.Banned || !status.Until.After(before) {
				t.Fatalf("the reputation table did not ban the peer: %+v", status)
			}
			entry, ok := store.ByNodeID(remote.nodeID)
			if !ok || !entry.BannedUntil.After(time.Now()) {
				t.Fatalf("the ban the reputation table gave was not written to the peer store: %+v", entry)
			}
			if diff := entry.BannedUntil.Sub(status.Until); diff < -time.Second || diff > time.Second {
				t.Fatalf("the peer store ban runs until %s, the reputation ban until %s: they must be the same", entry.BannedUntil, status.Until)
			}

			restarted := restartedWith(t, local, store)
			if restarted.isBanned(remote.nodeID) {
				t.Fatalf("the restarted server should hold no reputation ban")
			}
			for attempt := 1; attempt <= 2; attempt++ {
				conn, err := connectRemote(t, restarted, remote, false)
				conn.Close()
				if err == nil || !strings.Contains(err.Error(), "banned") {
					t.Fatalf("attempt %d: a peer banned for its behaviour was accepted again after a restart: %v", attempt, err)
				}
				if restarted.hasPeer(remote.nodeID) {
					t.Fatalf("attempt %d: the banned peer was registered", attempt)
				}
			}
		})
	}
}

// A penalty that stays below the ban line gives no ban, so nothing is written.
func TestAScoreBelowTheBanLineWritesNothingToThePeerstore(t *testing.T) {
	local, remote, store := banTestServers(t, 0xC4)
	storeEntryFor(t, store, remote.nodeID)
	status := local.adjustScore(remote.nodeID, -1)
	if status.Banned {
		t.Fatalf("a one point penalty banned the peer: %+v", status)
	}
	entry, ok := store.ByNodeID(remote.nodeID)
	if !ok || !entry.BannedUntil.IsZero() {
		t.Fatalf("a peer that was not banned has a ban in the peer store: %+v", entry)
	}
}

// A peer that is only greylisted (its score is at the grey line, not at the ban line) has an expiry in its status too, the end of the
// greylist; that is not a ban, and nothing may be written to the peer store for it.
func TestAGreylistedPeerGetsNoPeerstoreBan(t *testing.T) {
	local, remote, store := banTestServers(t, 0xC8)
	storeEntryFor(t, store, remote.nodeID)
	status := local.adjustScore(remote.nodeID, -local.cfg.GreyScore)
	if !status.Greylisted || status.Banned {
		t.Fatalf("the test needs a peer that is greylisted and not banned: %+v", status)
	}
	if !status.Until.After(time.Now()) {
		t.Fatalf("the test needs the greylist expiry in the status, which is what a careless write would store: %+v", status)
	}
	entry, ok := store.ByNodeID(remote.nodeID)
	if !ok || !entry.BannedUntil.IsZero() {
		t.Fatalf("a peer that is only greylisted has a ban in the peer store: %+v", entry)
	}
}

// A configured persistent peer is never banned, as before, and nothing is written for it.
func TestAConfiguredPersistentPeerGetsNoPeerstoreBanFromItsScore(t *testing.T) {
	local, remote, store := banTestServers(t, 0xC5)
	storeEntryFor(t, store, remote.nodeID)
	local.rememberPersistentPeerID(remote.nodeID)
	status := local.adjustScore(remote.nodeID, -local.cfg.BanScore*3)
	if status.Banned {
		t.Fatalf("a configured persistent peer was banned: %+v", status)
	}
	local.applyBan(remote.nodeID, true)
	entry, ok := store.ByNodeID(remote.nodeID)
	if !ok || !entry.BannedUntil.IsZero() {
		t.Fatalf("a configured persistent peer has a ban in the peer store: %+v", entry)
	}
}

// A peer the store does not hold (it was dropped from a full table) cannot carry a ban, and giving one must not fail or create a record.
func TestABanForAPeerTheStoreDoesNotHoldCreatesNoRecord(t *testing.T) {
	local, remote, store := banTestServers(t, 0xC6)
	status := local.adjustScore(remote.nodeID, -local.cfg.BanScore)
	if !status.Banned {
		t.Fatalf("the reputation table did not ban the peer: %+v", status)
	}
	if _, ok := store.ByNodeID(remote.nodeID); ok {
		t.Fatalf("giving a ban created a peer store record for a peer that was never registered")
	}
}

// A second ban for a peer that is already banned does not shorten the stored ban, and an equal expiry is not written again.
func TestARepeatedBanNeverShortensTheStoredBan(t *testing.T) {
	local, remote, store := banTestServers(t, 0xC7)
	storeEntryFor(t, store, remote.nodeID)
	longer := time.Now().Add(48 * time.Hour)
	if err := store.SetBan(remote.nodeID, longer); err != nil {
		t.Fatalf("ban: %v", err)
	}
	local.adjustScore(remote.nodeID, -local.cfg.BanScore)
	entry, _ := store.ByNodeID(remote.nodeID)
	if !entry.BannedUntil.Equal(longer) {
		t.Fatalf("a shorter ban replaced the longer one the store held: %s, want %s", entry.BannedUntil, longer)
	}
}

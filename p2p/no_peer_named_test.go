package p2p

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

// Ledger PL-EXT-105: a node that names no peer has nothing reserved for an honest peer. The node says so once at start.

func newServerForPeerWarning(t *testing.T, bootnodes, persistent []string) (*Server, *clientVersionLogSink) {
	t.Helper()
	cfg := baseConfig(make([]byte, 32))
	cfg.Bootnodes = bootnodes
	cfg.PersistentPeers = persistent
	server := NewServer(noopHandler{}, mustKey(t), cfg)
	sink := &clientVersionLogSink{}
	server.logger = slog.New(slog.NewTextHandler(sink, nil))
	return server, sink
}

func TestWarnsWhenNeitherBootnodesNorPersistentPeersNameAPeer(t *testing.T) {
	server, sink := newServerForPeerWarning(t, nil, nil)
	if !server.warnIfNoPeerIsNamed() {
		t.Fatal("no peer is named: want a warning")
	}
	out := sink.String()
	if !strings.Contains(out, "No peer is named in Bootnodes or PersistentPeers") || !strings.Contains(out, "PL-EXT-105") || !strings.Contains(out, "level=WARN") {
		t.Fatalf("the warning is missing or incomplete: %q", out)
	}
}

// The warning must really be given when the server starts, not only be available as a method.
func TestStartingTheServerWarnsWhenNoPeerIsNamed(t *testing.T) {
	server, sink := newServerForPeerWarning(t, nil, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Start()
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(sink.String(), "No peer is named in Bootnodes or PersistentPeers") {
		time.Sleep(10 * time.Millisecond)
	}
	got := sink.String()
	_ = server.Stop()
	<-done
	if !strings.Contains(got, "No peer is named in Bootnodes or PersistentPeers") {
		t.Fatalf("starting the server gave no warning: %q", got)
	}
}

func TestNoWarningWhenABootnodeOrAPersistentPeerIsNamed(t *testing.T) {
	for name, tc := range map[string]struct{ boot, persist []string }{
		"a bootnode":        {boot: []string{"203.0.113.9:6001"}},
		"a persistent peer": {persist: []string{"203.0.113.9:6001"}},
		"both":              {boot: []string{"203.0.113.9:6001"}, persist: []string{"203.0.113.9:6001"}},
	} {
		server, sink := newServerForPeerWarning(t, tc.boot, tc.persist)
		if server.warnIfNoPeerIsNamed() {
			t.Errorf("%s is named: no warning wanted", name)
		}
		if sink.Len() != 0 {
			t.Errorf("%s is named: nothing should be logged, got %q", name, sink.String())
		}
	}
}

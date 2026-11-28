package core

import (
	"math"
	"testing"

	"nhbchain/core/events"
)

// Ledger PL-EXT-107: nhb_getSlashingEvents now reads the penalty events through
// EventsMatching(events.TypePotsoPenaltyApplied, math.MaxInt) instead of copying
// the whole log with Events(). This is the call the handler makes, on a log at
// both of its caps.

func appendCommitted(node *Node, eventType string, from, count int) {
	node.stateMu.Lock()
	defer node.stateMu.Unlock()
	for i := 0; i < count; i++ {
		evt := fixtureEvent(eventType, from+i)
		node.state.AppendEvent(&evt)
	}
	node.retainCommittedEventsLocked()
}

func TestSlashingEventsReadReturnsEveryPenaltyOldestFirstAndNothingElse(t *testing.T) {
	node := newTestNode(t)
	fillEventLog(node, 300, 40)
	appendCommitted(node, events.TypePotsoPenaltyApplied, 1000, 3)
	appendCommitted(node, "test.event", 2000, 50)
	appendCommitted(node, events.TypePotsoPenaltyApplied+".detail", 3000, 2) // a longer name: the prefix admits it
	appendCommitted(node, events.TypePotsoPenaltyApplied, 1003, 2)

	got := node.EventsMatching(events.TypePotsoPenaltyApplied, math.MaxInt)
	exact := 0
	var order []string
	for _, evt := range got {
		if evt.Type == events.TypePotsoPenaltyApplied {
			exact++
			order = append(order, evt.Attributes["n"])
		}
	}
	if exact != 5 {
		t.Fatalf("exact penalty events = %d, want 5 (got %d with the longer name)", exact, len(got))
	}
	want := []string{"1000", "1001", "1002", "1003", "1004"}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("penalty events out of order: got %v, want %v", order, want)
		}
	}
	// The copies are the caller's: changing one must not reach the log.
	got[0].Attributes["n"] = "changed"
	again := node.EventsMatching(events.TypePotsoPenaltyApplied, 1)
	if len(again) != 1 || again[0].Attributes["n"] == "changed" {
		t.Fatal("EventsMatching handed out the log's own attribute map")
	}
}

func TestSlashingEventsReadCostFollowsTheAnswerNotTheLog(t *testing.T) {
	node := newTestNode(t)
	fillEventLog(node, maxRetainedEvents, maxPinnedEvents) // the log at both caps, no penalty in it

	whole := allocatedBy(func() { _ = node.Events() })
	filtered := allocatedBy(func() { _ = node.EventsMatching(events.TypePotsoPenaltyApplied, math.MaxInt) })
	t.Logf("Events(): %d KB, the slashing read: %d KB", whole>>10, filtered>>10)
	if whole < 5<<20 {
		t.Fatalf("the full copy allocated only %d bytes: the test log is not at its caps", whole)
	}
	// What is left is the merged view of the two rings (one slice header per event,
	// about 2.8 MB at the caps, the same as escrow_listEvents since PL-EXT-78), not
	// a copy of every event's attribute map (about 43 MB); the bound keeps a
	// return to the full copy from passing.
	if filtered*10 > whole {
		t.Fatalf("the slashing read allocated %d bytes against %d for the whole log: it must be a small fraction of the full copy", filtered, whole)
	}
}

package state

import (
	"testing"

	"nhbchain/native/subscriptions"
)

// Scheduling several entries onto a day in one call leaves exactly the list, and
// the state root, that scheduling them one call at a time leaves: what was there,
// then the new entries in the order given, repeats kept, and nothing at all for an
// empty set (ledger PL-R5T-28).
func TestSubscriptionsAppendDueManyLeavesWhatRepeatedAppendsLeave(t *testing.T) {
	type batch struct {
		day uint64
		ids []subscriptions.SubscriptionID
	}
	plans := map[string][]batch{
		"one day, new ids":             {{20_000, []subscriptions.SubscriptionID{1, 2, 3}}},
		"ids repeated inside the call": {{20_000, []subscriptions.SubscriptionID{4, 4, 5, 4}}},
		"an id already on the list":    {{20_000, []subscriptions.SubscriptionID{1}}, {20_000, []subscriptions.SubscriptionID{1, 9}}},
		"two days":                     {{20_000, []subscriptions.SubscriptionID{7, 8}}, {20_030, []subscriptions.SubscriptionID{7}}, {20_000, []subscriptions.SubscriptionID{9}}},
		"an empty set writes nothing":  {{20_001, nil}, {20_001, []subscriptions.SubscriptionID{}}},
		"a large set": {{20_000, func() []subscriptions.SubscriptionID {
			ids := make([]subscriptions.SubscriptionID, 700)
			for i := range ids {
				ids[i] = subscriptions.SubscriptionID(i%37 + 1)
			}
			return ids
		}()}},
		"order is not sorted and is kept":   {{20_000, []subscriptions.SubscriptionID{9, 3, 7, 1}}},
		"the largest identifier is encoded": {{20_000, []subscriptions.SubscriptionID{^subscriptions.SubscriptionID(0), 1}}},
	}
	for name, plan := range plans {
		t.Run(name, func(t *testing.T) {
			many, one := newTestManagerForLendingAutoDebit(t), newTestManagerForLendingAutoDebit(t)
			// Both start with the same list on day 20,000: 5 6 5.
			for _, m := range []*Manager{many, one} {
				for _, id := range []subscriptions.SubscriptionID{5, 6, 5} {
					if err := m.SubscriptionsAppendDue(20_000, id); err != nil {
						t.Fatalf("seed: %v", err)
					}
				}
			}
			for _, b := range plan {
				if err := many.SubscriptionsAppendDueMany(b.day, b.ids); err != nil {
					t.Fatalf("append many: %v", err)
				}
				for _, id := range b.ids {
					if err := one.SubscriptionsAppendDue(b.day, id); err != nil {
						t.Fatalf("append one: %v", err)
					}
				}
				for _, day := range []uint64{20_000, 20_001, 20_030} {
					got, err := many.SubscriptionsDueOnDay(day)
					if err != nil {
						t.Fatalf("read many: %v", err)
					}
					want, err := one.SubscriptionsDueOnDay(day)
					if err != nil {
						t.Fatalf("read one: %v", err)
					}
					if len(got) != len(want) {
						t.Fatalf("day %d: %v after one call, %v after repeated calls", day, got, want)
					}
					for i := range got {
						if got[i] != want[i] {
							t.Fatalf("day %d: %v after one call, %v after repeated calls", day, got, want)
						}
					}
				}
				if a, b := many.trie.Hash(), one.trie.Hash(); a != b {
					t.Fatalf("state root %x after one call, %x after repeated calls", a, b)
				}
			}
		})
	}
}

// One settlement pass reads a day's due list, handles some of its entries and
// may append entries of its own to the same day (a retry). Only the handled
// entries leave the list; the appended ones stay, in order, and an emptied list
// is deleted.
func TestSubscriptionsRemoveDueKeepsEntriesAddedDuringThePass(t *testing.T) {
	m := newTestManagerForLendingAutoDebit(t)
	const day = 20_000
	for _, id := range []subscriptions.SubscriptionID{1, 2, 3, 2} {
		if err := m.SubscriptionsAppendDue(day, id); err != nil {
			t.Fatalf("append due: %v", err)
		}
	}
	// The pass read [1 2 3 2], handled 1, 2 and 3, and appended 9 meanwhile.
	if err := m.SubscriptionsAppendDue(day, 9); err != nil {
		t.Fatalf("append due: %v", err)
	}
	if err := m.SubscriptionsRemoveDue(day, []subscriptions.SubscriptionID{1, 2, 3}); err != nil {
		t.Fatalf("remove due: %v", err)
	}
	due, err := m.SubscriptionsDueOnDay(day)
	if err != nil {
		t.Fatalf("load due: %v", err)
	}
	if len(due) != 2 || due[0] != 2 || due[1] != 9 {
		t.Fatalf("expected [2 9] to remain, got %v", due)
	}

	// Nothing handled: nothing is written or removed.
	if err := m.SubscriptionsRemoveDue(day, nil); err != nil {
		t.Fatalf("remove nothing: %v", err)
	}
	if due, _ := m.SubscriptionsDueOnDay(day); len(due) != 2 {
		t.Fatalf("removing nothing changed the bucket: %v", due)
	}

	if err := m.SubscriptionsRemoveDue(day, []subscriptions.SubscriptionID{2, 9}); err != nil {
		t.Fatalf("remove due: %v", err)
	}
	if due, _ := m.SubscriptionsDueOnDay(day); len(due) != 0 {
		t.Fatalf("expected an empty bucket, got %v", due)
	}
	var raw []uint64
	if err := m.KVGetList(subscriptionsDueListKey(day), &raw); err != nil {
		t.Fatalf("read bucket key: %v", err)
	}
	if len(raw) != 0 {
		t.Fatalf("expected the emptied bucket to be gone, key still holds %v", raw)
	}
}

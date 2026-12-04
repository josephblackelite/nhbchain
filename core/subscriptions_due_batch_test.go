package core

import (
	"fmt"
	"math/big"
	"math/rand"
	"reflect"
	"runtime"
	"strconv"
	"testing"
	"time"

	"nhbchain/core/events"
	"nhbchain/core/types"
	"nhbchain/native/subscriptions"
)

// A settlement pass used to write the due list of the day a charge is scheduled onto
// once for every charge: a pass over N entries read and rewrote a list that grew from
// 1 to N entries N times, so it cost O(N squared) in time and in memory, and it runs
// in the block lifecycle, outside the proposal budget (ledger PL-R5T-28). The pass now
// holds what it schedules and writes each day's list once. These tests prove that it
// leaves the state it always left, and that its cost is linear.

// subscriptionTwin drives two processors through one history: the first writes each
// day's due list once per pass (what the node runs), the second writes every scheduled
// charge at once (what it ran before). Every step is applied to both and the state
// root and the events are compared after every settlement pass.
type subscriptionTwin struct {
	t       *testing.T
	fx      [2]*sameDayFixture
	now     time.Time
	payers  [][20]byte
	mercs   [][20]byte
	ids     []subscriptions.SubscriptionID
	events  int
	settles int
	seen    int
	cover   twinCoverage
}

// twinCoverage counts what the histories did, so that the comparison cannot pass on
// histories that never reach the cases it is for.
type twinCoverage struct {
	paid       int // charges made
	retried    int // failed charges scheduled for another attempt
	suspended  int // subscriptions given up on
	sameDay    int // charges scheduled onto the day being settled (a retry shorter than the day)
	laterDays  int // charges scheduled onto a later day
	batches    int // days that received two or more entries from one pass
	largest    int // the most entries one pass put on one day
	passes     int
	catchUps   int // passes that settled more than one day
	multiMixed int // days that received both successes and retries from one pass
}

func (c *twinCoverage) add(o twinCoverage) {
	c.paid += o.paid
	c.retried += o.retried
	c.suspended += o.suspended
	c.sameDay += o.sameDay
	c.laterDays += o.laterDays
	c.batches += o.batches
	if o.largest > c.largest {
		c.largest = o.largest
	}
	c.passes += o.passes
	c.catchUps += o.catchUps
	c.multiMixed += o.multiMixed
}

// observe reads the events one pass made and counts where it scheduled charges.
func (c *twinCoverage) observe(evs []types.Event, today uint64) {
	type dayCount struct{ paid, retried int }
	perDay := map[uint64]*dayCount{}
	for _, e := range evs {
		var paid bool
		switch e.Type {
		case events.TypeSubscriptionChargeSucceeded:
			c.paid++
			paid = true
		case events.TypeSubscriptionChargeFailed:
			if e.Attributes["newStatus"] == "suspended" {
				c.suspended++
				continue
			}
			c.retried++
		default:
			continue
		}
		next, err := strconv.ParseUint(e.Attributes["nextChargeAt"], 10, 64)
		if err != nil {
			continue
		}
		day := next / secondsPerDay
		if perDay[day] == nil {
			perDay[day] = &dayCount{}
		}
		if paid {
			perDay[day].paid++
		} else {
			perDay[day].retried++
		}
		if day == today {
			c.sameDay++
		} else {
			c.laterDays++
		}
	}
	for _, d := range perDay {
		n := d.paid + d.retried
		if n >= 2 {
			c.batches++
		}
		if n > c.largest {
			c.largest = n
		}
		if d.paid > 0 && d.retried > 0 {
			c.multiMixed++
		}
	}
}

func newSubscriptionTwin(t *testing.T, cfg subscriptions.Config, start time.Time) *subscriptionTwin {
	t.Helper()
	tw := &subscriptionTwin{t: t, now: start}
	for i := range tw.fx {
		tw.fx[i] = newSameDayFixture(t, cfg)
	}
	tw.fx[1].sp.subscriptionDueDirect = true
	for i := byte(1); i <= 8; i++ {
		tw.payers = append(tw.payers, [20]byte{0xE0, i})
	}
	for i := byte(1); i <= 3; i++ {
		tw.mercs = append(tw.mercs, [20]byte{0xE8, i})
	}
	// One payer is also a merchant: a charge to oneself.
	tw.mercs = append(tw.mercs, tw.payers[0])
	for _, p := range tw.payers {
		tw.setBalances(p, 0, 0)
	}
	for _, m := range tw.mercs {
		tw.setBalances(m, 0, 0)
	}
	if cfg.Treasury != ([20]byte{}) {
		tw.setBalances(cfg.Treasury, 0, 0)
	}
	return tw
}

func (tw *subscriptionTwin) setBalances(addr [20]byte, nhb, znhb int64) {
	tw.t.Helper()
	for _, fx := range tw.fx {
		acc := &types.Account{BalanceNHB: big.NewInt(nhb), BalanceZNHB: big.NewInt(znhb), Stake: big.NewInt(0)}
		if err := fx.sp.setAccount(addr[:], acc); err != nil {
			tw.t.Fatalf("seed account: %v", err)
		}
	}
}

// subscribe stores a subscription the way Subscribe does: the record, then its first
// charge in the due list of the day it is due.
func (tw *subscriptionTwin) subscribe(payer, merchant [20]byte, price int64, asset subscriptions.Asset, interval, trial uint64) subscriptions.SubscriptionID {
	tw.t.Helper()
	var first subscriptions.SubscriptionID
	for i, fx := range tw.fx {
		id, err := fx.manager.SubscriptionsNextSubscriptionID()
		if err != nil {
			tw.t.Fatalf("assign subscription id: %v", err)
		}
		if i == 0 {
			first = id
		} else if id != first {
			tw.t.Fatalf("the twins assigned different subscription ids: %d and %d", first, id)
		}
		ts := uint64(tw.now.Unix())
		next := subscriptions.AddSeconds(ts, trial)
		sub := &subscriptions.Subscription{
			ID:              id,
			PlanID:          1,
			Payer:           payer,
			Merchant:        merchant,
			PriceWei:        big.NewInt(price),
			Asset:           asset,
			IntervalSeconds: interval,
			Status:          subscriptions.SubscriptionStatusActive,
			StartAt:         ts,
			NextChargeAt:    next,
			CreatedAt:       ts,
		}
		if err := fx.registry.PutSubscription(sub); err != nil {
			tw.t.Fatalf("store subscription: %v", err)
		}
		if err := fx.manager.SubscriptionsAppendDue(next/secondsPerDay, id); err != nil {
			tw.t.Fatalf("schedule first charge: %v", err)
		}
	}
	tw.ids = append(tw.ids, first)
	return first
}

func (tw *subscriptionTwin) cancel(id subscriptions.SubscriptionID) {
	tw.t.Helper()
	for _, fx := range tw.fx {
		sub, ok := fx.registry.GetSubscription(id)
		if !ok {
			tw.t.Fatalf("subscription %d is missing", id)
		}
		sub.Status = subscriptions.SubscriptionStatusCancelled
		sub.CancelledAt = uint64(tw.now.Unix())
		if err := fx.registry.PutSubscription(sub); err != nil {
			tw.t.Fatalf("cancel: %v", err)
		}
	}
}

// settle runs one settlement pass at now on both processors and compares them.
func (tw *subscriptionTwin) settle(comment string) {
	tw.t.Helper()
	today := uint64(tw.now.Unix()) / secondsPerDay
	if last, has, err := tw.fx[0].manager.SubscriptionsLastProcessedDay(); err == nil && has && today > last+1 {
		tw.cover.catchUps++
	}
	for _, fx := range tw.fx {
		fx.settle(tw.now)
	}
	tw.settles++
	tw.cover.passes++
	a, b := tw.fx[0].sp.PendingRoot(), tw.fx[1].sp.PendingRoot()
	if a != b {
		tw.t.Fatalf("%s (at %s): the state root is %x with one write per day and %x with one write per charge",
			comment, tw.now.Format(time.RFC3339), a, b)
	}
	// The events of the passes before this one were compared when they ran.
	ea, eb := tw.fx[0].sp.events, tw.fx[1].sp.events
	if len(ea) != len(eb) || !reflect.DeepEqual(ea[tw.seen:], eb[tw.seen:]) {
		tw.t.Fatalf("%s (at %s): the events differ: %d with one write per day, %d with one write per charge",
			comment, tw.now.Format(time.RFC3339), len(ea), len(eb))
	}
	tw.cover.observe(ea[tw.seen:], today)
	tw.seen = len(ea)
	tw.events = len(ea)
	for _, id := range tw.ids {
		sa, _ := tw.fx[0].registry.GetSubscription(id)
		sb, _ := tw.fx[1].registry.GetSubscription(id)
		if !reflect.DeepEqual(sa, sb) {
			tw.t.Fatalf("%s: subscription %d differs: %+v and %+v", comment, id, sa, sb)
		}
	}
}

func (tw *subscriptionTwin) advance(d time.Duration) { tw.now = tw.now.Add(d) }

// TestSubscriptionSettlementWritesTheSameStateWhenEachDayIsWrittenOnce runs random
// histories of subscriptions (both assets, intervals from under a day to forty days,
// trials, payers that run out of funds and are topped up, cancellations, bursts that
// fall due together, passes minutes apart and days apart, catch-up over several days)
// through both ways of writing the due lists and requires the same state root, the
// same events and the same subscription records after every pass.
func TestSubscriptionSettlementWritesTheSameStateWhenEachDayIsWrittenOnce(t *testing.T) {
	var total twinCoverage
	var bursts int
	for seed := int64(1); seed <= 40; seed++ {
		seed := seed
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			retryEvery := []uint64{600, 3600, 6 * 3600, 86400}[rng.Intn(4)]
			cfg := subscriptions.Config{
				ManagementFeeBps:     uint32(rng.Intn(3) * 100),
				ManagementFeeCapBps:  500,
				MaxRetries:           uint32(2 + rng.Intn(4)),
				RetryIntervalSeconds: retryEvery,
			}
			if cfg.ManagementFeeBps > 0 {
				cfg.Treasury = [20]byte{0xF1}
				if seed%5 == 0 {
					cfg.Treasury = [20]byte{0xE8, 1} // the fee treasury is also a merchant
				}
			}
			start := time.Date(2026, 9, 19, rng.Intn(24), rng.Intn(60), 0, 0, time.UTC)
			tw := newSubscriptionTwin(t, cfg, start)

			assets := []subscriptions.Asset{subscriptions.AssetNHB, subscriptions.AssetZNHB}
			intervals := []uint64{3600, 86400, 2 * 86400, 7 * 86400, 30 * 86400, 40 * 86400}
			trials := []uint64{0, 0, 0, 1800, 3600, 12 * 3600, 86400, 3 * 86400}
			steps := []time.Duration{time.Minute, 10 * time.Minute, time.Hour, 5 * time.Hour, 20 * time.Hour, 24 * time.Hour, 48 * time.Hour, 72 * time.Hour, 10 * 24 * time.Hour}

			for step := 0; step < 70; step++ {
				switch op := rng.Intn(100); {
				case op < 30: // a few subscriptions
					for n := 1 + rng.Intn(5); n > 0; n-- {
						tw.subscribe(tw.payers[rng.Intn(len(tw.payers))], tw.mercs[rng.Intn(len(tw.mercs))],
							int64(100*(1+rng.Intn(6))), assets[rng.Intn(2)], intervals[rng.Intn(len(intervals))], trials[rng.Intn(len(trials))])
					}
				case op < 35: // a burst that falls due together
					bursts++
					trial := trials[rng.Intn(len(trials))]
					interval := intervals[rng.Intn(len(intervals))]
					asset := assets[rng.Intn(2)]
					for n := 20 + rng.Intn(50); n > 0; n-- {
						tw.subscribe(tw.payers[rng.Intn(len(tw.payers))], tw.mercs[rng.Intn(len(tw.mercs))], int64(100*(1+rng.Intn(3))), asset, interval, trial)
					}
				case op < 50: // funds change
					tw.setBalances(tw.payers[rng.Intn(len(tw.payers))], int64(rng.Intn(4000)*(1+rng.Intn(5))), int64(rng.Intn(4000)*(1+rng.Intn(5))))
				case op < 55: // a cancellation
					if len(tw.ids) > 0 {
						tw.cancel(tw.ids[rng.Intn(len(tw.ids))])
					}
				default: // time passes and a pass runs, sometimes twice at the same time
					tw.advance(steps[rng.Intn(len(steps))])
					tw.settle(fmt.Sprintf("step %d", step))
					if rng.Intn(6) == 0 {
						tw.settle(fmt.Sprintf("step %d, second pass at the same time", step))
					}
				}
			}
			tw.advance(40 * 24 * time.Hour)
			tw.settle("a catch-up over forty days")
			total.add(tw.cover)
		})
	}
	t.Logf("the histories made %+v, and %d bursts", total, bursts)
	// The histories must have reached the cases the change is for, or the comparison proves
	// nothing: charges made and failed, subscriptions given up on, retries that land on
	// the day being settled and on later days, days that several entries of one pass were
	// scheduled onto (successes and retries together), and passes that catch up on days.
	if total.passes < 1000 || total.paid < 6000 || total.retried < 8000 || total.suspended < 2500 ||
		total.sameDay < 7000 || total.laterDays < 8000 || total.batches < 1000 || total.multiMixed < 70 ||
		total.largest < 80 || total.catchUps < 450 || bursts < 80 {
		t.Fatalf("the histories were too thin to prove anything: %+v, %d bursts", total, bursts)
	}
}

// A burst that all falls due on one day, charged and failed together and re-scheduled
// onto the same later days and onto the day being settled, then passes over the day
// boundaries: the case the change is for, compared with the old way pass by pass.
func TestSubscriptionSettlementOfABurstIsTheSameWhenEachDayIsWrittenOnce(t *testing.T) {
	cfg := subscriptions.Config{ManagementFeeBps: 100, ManagementFeeCapBps: 500, Treasury: [20]byte{0xF1}, MaxRetries: 6, RetryIntervalSeconds: 3600}
	start := time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC)
	tw := newSubscriptionTwin(t, cfg, start)
	// Half the payers can pay, half cannot: the first pass charges some and fails the rest
	// (a retry an hour on, the same day), and every success is scheduled 30 days on.
	for i, p := range tw.payers {
		if i%2 == 0 {
			tw.setBalances(p, 1_000_000, 1_000_000)
		}
	}
	for n := 0; n < 600; n++ {
		tw.subscribe(tw.payers[n%len(tw.payers)], tw.mercs[n%len(tw.mercs)], int64(100*(1+n%4)), subscriptions.AssetNHB, 30*86400, 0)
	}
	tw.settle("the burst falls due")
	for _, step := range []time.Duration{30 * time.Minute, 31 * time.Minute} {
		tw.advance(step)
		tw.settle(fmt.Sprintf("%s later", step))
	}
	// Two of the payers that could not pay are funded: their retries, which land on the
	// day being settled, now succeed and are scheduled a month on, among the others'
	// retries, which fail again and are scheduled an hour on.
	tw.setBalances(tw.payers[1], 1_000_000, 1_000_000)
	tw.setBalances(tw.payers[3], 1_000_000, 1_000_000)
	for _, step := range []time.Duration{time.Hour, time.Hour, 3 * time.Hour, 9 * time.Hour, 24 * time.Hour, 24 * time.Hour} {
		tw.advance(step)
		tw.settle(fmt.Sprintf("%s later", step))
	}
	// The rest are funded and the history runs on, a cycle at a time.
	for _, p := range tw.payers {
		tw.setBalances(p, 1_000_000, 1_000_000)
	}
	tw.advance(31 * 24 * time.Hour)
	tw.settle("a month later, everyone funded")
	tw.advance(31 * 24 * time.Hour)
	tw.settle("two months later")
	t.Logf("the burst made %+v", tw.cover)
	if tw.events < 1000 || tw.cover.largest < 100 || tw.cover.sameDay < 100 || tw.cover.paid < 500 || tw.cover.suspended < 50 {
		t.Fatalf("the burst did not reach the cases it is for: %d events, %+v", tw.events, tw.cover)
	}
}

// The cost of a pass is linear in the entries due. With one write of the list per charge
// the pass over this many entries allocated about 1.7 GiB (and took seconds); one write
// per day it allocates about 150 MiB. The bound sits between the two, so a pass that
// goes back to a write per charge fails here.
func TestSubscriptionSettlementAllocatesInProportionToTheEntriesDue(t *testing.T) {
	const due = 8000
	fx := newSameDayFixture(t, subscriptions.Config{MaxRetries: 5, RetryIntervalSeconds: 3600})
	start := time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC)
	fx.setBalance(fx.payer, due*10) // every charge succeeds and is scheduled thirty days on
	for i := 0; i < due; i++ {
		fx.subscribe(start, 1, 30*86400)
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fx.settle(start)
	runtime.ReadMemStats(&after)
	got := (after.TotalAlloc - before.TotalAlloc) >> 20
	t.Logf("a pass over %d entries due at once allocated %d MiB", due, got)
	if got > 400 {
		t.Fatalf("a pass over %d entries due on one day allocated %d MiB; the pass must write each day's list once, not once per charge", due, got)
	}
	// And every charge was made and re-scheduled onto the same later day.
	next := start.Add(30 * 24 * time.Hour)
	if scheduled := fx.dueOn(next); len(scheduled) != due {
		t.Fatalf("%d charges were scheduled for the next cycle, want %d", len(scheduled), due)
	}
}

package auth

import (
	"context"
	"encoding/hex"
	"math"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ledger PL-EXT-111 (bug-bounty report of Boys, 2026-11-27).
//
// The skew check took the absolute value of now.Sub(ts) by negation. time.Time.Sub
// saturates at the smallest duration for a time more than about 292 years ahead,
// and negating that value gives the same negative number, so the comparison with
// the allowed skew never fired: a signed request with a far-future timestamp was
// accepted, and the timestamp then became the key's last-seen mark, which refused
// every later request of that key until the clock caught up.

const yearSeconds = int64(365*24*3600 + 6*3600)

func farTimestamps(now time.Time) map[string]int64 {
	n := now.Unix()
	return map[string]int64{
		"3 years ahead":      n + 3*yearSeconds,
		"290 years ahead":    n + 290*yearSeconds,
		"300 years ahead":    n + 300*yearSeconds,
		"1000 years ahead":   n + 1000*yearSeconds,
		"largest timestamp":  math.MaxInt64,
		"a third of the max": math.MaxInt64 / 3,
		"300 years behind":   n - 300*yearSeconds,
		"1000 years behind":  n - 1000*yearSeconds,
		"smallest timestamp": math.MinInt64,
		"a third of the min": math.MinInt64 / 3,
		"the unix epoch":     0,
		"a day ahead":        n + 86400,
		"a day behind":       n - 86400,
		"just past the skew": n + int64(maxAllowedTimestampSkew/time.Second) + 1,
		"just past, behind":  n - int64(maxAllowedTimestampSkew/time.Second) - 1,
		"35000 years ahead":  n + 1<<40,
	}
}

func TestATimestampOutsideTheSkewIsRefusedHoweverFarOut(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	for name, ts := range farTimestamps(now) {
		name, ts := name, ts
		t.Run(name, func(t *testing.T) {
			for _, read := range []bool{false, true} {
				auth := readTestAuthenticator(&now)
				var err error
				if read {
					_, err = auth.AuthenticateRead(signedRequest(http.MethodGet, ts, "n-"+name))
				} else {
					_, err = auth.Authenticate(signedRequest(http.MethodPost, ts, "n-"+name), nil)
				}
				if err == nil {
					t.Fatalf("read=%v: a timestamp of %d (now %d) was accepted", read, ts, now.Unix())
				}
				want := "timestamp outside allowed skew of 2m0s"
				if err.Error() != want {
					t.Fatalf("read=%v: error %q, want %q", read, err.Error(), want)
				}
			}
		})
	}
}

func TestAFarFutureTimestampDoesNotLockTheKeyOut(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	auth := readTestAuthenticator(&now)

	if _, err := auth.Authenticate(signedRequest(http.MethodPost, now.Unix()+300*yearSeconds, "far"), nil); err == nil {
		t.Fatalf("a timestamp 300 years ahead was accepted")
	}
	if _, err := auth.Authenticate(signedRequest(http.MethodPost, now.Unix(), "normal"), nil); err != nil {
		t.Fatalf("a normal request after the refused one: %v", err)
	}
	now = now.Add(time.Second)
	if _, err := auth.Authenticate(signedRequest(http.MethodPost, now.Unix(), "normal-2"), nil); err != nil {
		t.Fatalf("a second normal request: %v", err)
	}
}

// The edges are exactly the allowed skew, in both directions.
func TestTheSkewWindowIsExactlyTheAllowedSkew(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	edge := int64(maxAllowedTimestampSkew / time.Second)
	cases := []struct {
		name   string
		ts     int64
		accept bool
	}{
		{"exactly the skew ahead", now.Unix() + edge, true},
		{"one second past the skew ahead", now.Unix() + edge + 1, false},
		{"exactly the skew behind", now.Unix() - edge, true},
		{"one second past the skew behind", now.Unix() - edge - 1, false},
		{"now", now.Unix(), true},
	}
	for _, tc := range cases {
		auth := readTestAuthenticator(&now)
		_, err := auth.AuthenticateRead(signedRequest(http.MethodGet, tc.ts, "edge"))
		if tc.accept && err != nil {
			t.Errorf("%s: refused: %v", tc.name, err)
		}
		if !tc.accept && err == nil {
			t.Errorf("%s: accepted", tc.name)
		}
	}
}

// With the skew check switched off (a configured skew of 0 is replaced by the
// default, so build the case directly) nothing is refused for its distance.
func TestNoAllowedSkewMeansNoDistanceCheck(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	for _, ts := range []int64{now.Unix() + 300*yearSeconds, math.MinInt64, math.MaxInt64} {
		if timestampOutsideSkew(now, time.Unix(ts, 0).UTC(), 0) {
			t.Errorf("timestamp %d refused although no skew is configured", ts)
		}
	}
}

// ledger PL-EXT-111, the secondary point: the nonce check and the nonce record
// were two steps, so two copies of one signed request that arrive together could
// both be accepted. Exactly one of them may be.
func TestOneSignedRequestSentManyTimesAtOnceIsAcceptedOnce(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	const copies = 48
	for round := 0; round < 150; round++ {
		auth := readTestAuthenticator(&now)
		nonce := "dup-" + strconv.Itoa(round)
		var accepted int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < copies; i++ {
			req := signedRequest(http.MethodGet, now.Unix(), nonce)
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if _, err := auth.AuthenticateRead(req); err == nil {
					atomic.AddInt32(&accepted, 1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if accepted != 1 {
			t.Fatalf("round %d: %d of %d copies of one request were accepted, want exactly 1", round, accepted, copies)
		}
	}
}

// slowPersistence checks and records in two steps with a pause between them, as a
// store that is not atomic would (the LevelDB one reads, then writes).
type slowPersistence struct {
	mu      sync.Mutex
	records map[string]bool
}

func (s *slowPersistence) EnsureNonce(ctx context.Context, record NonceRecord) (bool, error) {
	key := record.APIKey + "|" + record.Timestamp + "|" + record.Nonce
	s.mu.Lock()
	existed := s.records[key]
	s.mu.Unlock()
	time.Sleep(5 * time.Millisecond)
	s.mu.Lock()
	s.records[key] = true
	s.mu.Unlock()
	return existed, nil
}

func (s *slowPersistence) RecentNonces(ctx context.Context, cutoff time.Time) ([]NonceRecord, error) {
	return nil, nil
}

func (s *slowPersistence) PruneNonces(ctx context.Context, cutoff time.Time) error { return nil }

func TestOneSignedRequestIsAcceptedOnceEvenWithANonAtomicStore(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	backend := &slowPersistence{records: map[string]bool{}}
	auth := NewAuthenticator(map[string]string{"partner": "secret"}, 2*time.Minute, 5*time.Minute, 16, func() time.Time { return now }, backend)
	const copies = 12
	var accepted int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < copies; i++ {
		req := signedRequest(http.MethodGet, now.Unix(), "slow")
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := auth.AuthenticateRead(req); err == nil {
				atomic.AddInt32(&accepted, 1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if accepted != 1 {
		t.Fatalf("%d of %d copies were accepted, want exactly 1", accepted, copies)
	}
}

// Requests of different keys do not wait for each other's store.
func TestAStoreThatIsSlowForOneKeyDoesNotHoldUpAnother(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	block := make(chan struct{})
	backend := &gatedPersistence{gate: block, onlyKey: "slowkey"}
	auth := NewAuthenticator(map[string]string{"slowkey": "secret", "partner": "secret"}, 2*time.Minute, 5*time.Minute, 16, func() time.Time { return now }, backend)

	slowDone := make(chan error, 1)
	go func() {
		req := signedRequest(http.MethodGet, now.Unix(), "a")
		req.Header.Set(HeaderAPIKey, "slowkey")
		ts := strconv.FormatInt(now.Unix(), 10)
		req.Header.Set(HeaderSignature, hexSig("secret", ts, "a", req))
		_, err := auth.AuthenticateRead(req)
		slowDone <- err
	}()
	time.Sleep(50 * time.Millisecond)
	otherDone := make(chan error, 1)
	go func() {
		_, err := auth.AuthenticateRead(signedRequest(http.MethodGet, now.Unix(), "b"))
		otherDone <- err
	}()
	select {
	case err := <-otherDone:
		if err != nil {
			t.Fatalf("the other key: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("a request of another key waited for the slow key's store")
	}
	close(block)
	if err := <-slowDone; err != nil {
		t.Fatalf("the slow key's request: %v", err)
	}
}

type gatedPersistence struct {
	gate    chan struct{}
	onlyKey string
}

func (g *gatedPersistence) EnsureNonce(ctx context.Context, record NonceRecord) (bool, error) {
	if record.APIKey == g.onlyKey {
		<-g.gate
	}
	return false, nil
}

func (g *gatedPersistence) RecentNonces(ctx context.Context, cutoff time.Time) ([]NonceRecord, error) {
	return nil, nil
}

func (g *gatedPersistence) PruneNonces(ctx context.Context, cutoff time.Time) error { return nil }

func hexSig(secret, ts, nonce string, req *http.Request) string {
	return hex.EncodeToString(ComputeSignature(secret, ts, nonce, req.Method, CanonicalRequestPath(req), nil))
}

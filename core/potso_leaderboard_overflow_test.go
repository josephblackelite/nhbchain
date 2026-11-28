package core

import (
	"fmt"
	"math"
	"testing"
)

// ledger PL-EXT-109 (bug-bounty report of apienz, 2026-11-27): potso_leaderboard
// took offset and limit from the caller and compared offset+limit with the list
// length. With a limit near the largest int the sum wraps to a negative number,
// the comparison is true and entries[offset:end] panics. The page now ends where
// the list ends, without adding the two numbers.
func TestPotsoLeaderboardHugeLimitReturnsTheRestOfTheList(t *testing.T) {
	node := newTestNode(t)
	fillPotsoLeaderboard(t, node, 3, 5)
	commitFixture(t, node)

	cases := []struct {
		offset, limit, want int
	}{
		{1, math.MaxInt, 4},     // the reported request: offset 1, limit 9223372036854775807
		{1, math.MaxInt - 1, 4}, // the sum is exactly the largest int plus zero
		{0, math.MaxInt, 5},
		{4, math.MaxInt, 1},
		{2, math.MaxInt - 2, 3}, // the largest sum that does not wrap
		{2, math.MaxInt - 1, 3}, // the smallest sum that wraps
		{2, math.MaxInt - 3, 3},
		{3, math.MaxInt, 2},
		{1, 2, 2}, // an ordinary page keeps its size
		{1, 3, 3}, // a page that is one short of the rest
		{1, 4, 4}, // a page that is exactly the rest
		{1, 5, 4}, // a page longer than the rest
		{2, 4, 3}, // a limit below the list length but past the end
		{3, 3, 2},
		{2, 0, 3},  // a limit of 0 still means no limit
		{0, 0, 5},  // and so does no offset
		{5, 10, 0}, // an offset at the end gives an empty page
		{9, math.MaxInt, 0},
	}
	for _, tc := range cases {
		tc := tc
		name := fmt.Sprintf("offset %d limit %d", tc.offset, tc.limit)
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%s: PotsoLeaderboard panicked: %v", name, r)
				}
			}()
			_, total, rows, err := node.PotsoLeaderboard(3, tc.offset, tc.limit)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				return
			}
			if total != 5 {
				t.Errorf("%s: total %d, want 5", name, total)
			}
			if len(rows) != tc.want {
				t.Errorf("%s: %d rows, want %d", name, len(rows), tc.want)
			}
		}()
	}
}

// A negative offset or limit from the caller is still read as 0.
func TestPotsoLeaderboardNegativeArgumentsAreZero(t *testing.T) {
	node := newTestNode(t)
	fillPotsoLeaderboard(t, node, 3, 5)
	commitFixture(t, node)

	_, _, rows, err := node.PotsoLeaderboard(3, -7, -9)
	if err != nil || len(rows) != 5 {
		t.Fatalf("negative offset and limit: %d rows, error %v; want all 5 rows", len(rows), err)
	}
	_, _, rows, err = node.PotsoLeaderboard(3, math.MinInt, math.MaxInt)
	if err != nil || len(rows) != 5 {
		t.Fatalf("smallest offset, largest limit: %d rows, error %v; want all 5 rows", len(rows), err)
	}
}

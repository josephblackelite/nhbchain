package core

import "testing"

// PL-BC-P (C3): bridge_getStatus reported the bridge as active as soon as its activation height was configured, not
// from that height. It must follow the same predicate the transaction handlers use.
func TestBridgeStatusActiveFollowsTheHeight(t *testing.T) {
	for _, tc := range []struct {
		name       string
		activation uint64
		height     uint64
		want       bool
	}{
		{"setting off", 0, 500, false},
		{"one block below the height", 100, 99, false},
		{"at the height", 100, 100, true},
		{"above the height", 100, 5_000, true},
	} {
		f := newBCFixture(t, BridgeSettings{ActivationHeight: tc.activation}, AmmSettings{})
		f.atHeight(tc.height)
		view, err := f.sp.BridgeStatus()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if view.Active != tc.want {
			t.Fatalf("%s: Active = %v, want %v", tc.name, view.Active, tc.want)
		}
		if view.ActivationHeight != tc.activation {
			t.Fatalf("%s: ActivationHeight = %d, want the configured %d", tc.name, view.ActivationHeight, tc.activation)
		}
	}
}

package config_test

import (
	"regexp"
	"strings"
	"testing"
)

// The values a node starts with when it is made from this tree (config.toml, the
// production template, the helm values) must be the ones the live validators run,
// and cmd/nhb-snapshot/pins.go is the list of those values the join check
// enforces. A setting that is switched on at a height on the live validators but
// left at 0 here is the case that made a joiner diverge at the first purchase at
// the scaled price (ledger PL-EXT-151). These tests keep the files from
// disagreeing with the pins, and the tokenomics document from stating a live value
// the files do not carry.

var pinLine = regexp.MustCompile(`(?m)^\s*\{"([a-z]*)", "([A-Za-z0-9]+)", (\d+)\},\s*$`)

// shippedPins reads the pinned settings out of pins.go: table.key (or key) to the
// number.
func shippedPins(t *testing.T) map[string]string {
	t.Helper()
	src := string(readRepoFile(t, "cmd/nhb-snapshot/pins.go"))
	start := strings.Index(src, "var liveChainRules")
	if start < 0 {
		t.Fatalf("pins.go: liveChainRules not found")
	}
	end := strings.Index(src[start:], "\n}\n")
	if end < 0 {
		t.Fatalf("pins.go: the end of liveChainRules not found")
	}
	pins := make(map[string]string)
	for _, m := range pinLine.FindAllStringSubmatch(src[start:start+end], -1) {
		name := m[2]
		if m[1] != "" {
			name = m[1] + "." + m[2]
		}
		pins[name] = m[3]
	}
	if len(pins) < 50 {
		t.Fatalf("pins.go: only %d pinned settings were read", len(pins))
	}
	return pins
}

func valuesOf(file []byte, key string) []string {
	var out []string
	for _, m := range regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(key) + `\s*=\s*(\d+)\s*$`).FindAllSubmatch(file, -1) {
		out = append(out, string(m[1]))
	}
	return out
}

func TestShippedFilesCarryTheValuesOfThePins(t *testing.T) {
	pins := shippedPins(t)
	files := []struct{ name string }{
		{"config.toml"},
		{"config/prod.toml"},
		{"deploy/helm/values/prod/consensusd.yaml"},
	}
	for _, file := range files {
		body := readRepoFile(t, file.name)
		for name, want := range pins {
			key := name
			if i := strings.LastIndex(name, "."); i >= 0 {
				key = name[i+1:]
			}
			got := valuesOf(body, key)
			if len(got) == 0 {
				// A setting left out of a file is the default, 0.
				if want != "0" {
					t.Errorf("%s does not set %s, the pin (what the live validators run) is %s", file.name, name, want)
				}
				continue
			}
			for _, g := range got {
				if g != want {
					t.Errorf("%s sets %s to %s, the pin (what the live validators run) is %s", file.name, name, g, want)
				}
			}
		}
	}
}

// The tokenomics document says from which block, and with which factor, the curve
// is scaled. If it says so the shipped files must carry exactly those numbers.
func TestTokenomicsDocumentAndShippedFilesAgreeOnTheCurveScale(t *testing.T) {
	doc := string(readRepoFile(t, "docs/tokenomics/tokenomics.md"))
	live := regexp.MustCompile(`From block ([0-9][0-9,]*) \(factor ([0-9]+), live\)`).FindStringSubmatch(doc)
	if live == nil {
		t.Skip("the tokenomics document does not say that the curve scale is live (the public copy does)")
	}
	height, factor := live[1], live[2]
	wantHeight := strings.ReplaceAll(height, ",", "")
	for _, file := range []string{"config.toml", "config/prod.toml", "deploy/helm/values/prod/consensusd.yaml"} {
		body := readRepoFile(t, file)
		if got := valuesOf(body, "ZNHBCurveScaleActivationHeight"); len(got) != 1 || got[0] != wantHeight {
			t.Errorf("%s: ZNHBCurveScaleActivationHeight is %v, the tokenomics document says block %s", file, got, wantHeight)
		}
		if got := valuesOf(body, "ZNHBCurveScaleFactor"); len(got) != 1 || got[0] != factor {
			t.Errorf("%s: ZNHBCurveScaleFactor is %v, the tokenomics document says factor %s", file, got, factor)
		}
	}
}

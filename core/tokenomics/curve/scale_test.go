package curve

import (
	"math/big"
	"testing"
)

// PL-BC-E: Scaled is the same curve with every price times a whole factor, exactly.

func TestScaledIsExactlyFactorTimesTheBaseTable(t *testing.T) {
	base := Default()
	scaled := base.Scaled(10)

	if scaled.TrancheCount != base.TrancheCount || scaled.TrancheSize.Cmp(base.TrancheSize) != 0 {
		t.Fatalf("the shape of the curve changed: %d tranches of %s, want %d of %s", scaled.TrancheCount, scaled.TrancheSize, base.TrancheCount, base.TrancheSize)
	}
	if scaled.SalePoolCapWei().Cmp(base.SalePoolCapWei()) != 0 {
		t.Fatalf("the Sale Pool changed: %s, want %s", scaled.SalePoolCapWei(), base.SalePoolCapWei())
	}
	ten := big.NewRat(10, 1)
	for i := uint64(0); i < base.TrancheCount; i++ {
		b, _ := base.TranchePrice(i)
		s, err := scaled.TranchePrice(i)
		if err != nil {
			t.Fatalf("tranche %d: %v", i, err)
		}
		if want := new(big.Rat).Mul(b, ten); s.Cmp(want) != 0 {
			t.Fatalf("tranche %d priced %s, want exactly ten times %s", i, s.FloatString(30), b.FloatString(30))
		}
	}
	if want := big.NewRat(5, 10); scaled.P0.Cmp(want) != 0 {
		t.Fatalf("P0 = %s, want 0.5", scaled.P0.FloatString(6))
	}
	if want := new(big.Rat).Mul(base.TerminalPrice(), ten); scaled.TerminalPrice().Cmp(want) != 0 {
		t.Fatalf("terminal price = %s, want exactly ten times the base %s", scaled.TerminalPrice().FloatString(30), base.TerminalPrice().FloatString(30))
	}
	if _, err := scaled.TranchePrice(scaled.TrancheCount); err != ErrTrancheOutOfRange {
		t.Fatalf("a tranche past the last must stay out of range, got %v", err)
	}
}

// The first tranche at $0.50 and the last just under $10.00: the numbers the owner named.
func TestScaledByTenStartsAtFiftyCentsAndEndsJustUnderTenDollars(t *testing.T) {
	scaled := Default().Scaled(10)
	first, _ := scaled.TranchePrice(0)
	if first.Cmp(big.NewRat(1, 2)) != 0 {
		t.Fatalf("first tranche = %s, want 0.5", first.FloatString(18))
	}
	last, _ := scaled.TranchePrice(scaled.TrancheCount - 1)
	ten := big.NewRat(10, 1)
	if last.Cmp(ten) >= 0 || last.Cmp(big.NewRat(99, 10)) < 0 {
		t.Fatalf("last tranche = %s, want just under 10", last.FloatString(18))
	}
	// The tranche the live sale is on (index 103) is $0.50973609... after the scale: the 0.51 the site shows.
	live, _ := scaled.TranchePrice(103)
	if got := live.FloatString(2); got != "0.51" {
		t.Fatalf("tranche 103 = %s, want 0.51 to two places", live.FloatString(18))
	}
}

// Cost across tranche boundaries stays exactly path-independent, and is exactly the base cost times the factor.
func TestScaledCostIsFactorTimesBaseAndPathIndependent(t *testing.T) {
	base, scaled := Default(), Default().Scaled(10)
	whole := func(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), weiPerWholeToken) }
	a, b, c := whole(49_990), whole(50_010), whole(160_000) // a to b crosses the first boundary, b to c crosses three more

	for _, rng := range [][2]*big.Int{{a, b}, {b, c}, {a, c}, {big.NewInt(0), whole(800_000_000)}} {
		bc, err := base.Cost(rng[0], rng[1])
		if err != nil {
			t.Fatal(err)
		}
		sc, err := scaled.Cost(rng[0], rng[1])
		if err != nil {
			t.Fatal(err)
		}
		if want := new(big.Rat).Mul(bc, big.NewRat(10, 1)); sc.Cmp(want) != 0 {
			t.Fatalf("cost %s..%s = %s, want exactly ten times %s", rng[0], rng[1], sc.FloatString(18), bc.FloatString(18))
		}
	}
	ab, _ := scaled.Cost(a, b)
	bcost, _ := scaled.Cost(b, c)
	ac, _ := scaled.Cost(a, c)
	if sum := new(big.Rat).Add(ab, bcost); sum.Cmp(ac) != 0 {
		t.Fatalf("splitting changed the cost: %s + %s != %s", ab.FloatString(18), bcost.FloatString(18), ac.FloatString(18))
	}
}

// The budget inverse still buys exactly what the budget pays for, at the scaled price.
func TestScaledInvertByBudgetBuysAFactorFewerTokens(t *testing.T) {
	base, scaled := Default(), Default().Scaled(10)
	c0 := new(big.Int).Mul(big.NewInt(5_183_475), weiPerWholeToken)
	// $100 buys a few thousand tokens at the base price: inside tranche 103, which holds 16,525 more from c0,
	// so neither the base nor the scaled purchase crosses a boundary and the two are exactly one factor apart.
	budget := big.NewRat(100, 1)

	bg, _, err := base.InvertByBudget(c0, budget)
	if err != nil {
		t.Fatal(err)
	}
	sg, spent, err := scaled.InvertByBudget(c0, budget)
	if err != nil {
		t.Fatal(err)
	}
	if spent.Cmp(budget) > 0 {
		t.Fatalf("spent %s of a budget of %s", spent.FloatString(18), budget.FloatString(2))
	}
	// Ten times the price buys a tenth of the tokens, to the last wei (floor of a floor over ten is the floor over ten).
	if tenth := new(big.Int).Quo(bg, big.NewInt(10)); tenth.Cmp(sg) != 0 {
		t.Fatalf("scaled budget bought %s, want exactly a tenth of %s = %s", sg, bg, tenth)
	}
	// And the cost of what it bought is within the budget.
	cost, _ := scaled.Cost(c0, new(big.Int).Add(c0, sg))
	if cost.Cmp(budget) > 0 {
		t.Fatalf("what it bought costs %s, more than the budget", cost.FloatString(18))
	}
}

// Scaled builds a new table: the base curve is not touched, and an unusable factor is no scale at all.
func TestScaledLeavesTheBaseAloneAndRefusesNonsenseFactors(t *testing.T) {
	base := Default()
	before, _ := base.TranchePrice(0)
	beforeStr := before.FloatString(40)
	_ = base.Scaled(10)
	_ = DefaultScaled(10)
	after, _ := Default().TranchePrice(0)
	if after.FloatString(40) != beforeStr {
		t.Fatalf("scaling changed the base curve: %s -> %s", beforeStr, after.FloatString(40))
	}
	if Default().P0.Cmp(big.NewRat(5, 100)) != 0 {
		t.Fatalf("the base P0 moved: %s", Default().P0.FloatString(6))
	}

	for _, f := range []uint64{0, 1, MaxScaleFactor + 1, ^uint64(0)} {
		got := base.Scaled(f)
		if p, _ := got.TranchePrice(0); p.Cmp(before) != 0 {
			t.Fatalf("factor %d must leave the curve alone, tranche 0 is %s", f, p.FloatString(6))
		}
		if ScaleFactorValid(f) {
			t.Fatalf("factor %d must not be valid", f)
		}
		dflt := DefaultScaled(f)
		if p, _ := dflt.TranchePrice(0); p.Cmp(before) != 0 {
			t.Fatalf("DefaultScaled(%d) must be the base curve, tranche 0 is %s", f, p.FloatString(6))
		}
	}
	for _, f := range []uint64{2, 10, MaxScaleFactor} {
		if !ScaleFactorValid(f) {
			t.Fatalf("factor %d must be valid", f)
		}
	}
	// A scale of a scale multiplies, never rounds: 10 then 3 is 30.
	thirty := base.Scaled(10).Scaled(3)
	if p, _ := thirty.TranchePrice(0); p.Cmp(big.NewRat(3, 2)) != 0 {
		t.Fatalf("10 then 3 gave tranche 0 = %s, want 1.5", p.FloatString(6))
	}
	if want := new(big.Rat).Mul(base.TerminalPrice(), big.NewRat(30, 1)); thirty.TerminalPrice().Cmp(want) != 0 {
		t.Fatalf("terminal of a double scale = %s, want thirty times the base", thirty.TerminalPrice().FloatString(18))
	}
}

// The cache hands back the same table each time and one factor never leaks into another.
func TestDefaultScaledIsCachedPerFactor(t *testing.T) {
	a, b := DefaultScaled(10), DefaultScaled(10)
	if &a.prices[0] != &b.prices[0] {
		t.Fatalf("the same factor must reuse one table")
	}
	two := DefaultScaled(2)
	p10, _ := a.TranchePrice(0)
	p2, _ := two.TranchePrice(0)
	if p10.Cmp(big.NewRat(1, 2)) != 0 || p2.Cmp(big.NewRat(1, 10)) != 0 {
		t.Fatalf("factor 10 gives %s and factor 2 gives %s for tranche 0", p10.FloatString(6), p2.FloatString(6))
	}
}

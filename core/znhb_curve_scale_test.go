package core

import (
	"math/big"
	"strings"
	"testing"
	"time"

	nhbstate "nhbchain/core/state"
	"nhbchain/core/tokenomics/curve"
)

// PL-BC-E: the treasury curve can be scaled by a whole factor from a chain height. These tests
// drive the real applyBuyZNHB, the quote, the tokenomics read and the buyback's curve price.

const curveScaleHeight = 100

var curveScaleRules = ValidatorRules{ZNHBCurveScaleActivationHeight: curveScaleHeight, ZNHBCurveScaleFactor: 10}

// baseCost is what the unscaled curve charges for the interval, rounded the way the sale rounds, times factor.
func baseCostTimes(t *testing.T, factor int64, c0, c1 *big.Int) *big.Int {
	t.Helper()
	cost, err := curve.Default().Cost(c0, c1)
	if err != nil {
		t.Fatalf("cost: %v", err)
	}
	return curve.RoundCostUp(new(big.Rat).Mul(cost, big.NewRat(factor, 1)))
}

func cumulativeSold(t *testing.T, e *saleRefEnv) *big.Int {
	t.Helper()
	got, err := nhbstate.NewManager(e.sp.Trie).ZNHBCumulativeSaleDistributed()
	if err != nil {
		t.Fatalf("cumulative: %v", err)
	}
	return new(big.Int).Set(got)
}

func TestValidateZNHBCurveScale(t *testing.T) {
	for _, tc := range []struct {
		name          string
		height, scale uint64
		wantErr       string
	}{
		{"both off, the live state", 0, 0, ""},
		{"a usable pair", 100, 10, ""},
		{"the smallest factor", 100, 2, ""},
		{"the largest factor", 100, curve.MaxScaleFactor, ""},
		{"a factor with no height", 0, 10, "would never apply"},
		{"a height with no factor", 100, 0, "whole number from 2"},
		{"a factor of one", 100, 1, "whole number from 2"},
		{"a factor above the largest", 100, curve.MaxScaleFactor + 1, "whole number from 2"},
	} {
		err := ValidateZNHBCurveScale(ValidatorRules{ZNHBCurveScaleActivationHeight: tc.height, ZNHBCurveScaleFactor: tc.scale})
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("%s: unexpected refusal: %v", tc.name, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%s: got %v, want a refusal that says %q", tc.name, err, tc.wantErr)
		}
	}
}

func TestCurveParamsAtFlipsAtTheHeightAndNeverBefore(t *testing.T) {
	first := func(p curve.Params) string {
		price, _ := p.TranchePrice(0)
		return price.FloatString(2)
	}
	for _, tc := range []struct {
		name   string
		rules  ValidatorRules
		height uint64
		want   string
	}{
		{"rule off", ValidatorRules{}, 1_000_000, "0.05"},
		{"before the height", curveScaleRules, curveScaleHeight - 1, "0.05"},
		{"at the height", curveScaleRules, curveScaleHeight, "0.50"},
		{"after the height", curveScaleRules, curveScaleHeight + 1, "0.50"},
		{"a height with a factor of one", ValidatorRules{ZNHBCurveScaleActivationHeight: 100, ZNHBCurveScaleFactor: 1}, 200, "0.05"},
		{"a height with no factor", ValidatorRules{ZNHBCurveScaleActivationHeight: 100}, 200, "0.05"},
		{"a height with a factor too large", ValidatorRules{ZNHBCurveScaleActivationHeight: 100, ZNHBCurveScaleFactor: curve.MaxScaleFactor + 1}, 200, "0.05"},
		{"a factor with no height", ValidatorRules{ZNHBCurveScaleFactor: 10}, 200, "0.05"},
	} {
		if got := first(curveParamsAt(tc.rules, tc.height)); got != tc.want {
			t.Errorf("%s: tranche 0 priced %s at height %d, want %s", tc.name, got, tc.height, tc.want)
		}
	}
}

// A buy in the block before the height pays the base curve; the same buy in the block at the height pays
// exactly ten times what the base curve asks for the same tokens from the same position.
func TestApplyBuyZNHB_ChargesFactorTimesFromTheHeight(t *testing.T) {
	e := newSaleRefEnv(t, curveScaleRules)
	oneThousand := wholeToWei(1000)

	before := e.buyerNHB(t)
	if err := e.buy(t, curveScaleHeight-1, saleRefStart, 1000, 100_000); err != nil {
		t.Fatalf("buy before the height: %v", err)
	}
	paid1 := new(big.Int).Sub(before, e.buyerNHB(t))
	if want := baseCostTimes(t, 1, big.NewInt(0), oneThousand); paid1.Cmp(want) != 0 {
		t.Fatalf("before the height the buyer paid %s, want the base curve's %s", paid1, want)
	}

	before = e.buyerNHB(t)
	if err := e.buy(t, curveScaleHeight, saleRefStart.Add(time.Second), 1000, 100_000); err != nil {
		t.Fatalf("buy at the height: %v", err)
	}
	paid2 := new(big.Int).Sub(before, e.buyerNHB(t))
	if want := baseCostTimes(t, 10, oneThousand, wholeToWei(2000)); paid2.Cmp(want) != 0 {
		t.Fatalf("at the height the buyer paid %s, want ten times the base curve's cost from that position, %s", paid2, want)
	}
	if ratio := new(big.Rat).SetFrac(paid2, paid1); ratio.Cmp(big.NewRat(10, 1)) < 0 || ratio.Cmp(big.NewRat(1001, 100)) > 0 {
		t.Fatalf("the second thousand cost %s times the first, want ten and a hair (the next price step)", ratio.FloatString(6))
	}

	// What was bought is the same either way: the amount asked, the counter advanced by it, nothing else moved.
	if got := e.buyerZNHB(t); got.Cmp(wholeToWei(2000)) != 0 {
		t.Fatalf("the buyer holds %s ZNHB, want 2000 whole", got)
	}
	if got := cumulativeSold(t, e); got.Cmp(wholeToWei(2000)) != 0 {
		t.Fatalf("cumulative sold = %s, want 2000 whole: the scale must not touch the counter", got)
	}
	pool, _ := nhbstate.NewManager(e.sp.Trie).ZNHBSalePoolBalance()
	if want := new(big.Int).Sub(znhbExpectedSalePoolWei, wholeToWei(2000)); pool.Cmp(want) != 0 {
		t.Fatalf("sale pool = %s, want %s", pool, want)
	}
}

// A purchase that starts below a tranche boundary and ends above it is blended the same way, only at ten times.
func TestApplyBuyZNHB_ScaleBlendsAcrossATrancheBoundary(t *testing.T) {
	e := newSaleRefEnv(t, curveScaleRules)
	if err := e.buy(t, curveScaleHeight-1, saleRefStart, 49_999, 100_000); err != nil {
		t.Fatalf("buy up to one token below the first boundary: %v", err)
	}
	c0 := wholeToWei(49_999)
	before := e.buyerNHB(t)
	if err := e.buy(t, curveScaleHeight, saleRefStart.Add(time.Second), 2, 100_000); err != nil {
		t.Fatalf("buy across the boundary: %v", err)
	}
	paid := new(big.Int).Sub(before, e.buyerNHB(t))
	if want := baseCostTimes(t, 10, c0, new(big.Int).Add(c0, wholeToWei(2))); paid.Cmp(want) != 0 {
		t.Fatalf("a purchase across the boundary cost %s, want ten times the blended base cost, %s", paid, want)
	}
}

// A buyer who holds a quote struck before the height and sends it after is refused on price, not charged ten
// times with nothing said: the chain keeps the slippage cap exactly as it was, and nothing is written.
func TestApplyBuyZNHB_ARefusedBuyAtTheNewPriceWritesNothing(t *testing.T) {
	e := newSaleRefEnv(t, curveScaleRules)
	oldQuote := baseCostTimes(t, 1, big.NewInt(0), wholeToWei(1000))
	nhbBefore, znhbBefore, soldBefore := e.buyerNHB(t), e.buyerZNHB(t), cumulativeSold(t, e)

	// the helper takes whole NHB; the cap here is the old quote in wei, so the transaction is built here
	e.sp.BeginBlock(curveScaleHeight, saleRefStart)
	defer e.sp.EndBlock()
	account, err := e.sp.getAccount(e.buyerAdr)
	if err != nil {
		t.Fatalf("buyer: %v", err)
	}
	tx := buyZNHBTx(t, account.Nonce, wholeToWei(1000), oldQuote)
	if err := tx.Sign(e.buyer.PrivateKey); err != nil {
		t.Fatalf("sign: %v", err)
	}
	err = e.sp.ApplyTransaction(tx)
	if err == nil || !strings.Contains(err.Error(), "price moved") {
		t.Fatalf("a buy capped at the old quote must be refused on price after the height, got %v", err)
	}
	if e.buyerNHB(t).Cmp(nhbBefore) != 0 || e.buyerZNHB(t).Cmp(znhbBefore) != 0 || cumulativeSold(t, e).Cmp(soldBefore) != 0 {
		t.Fatalf("a refused buy changed state")
	}
}

// A pair of settings the node would refuse to start with must still never reach a price if it did get here.
func TestApplyBuyZNHB_AnUnusableScaleChargesTheBaseCurve(t *testing.T) {
	for _, rules := range []ValidatorRules{
		{ZNHBCurveScaleActivationHeight: curveScaleHeight, ZNHBCurveScaleFactor: 1},
		{ZNHBCurveScaleActivationHeight: curveScaleHeight, ZNHBCurveScaleFactor: 0},
		{ZNHBCurveScaleActivationHeight: curveScaleHeight, ZNHBCurveScaleFactor: curve.MaxScaleFactor + 1},
		{ZNHBCurveScaleActivationHeight: 0, ZNHBCurveScaleFactor: 10},
		{},
	} {
		e := newSaleRefEnv(t, rules)
		before := e.buyerNHB(t)
		if err := e.buy(t, curveScaleHeight+50, saleRefStart, 1000, 100_000); err != nil {
			t.Fatalf("%+v: buy: %v", rules, err)
		}
		paid := new(big.Int).Sub(before, e.buyerNHB(t))
		if want := baseCostTimes(t, 1, big.NewInt(0), wholeToWei(1000)); paid.Cmp(want) != 0 {
			t.Fatalf("%+v: paid %s, want the base curve's %s", rules, paid, want)
		}
	}
}

// The read the site prices from and the quote a wallet caps its buy by both describe the NEXT block, so
// they flip in the block before the first scaled one, and they agree with what the buy then charges.
func TestZNHBTokenomicsStateAndQuoteFollowTheScale(t *testing.T) {
	node := newZNHBRPCTestNode(t)
	oneZNHB := wholeToWei(1)

	state, err := node.GetZNHBTokenomicsState()
	if err != nil || state.CurveScale != nil || state.CurrentTranchePrice != "0.050000000000000000" {
		t.Fatalf("rule not set: state %+v err %v", state, err)
	}

	next := node.nextBlockHeight()
	node.SetValidatorRules(ValidatorRules{ZNHBCurveScaleActivationHeight: next, ZNHBCurveScaleFactor: 10})
	state, err = node.GetZNHBTokenomicsState()
	if err != nil || state.CurveScale == nil {
		t.Fatalf("rule set: state %+v err %v", state, err)
	}
	if !state.CurveScale.Active || state.CurveScale.Factor != 10 || state.CurveScale.ActivationHeight != next {
		t.Fatalf("scale state: %+v", state.CurveScale)
	}
	if state.CurrentTranchePrice != "0.500000000000000000" {
		t.Fatalf("the price the next block charges is %s, want 0.5", state.CurrentTranchePrice)
	}
	quote, err := node.QuoteBuyZNHB(oneZNHB)
	if err != nil || quote.EffectiveRate != "0.500000000000000000" {
		t.Fatalf("quote %+v err %v, want an effective rate of 0.5", quote, err)
	}

	node.SetValidatorRules(ValidatorRules{ZNHBCurveScaleActivationHeight: next + 1, ZNHBCurveScaleFactor: 10})
	state, _ = node.GetZNHBTokenomicsState()
	if state.CurveScale == nil || state.CurveScale.Active || state.CurrentTranchePrice != "0.050000000000000000" {
		t.Fatalf("set but one block away: %+v price %s", state.CurveScale, state.CurrentTranchePrice)
	}
	if quote, _ = node.QuoteBuyZNHB(oneZNHB); quote.EffectiveRate != "0.050000000000000000" {
		t.Fatalf("one block away the quote is %s, want 0.05", quote.EffectiveRate)
	}
}

// The curve price the buyback's highest price is taken from is the scaled one from the height.
func TestBuybackCurvePriceFollowsTheScale(t *testing.T) {
	e := newSaleRefEnv(t, curveScaleRules)
	manager := nhbstate.NewManager(e.sp.Trie)
	for _, tc := range []struct {
		height uint64
		want   string
	}{{curveScaleHeight - 1, "0.05"}, {curveScaleHeight, "0.50"}, {curveScaleHeight + 7, "0.50"}} {
		e.sp.BeginBlock(tc.height, saleRefStart)
		price, err := e.sp.currentZNHBCurvePrice(manager)
		e.sp.EndBlock()
		if err != nil {
			t.Fatalf("height %d: %v", tc.height, err)
		}
		if got := price.FloatString(2); got != tc.want {
			t.Fatalf("height %d: the buyback's curve price is %s, want %s", tc.height, got, tc.want)
		}
	}
}

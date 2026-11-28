package core

import (
	"testing"
	"time"
)

// PL-BC-E, the second sale path: the swap voucher mint holds its USD budget to the curve's price, so from the
// height of the scale a voucher struck at the old price is refused instead of minting at a tenth of the new one,
// and one struck at the new price mints. These run real voucher submissions through the node (submit, build a
// block, commit) like the PL-BC-D tests in sale_reference_voucher_test.go. The test node's first block is height 1.

var (
	curveScaleOnRules  = ValidatorRules{ZNHBCurveScaleActivationHeight: 1, ZNHBCurveScaleFactor: 10}
	curveScaleFarRules = ValidatorRules{ZNHBCurveScaleActivationHeight: 1_000_000, ZNHBCurveScaleFactor: 10}
)

func TestCurveScaleVoucher_BeforeTheHeightAnOldPricedVoucherMints(t *testing.T) {
	// $100 at 0.05 per ZNHB = 2,000 ZNHB = the base curve's price; the scale is set but its height is far away.
	out := runSaleRefVoucher(t, curveScaleFarRules, 0, 0, time.Minute, "100.00", "0.05")
	if !out.minted() {
		t.Fatalf("before the height a voucher at the base curve's price was refused (%+v)", out)
	}
}

func TestCurveScaleVoucher_AtTheHeightAnOldPricedVoucherIsRefused(t *testing.T) {
	// the same voucher in a block at the height: the curve now asks ten times as much for the 2,000 ZNHB
	out := runSaleRefVoucher(t, curveScaleOnRules, 0, 0, time.Minute, "100.00", "0.05")
	if out.minted() {
		t.Fatalf("a voucher struck at the old price minted after the scale (%+v)", out)
	}
}

func TestCurveScaleVoucher_AtTheHeightAVoucherAtTheNewPriceMints(t *testing.T) {
	// $1,000 at 0.50 per ZNHB = 2,000 ZNHB = ten times the base price, the scaled curve's price
	out := runSaleRefVoucher(t, curveScaleOnRules, 0, 0, time.Minute, "1000.00", "0.5")
	if !out.minted() {
		t.Fatalf("a voucher at the scaled curve's price was refused (%+v)", out)
	}
}

func TestCurveScaleVoucher_AVoucherBetweenTheTwoPricesIsRefused(t *testing.T) {
	// $500 at 0.25 per ZNHB = 2,000 ZNHB, half the scaled price: refused, never minted at a discount
	out := runSaleRefVoucher(t, curveScaleOnRules, 0, 0, time.Minute, "500.00", "0.25")
	if out.minted() {
		t.Fatalf("a voucher at half the scaled price minted (%+v)", out)
	}
}

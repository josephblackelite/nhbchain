package core

import (
	"fmt"

	"nhbchain/core/tokenomics/curve"
)

// The treasury curve can be scaled (ledger PL-BC-E).
//
// The Genesis Treasury Distribution Curve prices what the treasury sells from the Sale
// Pool: 16,000 tranches of 50,000 ZNHB, the first at $0.05 and the last just under $1.00.
// Its table is a constant of the code, so a different starting price cannot be reached by
// a vote or a setting; it takes a rule that every validator holds at the same height.
//
// From ZNHBCurveScaleActivationHeight (zero = off; the live validators run 3139000 and a
// factor of 10, and every node that follows the network must too) every price the curve
// names is its table times ZNHBCurveScaleFactor, exactly (curve.Params.Scaled): the direct
// purchase, the swap voucher mint's curve guard, the quote, the tokenomics state and the
// curve price the buyback's highest price is taken from. Nothing else moves: the amount
// sold, the tranche the sale is on, the Sale Pool and every balance are the same before
// and after, a unit already sold stays sold at the price it was sold at, and the
// tranche boundaries and the blend across them are the same. The next unit simply costs
// factor times what it would have.
//
// A chain rule: the same two values on every validator, above the chain tip, restarted
// together. Replay of any block below the height is byte-identical because below it
// curveParamsAt returns the unscaled curve, the one object every earlier release used.

// MaxZNHBCurveScaleFactor is the largest factor a rule may name.
const MaxZNHBCurveScaleFactor = curve.MaxScaleFactor

// ValidateZNHBCurveScale refuses a pair of settings that cannot be meant: a height with
// no usable factor (the price would silently not change, or change by a nonsense amount)
// or a factor with no height (a setting that does nothing and looks as if it does). Both
// zero means the rule is off and is fine for a node: it is not the state of the live
// network, which has the rule on (ledger PL-EXT-151).
func ValidateZNHBCurveScale(rules ValidatorRules) error {
	height, factor := rules.ZNHBCurveScaleActivationHeight, rules.ZNHBCurveScaleFactor
	switch {
	case height == 0 && factor == 0:
		return nil
	case height == 0:
		return fmt.Errorf("ZNHBCurveScaleFactor is %d but ZNHBCurveScaleActivationHeight is 0: the factor would never apply; set the height or clear the factor", factor)
	case !curve.ScaleFactorValid(factor):
		return fmt.Errorf("ZNHBCurveScaleActivationHeight is %d but ZNHBCurveScaleFactor is %d: it must be a whole number from 2 to %d", height, factor, MaxZNHBCurveScaleFactor)
	}
	return nil
}

// curveParamsAt is the curve a sale at height is priced by: the base curve below the
// rule's height (and always when the rule is off or its factor is not usable), the base
// curve times the factor from it.
func curveParamsAt(rules ValidatorRules, height uint64) curve.Params {
	if ruleActiveAt(rules.ZNHBCurveScaleActivationHeight, height) && curve.ScaleFactorValid(rules.ZNHBCurveScaleFactor) {
		return curve.DefaultScaled(rules.ZNHBCurveScaleFactor)
	}
	return curve.Default()
}

// curveParams is curveParamsAt for the block being executed.
func (sp *StateProcessor) curveParams() curve.Params {
	return curveParamsAt(sp.validatorRules, sp.blockHeight())
}

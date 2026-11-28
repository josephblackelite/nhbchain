package core

import "errors"

// classifyBridgeAmmError gives the bridge's and the pool's refusals their disposition (ledger PL-BC-C, PL-BC-B).
// Every error a transaction of these types can return is listed, so none of them falls to the default
// quarantine: a refusal that is a pure function of the transaction's own bytes and committed rules is pruned, one
// that a later block can undo (a balance, the escrow, the pool's reserves, the swap opening, a pause, a window, a
// waiting release not yet due) is skipped.
func classifyBridgeAmmError(err error) (proposalTxDisposition, bool) {
	switch {
	case errors.Is(err, ErrBridgeInvalidPayload),
		errors.Is(err, ErrBridgeAdminWallet),
		errors.Is(err, ErrBridgeAboveMax),
		errors.Is(err, ErrBridgeAboveMaxRelease),
		errors.Is(err, ErrBridgeNotGuardian),
		errors.Is(err, ErrBridgeBadSignatures),
		errors.Is(err, ErrBridgeAlreadyReleased),
		errors.Is(err, ErrAmmInvalidPayload),
		errors.Is(err, ErrAmmUnauthorized),
		errors.Is(err, ErrAmmAdminWallet):
		return proposalDispositionPrune, true
	case errors.Is(err, ErrBridgeInsufficientBalance),
		// A rotation can add a chain or a sender later, and a cancelled release can come in a later transaction, so these
		// are skipped, not pruned. The first and the third were declared but not listed in the first R16f candidate and
		// fell to the default quarantine (found while adding the sender list, 2026-11-26).
		errors.Is(err, ErrBridgeDestinationNotServed),
		errors.Is(err, ErrBridgeSenderNotAllowed),
		errors.Is(err, ErrBridgeNotCancelled),
		errors.Is(err, ErrBridgeEscrowShort),
		errors.Is(err, ErrBridgePaused),
		errors.Is(err, ErrBridgeWindowCap),
		errors.Is(err, ErrBridgeNotPending),
		errors.Is(err, ErrBridgeNotYet),
		errors.Is(err, ErrAmmSwapsClosed),
		errors.Is(err, ErrAmmInsufficientBalance),
		errors.Is(err, ErrAmmSlippage),
		errors.Is(err, ErrAmmTooLarge),
		errors.Is(err, ErrAmmReserveFloor),
		errors.Is(err, ErrAmmEmptyPool),
		errors.Is(err, ErrAmmZeroOutput):
		return proposalDispositionSkip, true
	}
	return 0, false
}

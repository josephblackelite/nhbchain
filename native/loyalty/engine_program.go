package loyalty

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"strconv"
	"strings"
	"time"

	"nhbchain/core/types"
)

const (
	eventProgramAccrued       = "loyalty.program.accrued"
	eventProgramSkipped       = "loyalty.program.skipped"
	eventProgramPaymasterWarn = "loyalty.program.paymaster_warning"

	resultAccrued             = "accrued"
	resultThrottledLowReserve = "throttled — low reserve"
)

// ProgramRewardState describes the additional state access required to process
// business-funded loyalty programs.
type ProgramRewardState interface {
	BaseRewardState
	LoyaltyProgramByID(id ProgramID) (*Program, bool, error)
	LoyaltyProgramsByOwner(owner [20]byte) ([]ProgramID, error)
	LoyaltyBusinessByMerchant(merchant [20]byte) (*Business, bool, error)
	LoyaltyProgramDailyAccrued(programID ProgramID, addr []byte, day string) (*big.Int, error)
	SetLoyaltyProgramDailyAccrued(programID ProgramID, addr []byte, day string, amount *big.Int) error
	LoyaltyProgramDailyTotalAccrued(programID ProgramID, day string) (*big.Int, error)
	SetLoyaltyProgramDailyTotalAccrued(programID ProgramID, day string, amount *big.Int) error
	// LoyaltyProgramDailyTxCount/SetLoyaltyProgramDailyTxCount meter the number
	// of successful accrual events (not the reward amount) for a program on a
	// given UTC day. Written unconditionally alongside the daily total below so
	// loyalty_programStats has a real, always-on transaction count regardless
	// of whether the program has a configured daily/epoch cap.
	LoyaltyProgramDailyTxCount(programID ProgramID, day string) (uint64, error)
	SetLoyaltyProgramDailyTxCount(programID ProgramID, day string, count uint64) error
	// LoyaltyProgramLifetimeAccrued/SetLoyaltyProgramLifetimeAccrued meter the
	// cumulative, never-reset total of rewards paid out by a program across
	// all users and all days. Unlike LoyaltyProgramDailyTotalAccrued this has
	// no day dimension and is never rolled over or reset -- it is written
	// unconditionally on every successful accrual (mirroring
	// LoyaltyProgramDailyAccrued's own unconditional write), giving
	// loyalty_programStats a genuine all-time total (lifetimeRewardsPaid)
	// alongside the existing per-day snapshot.
	LoyaltyProgramLifetimeAccrued(programID ProgramID) (*big.Int, error)
	SetLoyaltyProgramLifetimeAccrued(programID ProgramID, amount *big.Int) error
	LoyaltyProgramEpochAccrued(programID ProgramID, epoch uint64) (*big.Int, error)
	SetLoyaltyProgramEpochAccrued(programID ProgramID, epoch uint64, amount *big.Int) error
	LoyaltyProgramIssuanceAccrued(programID ProgramID, addr []byte) (*big.Int, error)
	SetLoyaltyProgramIssuanceAccrued(programID ProgramID, addr []byte, amount *big.Int) error
	// AppendLoyaltyProgramAccrualRecord/LoyaltyProgramDailyAccrualRecords
	// maintain a day-bucketed index of individual accrual line items (kind
	// AccrualKindProgram) for the program, independent of the aggregate
	// meters above -- this is what backs the "Rewards Accrual History"
	// business dashboard feature and the loyalty_listAccruals RPC method, see
	// AccrualRecord's doc comment for why every record carries a transaction
	// hash.
	AppendLoyaltyProgramAccrualRecord(programID ProgramID, day string, record AccrualRecord) error
	LoyaltyProgramDailyAccrualRecords(programID ProgramID, day string) ([]AccrualRecord, error)
}

// ProgramRewardContext extends the base reward context with optional hints used
// when resolving programs.
type ProgramRewardContext struct {
	*BaseRewardContext
	ProgramHint *ProgramID
	Merchant    []byte
}

func (ctx *ProgramRewardContext) merchantBytes() []byte {
	if ctx == nil {
		return nil
	}
	if len(ctx.Merchant) > 0 {
		return ctx.Merchant
	}
	if ctx.BaseRewardContext != nil && len(ctx.BaseRewardContext.To) > 0 {
		return ctx.BaseRewardContext.To
	}
	return nil
}

func (ctx *ProgramRewardContext) dayKey() string {
	if ctx == nil || ctx.BaseRewardContext == nil {
		return ""
	}
	return ctx.BaseRewardContext.dayKey()
}

func (ctx *ProgramRewardContext) timestamp() time.Time {
	if ctx == nil || ctx.BaseRewardContext == nil {
		return time.Time{}
	}
	return ctx.BaseRewardContext.Timestamp
}

func (ctx *ProgramRewardContext) programEventAttributes(program *Program, business *Business) map[string]string {
	attrs := map[string]string{}
	if ctx != nil && ctx.BaseRewardContext != nil {
		baseAttrs := ctx.BaseRewardContext.baseEventAttributes()
		for k, v := range baseAttrs {
			attrs[k] = v
		}
	}
	if program != nil {
		attrs["programId"] = hex.EncodeToString(program.ID[:])
		if program.RewardMode == RewardModeFixed {
			attrs["rewardMode"] = "fixed"
			if program.FixedRewardWei != nil {
				attrs["fixedRewardWei"] = program.FixedRewardWei.String()
			}
		} else {
			attrs["rewardMode"] = "bps"
			attrs["accrualBps"] = strconv.FormatUint(uint64(program.AccrualBps), 10)
		}
		token := strings.ToUpper(strings.TrimSpace(program.TokenSymbol))
		if token != "" {
			attrs["rewardToken"] = token
		}
		if !isZeroAddress(program.Owner) {
			attrs["programOwner"] = hex.EncodeToString(program.Owner[:])
		}
	}
	if business != nil && !isZeroAddress(business.Paymaster) {
		attrs["paymaster"] = hex.EncodeToString(business.Paymaster[:])
	}
	if merchant := ctx.merchantBytes(); len(merchant) == 20 {
		attrs["merchant"] = hex.EncodeToString(merchant)
	}
	return attrs
}

// paymasterConsentGate is implemented by a program state that carries the
// standing paymaster-consent rule (PL-R5T-15). A state that does not implement it
// behaves as it always did. LoyaltyPaymasterConsentRequired reports whether the
// rule is active for the block being executed; LoyaltyPaymasterAssigned whether the
// standing record of a wallet assigned to a business exists.
type paymasterConsentGate interface {
	LoyaltyPaymasterConsentRequired() bool
	LoyaltyPaymasterAssigned(id BusinessID, paymaster [20]byte) (bool, error)
}

// programSelfTransferGate is implemented by a program state that carries the rule
// that a transfer from an address to itself earns no program reward (PL-EXT-61), as
// the base reward has always refused it. LoyaltyProgramSelfTransferRefused reports
// whether the rule is active for the block being executed. A state that does not
// implement it behaves as it always did.
type programSelfTransferGate interface {
	LoyaltyProgramSelfTransferRefused() bool
}

// ApplyProgramReward evaluates and applies a loyalty program reward when a
// matching program and funded paymaster are available.
func (e *Engine) ApplyProgramReward(st ProgramRewardState, ctx *ProgramRewardContext) string {
	if st == nil || ctx == nil || ctx.BaseRewardContext == nil {
		return ""
	}
	baseCtx := ctx.BaseRewardContext
	if baseCtx.FromAccount == nil {
		emitProgramSkip(st, ctx, nil, nil, "missing_from_account", nil)
		return "missing_from_account"
	}
	amount := baseCtx.amountValue()
	if amount.Sign() <= 0 {
		emitProgramSkip(st, ctx, nil, nil, "amount_not_positive", nil)
		return "amount_not_positive"
	}
	fromAddr := baseCtx.From
	if len(fromAddr) != 20 {
		emitProgramSkip(st, ctx, nil, nil, "invalid_from_address", map[string]string{"length": strconv.Itoa(len(fromAddr))})
		return "invalid_from_address"
	}
	// PL-EXT-61: once the rule is active a transfer from an address to itself earns
	// nothing, as in the base reward (engine_base.go, reason self_transfer). Before it
	// a merchant could send NHB to itself over and over and collect the program
	// reward from its business's paymaster, bounded only by the paymaster's balance
	// and the program's own caps.
	if gate, ok := st.(programSelfTransferGate); ok && gate.LoyaltyProgramSelfTransferRefused() &&
		len(baseCtx.To) == len(fromAddr) && string(baseCtx.To) == string(fromAddr) {
		emitProgramSkip(st, ctx, nil, nil, "self_transfer", nil)
		return "self_transfer"
	}
	timestamp := uint64(baseCtx.Timestamp.UTC().Unix())

	resolution, reason, extra := resolveProgram(st, ctx, timestamp)
	if reason != "" {
		emitProgramSkip(st, ctx, resolution.program, resolution.business, reason, extra)
		return reason
	}
	program := resolution.program
	business := resolution.business
	if program == nil || business == nil {
		emitProgramSkip(st, ctx, program, business, "program_not_found", nil)
		return "program_not_found"
	}
	if !programActiveForTimestamp(program, timestamp) {
		emitProgramSkip(st, ctx, program, business, "program_inactive", nil)
		return "program_inactive"
	}

	if token := strings.ToUpper(strings.TrimSpace(baseCtx.Token)); token != "NHB" {
		emitProgramSkip(st, ctx, program, business, "token_not_supported", map[string]string{"token": baseCtx.Token})
		return "token_not_supported"
	}
	if token := strings.ToUpper(strings.TrimSpace(program.TokenSymbol)); token != "ZNHB" {
		emitProgramSkip(st, ctx, program, business, "reward_token_not_supported", map[string]string{"token": program.TokenSymbol})
		return "reward_token_not_supported"
	}
	if program.MinSpendWei != nil && amount.Cmp(program.MinSpendWei) < 0 {
		emitProgramSkip(st, ctx, program, business, "below_min_spend", map[string]string{"minSpend": program.MinSpendWei.String()})
		return "below_min_spend"
	}
	if program.StartTime != 0 && timestamp < program.StartTime {
		emitProgramSkip(st, ctx, program, business, "not_started", map[string]string{"startTime": strconv.FormatUint(program.StartTime, 10)})
		return "not_started"
	}
	if program.EndTime != 0 && timestamp > program.EndTime {
		emitProgramSkip(st, ctx, program, business, "program_ended", map[string]string{"endTime": strconv.FormatUint(program.EndTime, 10)})
		return "program_ended"
	}
	// RewardMode only changes how the initial reward amount is computed --
	// every safeguard below this point (per-tx/daily/epoch/issuance caps,
	// paymaster-funded debit/credit, exactly-once event emission) applies
	// identically regardless of mode, so a fixed reward inherits the same
	// atomicity and funding guarantees the bps path already has.
	var reward *big.Int
	switch program.RewardMode {
	case RewardModeFixed:
		if program.FixedRewardWei == nil || program.FixedRewardWei.Sign() <= 0 {
			emitProgramSkip(st, ctx, program, business, "no_reward_rate", nil)
			return "no_reward_rate"
		}
		reward = new(big.Int).Set(program.FixedRewardWei)
	default:
		if program.AccrualBps == 0 {
			emitProgramSkip(st, ctx, program, business, "no_reward_rate", nil)
			return "no_reward_rate"
		}
		reward = new(big.Int).Mul(amount, new(big.Int).SetUint64(uint64(program.AccrualBps)))
		reward = reward.Quo(reward, big.NewInt(10_000))
		if reward.Sign() <= 0 {
			emitProgramSkip(st, ctx, program, business, "reward_zero", nil)
			return "reward_zero"
		}
	}
	if program.CapPerTx != nil && program.CapPerTx.Sign() > 0 && reward.Cmp(program.CapPerTx) > 0 {
		reward = new(big.Int).Set(program.CapPerTx)
	}

	dayKey := ctx.dayKey()
	var (
		accruedToday      *big.Int
		programDailyTotal *big.Int
		programEpochTotal *big.Int
		issuanceTotal     *big.Int
	)
	if program.DailyCapUser != nil && program.DailyCapUser.Sign() > 0 {
		if dayKey == "" {
			emitProgramSkip(st, ctx, program, business, "missing_day_key", nil)
			return "missing_day_key"
		}
		var err error
		accruedToday, err = st.LoyaltyProgramDailyAccrued(program.ID, fromAddr, dayKey)
		if err != nil {
			emitProgramSkip(st, ctx, program, business, "meter_error", map[string]string{"error": err.Error()})
			return "meter_error"
		}
		remaining := new(big.Int).Sub(program.DailyCapUser, accruedToday)
		if remaining.Sign() <= 0 {
			emitProgramSkip(st, ctx, program, business, "daily_cap_reached", map[string]string{"dailyCap": program.DailyCapUser.String()})
			return "daily_cap_reached"
		}
		if reward.Cmp(remaining) > 0 {
			reward = remaining
		}
	}
	if reward.Sign() <= 0 {
		emitProgramSkip(st, ctx, program, business, "reward_zero", nil)
		return "reward_zero"
	}

	if program.DailyCapProgram != nil && program.DailyCapProgram.Sign() > 0 {
		if dayKey == "" {
			emitProgramSkip(st, ctx, program, business, "missing_day_key", nil)
			return "missing_day_key"
		}
		var err error
		programDailyTotal, err = st.LoyaltyProgramDailyTotalAccrued(program.ID, dayKey)
		if err != nil {
			emitProgramSkip(st, ctx, program, business, "meter_error", map[string]string{"error": err.Error()})
			return "meter_error"
		}
		remaining := new(big.Int).Sub(program.DailyCapProgram, programDailyTotal)
		if remaining.Sign() <= 0 {
			emitProgramSkip(st, ctx, program, business, "daily_program_cap_reached", map[string]string{"dailyCap": program.DailyCapProgram.String()})
			return "daily_program_cap_reached"
		}
		if reward.Cmp(remaining) > 0 {
			reward = remaining
		}
	}

	var epochKey uint64
	if program.EpochCapProgram != nil && program.EpochCapProgram.Sign() > 0 {
		if program.EpochLengthSeconds == 0 {
			emitProgramSkip(st, ctx, program, business, "epoch_not_configured", nil)
			return "epoch_not_configured"
		}
		epochKey = timestamp / program.EpochLengthSeconds
		var err error
		programEpochTotal, err = st.LoyaltyProgramEpochAccrued(program.ID, epochKey)
		if err != nil {
			emitProgramSkip(st, ctx, program, business, "meter_error", map[string]string{"error": err.Error()})
			return "meter_error"
		}
		remaining := new(big.Int).Sub(program.EpochCapProgram, programEpochTotal)
		if remaining.Sign() <= 0 {
			emitProgramSkip(st, ctx, program, business, "epoch_cap_reached", map[string]string{"epochCap": program.EpochCapProgram.String(), "epoch": strconv.FormatUint(epochKey, 10)})
			return "epoch_cap_reached"
		}
		if reward.Cmp(remaining) > 0 {
			reward = remaining
		}
	}

	if reward.Sign() <= 0 {
		emitProgramSkip(st, ctx, program, business, "reward_zero", nil)
		return "reward_zero"
	}

	if program.IssuanceCapUser != nil && program.IssuanceCapUser.Sign() > 0 {
		var err error
		issuanceTotal, err = st.LoyaltyProgramIssuanceAccrued(program.ID, fromAddr)
		if err != nil {
			emitProgramSkip(st, ctx, program, business, "meter_error", map[string]string{"error": err.Error()})
			return "meter_error"
		}
		remaining := new(big.Int).Sub(program.IssuanceCapUser, issuanceTotal)
		if remaining.Sign() <= 0 {
			emitProgramSkip(st, ctx, program, business, "issuance_cap_reached", map[string]string{"issuanceCap": program.IssuanceCapUser.String()})
			return "issuance_cap_reached"
		}
		if reward.Cmp(remaining) > 0 {
			reward = remaining
		}
	}

	if isZeroAddress(business.Paymaster) {
		emitProgramSkip(st, ctx, program, business, "paymaster_missing", nil)
		return "paymaster_missing"
	}
	// PL-R5T-15: once the standing-consent rule is active the wallet that funds the
	// reward must be the owner's own or have a standing record that it was assigned
	// with its consent. An assignment made before the rule, naming a wallet that
	// never consented (the treasury wallet included), stops paying.
	if gate, ok := st.(paymasterConsentGate); ok && gate.LoyaltyPaymasterConsentRequired() && business.Paymaster != business.Owner {
		assigned, err := gate.LoyaltyPaymasterAssigned(business.ID, business.Paymaster)
		if err != nil {
			emitProgramSkip(st, ctx, program, business, "paymaster_error", map[string]string{"error": err.Error()})
			return "paymaster_error"
		}
		if !assigned {
			emitProgramSkip(st, ctx, program, business, "paymaster_not_consented", nil)
			return "paymaster_not_consented"
		}
	}
	paymasterAcc, err := st.GetAccount(business.Paymaster[:])
	if err != nil {
		emitProgramSkip(st, ctx, program, business, "paymaster_error", map[string]string{"error": err.Error()})
		return "paymaster_error"
	}
	if paymasterAcc.BalanceZNHB == nil {
		paymasterAcc.BalanceZNHB = big.NewInt(0)
	}

	if business.PaymasterReserveMin != nil && business.PaymasterReserveMin.Sign() > 0 {
		projected := new(big.Int).Sub(paymasterAcc.BalanceZNHB, reward)
		warnThreshold := new(big.Int).Mul(business.PaymasterReserveMin, big.NewInt(120))
		warnThreshold = warnThreshold.Quo(warnThreshold, big.NewInt(100))
		if projected.Cmp(warnThreshold) <= 0 {
			emitPaymasterWarning(st, ctx, program, business, projected, business.PaymasterReserveMin)
		}
		if projected.Cmp(business.PaymasterReserveMin) < 0 {
			emitProgramSkip(st, ctx, program, business, resultThrottledLowReserve, map[string]string{
				"available":  paymasterAcc.BalanceZNHB.String(),
				"reserveMin": business.PaymasterReserveMin.String(),
			})
			return resultThrottledLowReserve
		}
	}
	if paymasterAcc.BalanceZNHB.Cmp(reward) < 0 {
		emitProgramSkip(st, ctx, program, business, "paymaster_insufficient", map[string]string{"available": paymasterAcc.BalanceZNHB.String()})
		return "paymaster_insufficient"
	}

	// The reward is one conserved movement paymaster -> customer. Each address
	// is loaded once and persisted once: when the paymaster and the customer
	// are the same address they share a single account object and the move nets
	// to zero, so no balance is ever overwritten by a stale copy of the same
	// address.
	recipientAcc := paymasterAcc
	if !bytes.Equal(business.Paymaster[:], fromAddr) {
		recipientAcc, err = st.GetAccount(fromAddr)
		if err != nil {
			emitProgramSkip(st, ctx, program, business, "recipient_error", map[string]string{"error": err.Error()})
			return "recipient_error"
		}
		if recipientAcc.BalanceZNHB == nil {
			recipientAcc.BalanceZNHB = big.NewInt(0)
		}
	}
	paymasterBefore := new(big.Int).Set(paymasterAcc.BalanceZNHB)
	paymasterAcc.BalanceZNHB = new(big.Int).Sub(paymasterAcc.BalanceZNHB, reward)
	recipientAcc.BalanceZNHB = new(big.Int).Add(recipientAcc.BalanceZNHB, reward)
	if err := st.PutAccount(business.Paymaster[:], paymasterAcc); err != nil {
		emitProgramSkip(st, ctx, program, business, "paymaster_persist_error", map[string]string{"error": err.Error()})
		return "paymaster_persist_error"
	}
	if recipientAcc != paymasterAcc {
		if err := st.PutAccount(fromAddr, recipientAcc); err != nil {
			// Undo the debit so a failed credit never burns the paymaster's funds.
			paymasterAcc.BalanceZNHB = paymasterBefore
			_ = st.PutAccount(business.Paymaster[:], paymasterAcc)
			emitProgramSkip(st, ctx, program, business, "recipient_persist_error", map[string]string{"error": err.Error()})
			return "recipient_persist_error"
		}
	}

	// Mirror the movement onto the caller's in-memory accounts. Callers that
	// persist those objects after this hook (the EVM path) would otherwise write
	// back a stale balance over what was just stored, and callers that do not
	// still expose the credited balance to later logic.
	if !bytes.Equal(business.Paymaster[:], fromAddr) {
		if baseCtx.FromAccount != recipientAcc {
			if baseCtx.FromAccount.BalanceZNHB == nil {
				baseCtx.FromAccount.BalanceZNHB = big.NewInt(0)
			}
			baseCtx.FromAccount.BalanceZNHB = new(big.Int).Add(baseCtx.FromAccount.BalanceZNHB, reward)
		}
		if baseCtx.ToAccount != nil && baseCtx.ToAccount != paymasterAcc && bytes.Equal(baseCtx.To, business.Paymaster[:]) {
			if baseCtx.ToAccount.BalanceZNHB == nil {
				baseCtx.ToAccount.BalanceZNHB = big.NewInt(0)
			}
			baseCtx.ToAccount.BalanceZNHB = new(big.Int).Sub(baseCtx.ToAccount.BalanceZNHB, reward)
		}
	}

	// The program's all-time lifetime total is metered unconditionally here,
	// independent of the day-scoped meters below and independent of any
	// DailyCapProgram/EpochCapProgram configuration -- this is a pure
	// reporting counter, not a cap-enforcement input, so it must never be
	// skipped the way LoyaltyProgramIssuanceAccrued is gated on
	// IssuanceCapUser. It fires exactly once per successful accrual, right
	// where the reward has just been credited to the user's balance above.
	lifetimeTotal, err := st.LoyaltyProgramLifetimeAccrued(program.ID)
	if err != nil {
		emitProgramSkip(st, ctx, program, business, "meter_error", map[string]string{"error": err.Error()})
		return "meter_error"
	}
	if err := st.SetLoyaltyProgramLifetimeAccrued(program.ID, new(big.Int).Add(lifetimeTotal, reward)); err != nil {
		emitProgramSkip(st, ctx, program, business, "meter_error", map[string]string{"error": err.Error()})
		return "meter_error"
	}

	if dayKey != "" {
		if accruedToday == nil {
			var err error
			accruedToday, err = st.LoyaltyProgramDailyAccrued(program.ID, fromAddr, dayKey)
			if err != nil {
				emitProgramSkip(st, ctx, program, business, "meter_error", map[string]string{"error": err.Error()})
				return "meter_error"
			}
		}
		newDaily := new(big.Int).Add(accruedToday, reward)
		if err := st.SetLoyaltyProgramDailyAccrued(program.ID, fromAddr, dayKey, newDaily); err != nil {
			emitProgramSkip(st, ctx, program, business, "meter_error", map[string]string{"error": err.Error()})
			return "meter_error"
		}
		// Individual accrual line item for the durable "Rewards Accrual
		// History" index (see AccrualRecord's doc comment), appended right
		// alongside the per-user daily meter above. A write failure here is
		// handled exactly like the adjacent meter writes -- emit
		// "meter_error" and bail out before emitProgramAccrued fires below --
		// so this new write can never silently fail differently than the
		// meters it sits next to.
		var fromAddr20 [20]byte
		copy(fromAddr20[:], fromAddr)
		var txHash [32]byte
		if baseCtx != nil {
			txHash = baseCtx.TxHash
		}
		accrualRecord := AccrualRecord{
			ProgramID: program.ID,
			Address:   fromAddr20,
			Amount:    new(big.Int).Set(reward),
			Kind:      AccrualKindProgram,
			TxHash:    txHash,
			Timestamp: timestamp,
		}
		if err := st.AppendLoyaltyProgramAccrualRecord(program.ID, dayKey, accrualRecord); err != nil {
			emitProgramSkip(st, ctx, program, business, "meter_error", map[string]string{"error": err.Error()})
			return "meter_error"
		}
		// The program-wide daily total is now maintained unconditionally (not
		// just when DailyCapProgram is configured) so that RPC reporting
		// (loyalty_programStats) has a real, always-on rewardsPaid aggregate
		// for every program, capped or not. Previously this meter was only
		// ever written for capped programs, which meant an uncapped program's
		// daily total silently stayed at its zero-value default forever --
		// indistinguishable from "no activity" to any reader.
		if programDailyTotal == nil {
			var err error
			programDailyTotal, err = st.LoyaltyProgramDailyTotalAccrued(program.ID, dayKey)
			if err != nil {
				emitProgramSkip(st, ctx, program, business, "meter_error", map[string]string{"error": err.Error()})
				return "meter_error"
			}
		}
		if err := st.SetLoyaltyProgramDailyTotalAccrued(program.ID, dayKey, new(big.Int).Add(programDailyTotal, reward)); err != nil {
			emitProgramSkip(st, ctx, program, business, "meter_error", map[string]string{"error": err.Error()})
			return "meter_error"
		}
		// Mirror the total with an always-on count of accrual events for the
		// same program/day, purely for reporting (loyalty_programStats'
		// txCount) -- never consulted by any cap-enforcement logic above.
		txCount, err := st.LoyaltyProgramDailyTxCount(program.ID, dayKey)
		if err != nil {
			emitProgramSkip(st, ctx, program, business, "meter_error", map[string]string{"error": err.Error()})
			return "meter_error"
		}
		if err := st.SetLoyaltyProgramDailyTxCount(program.ID, dayKey, txCount+1); err != nil {
			emitProgramSkip(st, ctx, program, business, "meter_error", map[string]string{"error": err.Error()})
			return "meter_error"
		}
	}
	if program.EpochCapProgram != nil && program.EpochCapProgram.Sign() > 0 {
		if programEpochTotal == nil {
			var err error
			programEpochTotal, err = st.LoyaltyProgramEpochAccrued(program.ID, epochKey)
			if err != nil {
				emitProgramSkip(st, ctx, program, business, "meter_error", map[string]string{"error": err.Error()})
				return "meter_error"
			}
		}
		if err := st.SetLoyaltyProgramEpochAccrued(program.ID, epochKey, new(big.Int).Add(programEpochTotal, reward)); err != nil {
			emitProgramSkip(st, ctx, program, business, "meter_error", map[string]string{"error": err.Error()})
			return "meter_error"
		}
	}
	if program.IssuanceCapUser != nil && program.IssuanceCapUser.Sign() > 0 {
		if issuanceTotal == nil {
			var err error
			issuanceTotal, err = st.LoyaltyProgramIssuanceAccrued(program.ID, fromAddr)
			if err != nil {
				emitProgramSkip(st, ctx, program, business, "meter_error", map[string]string{"error": err.Error()})
				return "meter_error"
			}
		}
		if err := st.SetLoyaltyProgramIssuanceAccrued(program.ID, fromAddr, new(big.Int).Add(issuanceTotal, reward)); err != nil {
			emitProgramSkip(st, ctx, program, business, "meter_error", map[string]string{"error": err.Error()})
			return "meter_error"
		}
	}

	emitProgramAccrued(st, ctx, program, business, reward)
	return resultAccrued
}

type programResolution struct {
	program  *Program
	business *Business
}

func resolveProgram(st ProgramRewardState, ctx *ProgramRewardContext, timestamp uint64) (programResolution, string, map[string]string) {
	if st == nil || ctx == nil {
		return programResolution{}, "program_not_found", nil
	}
	merchantBytes := ctx.merchantBytes()
	var merchantAddr [20]byte
	if len(merchantBytes) == 20 {
		copy(merchantAddr[:], merchantBytes)
	}

	var (
		program  *Program
		business *Business
		err      error
	)

	if ctx.ProgramHint != nil {
		program, err = loadProgramByID(st, *ctx.ProgramHint)
		if err != nil {
			return programResolution{}, "program_lookup_error", map[string]string{"error": err.Error()}
		}
		if program == nil {
			return programResolution{}, "program_not_found", nil
		}
		if merchantBytes == nil || len(merchantBytes) != 20 {
			merchantAddr = program.Owner
		}
	} else {
		if len(merchantBytes) != 20 {
			return programResolution{}, "merchant_missing", nil
		}
		ids, err := st.LoyaltyProgramsByOwner(merchantAddr)
		if err != nil {
			return programResolution{}, "program_list_error", map[string]string{"error": err.Error()}
		}
		for _, id := range ids {
			candidate, err := loadProgramByID(st, id)
			if err != nil {
				return programResolution{}, "program_lookup_error", map[string]string{"error": err.Error()}
			}
			if candidate == nil || !candidate.Active {
				continue
			}
			if !programActiveForTimestamp(candidate, timestamp) {
				continue
			}
			program = candidate
			break
		}
		if program == nil {
			return programResolution{}, "program_not_found", nil
		}
	}

	lookupMerchant := merchantAddr
	if isZeroAddress(lookupMerchant) {
		lookupMerchant = program.Owner
	}
	if !isZeroAddress(lookupMerchant) {
		business, err = loadBusinessForMerchant(st, lookupMerchant)
		if err != nil {
			return programResolution{program: program}, "business_lookup_error", map[string]string{"error": err.Error()}
		}
	}
	if business == nil {
		return programResolution{program: program}, "business_not_found", nil
	}
	return programResolution{program: program, business: business}, "", nil
}

func loadProgramByID(st ProgramRewardState, id ProgramID) (*Program, error) {
	program, ok, err := st.LoyaltyProgramByID(id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	return program, nil
}

func loadBusinessForMerchant(st ProgramRewardState, merchant [20]byte) (*Business, error) {
	business, ok, err := st.LoyaltyBusinessByMerchant(merchant)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	return business, nil
}

func programActiveForTimestamp(program *Program, timestamp uint64) bool {
	if program == nil || !program.Active {
		return false
	}
	if program.StartTime != 0 && timestamp < program.StartTime {
		return false
	}
	if program.EndTime != 0 && timestamp > program.EndTime {
		return false
	}
	return true
}

func emitProgramSkip(st ProgramRewardState, ctx *ProgramRewardContext, program *Program, business *Business, reason string, extra map[string]string) {
	if st == nil || ctx == nil {
		return
	}
	attrs := ctx.programEventAttributes(program, business)
	attrs["reason"] = reason
	for k, v := range extra {
		attrs[k] = v
	}
	st.AppendEvent(&types.Event{Type: eventProgramSkipped, Attributes: attrs})
}

func emitProgramAccrued(st ProgramRewardState, ctx *ProgramRewardContext, program *Program, business *Business, reward *big.Int) {
	if st == nil || ctx == nil || reward == nil {
		return
	}
	attrs := ctx.programEventAttributes(program, business)
	attrs["reward"] = reward.String()
	st.AppendEvent(&types.Event{Type: eventProgramAccrued, Attributes: attrs})
}

func emitPaymasterWarning(st ProgramRewardState, ctx *ProgramRewardContext, program *Program, business *Business, balance, reserve *big.Int) {
	if st == nil || ctx == nil {
		return
	}
	attrs := ctx.programEventAttributes(program, business)
	if balance != nil {
		attrs["balance"] = balance.String()
	}
	if reserve != nil {
		attrs["reserveMin"] = reserve.String()
	}
	st.AppendEvent(&types.Event{Type: eventProgramPaymasterWarn, Attributes: attrs})
}

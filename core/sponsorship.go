package core

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"nhbchain/core/events"
	nhbstate "nhbchain/core/state"
	coretx "nhbchain/core/tx"
	"nhbchain/core/types"
	"nhbchain/native/governance"
	"nhbchain/observability"

	"github.com/ethereum/go-ethereum/common"
)

// SponsorshipStatus describes the evaluation outcome for a transaction's
// paymaster request.
type SponsorshipStatus string

const (
	SponsorshipStatusNone                SponsorshipStatus = "none"
	SponsorshipStatusModuleDisabled      SponsorshipStatus = "module_disabled"
	SponsorshipStatusSignatureMissing    SponsorshipStatus = "signature_missing"
	SponsorshipStatusSignatureInvalid    SponsorshipStatus = "signature_invalid"
	SponsorshipStatusInsufficientBalance SponsorshipStatus = "insufficient_balance"
	SponsorshipStatusThrottled           SponsorshipStatus = "throttled"
	SponsorshipStatusReady               SponsorshipStatus = "ready"
)

// PaymasterThrottleScope identifies the scope for a throttled sponsorship attempt.
type PaymasterThrottleScope string

const (
	// PaymasterThrottleScopeMerchant indicates the merchant aggregate exceeded its budget.
	PaymasterThrottleScopeMerchant PaymasterThrottleScope = "merchant"
	// PaymasterThrottleScopeDevice indicates the device exhausted its transaction allocation.
	PaymasterThrottleScopeDevice PaymasterThrottleScope = "device"
	// PaymasterThrottleScopeGlobal indicates the global sponsorship cap has been consumed.
	PaymasterThrottleScopeGlobal PaymasterThrottleScope = "global"
)

// PaymasterThrottle captures context for a throttled sponsorship attempt.
type PaymasterThrottle struct {
	Scope            PaymasterThrottleScope
	Merchant         string
	DeviceID         string
	Day              string
	LimitWei         *big.Int
	UsedBudgetWei    *big.Int
	AttemptBudgetWei *big.Int
	TxCount          uint64
	LimitTxCount     uint64
}

// Clone returns a deep copy of the throttle metadata.
func (p *PaymasterThrottle) Clone() *PaymasterThrottle {
	if p == nil {
		return nil
	}
	clone := &PaymasterThrottle{
		Scope:        p.Scope,
		Merchant:     p.Merchant,
		DeviceID:     p.DeviceID,
		Day:          p.Day,
		TxCount:      p.TxCount,
		LimitTxCount: p.LimitTxCount,
	}
	if p.LimitWei != nil {
		clone.LimitWei = new(big.Int).Set(p.LimitWei)
	}
	if p.UsedBudgetWei != nil {
		clone.UsedBudgetWei = new(big.Int).Set(p.UsedBudgetWei)
	}
	if p.AttemptBudgetWei != nil {
		clone.AttemptBudgetWei = new(big.Int).Set(p.AttemptBudgetWei)
	}
	return clone
}

// SponsorshipAssessment summarises the pre-flight checks for a paymaster
// sponsored transaction. Callers may surface the status and reason to clients.
type SponsorshipAssessment struct {
	Status   SponsorshipStatus
	Reason   string
	Sponsor  common.Address
	GasCost  *big.Int
	GasPrice *big.Int
	Throttle *PaymasterThrottle
	day      string
	merchant string
	deviceID string
}

// PaymasterLimits captures the configured sponsorship bounds enforced per merchant, device, and globally.
type PaymasterLimits struct {
	MerchantDailyCapWei *big.Int
	DeviceDailyTxCap    uint64
	GlobalDailyCapWei   *big.Int
}

// Clone returns a deep copy of the limits structure.
func (l PaymasterLimits) Clone() PaymasterLimits {
	clone := PaymasterLimits{DeviceDailyTxCap: l.DeviceDailyTxCap}
	if l.MerchantDailyCapWei != nil {
		clone.MerchantDailyCapWei = new(big.Int).Set(l.MerchantDailyCapWei)
	}
	if l.GlobalDailyCapWei != nil {
		clone.GlobalDailyCapWei = new(big.Int).Set(l.GlobalDailyCapWei)
	}
	return clone
}

// PaymasterAutoTopUpPolicy captures the automatic top-up policy applied to paymaster accounts.
// Token is the asset the top-up watches, debits and credits: NHB, the asset
// sponsored gas is paid in, when empty (see paymasterSponsoredAsset), or ZNHB.
type PaymasterAutoTopUpPolicy struct {
	Enabled        bool
	Token          string
	MinBalanceWei  *big.Int
	TopUpAmountWei *big.Int
	DailyCapWei    *big.Int
	Cooldown       time.Duration
	FundingAccount [20]byte
	Minter         [20]byte
	Approver       [20]byte
	ApproverRole   string
	MinterRole     string
	// SponsorRole, when set, is the on-chain role an address must hold before
	// the policy tops it up (failure reason sponsor_not_registered). Empty keeps
	// every address eligible, which lets a fresh key draw a full allowance
	// (PL-R5T-64); the node's config refuses to enable the policy without it.
	SponsorRole string
	// AggregateDailyCapWei, when positive, caps what the funding account pays out
	// per UTC day over all sponsors together, fee included (failure reason
	// global_daily_cap_exceeded). DailyCapWei is per sponsor address, so without
	// this a new key gets a new allowance each day (PL-R5T-64).
	AggregateDailyCapWei *big.Int
}

// Clone returns a deep copy of the policy structure.
func (p PaymasterAutoTopUpPolicy) Clone() PaymasterAutoTopUpPolicy {
	clone := PaymasterAutoTopUpPolicy{
		Enabled:        p.Enabled,
		Token:          p.Token,
		Cooldown:       p.Cooldown,
		FundingAccount: p.FundingAccount,
		Minter:         p.Minter,
		Approver:       p.Approver,
		ApproverRole:   p.ApproverRole,
		MinterRole:     p.MinterRole,
		SponsorRole:    p.SponsorRole,
	}
	if p.AggregateDailyCapWei != nil {
		clone.AggregateDailyCapWei = new(big.Int).Set(p.AggregateDailyCapWei)
	}
	if p.MinBalanceWei != nil {
		clone.MinBalanceWei = new(big.Int).Set(p.MinBalanceWei)
	}
	if p.TopUpAmountWei != nil {
		clone.TopUpAmountWei = new(big.Int).Set(p.TopUpAmountWei)
	}
	if p.DailyCapWei != nil {
		clone.DailyCapWei = new(big.Int).Set(p.DailyCapWei)
	}
	return clone
}

// PaymasterCounters aggregates usage statistics for the configured scopes on a given day.
type PaymasterCounters struct {
	Day string

	Merchant string
	DeviceID string

	MerchantBudgetWei  *big.Int
	MerchantChargedWei *big.Int
	MerchantTxCount    uint64

	DeviceBudgetWei  *big.Int
	DeviceChargedWei *big.Int
	DeviceTxCount    uint64

	GlobalBudgetWei  *big.Int
	GlobalChargedWei *big.Int
	GlobalTxCount    uint64
}

// Clone returns a deep copy of the counters snapshot.
func (p *PaymasterCounters) Clone() *PaymasterCounters {
	if p == nil {
		return nil
	}
	clone := &PaymasterCounters{
		Day:             p.Day,
		Merchant:        p.Merchant,
		DeviceID:        p.DeviceID,
		MerchantTxCount: p.MerchantTxCount,
		DeviceTxCount:   p.DeviceTxCount,
		GlobalTxCount:   p.GlobalTxCount,
	}
	if p.MerchantBudgetWei != nil {
		clone.MerchantBudgetWei = new(big.Int).Set(p.MerchantBudgetWei)
	}
	if p.MerchantChargedWei != nil {
		clone.MerchantChargedWei = new(big.Int).Set(p.MerchantChargedWei)
	}
	if p.DeviceBudgetWei != nil {
		clone.DeviceBudgetWei = new(big.Int).Set(p.DeviceBudgetWei)
	}
	if p.DeviceChargedWei != nil {
		clone.DeviceChargedWei = new(big.Int).Set(p.DeviceChargedWei)
	}
	if p.GlobalBudgetWei != nil {
		clone.GlobalBudgetWei = new(big.Int).Set(p.GlobalBudgetWei)
	}
	if p.GlobalChargedWei != nil {
		clone.GlobalChargedWei = new(big.Int).Set(p.GlobalChargedWei)
	}
	return clone
}

// EvaluateSponsorship inspects the transaction and returns the expected
// sponsorship status. Errors represent unexpected state retrieval failures; all
// validation issues are reflected in the returned assessment instead.
func (sp *StateProcessor) EvaluateSponsorship(tx *types.Transaction) (*SponsorshipAssessment, error) {
	if tx == nil {
		return nil, fmt.Errorf("transaction required")
	}
	assessment := &SponsorshipAssessment{Status: SponsorshipStatusNone}
	if len(tx.Paymaster) == 0 {
		return assessment, nil
	}

	sponsorAddr := common.BytesToAddress(tx.Paymaster)
	assessment.Sponsor = sponsorAddr

	if sponsorAddr == (common.Address{}) {
		assessment.Status = SponsorshipStatusSignatureInvalid
		assessment.Reason = "paymaster address cannot be zero"
		return assessment, nil
	}

	if !sp.paymasterEnabled {
		assessment.Status = SponsorshipStatusModuleDisabled
		assessment.Reason = "paymaster module disabled"
		return assessment, nil
	}

	var sponsor []byte
	var err error
	if sp.paymasterSponsorBindingActive() {
		// PL-R5T-22: from the configured height the sponsor's signature is over a
		// digest that names the sender, so it neither validates for another sender
		// nor serves as an envelope signature. See paymaster_sponsor_binding.go.
		from, fromErr := tx.From()
		if fromErr != nil {
			assessment.Status = SponsorshipStatusSignatureInvalid
			assessment.Reason = "unable to recover the sender the paymaster signed for"
			return assessment, nil
		}
		sponsor, err = tx.PaymasterSponsorBound(from)
	} else {
		sponsor, err = tx.PaymasterSponsor()
	}
	if err != nil {
		switch err {
		case types.ErrPaymasterSignatureMissing:
			assessment.Status = SponsorshipStatusSignatureMissing
			assessment.Reason = "missing paymaster signature"
			return assessment, nil
		case types.ErrPaymasterSignatureInvalid:
			assessment.Status = SponsorshipStatusSignatureInvalid
			assessment.Reason = "invalid paymaster signature"
			return assessment, nil
		default:
			return nil, err
		}
	}
	if len(sponsor) == 0 {
		assessment.Status = SponsorshipStatusSignatureInvalid
		assessment.Reason = "unable to recover paymaster"
		return assessment, nil
	}

	// Paymaster sponsorship is a separate, opt-in mechanism from the
	// self-pay free-tier fee (docs/issue30.md item 7b): a paymaster
	// explicitly commits its own budget via the GasLimit/GasPrice it signs
	// off on, rather than a sender trying to underpay their own charge.
	// This pre-check intentionally stays gas-price-based; the actual debit
	// in state_transition.go's transfer fast path is computed independently
	// from the protocol-enforced fee regardless of what's assessed here, so
	// there's no way for a sponsored transaction to evade that fee by
	// declaring a low GasPrice -- this only affects how conservative the
	// paymaster-affordability pre-check is.
	gasPrice := big.NewInt(0)
	if tx.GasPrice != nil {
		gasPrice = new(big.Int).Set(tx.GasPrice)
	}
	gasCost := new(big.Int).Mul(new(big.Int).SetUint64(tx.GasLimit), gasPrice)
	// From PaymasterCapsOnRealFeeActivationHeight (PL-EXT-86) a native transfer is assessed
	// and metered at the larger of what the sender declares and what the transfer really
	// debits from the sponsor: ComputeFee("NHB", value) of the governed policy, which is
	// what the fast path in applyTransaction takes from a sponsor whatever the declared
	// price. With a declared price of 0 the budget was 0 and checkPaymasterCaps returned at
	// once, so the caps never bound and the meters never moved.
	if tx.Type == types.TxTypeTransfer && ruleActiveAt(sp.validatorRules.PaymasterCapsOnRealFeeActivationHeight, sp.blockHeight()) {
		policy, policyErr := sp.effectiveTransferGasPolicy()
		if policyErr != nil {
			return nil, policyErr
		}
		if fee := policy.ComputeFee("NHB", tx.Value); fee.Cmp(gasCost) > 0 {
			gasCost = fee
		}
	}
	assessment.GasCost = gasCost
	assessment.GasPrice = gasPrice

	account, err := sp.getAccount(tx.Paymaster)
	if err != nil {
		return nil, err
	}
	if account == nil || account.BalanceNHB == nil || account.BalanceNHB.Cmp(gasCost) < 0 {
		assessment.Status = SponsorshipStatusInsufficientBalance
		assessment.Reason = "paymaster balance below required gas budget"
		return assessment, nil
	}

	assessment.merchant = nhbstate.NormalizePaymasterMerchant(tx.MerchantAddress)
	assessment.deviceID = nhbstate.NormalizePaymasterDevice(tx.DeviceID)
	assessment.day = sp.currentPaymasterDay()

	manager := nhbstate.NewManager(sp.Trie)
	reason, err := coretx.CheckPOSRegistry(manager, assessment.merchant, assessment.deviceID)
	if err != nil {
		return nil, err
	}
	if reason != "" {
		assessment.Status = SponsorshipStatusThrottled
		assessment.Reason = reason
		return assessment, nil
	}

	if err := sp.checkPaymasterCaps(assessment); err != nil {
		return nil, err
	}
	if assessment.Status == SponsorshipStatusThrottled {
		return assessment, nil
	}

	assessment.Status = SponsorshipStatusReady
	assessment.Reason = ""
	return assessment, nil
}

func (sp *StateProcessor) currentPaymasterDay() string {
	if sp == nil {
		return ""
	}
	return nhbstate.NormalizePaymasterDay(sp.blockTimestamp().UTC().Format(nhbstate.PaymasterDayFormat))
}

func (sp *StateProcessor) checkPaymasterCaps(assessment *SponsorshipAssessment) error {
	if sp == nil || assessment == nil {
		return nil
	}
	limits := sp.paymasterLimits.Clone()
	if assessment.GasCost == nil {
		return nil
	}
	budget := new(big.Int).Set(assessment.GasCost)
	if budget.Sign() <= 0 {
		return nil
	}

	manager := nhbstate.NewManager(sp.Trie)
	day := assessment.day

	// Global cap check.
	if limits.GlobalDailyCapWei != nil && limits.GlobalDailyCapWei.Sign() > 0 {
		global, _, err := manager.PaymasterGetGlobalDay(day)
		if err != nil {
			return err
		}
		used := big.NewInt(0)
		if global != nil && global.BudgetWei != nil {
			used = new(big.Int).Set(global.BudgetWei)
		}
		projected := new(big.Int).Add(used, budget)
		if projected.Cmp(limits.GlobalDailyCapWei) > 0 {
			assessment.Status = SponsorshipStatusThrottled
			assessment.Reason = "global sponsorship cap reached"
			assessment.Throttle = &PaymasterThrottle{
				Scope:            PaymasterThrottleScopeGlobal,
				Day:              day,
				LimitWei:         new(big.Int).Set(limits.GlobalDailyCapWei),
				UsedBudgetWei:    used,
				AttemptBudgetWei: budget,
			}
			return nil
		}
	}

	merchant := assessment.merchant
	if limits.MerchantDailyCapWei != nil && limits.MerchantDailyCapWei.Sign() > 0 {
		if merchant == "" {
			assessment.Status = SponsorshipStatusThrottled
			assessment.Reason = "merchant address required for sponsorship throttling"
			assessment.Throttle = &PaymasterThrottle{
				Scope:            PaymasterThrottleScopeMerchant,
				Day:              day,
				LimitWei:         new(big.Int).Set(limits.MerchantDailyCapWei),
				AttemptBudgetWei: budget,
			}
			return nil
		}
		merchantRecord, _, err := manager.PaymasterGetMerchantDay(merchant, day)
		if err != nil {
			return err
		}
		used := big.NewInt(0)
		txCount := uint64(0)
		if merchantRecord != nil {
			if merchantRecord.BudgetWei != nil {
				used = new(big.Int).Set(merchantRecord.BudgetWei)
			}
			txCount = merchantRecord.TxCount
		}
		projected := new(big.Int).Add(used, budget)
		if projected.Cmp(limits.MerchantDailyCapWei) > 0 {
			assessment.Status = SponsorshipStatusThrottled
			assessment.Reason = "merchant sponsorship cap reached"
			assessment.Throttle = &PaymasterThrottle{
				Scope:            PaymasterThrottleScopeMerchant,
				Merchant:         merchant,
				Day:              day,
				LimitWei:         new(big.Int).Set(limits.MerchantDailyCapWei),
				UsedBudgetWei:    used,
				AttemptBudgetWei: budget,
				TxCount:          txCount,
			}
			return nil
		}
	}

	if limits.DeviceDailyTxCap > 0 {
		device := assessment.deviceID
		if device == "" || merchant == "" {
			assessment.Status = SponsorshipStatusThrottled
			assessment.Reason = "device identifier required for sponsorship throttling"
			assessment.Throttle = &PaymasterThrottle{
				Scope:            PaymasterThrottleScopeDevice,
				Merchant:         merchant,
				DeviceID:         device,
				Day:              day,
				AttemptBudgetWei: budget,
				LimitTxCount:     limits.DeviceDailyTxCap,
			}
			return nil
		}
		deviceRecord, _, err := manager.PaymasterGetDeviceDay(merchant, device, day)
		if err != nil {
			return err
		}
		txCount := uint64(0)
		if deviceRecord != nil {
			txCount = deviceRecord.TxCount
		}
		if txCount >= limits.DeviceDailyTxCap {
			assessment.Status = SponsorshipStatusThrottled
			assessment.Reason = "device sponsorship cap reached"
			assessment.Throttle = &PaymasterThrottle{
				Scope:            PaymasterThrottleScopeDevice,
				Merchant:         merchant,
				DeviceID:         device,
				Day:              day,
				AttemptBudgetWei: budget,
				TxCount:          txCount,
				LimitTxCount:     limits.DeviceDailyTxCap,
			}
			return nil
		}
	}

	return nil
}

// PaymasterLimits returns the current sponsorship caps applied to the state processor.
func (sp *StateProcessor) PaymasterLimits() PaymasterLimits {
	if sp == nil {
		return PaymasterLimits{}
	}
	return sp.paymasterLimits.Clone()
}

// SetPaymasterLimits updates the sponsorship caps enforced during evaluation.
func (sp *StateProcessor) SetPaymasterLimits(limits PaymasterLimits) {
	if sp == nil {
		return
	}
	sp.paymasterLimits = limits.Clone()
}

// PaymasterAutoTopUpPolicy returns the current automatic top-up policy snapshot.
func (sp *StateProcessor) PaymasterAutoTopUpPolicy() PaymasterAutoTopUpPolicy {
	if sp == nil {
		return PaymasterAutoTopUpPolicy{}
	}
	return sp.paymasterTopUp.Clone()
}

// SetPaymasterAutoTopUpPolicy configures the automatic top-up policy enforced for paymaster accounts.
func (sp *StateProcessor) SetPaymasterAutoTopUpPolicy(policy PaymasterAutoTopUpPolicy) {
	if sp == nil {
		return
	}
	sp.paymasterTopUp = policy.Clone()
}

// PaymasterCounters aggregates the current usage metrics for the provided scope and day.
func (sp *StateProcessor) PaymasterCounters(merchant, device, day string) (*PaymasterCounters, error) {
	if sp == nil {
		return nil, fmt.Errorf("state processor not initialised")
	}
	manager := nhbstate.NewManager(sp.Trie)
	normalizedDay := nhbstate.NormalizePaymasterDay(day)
	if normalizedDay == "" {
		normalizedDay = sp.currentPaymasterDay()
	}
	normalizedMerchant := nhbstate.NormalizePaymasterMerchant(merchant)
	normalizedDevice := nhbstate.NormalizePaymasterDevice(device)

	snapshot := &PaymasterCounters{Day: normalizedDay, Merchant: normalizedMerchant, DeviceID: normalizedDevice}

	if normalizedMerchant != "" {
		merchantRecord, _, err := manager.PaymasterGetMerchantDay(normalizedMerchant, normalizedDay)
		if err != nil {
			return nil, err
		}
		if merchantRecord != nil {
			snapshot.MerchantTxCount = merchantRecord.TxCount
			snapshot.MerchantBudgetWei = new(big.Int).Set(merchantRecord.BudgetWei)
			snapshot.MerchantChargedWei = new(big.Int).Set(merchantRecord.ChargedWei)
		} else {
			snapshot.MerchantBudgetWei = big.NewInt(0)
			snapshot.MerchantChargedWei = big.NewInt(0)
		}
	} else {
		snapshot.MerchantBudgetWei = big.NewInt(0)
		snapshot.MerchantChargedWei = big.NewInt(0)
	}

	if normalizedMerchant != "" && normalizedDevice != "" {
		deviceRecord, _, err := manager.PaymasterGetDeviceDay(normalizedMerchant, normalizedDevice, normalizedDay)
		if err != nil {
			return nil, err
		}
		if deviceRecord != nil {
			snapshot.DeviceTxCount = deviceRecord.TxCount
			snapshot.DeviceBudgetWei = new(big.Int).Set(deviceRecord.BudgetWei)
			snapshot.DeviceChargedWei = new(big.Int).Set(deviceRecord.ChargedWei)
		} else {
			snapshot.DeviceBudgetWei = big.NewInt(0)
			snapshot.DeviceChargedWei = big.NewInt(0)
		}
	} else {
		snapshot.DeviceBudgetWei = big.NewInt(0)
		snapshot.DeviceChargedWei = big.NewInt(0)
	}

	globalRecord, _, err := manager.PaymasterGetGlobalDay(normalizedDay)
	if err != nil {
		return nil, err
	}
	if globalRecord != nil {
		snapshot.GlobalTxCount = globalRecord.TxCount
		snapshot.GlobalBudgetWei = new(big.Int).Set(globalRecord.BudgetWei)
		snapshot.GlobalChargedWei = new(big.Int).Set(globalRecord.ChargedWei)
	} else {
		snapshot.GlobalBudgetWei = big.NewInt(0)
		snapshot.GlobalChargedWei = big.NewInt(0)
	}

	return snapshot, nil
}

func (sp *StateProcessor) emitPaymasterAutoTopUpEvent(paymaster [20]byte, token string, amount, balance *big.Int, day, status, reason string) {
	if sp == nil {
		return
	}
	evt := events.PaymasterAutoTopUp{
		Paymaster: paymaster,
		Token:     strings.TrimSpace(token),
		Day:       strings.TrimSpace(day),
		Status:    strings.TrimSpace(status),
		Reason:    strings.TrimSpace(reason),
	}
	if amount != nil {
		evt.AmountWei = new(big.Int).Set(amount)
	}
	if balance != nil {
		evt.BalanceWei = new(big.Int).Set(balance)
	}
	sp.AppendEvent(evt.Event())
}

// defaultPaymasterTopUpFeeWei is 0 -- the paymaster auto-top-up skim fee
// (governance.ParamKeyPaymasterTopUpFeeWei) is a no-op until governance
// explicitly sets a nonzero rate. Unlike defaultMarketFlatFeeWei (which
// ships live at 0.1 NHB), this new fee mechanism defaults OFF so wiring it
// up here never silently changes the economics of the (currently disabled
// in production) paymaster auto top-up feature; an operator opts in via a
// ProposalKindParamUpdate proposal once ready.
const defaultPaymasterTopUpFeeWei = "0"

// paymasterSponsoredAsset is the asset sponsored gas is paid in: the sponsor's
// BalanceNHB is what EvaluateSponsorship checks and what a sponsored transfer
// debits (core/state_transition.go). It is therefore the asset an automatic
// top-up replenishes unless the policy names ZNHB explicitly.
const paymasterSponsoredAsset = "NHB"

// topUpAssetBalance returns account's balance of the top-up asset (NHB or
// ZNHB), reading an unset balance as zero.
func topUpAssetBalance(account *types.Account, token string) *big.Int {
	balance := account.BalanceNHB
	if token == "ZNHB" {
		balance = account.BalanceZNHB
	}
	if balance == nil {
		return big.NewInt(0)
	}
	return balance
}

// setTopUpAssetBalance stores value as account's balance of the top-up asset.
func setTopUpAssetBalance(account *types.Account, token string, value *big.Int) {
	if token == "ZNHB" {
		account.BalanceZNHB = value
		return
	}
	account.BalanceNHB = value
}

// accountHeld reports whether addr is one of the addresses in held.
func accountHeld(held [][]byte, addr []byte) bool {
	for _, h := range held {
		if bytes.Equal(h, addr) {
			return true
		}
	}
	return false
}

// readGovernedPaymasterTopUpFeeWei resolves the flat fee, in the top-up asset,
// skimmed from the funding account on every automatic paymaster top-up from the generic
// governance param store, falling back to defaultPaymasterTopUpFeeWei when
// never set. Mirrors core/market_native.go's readGovernedMarketFlatFeeWei
// exactly -- both are thin wrappers over readGovernedSwapRiskWei (defined in
// core/swap_risk_params.go), which despite its name/location is a generic
// "governed wei amount with a string default" reader.
func readGovernedPaymasterTopUpFeeWei(manager *nhbstate.Manager) (*big.Int, error) {
	return readGovernedSwapRiskWei(manager, governance.ParamKeyPaymasterTopUpFeeWei, defaultPaymasterTopUpFeeWei)
}

type paymasterTopUpMutation struct {
	paymaster        common.Address
	paymasterBytes   [20]byte
	paymasterRaw     []byte
	paymasterKey     string
	funding          [20]byte
	fundingRaw       []byte
	token            string
	amount           *big.Int
	previousBalance  *big.Int
	newBalance       *big.Int
	previousFunding  *big.Int
	newFunding       *big.Int
	// feeWei, treasuryRaw, previousTreasury and newTreasury track the
	// governance-adjustable skim (see readGovernedPaymasterTopUpFeeWei)
	// debited from the funding account alongside amount and credited to the
	// escrow fee treasury -- mirrors native/market/engine.go's FillListing
	// flatFeeWei pattern. treasuryRaw stays nil/empty when feeWei is zero,
	// so Rollback below knows not to touch a treasury account this
	// mutation never wrote to.
	feeWei           *big.Int
	treasuryRaw      []byte
	previousTreasury *big.Int
	newTreasury      *big.Int
	day              string
	previousDay      *nhbstate.PaymasterTopUpDay
	dayRecordExisted bool
	previousStatus   *nhbstate.PaymasterTopUpStatus
	statusExisted    bool
	// aggregateTouched is set once the aggregate day record has been written, so
	// Rollback restores it (previousAggregate nil: it did not exist) and a top-up
	// without an aggregate cap never touches the key.
	aggregateTouched  bool
	previousAggregate *nhbstate.PaymasterTopUpDay
}

// paymasterTopUpAggregateKey is the "paymaster" key of the day record that totals
// what the funding account paid out over all sponsors (PL-R5T-64). Sponsor keys
// are lower-case hex addresses, so it cannot collide with one.
const paymasterTopUpAggregateKey = "aggregate"

func (m *paymasterTopUpMutation) Finalize(sp *StateProcessor) {
	if m == nil || sp == nil {
		return
	}
	// Built directly rather than via emitPaymasterAutoTopUpEvent (used by
	// every failure call site above, whose signature stays untouched) so
	// the fee can ride along on the success event without threading a new
	// parameter through call sites that never carry one.
	evt := events.PaymasterAutoTopUp{
		Paymaster: m.paymasterBytes,
		Token:     strings.TrimSpace(m.token),
		Day:       strings.TrimSpace(m.day),
		Status:    "success",
	}
	if m.amount != nil {
		evt.AmountWei = new(big.Int).Set(m.amount)
	}
	if m.newBalance != nil {
		evt.BalanceWei = new(big.Int).Set(m.newBalance)
	}
	if m.feeWei != nil && m.feeWei.Sign() > 0 {
		evt.FeeWei = new(big.Int).Set(m.feeWei)
	}
	sp.AppendEvent(evt.Event())
	observability.Paymaster().RecordAutoTopUp("success", m.amount)
}

func (m *paymasterTopUpMutation) Rollback(sp *StateProcessor) error {
	if m == nil || sp == nil {
		return nil
	}
	account, err := sp.getAccount(m.paymasterRaw)
	if err != nil {
		return err
	}
	if account == nil {
		account = &types.Account{}
	}
	if m.previousBalance != nil {
		setTopUpAssetBalance(account, m.token, new(big.Int).Set(m.previousBalance))
	} else {
		setTopUpAssetBalance(account, m.token, big.NewInt(0))
	}
	if err := sp.setAccount(m.paymasterRaw, account); err != nil {
		return err
	}
	if len(m.fundingRaw) > 0 {
		fundingAccount, err := sp.getAccount(m.fundingRaw)
		if err != nil {
			return err
		}
		if fundingAccount == nil {
			fundingAccount = &types.Account{}
		}
		if m.previousFunding != nil {
			setTopUpAssetBalance(fundingAccount, m.token, new(big.Int).Set(m.previousFunding))
		} else {
			setTopUpAssetBalance(fundingAccount, m.token, big.NewInt(0))
		}
		if err := sp.setAccount(m.fundingRaw, fundingAccount); err != nil {
			return err
		}
	}
	if len(m.treasuryRaw) > 0 {
		treasuryAccount, err := sp.getAccount(m.treasuryRaw)
		if err != nil {
			return err
		}
		if treasuryAccount == nil {
			treasuryAccount = &types.Account{}
		}
		if m.previousTreasury != nil {
			setTopUpAssetBalance(treasuryAccount, m.token, new(big.Int).Set(m.previousTreasury))
		} else {
			setTopUpAssetBalance(treasuryAccount, m.token, big.NewInt(0))
		}
		if err := sp.setAccount(m.treasuryRaw, treasuryAccount); err != nil {
			return err
		}
	}
	manager := nhbstate.NewManager(sp.Trie)
	if m.aggregateTouched {
		if m.previousAggregate != nil {
			if err := manager.PaymasterPutTopUpDay(m.previousAggregate.Clone()); err != nil {
				return err
			}
		} else if err := manager.PaymasterDeleteTopUpDay(paymasterTopUpAggregateKey, m.day); err != nil {
			return err
		}
	}
	if m.dayRecordExisted {
		if m.previousDay != nil {
			if err := manager.PaymasterPutTopUpDay(m.previousDay.Clone()); err != nil {
				return err
			}
		}
	} else {
		if err := manager.PaymasterDeleteTopUpDay(m.paymasterKey, m.day); err != nil {
			return err
		}
	}
	if m.statusExisted {
		if m.previousStatus != nil {
			if err := manager.PaymasterPutTopUpStatus(m.previousStatus.Clone()); err != nil {
				return err
			}
		}
	} else {
		if err := manager.PaymasterDeleteTopUpStatus(m.paymasterKey); err != nil {
			return err
		}
	}
	return nil
}

// maybeAutoTopUpPaymaster replenishes the sponsor's balance of the policy's
// asset from the funding account when it has dipped below the floor. The
// asset is chosen once, from the policy (NHB unless the policy names ZNHB),
// and the balance check, the funding debit, the paymaster credit and the fee
// credit all use it. held lists accounts whose objects the caller has loaded
// and will still write after this call (the transfer's sender and
// recipient): the funding and fee accounts may not be one of them, because the
// caller's later write of its own object would undo this call's write to that
// account.
func (sp *StateProcessor) maybeAutoTopUpPaymaster(addr common.Address, raw []byte, account *types.Account, held ...[]byte) (*paymasterTopUpMutation, error) {
	if sp == nil || sp.execContext == nil {
		return nil, nil
	}
	policy := sp.paymasterTopUp.Clone()
	if !policy.Enabled {
		return nil, nil
	}
	if policy.DailyCapWei == nil || policy.DailyCapWei.Sign() <= 0 {
		return nil, errors.New("paymaster auto top-up requires a positive daily cap when enabled")
	}
	token := strings.ToUpper(strings.TrimSpace(policy.Token))
	if token == "" {
		token = paymasterSponsoredAsset
	}
	if token != "NHB" && token != "ZNHB" {
		return nil, nil
	}
	if account == nil {
		return nil, nil
	}
	if policy.MinBalanceWei == nil || policy.MinBalanceWei.Sign() <= 0 {
		return nil, nil
	}
	currentBalance := new(big.Int).Set(topUpAssetBalance(account, token))
	if currentBalance.Cmp(policy.MinBalanceWei) >= 0 {
		return nil, nil
	}
	amount := policy.TopUpAmountWei
	if amount == nil || amount.Sign() <= 0 {
		var paymasterBytes [20]byte
		copy(paymasterBytes[:], addr.Bytes())
		sp.emitPaymasterAutoTopUpEvent(paymasterBytes, token, nil, currentBalance, sp.currentPaymasterDay(), "failure", "amount_not_configured")
		observability.Paymaster().RecordAutoTopUp("failure", big.NewInt(0))
		return nil, nil
	}
	if addr == (common.Address{}) {
		var paymasterBytes [20]byte
		sp.emitPaymasterAutoTopUpEvent(paymasterBytes, token, nil, currentBalance, sp.currentPaymasterDay(), "failure", "paymaster_missing")
		observability.Paymaster().RecordAutoTopUp("failure", big.NewInt(0))
		return nil, nil
	}
	paymasterKey := strings.ToLower(addr.Hex())
	manager := nhbstate.NewManager(sp.Trie)
	// PL-R5T-64: when the policy names a sponsor role only an address holding it is
	// topped up. Without one any address that signs a sponsored transfer is.
	if role := strings.TrimSpace(policy.SponsorRole); role != "" && !manager.HasRole(role, addr.Bytes()) {
		var paymasterBytes [20]byte
		copy(paymasterBytes[:], addr.Bytes())
		sp.emitPaymasterAutoTopUpEvent(paymasterBytes, token, nil, currentBalance, sp.currentPaymasterDay(), "failure", "sponsor_not_registered")
		observability.Paymaster().RecordAutoTopUp("failure", big.NewInt(0))
		return nil, nil
	}
	feeWei, err := readGovernedPaymasterTopUpFeeWei(manager)
	if err != nil {
		return nil, err
	}
	if feeWei.Sign() > 0 && sp.escrowFeeTreasury == ([20]byte{}) {
		// Fail closed rather than silently crediting the zero address: a
		// governance vote can set the fee rate independently of whether
		// SetEscrowFeeTreasury has ever been wired up on this node, and the
		// two must never disagree about whether there's a real destination
		// for the skimmed fee.
		var paymasterBytes [20]byte
		copy(paymasterBytes[:], addr.Bytes())
		sp.emitPaymasterAutoTopUpEvent(paymasterBytes, token, nil, currentBalance, sp.currentPaymasterDay(), "failure", "treasury_missing")
		observability.Paymaster().RecordAutoTopUp("failure", big.NewInt(0))
		return nil, nil
	}
	// totalDebit is what actually leaves the funding account: the amount
	// credited to the paymaster plus the governance-adjustable skim, per
	// native/market/engine.go's FillListing (totalDebit = nhbCost +
	// flatFeeWei) -- feeWei is 0 (see defaultPaymasterTopUpFeeWei) until an
	// operator opts in, so totalDebit == amount and every byte of existing
	// behavior below is unchanged in that default case.
	totalDebit := new(big.Int).Add(amount, feeWei)
	day := sp.currentPaymasterDay()
	dayRecord, _, err := manager.PaymasterGetTopUpDay(paymasterKey, day)
	if err != nil {
		return nil, err
	}
	debitedSoFar := big.NewInt(0)
	if dayRecord != nil && dayRecord.DebitedWei != nil {
		debitedSoFar = new(big.Int).Set(dayRecord.DebitedWei)
	}
	// projected (and the DebitedWei value persisted below) is measured
	// against totalDebit, not the bare amount -- DailyCapWei is a cap on
	// the funding account's actual daily outflow, and the fee is part of
	// that outflow.
	projected := new(big.Int).Add(debitedSoFar, totalDebit)
	if policy.DailyCapWei != nil && policy.DailyCapWei.Sign() > 0 && projected.Cmp(policy.DailyCapWei) > 0 {
		var paymasterBytes [20]byte
		copy(paymasterBytes[:], addr.Bytes())
		sp.emitPaymasterAutoTopUpEvent(paymasterBytes, token, nil, currentBalance, day, "failure", "daily_cap_exceeded")
		observability.Paymaster().RecordAutoTopUp("failure", big.NewInt(0))
		return nil, nil
	}
	// PL-R5T-64: the cap on the funding account's outflow over all sponsors. The
	// per-sponsor cap above is keyed by the sponsor address, so a new address gets a
	// new allowance; this one is not. Nothing is read or written without it.
	var aggregateRecord *nhbstate.PaymasterTopUpDay
	aggregateProjected := (*big.Int)(nil)
	if policy.AggregateDailyCapWei != nil && policy.AggregateDailyCapWei.Sign() > 0 {
		aggregateRecord, _, err = manager.PaymasterGetTopUpDay(paymasterTopUpAggregateKey, day)
		if err != nil {
			return nil, err
		}
		aggregateSoFar := big.NewInt(0)
		if aggregateRecord != nil && aggregateRecord.DebitedWei != nil {
			aggregateSoFar = new(big.Int).Set(aggregateRecord.DebitedWei)
		}
		aggregateProjected = new(big.Int).Add(aggregateSoFar, totalDebit)
		if aggregateProjected.Cmp(policy.AggregateDailyCapWei) > 0 {
			var paymasterBytes [20]byte
			copy(paymasterBytes[:], addr.Bytes())
			sp.emitPaymasterAutoTopUpEvent(paymasterBytes, token, nil, currentBalance, day, "failure", "global_daily_cap_exceeded")
			observability.Paymaster().RecordAutoTopUp("failure", big.NewInt(0))
			return nil, nil
		}
	}
	statusRecord, _, err := manager.PaymasterGetTopUpStatus(paymasterKey)
	if err != nil {
		return nil, err
	}
	if policy.Cooldown > 0 && statusRecord != nil && statusRecord.LastUnix > 0 {
		last := time.Unix(int64(statusRecord.LastUnix), 0)
		if sp.blockTimestamp().Before(last.Add(policy.Cooldown)) {
			var paymasterBytes [20]byte
			copy(paymasterBytes[:], addr.Bytes())
			sp.emitPaymasterAutoTopUpEvent(paymasterBytes, token, nil, currentBalance, day, "failure", "cooldown_active")
			observability.Paymaster().RecordAutoTopUp("failure", big.NewInt(0))
			return nil, nil
		}
	}
	if policy.FundingAccount == ([20]byte{}) {
		var paymasterBytes [20]byte
		copy(paymasterBytes[:], addr.Bytes())
		sp.emitPaymasterAutoTopUpEvent(paymasterBytes, token, nil, currentBalance, day, "failure", "funding_account_missing")
		observability.Paymaster().RecordAutoTopUp("failure", big.NewInt(0))
		return nil, nil
	}
	funding := policy.FundingAccount
	fundingRaw := append([]byte(nil), funding[:]...)
	// The paymaster's own object is the one passed in, and the caller may hold
	// more (see held): a funding account that is one of them would be loaded
	// here as a second object for the same address and overwritten by the
	// caller's write, so the top-up refuses to run rather than lose the debit.
	if bytes.Equal(fundingRaw, raw) || accountHeld(held, fundingRaw) {
		var paymasterBytes [20]byte
		copy(paymasterBytes[:], addr.Bytes())
		sp.emitPaymasterAutoTopUpEvent(paymasterBytes, token, nil, currentBalance, day, "failure", "funding_account_in_use")
		observability.Paymaster().RecordAutoTopUp("failure", big.NewInt(0))
		return nil, nil
	}
	if feeWei.Sign() > 0 && accountHeld(held, sp.escrowFeeTreasury[:]) {
		var paymasterBytes [20]byte
		copy(paymasterBytes[:], addr.Bytes())
		sp.emitPaymasterAutoTopUpEvent(paymasterBytes, token, nil, currentBalance, day, "failure", "treasury_account_in_use")
		observability.Paymaster().RecordAutoTopUp("failure", big.NewInt(0))
		return nil, nil
	}
	fundingAccount, err := sp.getAccount(fundingRaw)
	if err != nil {
		return nil, err
	}
	if fundingAccount == nil {
		fundingAccount = &types.Account{}
	}
	operator := policy.Minter
	if operator == ([20]byte{}) {
		var paymasterBytes [20]byte
		copy(paymasterBytes[:], addr.Bytes())
		sp.emitPaymasterAutoTopUpEvent(paymasterBytes, token, nil, currentBalance, day, "failure", "operator_missing")
		observability.Paymaster().RecordAutoTopUp("failure", big.NewInt(0))
		return nil, nil
	}
	if strings.TrimSpace(policy.MinterRole) != "" {
		if !manager.HasRole(policy.MinterRole, operator[:]) {
			var paymasterBytes [20]byte
			copy(paymasterBytes[:], addr.Bytes())
			sp.emitPaymasterAutoTopUpEvent(paymasterBytes, token, nil, currentBalance, day, "failure", "operator_role_missing")
			observability.Paymaster().RecordAutoTopUp("failure", big.NewInt(0))
			return nil, nil
		}
	}
	approver := policy.Approver
	if approver == ([20]byte{}) {
		var paymasterBytes [20]byte
		copy(paymasterBytes[:], addr.Bytes())
		sp.emitPaymasterAutoTopUpEvent(paymasterBytes, token, nil, currentBalance, day, "failure", "approver_missing")
		observability.Paymaster().RecordAutoTopUp("failure", big.NewInt(0))
		return nil, nil
	}
	if bytes.Equal(operator[:], approver[:]) {
		var paymasterBytes [20]byte
		copy(paymasterBytes[:], addr.Bytes())
		sp.emitPaymasterAutoTopUpEvent(paymasterBytes, token, nil, currentBalance, day, "failure", "approver_missing")
		observability.Paymaster().RecordAutoTopUp("failure", big.NewInt(0))
		return nil, nil
	}
	if strings.TrimSpace(policy.ApproverRole) != "" {
		if !manager.HasRole(policy.ApproverRole, approver[:]) {
			var paymasterBytes [20]byte
			copy(paymasterBytes[:], addr.Bytes())
			sp.emitPaymasterAutoTopUpEvent(paymasterBytes, token, nil, currentBalance, day, "failure", "approver_role_missing")
			observability.Paymaster().RecordAutoTopUp("failure", big.NewInt(0))
			return nil, nil
		}
	}
	fundingBalance := new(big.Int).Set(topUpAssetBalance(fundingAccount, token))
	if fundingBalance.Cmp(totalDebit) < 0 {
		var paymasterBytes [20]byte
		copy(paymasterBytes[:], addr.Bytes())
		sp.emitPaymasterAutoTopUpEvent(paymasterBytes, token, nil, currentBalance, day, "failure", "funding_insufficient")
		observability.Paymaster().RecordAutoTopUp("failure", big.NewInt(0))
		return nil, nil
	}
	mutation := &paymasterTopUpMutation{
		paymaster:        addr,
		paymasterRaw:     append([]byte(nil), raw...),
		paymasterKey:     paymasterKey,
		funding:          funding,
		fundingRaw:       append([]byte(nil), fundingRaw...),
		token:            token,
		amount:           new(big.Int).Set(amount),
		feeWei:           new(big.Int).Set(feeWei),
		previousBalance:  new(big.Int).Set(currentBalance),
		previousFunding:  new(big.Int).Set(fundingBalance),
		day:              day,
		dayRecordExisted: dayRecord != nil,
		previousDay:      nil,
		statusExisted:    statusRecord != nil,
		previousStatus:   nil,
	}
	copy(mutation.paymasterBytes[:], addr.Bytes())
	if dayRecord != nil {
		mutation.previousDay = dayRecord.Clone()
	}
	if statusRecord != nil {
		mutation.previousStatus = statusRecord.Clone()
	}

	// One object per address, every delta applied to it, one write each. The
	// fee treasury is the funding account (the fee returns to where it came
	// from) or the paymaster itself in the configurations where those roles
	// share an address; only a third account is loaded separately.
	treasuryRaw := append([]byte(nil), sp.escrowFeeTreasury[:]...)
	var treasuryAccount *types.Account
	if feeWei.Sign() > 0 {
		switch {
		case bytes.Equal(treasuryRaw, fundingRaw):
			treasuryAccount = fundingAccount
		case bytes.Equal(treasuryRaw, raw):
			treasuryAccount = account
		default:
			treasuryAccount, err = sp.getAccount(treasuryRaw)
			if err != nil {
				return nil, err
			}
			if treasuryAccount == nil {
				treasuryAccount = &types.Account{}
			}
			mutation.treasuryRaw = treasuryRaw
			mutation.previousTreasury = new(big.Int).Set(topUpAssetBalance(treasuryAccount, token))
		}
	}
	setTopUpAssetBalance(fundingAccount, token, new(big.Int).Sub(topUpAssetBalance(fundingAccount, token), totalDebit))
	setTopUpAssetBalance(account, token, new(big.Int).Add(topUpAssetBalance(account, token), amount))
	if treasuryAccount != nil {
		setTopUpAssetBalance(treasuryAccount, token, new(big.Int).Add(topUpAssetBalance(treasuryAccount, token), feeWei))
	}
	mutation.newFunding = new(big.Int).Set(topUpAssetBalance(fundingAccount, token))
	mutation.newBalance = new(big.Int).Set(topUpAssetBalance(account, token))
	if len(mutation.treasuryRaw) > 0 {
		mutation.newTreasury = new(big.Int).Set(topUpAssetBalance(treasuryAccount, token))
	}

	if err := sp.setAccount(mutation.fundingRaw, fundingAccount); err != nil {
		return nil, err
	}
	if err := sp.setAccount(raw, account); err != nil {
		if rollbackErr := mutation.Rollback(sp); rollbackErr != nil {
			return nil, errors.Join(err, rollbackErr)
		}
		return nil, err
	}
	if len(mutation.treasuryRaw) > 0 {
		if err := sp.setAccount(mutation.treasuryRaw, treasuryAccount); err != nil {
			if rollbackErr := mutation.Rollback(sp); rollbackErr != nil {
				return nil, errors.Join(err, rollbackErr)
			}
			return nil, err
		}
	}

	updatedDay := dayRecord
	if updatedDay == nil {
		updatedDay = &nhbstate.PaymasterTopUpDay{Paymaster: paymasterKey, Day: day, DebitedWei: big.NewInt(0)}
	}
	updatedDay.DebitedWei = projected
	if err := manager.PaymasterPutTopUpDay(updatedDay); err != nil {
		if rollbackErr := mutation.Rollback(sp); rollbackErr != nil {
			return nil, errors.Join(err, rollbackErr)
		}
		return nil, err
	}

	if aggregateProjected != nil {
		updatedAggregate := &nhbstate.PaymasterTopUpDay{Paymaster: paymasterTopUpAggregateKey, Day: day, DebitedWei: aggregateProjected}
		mutation.aggregateTouched = true
		if aggregateRecord != nil {
			mutation.previousAggregate = aggregateRecord.Clone()
		}
		if err := manager.PaymasterPutTopUpDay(updatedAggregate); err != nil {
			if rollbackErr := mutation.Rollback(sp); rollbackErr != nil {
				return nil, errors.Join(err, rollbackErr)
			}
			return nil, err
		}
	}

	status := &nhbstate.PaymasterTopUpStatus{Paymaster: paymasterKey, LastUnix: uint64(sp.blockTimestamp().Unix())}
	if err := manager.PaymasterPutTopUpStatus(status); err != nil {
		if rollbackErr := mutation.Rollback(sp); rollbackErr != nil {
			return nil, errors.Join(err, rollbackErr)
		}
		return nil, err
	}
	return mutation, nil
}

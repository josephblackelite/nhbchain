package core

import (
	"errors"
	"math/big"
	"testing"
	"time"

	"nhbchain/config"
	nhbstate "nhbchain/core/state"
	"nhbchain/core/types"
	"nhbchain/crypto"
)

// A sponsored native transfer debits the sponsor a fee of a percentage of the transfer value
// whatever gas price the sender declared, while the sponsorship pre-check and the sponsor's
// daily cap meters used the declared cost (gas limit times gas price): with a declared price
// of 0 the budget was 0, checkPaymasterCaps returned at once and the caps never bound. These
// tests cover PaymasterCapsOnRealFeeActivationHeight (ledger PL-EXT-86). The policy is the
// one of the conservation tests: a fee of 10 percent, so a transfer of 10,000 costs the
// sponsor 1,000.

const (
	capsRealFeeActivation = uint64(500)
	capsRealFeeValue      = 10_000
	capsRealFeeFee        = 1_000
	capsRealFeeSponsorBal = 1_000_000
)

type capsRealFeeEnv struct {
	t       *testing.T
	sp      *StateProcessor
	sender  *crypto.PrivateKey
	sponsor *crypto.PrivateKey
	to      []byte
	nonce   uint64
}

// newCapsRealFeeEnv builds a state processor with the sponsored-transfer policy, the paymaster
// module on, a global daily cap of 2,500 (two real fees fit, three do not), the rule at
// activation and the block at height.
func newCapsRealFeeEnv(t *testing.T, activation, height uint64, limits PaymasterLimits) *capsRealFeeEnv {
	t.Helper()
	sp := newStakingStateProcessor(t)
	sp.SetPaymasterEnabled(true)
	sp.SetPaymasterLimits(limits)
	sp.SetValidatorRules(ValidatorRules{PaymasterCapsOnRealFeeActivationHeight: activation})
	var collector [20]byte
	collector[19] = 0x55
	sp.SetTransferGasPolicy(TransferGasPolicy{
		Enabled:           true,
		FreeSpendLimitWei: big.NewInt(0),
		Window:            TransferGasWindowLifetime,
		FeeCollector:      collector,
		FeeBps:            1_000,
	})
	env := &capsRealFeeEnv{t: t, sp: sp, to: make([]byte, 20)}
	env.to[19] = 0x77
	var err error
	if env.sender, err = crypto.GeneratePrivateKey(); err != nil {
		t.Fatalf("sender key: %v", err)
	}
	if env.sponsor, err = crypto.GeneratePrivateKey(); err != nil {
		t.Fatalf("sponsor key: %v", err)
	}
	seed := func(addr []byte, nhb int64) {
		if err := sp.setAccount(addr, &types.Account{BalanceNHB: big.NewInt(nhb), BalanceZNHB: big.NewInt(0), Stake: big.NewInt(0)}); err != nil {
			t.Fatalf("seed account: %v", err)
		}
	}
	seed(env.sender.PubKey().Address().Bytes(), 100_000_000)
	seed(env.sponsor.PubKey().Address().Bytes(), capsRealFeeSponsorBal)
	seed(env.to, 0)
	sp.BeginBlock(height, time.Date(2024, time.January, 2, 8, 0, 0, 0, time.UTC))
	return env
}

func (e *capsRealFeeEnv) tx(gasPrice int64) *types.Transaction {
	e.t.Helper()
	tx := &types.Transaction{
		ChainID:   types.NHBChainID(),
		Type:      types.TxTypeTransfer,
		Nonce:     e.nonce,
		To:        append([]byte(nil), e.to...),
		Value:     big.NewInt(capsRealFeeValue),
		GasLimit:  21_000,
		GasPrice:  big.NewInt(gasPrice),
		Paymaster: e.sponsor.PubKey().Address().Bytes(),
	}
	signPaymaster(e.t, tx, e.sponsor)
	signTransaction(e.t, tx, e.sender)
	return tx
}

// send applies one sponsored transfer declaring gasPrice; the nonce advances only when it
// was applied.
func (e *capsRealFeeEnv) send(gasPrice int64) error {
	e.t.Helper()
	err := e.sp.ApplyTransaction(e.tx(gasPrice))
	if err == nil {
		e.nonce++
	}
	return err
}

func (e *capsRealFeeEnv) sponsorBalance() int64 {
	e.t.Helper()
	acc, err := e.sp.getAccount(e.sponsor.PubKey().Address().Bytes())
	if err != nil {
		e.t.Fatalf("sponsor account: %v", err)
	}
	return acc.BalanceNHB.Int64()
}

func (e *capsRealFeeEnv) globalMeter() (budget, charged int64) {
	e.t.Helper()
	day := e.sp.currentPaymasterDay()
	record, _, err := nhbstate.NewManager(e.sp.Trie).PaymasterGetGlobalDay(day)
	if err != nil {
		e.t.Fatalf("global meter: %v", err)
	}
	if record == nil {
		return 0, 0
	}
	if record.BudgetWei != nil {
		budget = record.BudgetWei.Int64()
	}
	if record.ChargedWei != nil {
		charged = record.ChargedWei.Int64()
	}
	return budget, charged
}

func capsRealFeeLimits() PaymasterLimits {
	return PaymasterLimits{GlobalDailyCapWei: big.NewInt(2_500)}
}

// Off, by default and below the height, a transfer that declares a gas price of 0 is metered
// at 0: five of them drain 5,000 from the sponsor past a global cap of 2,500, and the budget
// meter stays at 0 while the charged meter shows the debit.
func TestPaymasterCapsOffLetAZeroPriceTransferDrainTheSponsorPastItsCap(t *testing.T) {
	for _, tc := range []struct {
		name       string
		activation uint64
		height     uint64
	}{
		{"default", 0, 1_000_000},
		{"below the height", capsRealFeeActivation, capsRealFeeActivation - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newCapsRealFeeEnv(t, tc.activation, tc.height, capsRealFeeLimits())
			for i := 0; i < 5; i++ {
				if err := env.send(0); err != nil {
					t.Fatalf("transfer %d: %v", i, err)
				}
			}
			if got := env.sponsorBalance(); got != capsRealFeeSponsorBal-5*capsRealFeeFee {
				t.Fatalf("sponsor balance %d, want %d", got, capsRealFeeSponsorBal-5*capsRealFeeFee)
			}
			if budget, charged := env.globalMeter(); budget != 0 || charged != 5*capsRealFeeFee {
				t.Fatalf("meters: budget %d (want 0), charged %d (want %d)", budget, charged, 5*capsRealFeeFee)
			}
		})
	}
}

// From the height the cap binds on the real fee: two transfers fit under 2,500, the third
// (projected 3,000) is refused as throttled, the sponsor lost exactly 2,000 and the budget
// meter equals the charged meter.
func TestPaymasterCapsOnBindOnTheRealFee(t *testing.T) {
	for _, height := range []uint64{capsRealFeeActivation, capsRealFeeActivation + 1, 5_000_000} {
		env := newCapsRealFeeEnv(t, capsRealFeeActivation, height, capsRealFeeLimits())
		for i := 0; i < 2; i++ {
			if err := env.send(0); err != nil {
				t.Fatalf("height %d transfer %d: %v", height, i, err)
			}
		}
		err := env.send(0)
		if !errors.Is(err, ErrSponsorshipRejected) {
			t.Fatalf("height %d: the third transfer returned %v, want ErrSponsorshipRejected", height, err)
		}
		if got := env.sponsorBalance(); got != capsRealFeeSponsorBal-2*capsRealFeeFee {
			t.Fatalf("height %d: sponsor balance %d, want %d", height, got, capsRealFeeSponsorBal-2*capsRealFeeFee)
		}
		if budget, charged := env.globalMeter(); budget != 2*capsRealFeeFee || charged != 2*capsRealFeeFee {
			t.Fatalf("height %d: meters budget %d charged %d, want both %d", height, budget, charged, 2*capsRealFeeFee)
		}
	}
}

// A declared cost above the real fee is kept: the rule takes the larger of the two, so a
// sender cannot lower the assessment and an honest high declaration is not lowered.
func TestPaymasterCapsOnKeepALargerDeclaredCost(t *testing.T) {
	for _, tc := range []struct {
		name       string
		activation uint64
	}{{"off", 0}, {"on", capsRealFeeActivation}} {
		t.Run(tc.name, func(t *testing.T) {
			env := newCapsRealFeeEnv(t, tc.activation, capsRealFeeActivation, PaymasterLimits{})
			assessment, err := env.sp.EvaluateSponsorship(env.tx(1)) // 21,000 declared against a fee of 1,000
			if err != nil {
				t.Fatalf("evaluate: %v", err)
			}
			if assessment.Status != SponsorshipStatusReady || assessment.GasCost.Int64() != 21_000 {
				t.Fatalf("status %s cost %s, want ready at the declared 21000", assessment.Status, assessment.GasCost)
			}
		})
	}
}

// The assessed cost of a zero-price transfer is the real fee from the height and 0 before it.
func TestPaymasterCapsOnAssessAZeroPriceTransferAtTheFee(t *testing.T) {
	off := newCapsRealFeeEnv(t, capsRealFeeActivation, capsRealFeeActivation-1, PaymasterLimits{})
	assessment, err := off.sp.EvaluateSponsorship(off.tx(0))
	if err != nil {
		t.Fatalf("evaluate below the height: %v", err)
	}
	if assessment.GasCost.Sign() != 0 {
		t.Fatalf("below the height the cost is %s, want 0", assessment.GasCost)
	}
	on := newCapsRealFeeEnv(t, capsRealFeeActivation, capsRealFeeActivation, PaymasterLimits{})
	assessment, err = on.sp.EvaluateSponsorship(on.tx(0))
	if err != nil {
		t.Fatalf("evaluate at the height: %v", err)
	}
	if assessment.GasCost.Int64() != capsRealFeeFee {
		t.Fatalf("at the height the cost is %s, want %d", assessment.GasCost, capsRealFeeFee)
	}
}

// The balance pre-check uses the real fee too: a sponsor that cannot cover it is reported
// as having an insufficient balance at assessment, where before the height the assessment
// was ready (and the transfer failed later, at execution).
func TestPaymasterCapsOnBalanceCheckUsesTheRealFee(t *testing.T) {
	for _, tc := range []struct {
		name       string
		activation uint64
		want       SponsorshipStatus
	}{
		{"off", 0, SponsorshipStatusReady},
		{"on", capsRealFeeActivation, SponsorshipStatusInsufficientBalance},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newCapsRealFeeEnv(t, tc.activation, capsRealFeeActivation, PaymasterLimits{})
			if err := env.sp.setAccount(env.sponsor.PubKey().Address().Bytes(), &types.Account{BalanceNHB: big.NewInt(capsRealFeeFee - 1), BalanceZNHB: big.NewInt(0), Stake: big.NewInt(0)}); err != nil {
				t.Fatalf("lower the sponsor's balance: %v", err)
			}
			assessment, err := env.sp.EvaluateSponsorship(env.tx(0))
			if err != nil {
				t.Fatalf("evaluate: %v", err)
			}
			if assessment.Status != tc.want {
				t.Fatalf("status %s, want %s", assessment.Status, tc.want)
			}
		})
	}
}

// With no fee policy the real fee is 0 and nothing changes; a transaction that is not a
// native transfer is never touched by the rule.
func TestPaymasterCapsOnLeaveNoFeePolicyAndOtherTypesAlone(t *testing.T) {
	env := newCapsRealFeeEnv(t, capsRealFeeActivation, capsRealFeeActivation, PaymasterLimits{})
	env.sp.SetTransferGasPolicy(TransferGasPolicy{})
	assessment, err := env.sp.EvaluateSponsorship(env.tx(0))
	if err != nil {
		t.Fatalf("evaluate with no policy: %v", err)
	}
	if assessment.GasCost.Sign() != 0 {
		t.Fatalf("with no fee policy the cost is %s, want 0", assessment.GasCost)
	}

	env = newCapsRealFeeEnv(t, capsRealFeeActivation, capsRealFeeActivation, PaymasterLimits{})
	other := env.tx(0)
	other.Type = types.TxTypeRegisterIdentity
	assessment, err = env.sp.EvaluateSponsorship(other)
	if err != nil {
		t.Fatalf("evaluate another type: %v", err)
	}
	if assessment.GasCost != nil && assessment.GasCost.Sign() != 0 {
		t.Fatalf("a transaction that is not a native transfer was assessed at %s, want 0", assessment.GasCost)
	}
}

// The rule is read from the setting of the same name, off when the setting is not there,
// and the processor reports what it was given.
func TestPaymasterCapsRuleIsReadFromTheConfig(t *testing.T) {
	if got := ValidatorRulesFromConfig(&config.Config{}).PaymasterCapsOnRealFeeActivationHeight; got != 0 {
		t.Fatalf("rule with no setting = %d, want 0 (off)", got)
	}
	cfg := &config.Config{PaymasterCapsOnRealFeeActivationHeight: capsRealFeeActivation}
	if got := ValidatorRulesFromConfig(cfg).PaymasterCapsOnRealFeeActivationHeight; got != capsRealFeeActivation {
		t.Fatalf("rule read from the config = %d, want %d", got, capsRealFeeActivation)
	}
	env := newCapsRealFeeEnv(t, capsRealFeeActivation, 1, PaymasterLimits{})
	if got := env.sp.ValidatorRulesInForce().PaymasterCapsOnRealFeeActivationHeight; got != capsRealFeeActivation {
		t.Fatalf("rule in force = %d, want %d", got, capsRealFeeActivation)
	}
}

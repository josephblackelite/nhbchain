package core

import (
	"math/big"
	"testing"
	"time"

	"nhbchain/config"
	nhbstate "nhbchain/core/state"
	"nhbchain/core/types"
	"nhbchain/native/loyalty"
)

// PL-EXT-61 through the real transaction path: a merchant that sends NHB to itself earns
// the program reward from its business's paymaster until LoyaltyProgramSelfTransferActivationHeight,
// and nothing from it. The environment of the program reward tests is used with a second
// business and program owned by the sender's own address, so the sender is its own merchant.

const loyaltySelfTransferActivation = uint64(500)

// newSelfMerchantEnv adds a business and a 1200 bps program owned by the sender's address
// to the program reward environment, with the same paymaster as the first business.
func newSelfMerchantEnv(t *testing.T, activation uint64) *loyaltyRewardEnv {
	t.Helper()
	env := newLoyaltyRewardEnv(t, "")
	env.sp.SetValidatorRules(ValidatorRules{LoyaltyProgramSelfTransferActivationHeight: activation})
	registry := loyalty.NewRegistry(nhbstate.NewManager(env.sp.Trie))
	bizID, err := registry.RegisterBusiness(env.sender, "self merchant")
	if err != nil {
		t.Fatalf("register the self business: %v", err)
	}
	var admin [20]byte
	admin[19] = 0x50
	if err := registry.SetPaymaster(bizID, env.paymaster, env.paymaster); err != nil {
		t.Fatalf("paymaster opt-in: %v", err)
	}
	if err := registry.SetPaymaster(bizID, admin, env.paymaster); err != nil {
		t.Fatalf("set the paymaster: %v", err)
	}
	if err := registry.AddMerchantAddress(bizID, env.sender); err != nil {
		t.Fatalf("add the merchant address: %v", err)
	}
	var programID loyalty.ProgramID
	programID[31] = 0x02
	if err := registry.CreateProgram(env.sender, &loyalty.Program{
		ID:              programID,
		Owner:           env.sender,
		TokenSymbol:     "ZNHB",
		AccrualBps:      1200,
		MinSpendWei:     big.NewInt(0),
		DailyCapProgram: big.NewInt(100_000),
		CapPerTx:        big.NewInt(400),
		Active:          true,
	}); err != nil {
		t.Fatalf("create the self program: %v", err)
	}
	return env
}

func (e *loyaltyRewardEnv) at(height uint64) {
	e.sp.BeginBlock(height, time.Unix(1_700_000_000, 0).UTC())
}

// payTo sends amount from the sender to to, advancing the sender's nonce.
func (e *loyaltyRewardEnv) payTo(t *testing.T, to [20]byte, amount int64) {
	t.Helper()
	acc, err := e.sp.getAccount(e.sender[:])
	if err != nil {
		t.Fatalf("sender account: %v", err)
	}
	tx := &types.Transaction{
		ChainID:  types.NHBChainID(),
		Type:     types.TxTypeTransfer,
		Nonce:    acc.Nonce,
		To:       append([]byte(nil), to[:]...),
		Value:    big.NewInt(amount),
		GasLimit: 21_000,
		GasPrice: big.NewInt(1),
	}
	if err := tx.Sign(e.senderKey.PrivateKey); err != nil {
		t.Fatalf("sign transfer: %v", err)
	}
	if err := e.sp.ApplyTransaction(tx); err != nil {
		t.Fatalf("apply transfer: %v", err)
	}
}

// Off, by default and below the height, the self-transfer is paid 240 ZNHB by the
// paymaster, and again on a second self-transfer: the drain of the report.
func TestLoyaltyProgramSelfTransferOffPaysTheMerchantItself(t *testing.T) {
	for _, tc := range []struct {
		name       string
		activation uint64
		height     uint64
	}{
		{"default", 0, 1_000_000},
		{"below the height", loyaltySelfTransferActivation, loyaltySelfTransferActivation - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newSelfMerchantEnv(t, tc.activation)
			env.at(tc.height)
			env.payTo(t, env.sender, 2_000)
			env.payTo(t, env.sender, 2_000)
			_, senderZ := env.balances(t, env.sender)
			_, paymasterZ := env.balances(t, env.paymaster)
			assertBig(t, "the merchant's ZNHB after two self-transfers", senderZ, 480)
			assertBig(t, "the paymaster's ZNHB", paymasterZ, 120)
		})
	}
}

// From the height the self-transfer earns nothing and the paymaster keeps its 600.
func TestLoyaltyProgramSelfTransferOnPaysNothing(t *testing.T) {
	for _, height := range []uint64{loyaltySelfTransferActivation, loyaltySelfTransferActivation + 1, 5_000_000} {
		env := newSelfMerchantEnv(t, loyaltySelfTransferActivation)
		env.at(height)
		znhbBefore := func() *big.Int { _, z := env.totals(t); return z }()
		env.payTo(t, env.sender, 2_000)
		env.payTo(t, env.sender, 2_000)
		_, senderZ := env.balances(t, env.sender)
		_, paymasterZ := env.balances(t, env.paymaster)
		assertBig(t, "the merchant's ZNHB", senderZ, 0)
		assertBig(t, "the paymaster's ZNHB", paymasterZ, 600)
		if _, after := env.totals(t); after.Cmp(znhbBefore) != 0 {
			t.Fatalf("height %d: ZNHB moved: before %s after %s", height, znhbBefore, after)
		}
	}
}

// From the height a transfer to another merchant is paid as before.
func TestLoyaltyProgramSelfTransferOnStillPaysATransferToAnotherMerchant(t *testing.T) {
	env := newSelfMerchantEnv(t, loyaltySelfTransferActivation)
	env.at(loyaltySelfTransferActivation)
	env.payTo(t, env.merchant, 2_000)
	_, senderZ := env.balances(t, env.sender)
	_, paymasterZ := env.balances(t, env.paymaster)
	assertBig(t, "the customer's ZNHB", senderZ, 240)
	assertBig(t, "the paymaster's ZNHB", paymasterZ, 360)
}

// The state the engine is handed reports the rule by height, off when the height is 0, and
// the rule is read from the setting of the same name.
func TestLoyaltyProgramSelfTransferRuleFollowsTheHeightAndTheConfig(t *testing.T) {
	env := newSelfMerchantEnv(t, loyaltySelfTransferActivation)
	state := loyaltyRewardState{env.sp}
	env.at(loyaltySelfTransferActivation - 1)
	if state.LoyaltyProgramSelfTransferRefused() {
		t.Fatalf("the rule is on one block before its height")
	}
	env.at(loyaltySelfTransferActivation)
	if !state.LoyaltyProgramSelfTransferRefused() {
		t.Fatalf("the rule is off at its height")
	}
	env.sp.SetValidatorRules(ValidatorRules{})
	env.at(5_000_000)
	if state.LoyaltyProgramSelfTransferRefused() {
		t.Fatalf("the rule is on with its setting at 0")
	}

	if got := ValidatorRulesFromConfig(&config.Config{}).LoyaltyProgramSelfTransferActivationHeight; got != 0 {
		t.Fatalf("rule with no setting = %d, want 0 (off)", got)
	}
	cfg := &config.Config{LoyaltyProgramSelfTransferActivationHeight: loyaltySelfTransferActivation}
	if got := ValidatorRulesFromConfig(cfg).LoyaltyProgramSelfTransferActivationHeight; got != loyaltySelfTransferActivation {
		t.Fatalf("rule read from the config = %d, want %d", got, loyaltySelfTransferActivation)
	}
}

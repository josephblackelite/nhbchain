package main

import (
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"

	"nhbchain/core/genesis"
	"nhbchain/crypto"
)

// liveQuorumCertActivationHeight is the height above which both live validators require a quorum certificate on every block that reaches them through peer
// sync (config QuorumCertActivationHeight). It is the same on every validator, so a node that follows the live network carries the same value: with 0 it would
// commit synced blocks without ever checking who signed them. Change it here, in config.toml and in the tests together, in the release that changes the live value.
const liveQuorumCertActivationHeight uint64 = 1380200

// liveRewardsByStakeFromEpoch is the first epoch whose emission the live validators pay by stake (config RewardsByStakeFromEpoch); zero would mean the earlier split. A node that starts from a snapshot executes every later block itself, so it must carry the same value: with another it would compute other
// reward payouts at an epoch boundary, a different state root, and stop following the network. Change it here, in config.toml and in the tests together, in
// the release that changes the live value.
const liveRewardsByStakeFromEpoch uint64 = 17280

// liveChainRules are the other settings that decide what a block leaves behind or
// whether a transaction is valid, each with the value the live validators run with:
// the five activation heights set on 2026-10-25 (1718500 to 1723300) and the block
// time of the duplicate-parameter-key rule, and 0 (off) for every rule not yet
// switched on. A node that starts from a snapshot executes every later block itself,
// so one set to another value computes another state root at the first block it
// applies to and stops following the network (a follower with RewardsByStakeFromEpoch
// left at 0 refuses block 2,321,100, the first epoch boundary after the hosted
// snapshot). A key left out of the file is the default, 0. Change a value here, in
// config.toml and in the tests together, in the release that changes the live value.
var liveChainRules = []struct {
	table string // "" for a top-level key
	key   string
	live  uint64
}{
	{"", "POSSweepSkipActivationHeight", 1718500},
	{"", "POSHoldUnstakeGuardActivationHeight", 1718500},
	{"", "GovCreditPreservationActivationHeight", 1719700},
	{"", "FeeRouteAliasActivationHeight", 1720900},
	{"", "LendingFixedTermIDActivationHeight", 1723300},
	{"", "NHBSupplyGenesisCorrectionActivationHeight", 0},
	{"", "TransferMonthlyFreeTierActivationHeight", 0},
	{"", "LoyaltyBudgetFloorActivationHeight", 0},
	{"", "PotsoGovernanceWeightActivationHeight", 0},
	{"", "ValidatorFlagNonceActivationHeight", 2726000},
	{"", "MintRunningChainIDActivationHeight", 0},
	{"", "MintPhaseEChainIDRetireHeight", 0},
	{"", "TxNetworkChainIDActivationHeight", 0},
	{"", "VoteChainBindingActivationHeight", 2726000},
	{"", "SlashEligibilityRefreshActivationHeight", 2726000},
	{"", "SlashPendingUnbondsActivationHeight", 2726000},
	{"", "EvidenceIntakeGuardActivationHeight", 2726000},
	{"", "StakeAPRFromStateActivationHeight", 3359500},
	{"", "ValidatorAdmissionGuardActivationHeight", 0},
	{"", "ValidatorAdmissionProbationSeconds", 0},
	{"", "PotsoTreasuryShortfallActivationHeight", 0},
	{"", "LendingAccountingFixesActivationHeight", 3359500},
	{"", "LendingPoolLimitsActivationHeight", 3359500},
	{"", "LendingMaxPools", 64},
	{"", "LendingPoolIDMaxLength", 64},
	{"", "LendingRefPriceGuardsActivationHeight", 3338000},
	{"", "LendingRefPriceMaxAheadSeconds", 300},
	{"", "LendingRefPriceMaxAgeSeconds", 3600},
	{"", "LendingRiskActivationHeight", 0},
	{"", "LendingFeeWithdrawActivationHeight", 0},
	{"", "PaymasterSponsorBindingActivationHeight", 3338000},
	{"", "LoyaltyPaymasterConsentActivationHeight", 0},
	{"", "LoyaltyCounterpartyCapActivationHeight", 0},
	{"", "BuybackMinAskActivationHeight", 0},
	{"", "SubscriptionsPauseSettlementActivationHeight", 0},
	{"", "SubscriptionsChargeHistoryMigrationActivationHeight", 0},
	{"", "BuybackUnpriceableEpochRefundActivationHeight", 2674600},
	{"", "SwapVoucherSignedBudgetActivationHeight", 2674600},
	{"", "SponsoredTransferFeeCreditActivationHeight", 2674600},
	{"", "UniformTransferFeeActivationHeight", 2770000},
	{"", "TransferFeeGovernanceActivationHeight", 2770000},
	{"", "TransferFeeGovernanceDelayBlocks", 41760},
	{"", "BuybackPriceGuardActivationHeight", 2770000},
	{"", "EpochSettlementFailsafeActivationHeight", 2770000},
	{"", "TransferFeeStrictAllowanceActivationHeight", 2770000},
	{"", "SaleReferenceActivationHeight", 0},
	{"", "SaleReferenceMaxAgeSeconds", 0},
	{"", "SaleReferenceMaxStepBps", 0},
	{"", "ZNHBCurveScaleActivationHeight", 3139000},
	{"", "ZNHBCurveScaleFactor", 10},
	{"", "DelegatorHoldWeightActivationHeight", 3359500},
	{"", "StakerPoolTargetFilterActivationHeight", 3422000},
	{"", "POSIntentRefOwnerActivationHeight", 3422000},
	{"", "LoyaltyProgramSelfTransferActivationHeight", 3422000},
	{"", "PaymasterCapsOnRealFeeActivationHeight", 3422000},
	{"", "SwapReconcileIDNoCommaActivationHeight", 3422000},
	{"", "UsernameIndexWriteOnChangeActivationHeight", 3422000},
	{"", "PotsoAbuseGuardsActivationHeight", 0},
	{"", "HeartbeatTimestampBoundActivationHeight", 3359500},
	{"", "HeartbeatBlockBoundsActivationHeight", 3422000},
	{"", "LendingClosedDayClampActivationHeight", 0},
	{"", "SlashSparesPOSHoldsActivationHeight", 3359500},
	{"", "GovernanceStakeVotingActivationHeight", 0},
	{"", "EscrowEnvelopeChainBindingActivationHeight", 3338000},
	{"swap", "PayoutReceiptActivationHeight", 0},
	{"bridge", "BridgeActivationHeight", 0},
	{"amm", "AmmActivationHeight", 0},
	{"amm", "SwapStartHeight", 0},
	{"governance", "RejectAmbiguousParamKeysFromUnix", 1792936800},
}

// A node that starts from a snapshot executes every later block itself, so the
// consensus-relevant values of its config must be the ones the live validators
// run with. Most of them are addresses of the network's treasury, which the
// genesis file names; the check below reads them from there instead of
// repeating them, so a config can only pass by agreeing with the genesis.
//
// liveConfigView is the part of config.toml the check reads.
type liveConfigView struct {
	QuorumCertActivationHeight uint64 `toml:"QuorumCertActivationHeight"`
	RewardsByStakeFromEpoch    uint64 `toml:"RewardsByStakeFromEpoch"`
	Potso                      struct {
		Rewards struct {
			TreasuryAddress string `toml:"TreasuryAddress"`
		} `toml:"rewards"`
	} `toml:"potso"`
	Subscriptions struct {
		Treasury string `toml:"Treasury"`
	} `toml:"subscriptions"`
	Global struct {
		Fees struct {
			OwnerWallet string `toml:"OwnerWallet"`
			Assets      []struct {
				Asset       string `toml:"Asset"`
				OwnerWallet string `toml:"OwnerWallet"`
			} `toml:"Assets"`
		} `toml:"Fees"`
	} `toml:"global"`
}

// The node's config loader quotes a bare NetworkId first (config.Load): a
// chain id above 2^63 is not a TOML integer.
var bareNetworkID = regexp.MustCompile(`(?m)^([ \t]*NetworkId[ \t]*=[ \t]*)(\d+)([ \t]*)$`)

func sameAddress(want, got string) bool {
	a, err := crypto.DecodeAddress(strings.TrimSpace(want))
	if err != nil {
		return false
	}
	b, err := crypto.DecodeAddress(strings.TrimSpace(got))
	if err != nil {
		return false
	}
	return a.Prefix() == b.Prefix() && string(a.Bytes()) == string(b.Bytes())
}

// checkLiveConfig returns what is wrong with the consensus-relevant values of
// the config at configPath, given the genesis file the node is started from.
// An empty result means the config passes. It reads both files and writes
// nothing.
func checkLiveConfig(configPath, genesisPath string) ([]string, error) {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return nil, err
	}
	var cfg liveConfigView
	text := string(bareNetworkID.ReplaceAll(raw, []byte(`$1"$2"$3`)))
	if _, err := toml.Decode(text, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", configPath, err)
	}
	var generic map[string]any
	if _, err := toml.Decode(text, &generic); err != nil {
		return nil, fmt.Errorf("parse %s: %w", configPath, err)
	}
	spec, err := genesis.LoadGenesisSpec(genesisPath)
	if err != nil {
		return nil, fmt.Errorf("load genesis %s: %w", genesisPath, err)
	}
	adminBytes, ok := spec.AdminWalletAddress()
	if !ok {
		return nil, fmt.Errorf("genesis %s names no adminWallet", genesisPath)
	}
	admin, err := crypto.NewAddress(crypto.NHBPrefix, adminBytes[:])
	if err != nil {
		return nil, err
	}
	if spec.LoyaltyGlobal == nil || strings.TrimSpace(spec.LoyaltyGlobal.Treasury) == "" {
		return nil, fmt.Errorf("genesis %s names no loyaltyGlobal treasury", genesisPath)
	}
	znhbTreasury := strings.TrimSpace(spec.LoyaltyGlobal.Treasury)

	var bad []string
	expect := func(name, got, want string) {
		if !sameAddress(want, got) {
			bad = append(bad, fmt.Sprintf("%s is %q, the genesis treasury is %s", name, got, want))
		}
	}
	if cfg.QuorumCertActivationHeight != liveQuorumCertActivationHeight {
		bad = append(bad, fmt.Sprintf("QuorumCertActivationHeight is %d, the live validators run with %d", cfg.QuorumCertActivationHeight, liveQuorumCertActivationHeight))
	}
	if cfg.RewardsByStakeFromEpoch != liveRewardsByStakeFromEpoch {
		bad = append(bad, fmt.Sprintf("RewardsByStakeFromEpoch is %d, the live validators run with %d", cfg.RewardsByStakeFromEpoch, liveRewardsByStakeFromEpoch))
	}
	for _, rule := range liveChainRules {
		scope := generic
		label := rule.key
		if rule.table != "" {
			scope, _ = generic[rule.table].(map[string]any)
			label = "[" + rule.table + "] " + rule.key
		}
		got := uint64(0)
		switch v := scope[rule.key].(type) {
		case nil:
		case int64:
			got = uint64(v)
		default:
			bad = append(bad, fmt.Sprintf("%s is %v, not a whole number", label, v))
			continue
		}
		if got != rule.live {
			bad = append(bad, fmt.Sprintf("%s is %d, the live validators run with %d", label, got, rule.live))
		}
	}
	expect("[global.Fees] OwnerWallet", cfg.Global.Fees.OwnerWallet, admin.String())
	assets := map[string]string{}
	for _, a := range cfg.Global.Fees.Assets {
		assets[strings.ToUpper(strings.TrimSpace(a.Asset))] = a.OwnerWallet
	}
	for asset, want := range map[string]string{"NHB": admin.String(), "ZNHB": znhbTreasury} {
		got, present := assets[asset]
		if !present {
			bad = append(bad, fmt.Sprintf("[[global.Fees.Assets]] has no %s entry", asset))
			continue
		}
		expect("[[global.Fees.Assets]] "+asset+" OwnerWallet", got, want)
	}
	expect("[subscriptions] Treasury", cfg.Subscriptions.Treasury, admin.String())
	expect("[potso.rewards] TreasuryAddress", cfg.Potso.Rewards.TreasuryAddress, znhbTreasury)
	return bad, nil
}

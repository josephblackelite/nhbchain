package core

import (
	"bytes"
	"fmt"
	"log/slog"
	"math/big"
	"sort"
	"strconv"

	"nhbchain/core/epoch"
	"nhbchain/core/rewards"
	nhbstate "nhbchain/core/state"
	"nhbchain/core/types"
	"nhbchain/crypto"
	"nhbchain/native/pos"
)

func cloneRewardAccumulator(acc *rewards.Accumulator) *rewards.Accumulator {
	if acc == nil {
		return nil
	}
	return acc.Clone()
}

func (sp *StateProcessor) accrueEpochRewards(height uint64) error {
	if !sp.rewardConfig.IsEnabled() {
		return nil
	}
	length := sp.epochConfig.Length
	if length == 0 || height == 0 {
		return nil
	}
	epochNumber := ((height - 1) / length) + 1
	emission := sp.rewardConfig.EmissionForEpoch(epochNumber)
	if emission == nil || emission.Sign() == 0 {
		if sp.rewardAccrual != nil && sp.rewardAccrual.Epoch != epochNumber {
			sp.rewardAccrual = nil
		}
		return nil
	}
	validatorsPlan, stakersPlan, engagementPlan := sp.rewardConfig.SplitEmission(emission)
	if sp.rewardAccrual == nil || sp.rewardAccrual.Epoch != epochNumber {
		sp.rewardAccrual = rewards.NewAccumulator(epochNumber, length, validatorsPlan, stakersPlan, engagementPlan)
	}
	if sp.rewardAccrual == nil {
		return nil
	}
	blockIndex := ((height - 1) % length) + 1
	if sp.rewardAccrual.BlocksProcessed >= blockIndex {
		return nil
	}
	sp.rewardAccrual.AccrueBlock()
	return nil
}

// rewardShortAdminLiquid is the short_reason of an epoch whose payout the admin
// wallet's liquid ZNHB limited (see core/settlement_failsafe.go).
const rewardShortAdminLiquid = "admin_liquid_balance"

// scaleRewardToBudget proportionally reduces amount so that, summed across
// every reward category, an epoch's total payout never exceeds budget.
// Always rounds down (protocol-favoring, mirroring curve.RoundZNHBDown's
// rounding direction for the same reason) -- never grants more ZNHB than
// the Reward Pool actually has, even after each category's own rounding.
func scaleRewardToBudget(amount, plannedTotal, budget *big.Int) *big.Int {
	if plannedTotal == nil || plannedTotal.Sign() <= 0 || amount == nil || amount.Sign() <= 0 {
		return big.NewInt(0)
	}
	scaled := new(big.Int).Mul(amount, budget)
	return scaled.Quo(scaled, plannedTotal)
}

type accountReward struct {
	addr       []byte
	total      *big.Int
	validators *big.Int
	stakers    *big.Int
	engagement *big.Int
}

type remainderEntry struct {
	addr      []byte
	remainder *big.Int
}

func (sp *StateProcessor) settleEpochRewards(snapshot epoch.Snapshot) error {
	if snapshot.Epoch == 0 {
		return nil
	}
	if _, exists := sp.RewardEpochSettlement(snapshot.Epoch); exists {
		sp.rewardAccrual = nil
		return nil
	}

	emission := sp.rewardConfig.EmissionForEpoch(snapshot.Epoch)
	validatorsPlan, stakersPlan, engagementPlan := sp.rewardConfig.SplitEmission(emission)
	blockCount := sp.epochConfig.Length
	if sp.rewardAccrual != nil && sp.rewardAccrual.Epoch == snapshot.Epoch {
		validatorsPlan = copyBigInt(sp.rewardAccrual.ValidatorsPlanned)
		stakersPlan = copyBigInt(sp.rewardAccrual.StakersPlanned)
		engagementPlan = copyBigInt(sp.rewardAccrual.EngagementPlanned)
		// blockCount is intentionally NOT taken from sp.rewardAccrual.BlocksProcessed:
		// that field is a process-local counter that is never persisted and resets to
		// 0 on every restart (see NewStateProcessor -- nothing reconstructs it), so two
		// independently-restarted validators reaching the same epoch boundary could
		// disagree on its value. It has no other consensus role (only the *Planned
		// fields above are read elsewhere), but it WAS getting RLP-encoded into the
		// state-hashed EpochSettlement.Blocks field via persistRewardHistory, which
		// caused a real production state-root mismatch at the first epoch boundary
		// after a validator restart (height 83100, 2026-08-14). blockCount now always
		// equals the deterministic epoch length instead.
	}

	// Validator/staking rewards are backed by the ZNHB Reward Pool
	// (core/tokenomics), not minted from nothing -- when a real admin
	// wallet is configured, the pool's live remaining balance is the hard
	// ceiling on what this epoch can pay out, never the schedule's planned
	// amount alone. Without an admin wallet there is no Reward Pool to
	// check against, matching how EnsureZNHBPoolsBootstrapped/
	// CheckZNHBSupplyInvariant already treat that case as a no-op (e.g. in
	// unit tests that exercise reward distribution without a genesis
	// treasury).
	var rewardManager *nhbstate.Manager
	rewardPoolBalance := big.NewInt(0)
	// shortReason is set only by the epoch settlement failsafe, when the admin
	// wallet's liquid balance limited the payout.
	shortReason := ""
	if sp.hasAdminWallet {
		rewardManager = nhbstate.NewManager(sp.Trie)
		balance, err := rewardManager.ZNHBRewardPoolBalance()
		if err != nil {
			return fmt.Errorf("settleEpochRewards: load reward pool balance: %w", err)
		}
		rewardPoolBalance = balance

		plannedTotal := new(big.Int).Add(validatorsPlan, stakersPlan)
		plannedTotal.Add(plannedTotal, engagementPlan)
		payoutBudget := rewardPoolBalance
		if sp.epochSettlementFailsafeActive(snapshot.Height) {
			// From the configured height the payout is also limited to what the
			// admin wallet holds liquid: the Reward Pool figure is a label on the
			// wallet's whole balance, and staking moves ZNHB out of the liquid
			// part, so a payout the liquid part cannot cover is paid short instead
			// of failing the block that closes the epoch (PL-EXT-29 item E-1b).
			// The balance read here is the one before the epoch's own credits; the
			// admin wallet's share of its own payout comes back to it, so this
			// limits at least as much as the debit below needs.
			adminAccount, err := sp.getAccount(sp.adminWallet[:])
			if err != nil {
				return fmt.Errorf("settleEpochRewards: load admin wallet: %w", err)
			}
			liquid := big.NewInt(0)
			if adminAccount.BalanceZNHB != nil {
				liquid = adminAccount.BalanceZNHB
			}
			if liquid.Cmp(payoutBudget) < 0 {
				payoutBudget = liquid
				if plannedTotal.Cmp(liquid) > 0 {
					shortReason = rewardShortAdminLiquid
					slog.Warn("rewards: the admin wallet's liquid ZNHB is below the epoch's payout, the epoch is recorded short",
						slog.Uint64("epoch", snapshot.Epoch),
						slog.String("planned", plannedTotal.String()),
						slog.String("liquid", liquid.String()))
				}
			}
		}
		if plannedTotal.Cmp(payoutBudget) > 0 {
			// The schedule wants to pay out more than the pool has left --
			// scale every category down proportionally (never round up) so
			// the epoch's total payout can never exceed what the pool can
			// actually back, instead of paying some categories in full
			// while silently starving others.
			validatorsPlan = scaleRewardToBudget(validatorsPlan, plannedTotal, payoutBudget)
			stakersPlan = scaleRewardToBudget(stakersPlan, plannedTotal, payoutBudget)
			engagementPlan = scaleRewardToBudget(engagementPlan, plannedTotal, payoutBudget)
		}
	}

	rewardMap := make(map[string]*accountReward)
	var validatorPaid, stakerPaid, engagementPaid *big.Int
	if sp.rewardsByStakeActive(snapshot.Epoch) {
		// Paid by investment: the validators' and the engagement pool follow stake exactly like the stakers' pool already does, and every pool reaches the
		// wallets that locked the stake (not the validator's own account, whose key lives on a server). See distributeStakeWeighted.
		validatorPaid = sp.distributeStakeWeighted(validatorsPlan, snapshot, false, addValidatorReward, rewardMap)
		stakerPaid = sp.distributeStakerRewards(stakersPlan, snapshot.Weights, rewardMap)
		engagementPaid = sp.distributeStakeWeighted(engagementPlan, snapshot, true, addEngagementReward, rewardMap)
	} else {
		validatorPaid = distributeValidatorRewards(validatorsPlan, snapshot.Selected, rewardMap)
		stakerPaid = sp.distributeStakerRewards(stakersPlan, snapshot.Weights, rewardMap)
		engagementPaid = distributeEngagementRewards(engagementPlan, snapshot.Weights, rewardMap)
	}

	paidTotal := big.NewInt(0)
	paidTotal.Add(paidTotal, validatorPaid)
	paidTotal.Add(paidTotal, stakerPaid)
	paidTotal.Add(paidTotal, engagementPaid)

	plannedTotal := big.NewInt(0)
	plannedTotal.Add(plannedTotal, validatorsPlan)
	plannedTotal.Add(plannedTotal, stakersPlan)
	plannedTotal.Add(plannedTotal, engagementPlan)

	payouts, err := sp.applyAccountRewards(snapshot.Epoch, rewardMap)
	if err != nil {
		return err
	}

	if sp.hasAdminWallet && paidTotal.Sign() > 0 {
		// If the admin/treasury wallet is itself among the recipients (e.g.
		// a phantom self-stake -- see the undelegation work referenced in
		// this repo's task history), that portion of paidTotal never
		// actually leaves the treasury: applyAccountRewards just credited
		// it straight back to the same wallet it was conceptually paid
		// from. Only the portion that reaches OTHER accounts represents
		// ZNHB genuinely released from the Reward Pool's ring-fenced
		// inventory, so that -- not the gross paidTotal -- is what the pool
		// ledger below must shrink by, or the ledger and the wallet's real
		// balance (adjusted next) permanently disagree by exactly the
		// self-paid amount.
		adminSelfPaid := big.NewInt(0)
		for _, payout := range payouts {
			if bytes.Equal(payout.Account, sp.adminWallet[:]) {
				adminSelfPaid.Add(adminSelfPaid, payout.Total)
			}
		}
		externalPaid := new(big.Int).Sub(paidTotal, adminSelfPaid)

		newRewardPoolBalance := new(big.Int).Sub(rewardPoolBalance, externalPaid)
		if newRewardPoolBalance.Sign() < 0 {
			// Unreachable given the clamp above, but never let the pool go
			// negative regardless of any formula or rounding edge case.
			newRewardPoolBalance = big.NewInt(0)
		}
		if err := rewardManager.ZNHBSetRewardPoolBalance(newRewardPoolBalance); err != nil {
			return fmt.Errorf("settleEpochRewards: update reward pool balance: %w", err)
		}
		// Reward payouts are a real transfer out of the admin/treasury
		// wallet's own ZNHB balance -- the Reward Pool figure above is only
		// a bookkeeping label for the portion of that balance earmarked for
		// future emissions, not a separate source of funds. Debiting the
		// label without also debiting the wallet that actually backs it
		// would mint ZNHB from nothing (recipients gain real, spendable
		// balance with no offsetting debit anywhere), which
		// CheckZNHBSupplyInvariant (core/state_transition.go) exists
		// specifically to catch. This debits the full gross paidTotal (not
		// externalPaid) because applyAccountRewards above already credited
		// the admin wallet its own adminSelfPaid share when applicable --
		// debiting the gross and having already credited the self-share
		// nets out to exactly -externalPaid on the admin wallet's real
		// balance, matching the pool ledger change above. This must run
		// after applyAccountRewards so it reads the admin wallet's balance
		// post-credit.
		adminAccount, err := sp.getAccount(sp.adminWallet[:])
		if err != nil {
			return fmt.Errorf("settleEpochRewards: load admin wallet: %w", err)
		}
		if adminAccount.BalanceZNHB == nil {
			adminAccount.BalanceZNHB = big.NewInt(0)
		}
		if adminAccount.BalanceZNHB.Cmp(paidTotal) < 0 {
			return fmt.Errorf("settleEpochRewards: admin wallet ZNHB balance (%s) is less than this epoch's payout total (%s)", adminAccount.BalanceZNHB, paidTotal)
		}
		adminAccount.BalanceZNHB.Sub(adminAccount.BalanceZNHB, paidTotal)
		if err := sp.setAccount(sp.adminWallet[:], adminAccount); err != nil {
			return fmt.Errorf("settleEpochRewards: debit admin wallet: %w", err)
		}
	}

	settlement := rewards.EpochSettlement{
		Epoch:             snapshot.Epoch,
		Height:            snapshot.Height,
		ClosedAt:          snapshot.FinalizedAt,
		Blocks:            blockCount,
		PlannedTotal:      plannedTotal,
		PaidTotal:         paidTotal,
		ValidatorsPlanned: validatorsPlan,
		ValidatorsPaid:    validatorPaid,
		StakersPlanned:    stakersPlan,
		StakersPaid:       stakerPaid,
		EngagementPlanned: engagementPlan,
		EngagementPaid:    engagementPaid,
		Payouts:           payouts,
	}

	sp.rewardHistory = append(sp.rewardHistory, settlement)
	sp.pruneRewardHistory()
	if err := sp.persistRewardHistory(); err != nil {
		return err
	}

	attrs := map[string]string{
		"epoch":              strconv.FormatUint(snapshot.Epoch, 10),
		"height":             strconv.FormatUint(snapshot.Height, 10),
		"closed_at":          strconv.FormatInt(snapshot.FinalizedAt, 10),
		"blocks":             strconv.FormatUint(blockCount, 10),
		"planned_total":      plannedTotal.String(),
		"paid_total":         paidTotal.String(),
		"validators_planned": validatorsPlan.String(),
		"validators_paid":    validatorPaid.String(),
		"stakers_planned":    stakersPlan.String(),
		"stakers_paid":       stakerPaid.String(),
		"engagement_planned": engagementPlan.String(),
		"engagement_paid":    engagementPaid.String(),
	}
	if shortReason != "" {
		attrs["short_reason"] = shortReason
	}
	sp.AppendEvent(&types.Event{Type: "rewards.epoch_closed", Attributes: attrs})
	sp.rewardAccrual = nil
	return nil
}

func (sp *StateProcessor) applyAccountRewards(epochNumber uint64, rewardMap map[string]*accountReward) ([]rewards.Payout, error) {
	if len(rewardMap) == 0 {
		return []rewards.Payout{}, nil
	}
	keys := make([]string, 0, len(rewardMap))
	for key := range rewardMap {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		return bytes.Compare([]byte(keys[i]), []byte(keys[j])) < 0
	})
	payouts := make([]rewards.Payout, 0, len(keys))
	for _, key := range keys {
		reward := rewardMap[key]
		if reward == nil || reward.total.Sign() == 0 {
			continue
		}
		account, err := sp.getAccount(reward.addr)
		if err != nil {
			return nil, err
		}
		// A validator may redirect its own epoch reward payouts to a wallet
		// it actually uses day to day (applySetRewardBeneficiary) -- its own
		// signing key is meant to stay on the validator server. Redirect the
		// credit there instead of the validator's own address when set.
		payoutAddr := reward.addr
		if len(account.RewardBeneficiary) > 0 && !bytes.Equal(account.RewardBeneficiary, reward.addr) {
			payoutAddr = account.RewardBeneficiary
		}
		payoutAccount := account
		if !bytes.Equal(payoutAddr, reward.addr) {
			payoutAccount, err = sp.getAccount(payoutAddr)
			if err != nil {
				return nil, err
			}
		}
		payoutAccount.BalanceZNHB.Add(payoutAccount.BalanceZNHB, reward.total)
		if err := sp.setAccount(payoutAddr, payoutAccount); err != nil {
			return nil, err
		}
		payout := rewards.Payout{
			Account:    append([]byte(nil), payoutAddr...),
			Total:      new(big.Int).Set(reward.total),
			Validators: new(big.Int).Set(reward.validators),
			Stakers:    new(big.Int).Set(reward.stakers),
			Engagement: new(big.Int).Set(reward.engagement),
		}
		payouts = append(payouts, payout)

		bech := crypto.MustNewAddress(crypto.NHBPrefix, reward.addr)
		attrs := map[string]string{
			"epoch":   strconv.FormatUint(epochNumber, 10),
			"account": bech.String(),
			"amount":  payout.Total.String(),
		}
		if !bytes.Equal(payoutAddr, reward.addr) {
			attrs["paidTo"] = crypto.MustNewAddress(crypto.NHBPrefix, payoutAddr).String()
		}
		if reward.validators.Sign() > 0 {
			attrs["validators"] = reward.validators.String()
		}
		if reward.stakers.Sign() > 0 {
			attrs["stakers"] = reward.stakers.String()
		}
		if reward.engagement.Sign() > 0 {
			attrs["engagement"] = reward.engagement.String()
		}
		sp.AppendEvent(&types.Event{Type: "rewards.paid", Attributes: attrs})
	}
	return payouts, nil
}

func distributeValidatorRewards(total *big.Int, selected [][]byte, rewardMap map[string]*accountReward) *big.Int {
	if total == nil || total.Sign() == 0 {
		return big.NewInt(0)
	}
	unique := make(map[string][]byte)
	for _, addr := range selected {
		if len(addr) == 0 {
			continue
		}
		key := string(addr)
		if _, exists := unique[key]; !exists {
			unique[key] = append([]byte(nil), addr...)
		}
	}
	if len(unique) == 0 {
		return big.NewInt(0)
	}
	keys := make([]string, 0, len(unique))
	for key := range unique {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		return bytes.Compare([]byte(keys[i]), []byte(keys[j])) < 0
	})
	count := len(keys)
	base := new(big.Int).Quo(new(big.Int).Set(total), big.NewInt(int64(count)))
	remainder := new(big.Int).Mod(new(big.Int).Set(total), big.NewInt(int64(count)))
	distributed := big.NewInt(0)
	one := big.NewInt(1)
	for _, key := range keys {
		amount := new(big.Int).Set(base)
		if remainder.Sign() > 0 {
			amount.Add(amount, one)
			remainder.Sub(remainder, one)
		}
		if amount.Sign() == 0 {
			continue
		}
		addValidatorReward(rewardMap, unique[key], amount)
		distributed.Add(distributed, amount)
	}
	return distributed
}

// distributeStakerRewards is a method (not a free function, unlike its
// siblings) because splitting a validator's share against its delegators
// (see splitStakerReward) needs sp.Trie -- added 2026-08-13 alongside the
// StakeDelegate/StakeUndelegate delegator-index changes.
func (sp *StateProcessor) distributeStakerRewards(total *big.Int, weights []epoch.Weight, rewardMap map[string]*accountReward) *big.Int {
	manager := nhbstate.NewManager(sp.Trie)
	return distributeProRata(total, weights, func(w epoch.Weight) *big.Int {
		if w.Stake == nil {
			return big.NewInt(0)
		}
		return w.Stake
	}, func(addr []byte, amount *big.Int) {
		sp.splitStakerReward(manager, addr, amount, rewardMap)
	})
}

// splitStakerReward credits a validator's pro-rata staker-pool share
// (computed against its Stake field, which includes everyone's delegated
// amount indistinguishably -- see StakeDelegate), splitting it between the
// validator's own basis (Stake minus what's delegated in by others) and
// each currently-indexed delegator's own LockedZNHB, pro-rata, using the
// same remainder-fair distributeProRata algorithm recursively. Added
// 2026-08-13: previously 100% of this share went to the validator
// regardless of how much of its Stake was actually contributed by others.
// Falls back to crediting the validator in full -- today's exact behavior
// -- whenever there's no indexed delegator or a lookup fails, so this is a
// byte-identical no-op for every validator nobody has ever delegated to.
func (sp *StateProcessor) splitStakerReward(manager *nhbstate.Manager, validatorAddr []byte, amount *big.Int, rewardMap map[string]*accountReward) {
	sp.splitStakeShare(manager, validatorAddr, amount, rewardMap, addStakerReward)
}

// splitStakeShare is splitStakerReward with the reward category chosen by the caller (add is addStakerReward, addValidatorReward or addEngagementReward). With
// addStakerReward it is exactly the function it was extracted from.
func (sp *StateProcessor) splitStakeShare(manager *nhbstate.Manager, validatorAddr []byte, amount *big.Int, rewardMap map[string]*accountReward, add func(map[string]*accountReward, []byte, *big.Int)) {
	if amount == nil || amount.Sign() == 0 {
		return
	}
	if len(validatorAddr) != 20 {
		add(rewardMap, validatorAddr, amount)
		return
	}
	var validatorKey [20]byte
	copy(validatorKey[:], validatorAddr)
	delegators, err := manager.StakeValidatorDelegators(validatorKey)
	if err != nil || len(delegators) == 0 {
		add(rewardMap, validatorAddr, amount)
		return
	}
	delegatedIn, err := manager.StakeValidatorDelegatedInTotal(validatorKey)
	if err != nil {
		add(rewardMap, validatorAddr, amount)
		return
	}
	validatorAcc, err := sp.getAccount(validatorAddr)
	if err != nil {
		add(rewardMap, validatorAddr, amount)
		return
	}
	validatorBasis := big.NewInt(0)
	if validatorAcc.Stake != nil {
		validatorBasis = new(big.Int).Sub(validatorAcc.Stake, delegatedIn)
		if validatorBasis.Sign() < 0 {
			validatorBasis = big.NewInt(0)
		}
	}
	// From DelegatorHoldWeightActivationHeight a delegator counts for its locked ZNHB
	// less what its own pending POS authorizations hold (PL-EXT-25): a hold moves ZNHB
	// into the locked balance, refundably, and used to count as stake. The holds are
	// read once for all delegators. A read that fails pays the validator in full, as a
	// failed lookup above does; every node reads the same state, so every node agrees.
	var held map[[20]byte]*big.Int
	if ruleActiveAt(sp.validatorRules.DelegatorHoldWeightActivationHeight, sp.blockHeight()) {
		held, err = pos.NewLifecycle(manager).PendingHeldByPayer()
		if err != nil {
			add(rewardMap, validatorAddr, amount)
			return
		}
	}
	subWeights := make([]epoch.Weight, 0, len(delegators)+1)
	if validatorBasis.Sign() > 0 {
		subWeights = append(subWeights, epoch.Weight{Address: append([]byte(nil), validatorAddr...), Stake: validatorBasis})
	}
	filterTarget := ruleActiveAt(sp.validatorRules.StakerPoolTargetFilterActivationHeight, sp.blockHeight())
	for _, delegator := range delegators {
		delegatorAddr := append([]byte(nil), delegator[:]...)
		delegatorAcc, err := sp.getAccount(delegatorAddr)
		if err != nil || delegatorAcc.LockedZNHB == nil || delegatorAcc.LockedZNHB.Sign() <= 0 {
			continue
		}
		// From StakerPoolTargetFilterActivationHeight (PL-EXT-67) an indexed delegator
		// is paid only by the validator it is delegated to now. The index entry of a
		// wallet that undelegated fully while a pending POS hold kept its locked
		// balance above zero is never removed, and the wallet may delegate again to
		// another validator once the hold clears.
		if filterTarget && !bytes.Equal(delegatorAcc.DelegatedValidator, validatorAddr) {
			continue
		}
		weight := new(big.Int).Set(delegatorAcc.LockedZNHB)
		if heldByDelegator := held[delegator]; heldByDelegator != nil {
			weight.Sub(weight, heldByDelegator)
			if weight.Sign() <= 0 {
				continue
			}
		}
		subWeights = append(subWeights, epoch.Weight{Address: delegatorAddr, Stake: weight})
	}
	if len(subWeights) == 0 {
		add(rewardMap, validatorAddr, amount)
		return
	}
	distributeProRata(amount, subWeights, func(w epoch.Weight) *big.Int {
		if w.Stake == nil {
			return big.NewInt(0)
		}
		return w.Stake
	}, func(addr []byte, share *big.Int) {
		add(rewardMap, addr, share)
	})
}

// distributeStakeWeighted pays total to the validators of this epoch in proportion to their stake, then hands each validator's share to the wallets that
// hold that stake (its delegators by their locked ZNHB, and the validator's own account only for the part it staked itself), with the reward category
// chosen by add. It is how the validators' and the engagement pool are paid from the epoch named by SetRewardsByStakeFromEpoch on; before that they are paid
// equally per validator (distributeValidatorRewards) and by engagement score (distributeEngagementRewards), to the validator's own account.
//
// Why: the equal split rewards the NUMBER of validators and not the stake behind them, so a stranger could multiply their pay by splitting 10,000 ZNHB per
// validator, and every validator's pay landed on the key that lives on its server. Paid by stake, splitting earns nothing extra, and a validator that is
// only delegated to (the install script's path) receives nothing on its own account: everything goes to the delegating wallets.
//
// Only validators in the epoch's selected set count. requireEngagement drops a validator whose engagement score is 0 (the engagement pool pays only a
// validator that is taking part), as the score-weighted split did. Validators are visited in the snapshot's own sorted order, so the result is the same on
// every node.
func (sp *StateProcessor) distributeStakeWeighted(total *big.Int, snapshot epoch.Snapshot, requireEngagement bool, add func(map[string]*accountReward, []byte, *big.Int), rewardMap map[string]*accountReward) *big.Int {
	if total == nil || total.Sign() == 0 {
		return big.NewInt(0)
	}
	selected := make(map[string]struct{}, len(snapshot.Selected))
	for _, addr := range snapshot.Selected {
		if len(addr) == 0 {
			continue
		}
		selected[string(addr)] = struct{}{}
	}
	weights := make([]epoch.Weight, 0, len(snapshot.Weights))
	for _, w := range snapshot.Weights {
		if _, ok := selected[string(w.Address)]; !ok {
			continue
		}
		if requireEngagement && w.Engagement == 0 {
			continue
		}
		weights = append(weights, w)
	}
	manager := nhbstate.NewManager(sp.Trie)
	return distributeProRata(total, weights, func(w epoch.Weight) *big.Int {
		if w.Stake == nil {
			return big.NewInt(0)
		}
		return w.Stake
	}, func(addr []byte, amount *big.Int) {
		sp.splitStakeShare(manager, addr, amount, rewardMap, add)
	})
}

func distributeEngagementRewards(total *big.Int, weights []epoch.Weight, rewardMap map[string]*accountReward) *big.Int {
	return distributeProRata(total, weights, func(w epoch.Weight) *big.Int {
		if w.Engagement == 0 {
			return big.NewInt(0)
		}
		return new(big.Int).SetUint64(w.Engagement)
	}, func(addr []byte, amount *big.Int) {
		addEngagementReward(rewardMap, addr, amount)
	})
}

func distributeProRata(total *big.Int, weights []epoch.Weight, valueFn func(epoch.Weight) *big.Int, apply func([]byte, *big.Int)) *big.Int {
	if total == nil || total.Sign() == 0 {
		return big.NewInt(0)
	}
	entries := make([]struct {
		addr  []byte
		value *big.Int
	}, 0, len(weights))
	denominator := big.NewInt(0)
	for i := range weights {
		value := valueFn(weights[i])
		if value == nil || value.Sign() <= 0 {
			continue
		}
		addr := append([]byte(nil), weights[i].Address...)
		entries = append(entries, struct {
			addr  []byte
			value *big.Int
		}{addr: addr, value: new(big.Int).Set(value)})
		denominator.Add(denominator, value)
	}
	if denominator.Sign() == 0 || len(entries) == 0 {
		return big.NewInt(0)
	}
	distributed := big.NewInt(0)
	remainders := make([]remainderEntry, len(entries))
	for i := range entries {
		product := new(big.Int).Mul(total, entries[i].value)
		share := new(big.Int)
		remainder := new(big.Int)
		share.QuoRem(product, denominator, remainder)
		if share.Sign() > 0 {
			apply(entries[i].addr, share)
			distributed.Add(distributed, share)
		}
		remainders[i] = remainderEntry{addr: entries[i].addr, remainder: remainder}
	}
	leftover := new(big.Int).Sub(new(big.Int).Set(total), distributed)
	if leftover.Sign() > 0 {
		sort.Slice(remainders, func(i, j int) bool {
			cmp := remainders[i].remainder.Cmp(remainders[j].remainder)
			if cmp == 0 {
				return bytes.Compare(remainders[i].addr, remainders[j].addr) < 0
			}
			return cmp > 0
		})
		leftoverUnits := leftover.Uint64()
		one := big.NewInt(1)
		for _, entry := range remainders {
			if leftoverUnits == 0 {
				break
			}
			if entry.remainder.Sign() == 0 {
				continue
			}
			apply(entry.addr, new(big.Int).Set(one))
			distributed.Add(distributed, one)
			leftoverUnits--
		}
		if leftoverUnits > 0 {
			sort.Slice(remainders, func(i, j int) bool {
				return bytes.Compare(remainders[i].addr, remainders[j].addr) < 0
			})
			for _, entry := range remainders {
				if leftoverUnits == 0 {
					break
				}
				apply(entry.addr, new(big.Int).Set(one))
				distributed.Add(distributed, one)
				leftoverUnits--
			}
		}
	}
	return distributed
}

func ensureAccountReward(m map[string]*accountReward, addr []byte) *accountReward {
	key := string(addr)
	reward, ok := m[key]
	if !ok {
		reward = &accountReward{
			addr:       append([]byte(nil), addr...),
			total:      big.NewInt(0),
			validators: big.NewInt(0),
			stakers:    big.NewInt(0),
			engagement: big.NewInt(0),
		}
		m[key] = reward
	}
	return reward
}

func addValidatorReward(m map[string]*accountReward, addr []byte, amount *big.Int) {
	if amount == nil || amount.Sign() == 0 {
		return
	}
	reward := ensureAccountReward(m, addr)
	reward.validators.Add(reward.validators, amount)
	reward.total.Add(reward.total, amount)
}

func addStakerReward(m map[string]*accountReward, addr []byte, amount *big.Int) {
	if amount == nil || amount.Sign() == 0 {
		return
	}
	reward := ensureAccountReward(m, addr)
	reward.stakers.Add(reward.stakers, amount)
	reward.total.Add(reward.total, amount)
}

func addEngagementReward(m map[string]*accountReward, addr []byte, amount *big.Int) {
	if amount == nil || amount.Sign() == 0 {
		return
	}
	reward := ensureAccountReward(m, addr)
	reward.engagement.Add(reward.engagement, amount)
	reward.total.Add(reward.total, amount)
}

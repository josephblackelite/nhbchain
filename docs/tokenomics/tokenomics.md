# NHBCoin Tokenomics - Reference Guide

> Applies to: `core/tokenomics/curve`, `core/tokenomics/buyback`, `core/rewards` (halving schedule), the ZNHB pool ledgers in `core/state/manager.go`, and the transaction handlers in `core/state_transition.go`, `core/swap_voucher_tx.go`, `core/buyback_tx.go` and `core/buyback_settlement.go`.

## Table of Contents
1. [Overview](#1-overview)
2. [NHB](#2-nhb)
3. [ZNHB supply and pools](#3-znhb-supply-and-pools)
4. [The Genesis Treasury Distribution Curve](#4-the-genesis-treasury-distribution-curve)
5. [The Reward Pool and the halving schedule](#5-the-reward-pool-and-the-halving-schedule)
6. [The treasury buyback engine](#6-the-treasury-buyback-engine)
7. [What governance can and cannot change](#7-what-governance-can-and-cannot-change)
8. [RPC reference](#8-rpc-reference)
9. [Not in the code](#9-not-in-the-code)

---

## 1) Overview

There are two native tokens. **NHB** has no supply cap constant in the code; `TxTypeMint` (signed vouchers) is its mint transaction and `TxTypeRedeemNHB` its burn transaction. **ZNHB** cannot be minted: `applyMintTransaction` rejects any ZNHB mint with `ErrMintZNHBNotMintable`. The chain's ZNHB supply is whatever genesis allocates, and the admin (treasury) wallet's ZNHB is split into two ledgers, a **Sale Pool** and a **Reward Pool**.

* ZNHB bought from the treasury (`TxTypeBuyZNHB`, or a swap-voucher mint) moves out of the Sale Pool. Nothing is minted for a purchase.
* ZNHB paid as validator/staking/engagement epoch rewards moves out of the Reward Pool.
* If a genesis buyback signer quorum is configured, a share of NHB domain-fee revenue funds a treasury buyback of ZNHB, and bought-back ZNHB is added back to the Sale Pool.
* `CheckZNHBSupplyInvariant` (`core/state_transition.go`) runs every block once the pools are bootstrapped and requires `Sale Pool + Reward Pool == the admin wallet's spendable ZNHB + its locked ZNHB + its pending unbonds + its governance escrow` (`adminZNHBOwned`). A violation is a hard error.

---

## 2) NHB

* **Minting.** `TxTypeMint` carries a signed voucher. The recovered signer must hold the role `MINTER_NHB`; the voucher chain id and expiry are checked; each `invoiceId` can be used once. If `mint.nhb.maxEmissionPerYearWei` is a positive governance value, a mint that would exceed it in the current calendar year fails with `ErrMintEmissionCapExceeded`. Mints increase the tracked total supply.
* **Burning.** `TxTypeRedeemNHB` burns the requested NHB immediately and records a redemption request (`swap.redeem.requested`); per-transaction and per-address caps come from `policy.swapRiskParams` (defaults in [params](../governance/params.md)). Total supply is decreased by the burn.

---

## 3) ZNHB supply and pools

`config/genesis.relaunch.json`, the genesis of the live network (chain id 18346390202490284624) and the file embedded in the node binary as `config.MainnetGenesis` (`config/embed.go`), allocates `1000000000000000000000000000` wei (1,000,000,000 ZNHB) to its `adminWallet` address. `EnsureZNHBPoolsBootstrapped` runs once (guarded by a state flag, called from `ProcessBlockLifecycle`) and splits the admin wallet's **live** ZNHB balance at that moment: the Reward Pool gets 20% (floored) and the Sale Pool gets the remainder. It refuses to run when the balance is not positive, and it does not assert any absolute total. For a balance of exactly 1,000,000,000 ZNHB the pools are 800,000,000 (Sale) and 200,000,000 (Reward).

| Pool | Share of the admin wallet's ZNHB at bootstrap | Purpose |
| --- | --- | --- |
| Sale Pool | 80% (the remainder) | Sold through the curve in section 4; also receives bought-back ZNHB (section 6) |
| Reward Pool | 20% | Backs epoch rewards (section 5); also absorbs the net ZNHB movement of the admin wallet that does not go through the curve, such as forfeited governance deposits and ZNHB transfer fees credited to it (see below) |

**Keeping the pools in step with the treasury wallet.** `CheckZNHBSupplyInvariant` runs once per block, after every transaction, so any state transition that moves the admin wallet's ZNHB without the pool ledgers following would halt block production. The code therefore books such movement into the Reward Pool ledger in the same state transition (`core/znhb_treasury_pool.go`):

* For the transaction types listed in `treasuryZNHBFlowTracked` (NHB and ZNHB transfers, escrow lock/release/refund/expire/arbitrate and delegated release/refund, `TxTypeStakeClaimRewards`, `TxTypePOSCapture`, POTSO stake lock and withdraw, ZNHB lending deposit, withdraw and liquidate, and governance finalize and execute), `executeTransaction` records the wallet's tracked ZNHB before the handler runs and, if the handler succeeds, adds the net change to (or subtracts it from) the Reward Pool ledger. A transaction that would take more out of the wallet than the Reward Pool holds is rejected with `ErrTreasuryRewardPoolInsufficient` (`znhb: treasury reward pool cannot cover this outflow`); it can succeed later if inflows raise the pool.
* The same booking wraps the block-lifecycle steps that can pay or charge the wallet (subscription charges, POTSO reward payout, loyalty end-of-block payouts) and the slasher used for evidence penalties (`bookedSlasher`, `core/potso_evidence_tx.go`). These are booked so as not to fail the block or the slash: a shortfall is drawn from the Sale Pool instead of being rejected.
* Loyalty program rewards paid out of or to the wallet adjust the Reward Pool when the account is written (`loyaltyRewardState.PutAccount`, `core/state_transition.go`).
* Types with their own pool logic (`TxTypeBuyZNHB`, swap voucher mint, the market) adjust the ledgers themselves. Two specific paths remain explicit: a ZNHB transfer sent from the admin wallet debits the Reward Pool by the amount sent, and a transfer fee credited to the admin wallet (or a rejected governance proposal's deposit forfeited to it) credits it.

The curve can sell at most 800,000,000 ZNHB in total (16,000 tranches of 50,000, section 4). The Sale Pool ledger is a separate number; a purchase needs both room under the curve and enough Sale Pool and admin-wallet ZNHB.

---

## 4) The Genesis Treasury Distribution Curve

The Sale Pool is sold in **16,000 tranches of 50,000 ZNHB each**. Prices are in NHB per whole ZNHB (USD-equivalent):

```
P(i) = P0 * r^i          i = 0 .. 15,999
P0   = 0.05              (tranche 0)
r    = 20^(1/16000)       (frozen as an exact 50-digit rational, curve.go)
```

`Params.TerminalPrice()` is `P0 * r^16000` = 1.00, the price one step past the last tranche; it is what `znhb_getTokenomicsState` reports once the Sale Pool is fully sold (`fullySoldOut`). The last purchasable tranche (index 15,999) is priced `P0 * r^15999`, just under 1.00. Per-tranche prices are built once by iterative multiplication and rounded to 50 decimal digits at each step (`buildPriceTable`), which keeps every validator's result identical.

**Purchase pricing.** The chain keeps one counter, `cumulative_sale_distributed` (attoZNHB sold so far). A purchase moving it from `c0` to `c1` costs `Params.Cost(c0, c1)`: the exact sum of `price(tranche) * amount-in-that-tranche` across the tranches the range spans, computed with `math/big.Rat`. The exact cost is path-independent (`Cost(a,c) == Cost(a,b) + Cost(b,c)`). The amount actually charged is rounded up to the next attoNHB (`RoundCostUp`), so it can differ by at most one attoNHB per transaction between one large and several small purchases.

Two transaction paths sell from the Sale Pool:

* **Direct purchase**, `TxTypeBuyZNHB` (`0x19`, `applyBuyZNHB`). Payload: `znhbAmount`, `maxNHBAmount`, optional `quoteId`. The chain computes the cost from the live counter and fails with `price moved` if it exceeds `maxNHBAmount`. The buyer pays NHB, which is credited to the admin wallet; the buyer receives ZNHB, the Sale Pool ledger decreases and `cumulative_sale_distributed` increases. The admin wallet cannot buy from itself. Emits `swap.buyznhb.recorded`.
* **Swap-voucher mint**, `applySwapVoucherMintTransaction` (`core/swap_voucher_tx.go`). Besides its price-proof signature and risk checks, it requires the voucher's ZNHB amount to be within `[swap] SlippageBps` (default `50`) of the amount the price proof's rate implies for the voucher's fiat amount (`swap.ComputeMintAmount`), and separately computes the curve cost of that ZNHB amount and requires the voucher's USD budget to be within the same `SlippageBps` of the curve cost. Both checks must pass. It then moves the ZNHB from the admin wallet and Sale Pool to the recipient.

Both fail when `cumulative_sale_distributed` plus the amount would exceed 800,000,000 ZNHB (`curve.ErrExceedsSalePool`); a later buyback can lower the counter.

**Scaling the curve (`ZNHBCurveScaleActivationHeight`, `ZNHBCurveScaleFactor`).** The table above is a constant of the code, so a different starting price needs a chain rule that every validator holds at the same height. From block 3,139,000 (factor 10, live) every price the curve names is the table times a whole factor, exactly (`curve.Params.Scaled`; no rounding step of its own, so `Cost` stays exactly path-independent and a purchase across a tranche boundary blends the same way). With a factor of 10 the first tranche is `0.50`, the last just under `10.00` and the terminal price `10.00`; the tranche the sale is on, the amount sold and the Sale Pool do not change, so the sale continues from the same tranche at ten times the price, and every unit already sold stays sold at the price it was sold at. Below the height, and with the height at 0, the curve is the one in the table. On this network the factor is 10 from block 3,139,000: the first tranche is 0.50 and the sale, which was on tranche 103 at the original 0.0510, continued from that tranche at 0.5097.

---

## 5) The Reward Pool and the halving schedule

`core/rewards/halving.go`:

```
B0 = 200 ZNHB per epoch      (HalvingBaseEmissionZNHB)
E  = 500,000 epochs per era  (HalvingEraLengthEpochs)
emission(epoch) = B0 >> floor((epoch-1) / E)     at attoZNHB precision, epoch >= 1
```

The shift rounds down each era; 200 ZNHB is about 2^67.4 attoZNHB, so the per-epoch emission reaches `0` after roughly 68 halvings, and `HalvingEmissionForEpoch` returns `0` for every era from `maxHalvingEras` (80) on. Since `2 * B0 * E` is 200,000,000 ZNHB, the sum of all eras is strictly less than 200,000,000 ZNHB.

An "epoch" here is the validator epoch of `epochConfig.Length` blocks; the length is `100` (`epoch.DefaultConfig`, `core/epoch/config.go`), and production code never changes it. It is counted in blocks, not in time, so how long an epoch, and therefore an era, lasts depends on how fast blocks are produced, which is set by the local `[consensus] MinBlockInterval` setting (see [block cadence](../consensus/block-cadence.md)):

```
seconds per epoch = 100 / blocks_per_second
seconds per era   = 500,000 * 100 / blocks_per_second
```

The pace is about `1 / (MinBlockInterval + 0.03 s)` blocks a second for validators in step (`docs/consensus/block-cadence.md`). At the 2 s interval both live validators run, that is about 0.49 blocks a second: an epoch of about 200 s, 200 ZNHB emitted per epoch (2 ZNHB a block), and an era of about 3.2 years. At a 1 s interval an era is about 1.6 years. Nothing in the code fixes a block time of 1 s or 2.5 s.

`StateProcessor.settleEpochRewards` (`core/rewards_logic.go`) reads the Reward Pool ledger: if the epoch's planned payout exceeds the pool balance, the plans are scaled down to the balance, and the pool is debited by what is paid.

`NewNode` (`core/node.go`) activates the schedule with `rewards.HalvingScheduleConfig(2000, 5000, 3000, 2000)` (20% validator / 50% staker / 30% engagement split, history length 2000) whenever an admin wallet is configured. The split and schedule are not reachable by any governance proposal kind.

---

## 6) The treasury buyback engine

The engine is dormant unless the genesis file declares `buybackSigners` and `buybackSignerThreshold` (`GenesisSpec.BuybackSignerConfig`, `core/genesis/spec.go`). Among the genesis files in `config/`, `genesis.relaunch.json` (the live network's genesis, embedded in the node) and `genesis.phase-e.json` declare them (three signers, threshold 2 in each); `genesis.local.json` does not. When they are absent, `applyBuybackAsk`, `applyBuybackRefPrice` and `settleBuybackEpoch` do nothing or fail with `treasury buyback engine is not configured for this network`.

**Funding.** `applyTransactionFee` (`core/state_transition.go`), the domain-fee path described in [fee policy](../fees/policy.md), credits `feeShareBps` of each NHB fee to the buyback accrual account, a real account balance, and the rest to the fee's route wallet. The default `feeShareBps` is `2000` (20%) and can be changed by a `policy.buybackParams` proposal. The protocol transfer fee (`TransferFeeBps` 20 for NHB, `TransferFeeBpsZNHB` 10 for ZNHB by default) goes entirely to the transfer fee collector and has no buyback share.

**Selling in.** `TxTypeBuybackAsk` (`0x24`) with `znhbAmount`. The seller's ZNHB is moved into the accrual account immediately and the ask is recorded for the current epoch. No price is named. An ask must be for at least 1 ZNHB (`1000000000000000000` wei, `ErrBuybackAskTooSmall`), a seller may have at most 8 pending asks in an epoch and an epoch holds at most 1,024 (`ErrBuybackAskLimit`; the count starts again with the next epoch), and these senders are rejected: the admin wallet, the accrual account, and any address whose `Stake` is positive (`applyBuybackAsk`, `core/buyback_tx.go`).

**Pricing.** Settlement computes

```
MaxBuybackPrice = min( curve_price * (1 - discount_bps/10000),
                       reference_price * (1 - safety_margin_bps/10000) )
```

`curve_price` is the price of the current tranche (the terminal price if sold out). `reference_price` comes from `TxTypeBuybackRefPrice` (`0x25`): a rate (`rateNum/rateDenom`), epoch and timestamp with signatures over the message `NHB_BUYBACK_REFPRICE_V1|epoch=..|rate=..|ts=..` (keccak256, 65-byte signatures), from at least `threshold` distinct genesis signers. Only one reference price is accepted per epoch and the epoch must be the current open epoch. Defaults for `discount_bps` and `safety_margin_bps` are `500` each (`core/node.go`), adjustable by `policy.buybackParams`. If no reference price is on file for the epoch, no purchase happens and every ask is refunded in full.

**Settlement.** `settleBuybackEpoch` runs in `finalizeEpoch` (`core/epochs.go`) right after reward settlement, once per validator epoch (100 blocks, so its length in seconds follows the block pace, see section 5). Every ask is filled pro-rata against the accrual account's NHB balance at `MaxBuybackPrice`: all asks fill fully if total demand fits the budget, otherwise each is scaled by the same ratio (rounding down). Sellers receive NHB for filled ZNHB and get unfilled ZNHB refunded. Filled ZNHB is credited to the admin wallet, the Sale Pool ledger increases by the same amount, and `cumulative_sale_distributed` decreases (floored at `0`). Emits `buyback.epoch.settled` (`core/events/buyback.go`).

---

## 7) What governance can and cannot change

There are 12 proposal kinds ([overview](../governance/overview.md)). Related to this document:

* `policy.buybackParams` sets `feeShareBps`, `discountBps` and `safetyMarginBps`, each `0`-`10000`. The payload has no field for the reference-price signers, which come only from genesis.
* `param.update` can set `mint.nhb.maxEmissionPerYearWei`, `mint.znhb.maxEmissionPerYearWei` (the ZNHB mint path is closed regardless) and the `staking.*` keys, see [params](../governance/params.md).
* `role.allowlist` cannot grant `MINTER_ZNHB`.
* `treasury.directive`, when `TreasuryAllowList` is configured, debits and credits ZNHB account balances directly (`applyTreasuryDirective`). It does not update the Sale Pool or Reward Pool ledgers itself, but `TxTypeGovExecute` is a tracked type (section 3), so when the source or a recipient is the admin wallet the net movement is booked into the Reward Pool ledger in the same transaction, and a directive that takes more from the admin wallet than the Reward Pool holds is rejected with `ErrTreasuryRewardPoolInsufficient`.

No proposal kind changes the curve parameters, the pool split, the halving schedule or the reward split.

---

## 8) RPC reference

`znhb_getTokenomicsState` and `znhb_quoteBuy` are read-only and unauthenticated.

### `znhb_getTokenomicsState`

No parameters. Returns zero values (not an error) before the pools are bootstrapped. Example for a freshly bootstrapped 1,000,000,000 ZNHB supply:

```json
{
  "currentTranchePrice": "0.050000000000000000",
  "currentTrancheIndex": 0,
  "fullySoldOut": false,
  "cumulativeSaleDistributedWei": "0",
  "salePoolBalanceWei": "800000000000000000000000000",
  "rewardPoolBalanceWei": "200000000000000000000000000",
  "buybackAccrualBalanceWei": "0"
}
```

`buybackAccrualBalanceWei` is the NHB balance recorded for the buyback accrual account.

### `znhb_quoteBuy`

One positional parameter: the ZNHB amount in attoZNHB as a decimal string. Returns the cost `applyBuyZNHB` would charge at the current counter (rounded up):

```
params: ["1000000000000000000"]   // 1 ZNHB
```

```json
{
  "znhbAmountWei": "1000000000000000000",
  "nhbCostWei": "50000000000000000",
  "effectiveRate": "0.050000000000000000"
}
```

An amount above the remaining curve capacity returns `znhbAmount exceeds the treasury Sale Pool's remaining inventory`. Use `nhbCostWei` plus a buffer as `maxNHBAmount`, since the price moves as other purchases land.

### `buyback_getRefPriceStatus`

Public. Params: `[{"epoch": <uint64>}]` (optional; defaults to the current open epoch). Returns `{epoch, hasRefPrice, rateNum, rateDenom, timestampAt, signerCount}` (the last four are omitted when no price is on file). Returns `buyback epoch scheduling is not enabled on this network` when epochs are not configured.

### `buyback_submitRefPrice`

Requires RPC authentication. Params: `[{"rateNum": "<int>", "rateDenom": "<int>", "epoch": <uint64>, "timestamp": <uint64>, "signatures": ["<hex 65 bytes>", ...]}]`. It wraps the payload in a `TxTypeBuybackRefPrice` transaction and returns `{"txHash": ...}`; signature verification happens on-chain.

---

## 9) Not in the code

* No governance proposal kind or on-chain mechanism gates or schedules the release of future curve tranches. `curve.ReleaseGate` and `AlwaysOpenGate` are defined in `core/tokenomics/curve/gate.go` but are not called by the purchase handlers.
* `znhb_getTokenomicsState` does not return per-epoch buyback asks, settlements or the signer set.

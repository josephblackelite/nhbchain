# Bug Bounty: Closed Reports

*Last updated: 2026-12-03.*

This page lists the reports we have received through the [bug bounty program](bug-bounty.md) that are **closed**: the finding was real or was already fixed, and the code that runs on the validators today is not exposed to it. It is the record that the network is being looked after, one report at a time.

**Only closed reports are listed.** We do not say what any report is about, or that it exists, while any part of it is still being worked on. We do not say which reports in a researcher's batch are confirmed and which are not. A report appears here on the day it is closed and not before. Reward amounts and disclosure timelines are handled privately with each researcher under our [disclosure policy](disclosure.md) and are not listed.

**Names.** A researcher who told us how they want to be credited is listed under that name. A researcher who has not is listed under an alias made from their username (for example `ridwan.g`); an alias is not an email address and can be changed or removed on request at **security@nhbcoin.com**.

**Rating** is ours, after reading the code, and may differ from the rating the researcher gave.

**Closed** is the date the fix was running on the validators (or the date we showed the running code was never exposed). A fix is not listed on the day it is written, only after the network has it.

| # | First received | Researcher | What was reported (in short) | Our rating | What was done | Closed |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | 2026-11-03 | oncodewa | A transfer of ZNHB to the treasury account could make every block fail a supply check | High | The guard that books every treasury movement was already in the running code; the researcher re-tested and confirmed | 2026-11-03 |
| 2 | 2026-11-03 | Rd Ss | A subscription whose payer and merchant are one account could create balance every cycle | High | A guard and one-object-per-address billing were already in the running code; a scan of every function that writes two accounts was added | 2026-11-03 |
| 3 | 2026-11-03 | Rico Dimas | A validator slash was not mirrored in the treasury accounting, and its evidence record differed between building and committing a block | High | Both parts were already fixed in the running code | 2026-11-03 |
| 4 | 2026-11-03 | algero.reports | Subscription settlement could clear charges it had not processed | Medium | Already fixed in the running code; the researcher re-ran their tests and confirmed | 2026-11-03 |
| 5 | 2026-11-05 | ASHWINI JADHAO (Azethra) | Expiring many point-of-sale authorizations together did quadratic work and delayed block finality | Medium | Fixed in validator release r10, with tests that fail before and pass after; deployed | 2026-11-09 |
| 6 | 2026-11-14 | Rudy Rusmanto | A governed buyback parameter at its maximum could make the epoch-closing block fail | Medium (reported as Critical) | Governance refuses the value and the settlement degrades safely instead of failing the block; active on the network | 2026-11-17 |
| 7 | 2026-11-03 to 2026-11-15 | Rudy Rusmanto, 0xpack, abubakarcb98 | Swap voucher read methods did not limit a partner to its own records | Low | Reads are limited to the caller's own records | 2026-11-17 |
| 8 | 2026-11-16 | fahrizal, ridwan.g | The USD budget checked against the treasury curve was a field the submitter wrote, not one that was signed | Medium | The budget is taken from signed fields only; the rule is active | 2026-11-17 |
| 9 | 2026-11-16 | ridwan.g | Per-identity rate limits on the public RPC did not apply on the general request path | Low | The identity of a valid token is read before the limiter counts the call | 2026-11-17 |
| 10 | 2026-11-15 | Abu (@abubakarelzi) | A sponsored transfer could burn its fee when a policy was disabled | Low | The fee is credited whenever it is debited; the rule is active | 2026-11-17 |
| 11 | 2026-11 | fahrizal | The generic message handler answered a block request with a broadcast to every peer | Low | The senderless entry point refuses a block request | 2026-11-18 |
| 12 | 2026-11-18 | ridwan.g | A blank line on a peer connection skipped the rate limits | Low | A blank line counts against the same limits; a run of more than sixteen is refused | 2026-11-18 |
| 13 | 2026-11-18 | ridwan.g | A repeated identical listing from the treasury account in one block could make a block fall back to an empty one | Low | The repeated call is recognised and skipped | 2026-11-18 |
| 14 | 2026-11 | ridwan.g | The per-identity quota could be reset by filling the limiter table | Low | A busy identity is never evicted to make room | 2026-11-20 |
| 15 | 2026-11-22 | Arifin (@pinrocks) | A block proposal that did not extend the chain passed validation and was refused only at commit | Low | The parent is compared with the tip before any other work | 2026-11-25 |
| 16 | 2026-11-22 | bambang | The fee collector could differ between two nodes when the genesis names none | Low | A node refuses to start in that configuration | 2026-11-25 |
| 17 | 2026-11-21 | gechoo | A public method with a huge page size could abort the request | Low | The page end is computed without overflow | 2026-11-25 |
| 18 | 2026-11-22 | kickpy | A public method built a filtered copy of the whole event log on every call | Medium | The log is filtered first and the answer is bounded | 2026-11-25 |
| 19 | 2026-11-22 | moch.t | The per-chain limit of the transaction endpoint never bound | Low | The limit is keyed by the chain alone | 2026-11-25 |
| 20 | 2026-11-26 | mrfzs | A second public method copied the whole event log on every call | Medium | The method filters first and copies only the matches | 2026-11-28 |
| 21 | 2026-11-27 | apienz | A public leaderboard method dropped the connection on a large page size | Low | The page end is compared without adding the two numbers | 2026-11-28 |
| 22 | 2026-11-29 | masta | An exact copy of a transaction a validator already held, passed on by a peer, was treated as a protocol violation and ended the link | Low | The copy is dropped quietly; every other invalid transaction is still refused | 2026-11-30 |
| 23 | 2026-11-26 | Jo Arsy | One remote host with many addresses could fill a node's inbound peer slots, and the addresses it left behind were dialled again after a restart | Low | Outbound connections are capped per address group and per network, addresses learned only from an inbound claim are tried last, the peers a node reached last are tried first after a restart, and a node that names no trusted peer says so at start | 2026-12-02 |
| 24 | 2026-11-29 | ahteentest | An invalid consensus message from a peer was scored as a valid one | Low | A message that no honest validator can send (no signature, a malformed signature, a proposer that is not the author of the block) is counted as invalid and penalised | 2026-12-02 |


## From the first weeks

The first report came in on 2026-10-07. Researchers whose every report from the first weeks is resolved (each is either fixed in the running network or does not apply to it) are listed here, in the order they first wrote to us. Their individual findings are not itemised, in line with the rule above.

| First received | Researcher | Status |
| --- | --- | --- |
| 2026-10-07 | sricharan pedhiti | Resolved |
| 2026-10-18 | Irman Fauzian (FZN Research) | Resolved |
| 2026-10-22 | BOB VERGA | Resolved |

The researchers credited in rows 1 to 4 above (oncodewa, Rd Ss, Rico Dimas, algero.reports) first wrote to us on 2026-11-03 and are also Resolved on the [status page](bounty-status.md).

*If your closed report is missing, or credited wrongly, email **security@nhbcoin.com**.*

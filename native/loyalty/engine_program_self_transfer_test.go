package loyalty

import (
	"math/big"
	"testing"
	"time"

	"nhbchain/core/types"
)

// PL-EXT-61: the base reward refuses a transfer from an address to itself, the program
// reward did not, so a merchant could send NHB to itself over and over and collect the
// program reward from its business's paymaster. Once the rule is active the program reward
// refuses it too, with the same reason.

// selfTransferState layers the rule's one method over the plain mock program state.
type selfTransferState struct {
	*mockProgramState
	refused bool
}

func (s *selfTransferState) LoyaltyProgramSelfTransferRefused() bool { return s.refused }

type selfTransferCase struct {
	state     *selfTransferState
	ctx       *BaseRewardContext
	paymaster [20]byte
	merchant  [20]byte
}

// newSelfTransferCase is the setup of the consent tests with the transfer sent by the
// merchant to itself. The paymaster is the merchant's own wallet, so no consent record is
// involved and the only difference between the cases is the rule.
func newSelfTransferCase(t *testing.T) *selfTransferCase {
	t.Helper()
	cfg := newConfig(0, 0, 0, 0, []byte("treasury"))
	state := &selfTransferState{mockProgramState: newMockProgramState(cfg)}
	c := &selfTransferCase{state: state}
	c.merchant[19] = 0x02
	c.paymaster[19] = 0x03
	var programID ProgramID
	programID[31] = 0xAA
	var businessID BusinessID
	businessID[31] = 0xBB
	state.addAccount(c.paymaster[:], &types.Account{BalanceZNHB: big.NewInt(1000), BalanceNHB: big.NewInt(0), Stake: big.NewInt(0)})
	state.addProgram(&Program{
		ID: programID, Owner: c.merchant, TokenSymbol: "ZNHB", AccrualBps: 500,
		MinSpendWei: big.NewInt(100), CapPerTx: big.NewInt(500), DailyCapUser: big.NewInt(1000),
		StartTime: uint64(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).Unix()), Active: true,
	})
	state.addBusinessMapping(c.merchant, &Business{ID: businessID, Owner: c.merchant, Paymaster: c.paymaster, Merchants: [][20]byte{c.merchant}})
	c.ctx = &BaseRewardContext{
		From: toBytes(c.merchant), To: toBytes(c.merchant), Token: "NHB", Amount: big.NewInt(1000),
		Timestamp:   time.Date(2024, 1, 10, 12, 0, 0, 0, time.UTC),
		FromAccount: &types.Account{BalanceNHB: big.NewInt(0), BalanceZNHB: big.NewInt(0), Stake: big.NewInt(0)},
	}
	return c
}

func (c *selfTransferCase) run() string {
	return NewEngine().ApplyProgramReward(c.state, &ProgramRewardContext{BaseRewardContext: c.ctx})
}

func (c *selfTransferCase) paymasterBalance(t *testing.T) string {
	t.Helper()
	acc, err := c.state.GetAccount(c.paymaster[:])
	if err != nil {
		t.Fatalf("paymaster account: %v", err)
	}
	return acc.BalanceZNHB.String()
}

// Off, a merchant that sends to itself is paid by its paymaster, as it always was.
func TestProgramRewardWithTheRuleOffPaysASelfTransfer(t *testing.T) {
	c := newSelfTransferCase(t)
	c.state.refused = false
	if got := c.run(); got != resultAccrued {
		t.Fatalf("rule off: result %q, want %q (the legacy behaviour)", got, resultAccrued)
	}
	if got := c.paymasterBalance(t); got != "950" {
		t.Fatalf("rule off: paymaster balance %s, want 950", got)
	}
}

// On, the self-transfer earns nothing, the paymaster is not touched, the spender is not
// credited, and one skip event names the reason.
func TestProgramRewardWithTheRuleOnSkipsASelfTransfer(t *testing.T) {
	c := newSelfTransferCase(t)
	c.state.refused = true
	if got := c.run(); got != "self_transfer" {
		t.Fatalf("result %q, want self_transfer", got)
	}
	if got := c.paymasterBalance(t); got != "1000" {
		t.Fatalf("the paymaster was debited: %s", got)
	}
	if c.ctx.FromAccount.BalanceZNHB.Sign() != 0 {
		t.Fatalf("the spender was credited")
	}
	if len(c.state.events) != 1 || c.state.events[0].Type != eventProgramSkipped {
		t.Fatalf("want one skip event, got %#v", c.state.events)
	}
	if reason := c.state.events[0].Attributes["reason"]; reason != "self_transfer" {
		t.Fatalf("skip reason %q", reason)
	}
}

// On, a transfer to another address is paid as before: the rule is about the two addresses
// being the same one, nothing else.
func TestProgramRewardWithTheRuleOnStillPaysATransferToAnotherAddress(t *testing.T) {
	c := newSelfTransferCase(t)
	c.state.refused = true
	var spender [20]byte
	spender[19] = 0x01
	c.ctx.From = toBytes(spender)
	if got := c.run(); got != resultAccrued {
		t.Fatalf("result %q, want %q", got, resultAccrued)
	}
	if got := c.paymasterBalance(t); got != "950" {
		t.Fatalf("paymaster balance %s, want 950", got)
	}
}

// An address that differs only in length is not the same address; the comparison is on
// the whole value, as the base reward's is.
func TestProgramRewardSelfTransferNeedsTheSameBytes(t *testing.T) {
	c := newSelfTransferCase(t)
	c.state.refused = true
	other := append([]byte(nil), c.ctx.To...)
	other[0] ^= 0xFF
	c.ctx.From = other
	if got := c.run(); got == "self_transfer" {
		t.Fatalf("two different addresses were taken for a self-transfer")
	}
}

// A state that does not carry the rule (every older fake, and any state built before the
// rule existed) behaves as it always did.
func TestProgramRewardSelfTransferOnAStateWithoutTheRulePaysAsBefore(t *testing.T) {
	c := newSelfTransferCase(t)
	plain := c.state.mockProgramState
	if got := NewEngine().ApplyProgramReward(plain, &ProgramRewardContext{BaseRewardContext: c.ctx}); got != resultAccrued {
		t.Fatalf("result %q, want %q", got, resultAccrued)
	}
}

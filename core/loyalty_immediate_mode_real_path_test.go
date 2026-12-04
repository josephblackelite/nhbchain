package core

import (
	"go/ast"
	"go/parser"
	"go/token"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// PL-EXT-96: in the immediate settlement mode (EnableProRate false) the base reward of an
// NHB transfer was said to be burned over the EVM path: the treasury pays it and the
// spender receives nothing, because applyEvmTransaction loads the sender's account, hands
// it to the loyalty hook, and only afterwards writes that same object back over the credit
// the hook wrote.
//
// The mechanism is in the code, but it is in a tail that no transaction reaches. Every
// transfer takes the native fast path of applyEvmTransaction, which persists the sender
// BEFORE the hook and returns; the only caller of applyEvmTransaction is the transfer case
// of the transaction switch, so the geth tail below the fast path (where the stale write
// is) has no caller that gets past the fast path. These tests state both facts so that the
// report stays closed: the real transaction path pays the spender (and debits the
// treasury) in the immediate mode, and the day the tail becomes reachable (a second caller,
// a second transaction type, a fast path that can fall through) the guards fail and say the
// stale write must be fixed first.

// immediateModeEnv is the live reward shape of newAbuseEnv switched to immediate settlement.
func immediateModeEnv(t *testing.T) *abuseEnv {
	t.Helper()
	env := newAbuseEnv(t, 2, nil, 10_000)
	cfg, err := env.manager.LoyaltyGlobalConfig()
	if err != nil || cfg == nil {
		t.Fatalf("read loyalty config: %v", err)
	}
	next := cfg.Clone()
	next.Dynamic.EnableProRate = false
	next.Dynamic.EnableProRateSet = true
	if err := env.manager.SetLoyaltyGlobalConfig(next.Normalize()); err != nil {
		t.Fatalf("set loyalty config: %v", err)
	}
	return env
}

func treasuryZNHB(t *testing.T, env *abuseEnv) *big.Int {
	t.Helper()
	acc, err := env.sp.getAccount(env.treasury[:])
	if err != nil {
		t.Fatalf("load treasury: %v", err)
	}
	return new(big.Int).Set(acc.BalanceZNHB)
}

// A real transfer in the immediate mode pays the spender at once and debits the treasury by
// the same amount: the spender is not left with nothing.
func TestPLEXT96_ImmediateMode_ARealTransferPaysTheSpender(t *testing.T) {
	env := immediateModeEnv(t)
	stack := znhb(10_000)
	env.fundNHB(0, stack)
	before := treasuryZNHB(t, env)

	env.pay(0, 1, stack) // no settlement step: the immediate mode pays inside the transaction

	got := env.znhbOf(0)
	if got.Sign() <= 0 {
		t.Fatalf("the spender received %s ZNHB wei in the immediate mode: the reward was burned", got)
	}
	if got.Cmp(znhb(50)) != 0 {
		t.Fatalf("the spender received %s, want the full 50 ZNHB per-transaction reward", got)
	}
	paid := new(big.Int).Sub(before, treasuryZNHB(t, env))
	if paid.Cmp(got) != 0 {
		t.Fatalf("the treasury paid %s but the spender received %s: the reward does not add up", paid, got)
	}
	if recv := env.znhbOf(1); recv.Sign() != 0 {
		t.Fatalf("the recipient received %s; the base reward follows the spender", recv)
	}
}

// Several transfers in a row add up in the spender's account: a later transfer does not
// overwrite what an earlier one paid.
func TestPLEXT96_ImmediateMode_SuccessiveTransfersAccumulate(t *testing.T) {
	env := immediateModeEnv(t)
	stack := znhb(10_000)
	env.fundNHB(0, new(big.Int).Mul(stack, big.NewInt(3)))
	before := treasuryZNHB(t, env)

	for i := 0; i < 3; i++ {
		env.pay(0, 1, stack)
	}

	got := env.znhbOf(0)
	if got.Cmp(znhb(150)) != 0 {
		t.Fatalf("after three transfers the spender holds %s ZNHB wei, want 150 ZNHB", got)
	}
	if paid := new(big.Int).Sub(before, treasuryZNHB(t, env)); paid.Cmp(got) != 0 {
		t.Fatalf("the treasury paid %s but the spender holds %s", paid, got)
	}
}

// parseCoreSources parses every non-test Go file of this package.
func parseCoreSources(t *testing.T) (*token.FileSet, map[string]*ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	files := map[string]*ast.File{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", name), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files[name] = f
	}
	return fset, files
}

// The only caller of applyEvmTransaction is the transfer case of the transaction switch.
func TestPLEXT96_ApplyEvmTransactionHasOneCallerAndItIsTheTransferCase(t *testing.T) {
	fset, files := parseCoreSources(t)
	total := 0
	for _, f := range files {
		var stack []ast.Node
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "applyEvmTransaction" {
				return true
			}
			total++
			var clause *ast.CaseClause
			for i := len(stack) - 1; i >= 0; i-- {
				if c, ok := stack[i].(*ast.CaseClause); ok {
					clause = c
					break
				}
			}
			if clause == nil || len(clause.List) != 1 {
				t.Errorf("%s: applyEvmTransaction is called outside a single-type case; its geth tail holds a stale account write over the loyalty reward (PL-EXT-96) and must be fixed before anything else reaches it", fset.Position(call.Pos()))
				return true
			}
			expr, ok := clause.List[0].(*ast.SelectorExpr)
			if !ok || expr.Sel.Name != "TxTypeTransfer" {
				t.Errorf("%s: applyEvmTransaction is called under a case that is not TxTypeTransfer; its geth tail holds a stale account write over the loyalty reward (PL-EXT-96) and must be fixed before any other type reaches it", fset.Position(call.Pos()))
			}
			return true
		})
	}
	if total != 1 {
		t.Fatalf("applyEvmTransaction has %d call sites, want exactly one, in the transfer case (PL-EXT-96)", total)
	}
}

// Every transfer takes the fast path of applyEvmTransaction and the fast path always
// returns: the geth tail below it, where the stale account write is, is not reachable.
func TestPLEXT96_TheTransferFastPathAlwaysReturns(t *testing.T) {
	fset, files := parseCoreSources(t)
	var fn *ast.FuncDecl
	for _, f := range files {
		for _, d := range f.Decls {
			if d, ok := d.(*ast.FuncDecl); ok && d.Name.Name == "applyEvmTransaction" && d.Recv != nil {
				fn = d
			}
		}
	}
	if fn == nil || fn.Body == nil {
		t.Fatal("applyEvmTransaction not found")
	}

	// isTransfer is exactly "the transaction type is a transfer".
	defined := false
	for _, stmt := range fn.Body.List {
		as, ok := stmt.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
			continue
		}
		id, ok := as.Lhs[0].(*ast.Ident)
		if !ok || id.Name != "isTransfer" {
			continue
		}
		bin, ok := as.Rhs[0].(*ast.BinaryExpr)
		if !ok || bin.Op != token.EQL {
			t.Fatalf("%s: isTransfer is no longer a plain comparison of the type with TxTypeTransfer", fset.Position(as.Pos()))
		}
		x, okx := bin.X.(*ast.SelectorExpr)
		y, oky := bin.Y.(*ast.SelectorExpr)
		if !okx || !oky || x.Sel.Name != "Type" || y.Sel.Name != "TxTypeTransfer" {
			t.Fatalf("%s: isTransfer is no longer tx.Type == types.TxTypeTransfer", fset.Position(as.Pos()))
		}
		defined = true
	}
	if !defined {
		t.Fatal("isTransfer is not defined at the top level of applyEvmTransaction")
	}

	// The fast path block is the last top-level `if isTransfer { ... }`; it ends in a return and
	// holds no goto or labeled branch that could leave it another way.
	var fast *ast.IfStmt
	for _, stmt := range fn.Body.List {
		if is, ok := stmt.(*ast.IfStmt); ok {
			if id, ok := is.Cond.(*ast.Ident); ok && id.Name == "isTransfer" && is.Else == nil && is.Init == nil {
				// There are two: the first prepares the transaction hash and the refund
				// origin, the last is the fast path. The last one is the one that must return.
				fast = is
			}
		}
	}
	if fast == nil {
		t.Fatal("the top-level `if isTransfer` fast path of applyEvmTransaction is gone: the geth tail may now be reachable by a transfer (PL-EXT-96)")
	}
	last := fast.Body.List[len(fast.Body.List)-1]
	if _, ok := last.(*ast.ReturnStmt); !ok {
		t.Fatalf("%s: the transfer fast path no longer ends in a return: the geth tail below it is reachable by a transfer, and it writes the sender's stale account over the loyalty reward (PL-EXT-96)", fset.Position(last.Pos()))
	}
	ast.Inspect(fast.Body, func(n ast.Node) bool {
		if br, ok := n.(*ast.BranchStmt); ok && (br.Tok == token.GOTO || br.Label != nil || br.Tok == token.FALLTHROUGH) {
			t.Errorf("%s: a %s inside the transfer fast path can leave it without a return (PL-EXT-96)", fset.Position(br.Pos()), br.Tok)
		}
		return true
	})
}

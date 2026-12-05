package rpc

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"nhbchain/core/types"
)

// PL-EXT-85 (2): a decimal number is turned into a big integer in time quadratic
// in its length, so one request body at the 1 MiB limit (one million digits) kept
// a core busy for about a second. nhb_sendTransaction is the method that is not
// counted by the per-source limiter until after its fields are parsed, so a
// caller could repeat it without being slowed. The request is now refused, with a
// 400, before any number of more than types.MaxDecimalDigits digits is read.

// numberDigitsBudget is far above what the scan costs and below what the old
// parse took for the sizes used here (about a second for a million digits).
const numberDigitsBudget = 500 * time.Millisecond

func rpcErrorMessage(t *testing.T, recorder *httptest.ResponseRecorder) string {
	t.Helper()
	var resp RPCResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response %q: %v", recorder.Body.String(), err)
	}
	if resp.Error == nil {
		t.Fatalf("expected an rpc error, got %s", recorder.Body.String())
	}
	return resp.Error.Message
}

func TestHandleRefusesABareNumberOfTooManyDigitsBeforeParsingIt(t *testing.T) {
	server := newTestServer(t, nil, nil, ServerConfig{})
	post := func(digits string) (*httptest.ResponseRecorder, time.Duration) {
		body := `{"jsonrpc":"2.0","id":1,"method":"nhb_sendTransaction","params":[{"type":1,"nonce":0,"value":` + digits + `,"gasLimit":21000,"gasPrice":1}]}`
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.RemoteAddr = "198.51.100.77:4000"
		req.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		start := time.Now()
		server.handle(recorder, req)
		return recorder, time.Since(start)
	}

	recorder, elapsed := post(strings.Repeat("7", 1_000_000))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected status 400, got %d body %.200s", recorder.Code, recorder.Body.String())
	}
	if msg := rpcErrorMessage(t, recorder); !strings.Contains(msg, "too many digits") {
		t.Fatalf("expected the digit-limit message, got %q", msg)
	}
	if elapsed > numberDigitsBudget {
		t.Fatalf("the request took %v: the number was parsed before it was refused", elapsed)
	}

	// A number inside the limit is not refused for its length (the request goes on
	// and is refused for another reason, the signature).
	recorder, _ = post(strings.Repeat("7", types.MaxDecimalDigits))
	if msg := rpcErrorMessage(t, recorder); strings.Contains(msg, "too many digits") {
		t.Fatalf("a number of exactly %d digits was refused for its length: %q", types.MaxDecimalDigits, msg)
	}
	recorder, _ = post(strings.Repeat("7", types.MaxDecimalDigits+1))
	if msg := rpcErrorMessage(t, recorder); !strings.Contains(msg, "too many digits") {
		t.Fatalf("a number of %d digits was not refused for its length: %q", types.MaxDecimalDigits+1, msg)
	}
}

// The refusal is made for every method, whatever its handler reads: here a public
// quote method, which has no authentication to wait for.
func TestHandleRefusesABareNumberInAPublicMethodToo(t *testing.T) {
	server := newTestServer(t, nil, nil, ServerConfig{})
	post := func(digits string) *httptest.ResponseRecorder {
		body := `{"jsonrpc":"2.0","id":1,"method":"znhb_quoteBuy","params":[` + digits + `]}`
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.RemoteAddr = "198.51.100.78:4000"
		req.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		server.handle(recorder, req)
		return recorder
	}
	recorder := post(strings.Repeat("7", types.MaxDecimalDigits+1))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected status 400, got %d body %.200s", recorder.Code, recorder.Body.String())
	}
	if msg := rpcErrorMessage(t, recorder); !strings.Contains(msg, "too many digits") {
		t.Fatalf("expected the digit-limit message, got %q", msg)
	}
	recorder = post(strings.Repeat("7", types.MaxDecimalDigits))
	if msg := rpcErrorMessage(t, recorder); strings.Contains(msg, "too many digits") {
		t.Fatalf("a number of exactly %d digits was refused for its length: %q", types.MaxDecimalDigits, msg)
	}

	// A quoted decimal amount is bounded where it is read.
	body := `{"jsonrpc":"2.0","id":1,"method":"znhb_quoteBuy","params":["` + strings.Repeat("7", 1_000_000) + `"]}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.RemoteAddr = "198.51.100.79:4000"
	req.Header.Set("Content-Type", "application/json")
	recorder = httptest.NewRecorder()
	start := time.Now()
	server.handle(recorder, req)
	if elapsed := time.Since(start); elapsed > numberDigitsBudget {
		t.Fatalf("a quoted amount of a million digits took %v: it was read before it was refused", elapsed)
	}
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected status 400, got %d body %.200s", recorder.Code, recorder.Body.String())
	}
}

// The numeric fields of the transaction object take quoted decimal strings (a web
// front end loses precision on 256-bit numbers written bare), and the string is
// what the big integer is read from.
func TestSendTransactionRefusesADecimalStringOfTooManyDigits(t *testing.T) {
	server := newTestServer(t, nil, nil, ServerConfig{})
	send := func(field, value string) (*httptest.ResponseRecorder, time.Duration) {
		param := json.RawMessage(`{"` + field + `":"` + value + `"}`)
		req := &RPCRequest{ID: 1, Params: []json.RawMessage{param}}
		recorder := httptest.NewRecorder()
		start := time.Now()
		server.handleSendTransaction(recorder, httptest.NewRequest(http.MethodPost, "/", nil), req)
		return recorder, time.Since(start)
	}

	for _, field := range []string{"chainId", "nonce", "gasLimit", "gasPrice", "value", "intentExpiry", "r", "s", "v"} {
		recorder, _ := send(field, strings.Repeat("7", 200_000))
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("%s: expected status 400, got %d", field, recorder.Code)
			continue
		}
		if msg := rpcErrorMessage(t, recorder); msg != field+" has too many digits" {
			t.Errorf("%s: expected the digit-limit message, got %q", field, msg)
		}
	}

	// At the limit the field is read (the request is then refused for something
	// else); a hexadecimal number is read in linear time and is not limited.
	recorder, _ := send("gasPrice", strings.Repeat("7", types.MaxDecimalDigits))
	if msg := rpcErrorMessage(t, recorder); strings.Contains(msg, "too many digits") {
		t.Errorf("a gasPrice of exactly %d digits was refused for its length: %q", types.MaxDecimalDigits, msg)
	}
	recorder, elapsed := send("value", "0x"+strings.Repeat("a", 200_000))
	if msg := rpcErrorMessage(t, recorder); strings.Contains(msg, "too many digits") {
		t.Errorf("a hexadecimal value was refused for its length: %q", msg)
	}
	if elapsed > numberDigitsBudget {
		t.Errorf("a hexadecimal value of 200,000 digits took %v", elapsed)
	}
}

// paymasterR, paymasterS and paymasterV are read with their errors ignored, so
// the handler never reports them; they must not be read at length either.
func TestSendTransactionDoesNotReadAnOversizedPaymasterNumber(t *testing.T) {
	server := newTestServer(t, nil, nil, ServerConfig{})
	digits := strings.Repeat("7", 1_000_000)
	param := json.RawMessage(`{"paymasterR":"` + digits + `","paymasterS":"` + digits + `","paymasterV":"` + digits + `"}`)
	req := &RPCRequest{ID: 1, Params: []json.RawMessage{param}}
	recorder := httptest.NewRecorder()
	start := time.Now()
	server.handleSendTransaction(recorder, httptest.NewRequest(http.MethodPost, "/", nil), req)
	if elapsed := time.Since(start); elapsed > numberDigitsBudget {
		t.Fatalf("three paymaster numbers of a million digits took %v: they were read before they were ignored", elapsed)
	}
}

// A big.Float reads its digits in the same quadratic time as a big integer.
func TestFlexibleAmountDoesNotReadAnOversizedNumberText(t *testing.T) {
	raw := json.RawMessage(`"` + strings.Repeat("7", 1_000_000) + `"`)
	start := time.Now()
	_, err := parseFlexibleAmount(raw)
	if err == nil {
		t.Fatalf("a numeric string of a million digits was read")
	}
	if elapsed := time.Since(start); elapsed > numberDigitsBudget {
		t.Fatalf("the string took %v: it was read before it was refused", elapsed)
	}
	if got, err := parseFlexibleAmount(json.RawMessage(`"12.5"`)); err != nil || got != 12.5 {
		t.Fatalf("an ordinary amount string must still be read: %v %v", got, err)
	}
}

func TestDecimalAmountParametersRefuseTooManyDigits(t *testing.T) {
	over := strings.Repeat("7", types.MaxDecimalDigits+1)
	widest := strings.Repeat("7", 78)

	if _, err := parsePositiveBigInt(over); err == nil {
		t.Errorf("parsePositiveBigInt read a number of %d digits", len(over))
	}
	if _, err := parsePositiveBigInt(widest); err != nil {
		t.Errorf("parsePositiveBigInt refused a number of 78 digits: %v", err)
	}
	if _, err := parseAmount(over); err == nil {
		t.Errorf("parseAmount read a number of %d digits", len(over))
	}
	if _, err := parseAmount(widest); err != nil {
		t.Errorf("parseAmount refused a number of 78 digits: %v", err)
	}
	s := over
	if _, err := parseBigInt(&s); err == nil {
		t.Errorf("parseBigInt read a number of %d digits", len(over))
	}
	s = widest
	if _, err := parseBigInt(&s); err != nil {
		t.Errorf("parseBigInt refused a number of 78 digits: %v", err)
	}
}

// Every base-10 SetString in this package (and its sub-packages) is a way for a
// request to make the node do quadratic work unless its input is bounded first, so
// a request-fed one must go through types.ParseDecimal. The sites below turn a
// decimal string into a number but are never fed by a request: they read chain
// data the node already holds, constants of the program, or a reply of the node
// itself. Keys are "file:function", relative to this directory.
func TestNoRequestFedDecimalParseBypassesTheDigitLimit(t *testing.T) {
	allowed := map[string]bool{
		"explorer_activity_index.go:currentExplorerActivityTotals": true, // totals the node wrote itself
		"explorer_activity_index.go:advanceExplorerActivityIndex":  true, // amounts of indexed blocks
		"explorer_query_handlers.go:mintVoucherRecipient":          true, // data of a mint transaction already in a block
		"explorer_query_handlers.go:recordAddressActivity":         true, // amounts of indexed records
		"explorer_query_handlers.go:recordMerchantActivity":        true, // amounts of indexed records
		"explorer_query_handlers.go:buildAdminBuyZNHBDebitRecord":  true, // explorer metadata the node wrote itself
		"snapshot_digest.go:digestBlock":                           true, // amounts of a block already in the chain
		"http.go:decimalToHex":                                     true, // values of event logs the node wrote
		"http.go:handleSendTransaction":                            true, // its two readers check the length of a base-10 string first (tested above)
		"swap_stable_handlers.go:parseFlexibleAmount":              true, // a big.Float: its text is length-checked first (tested above)
		"modules/lending.go:mustBigInt":                            true, // constants of the program
		"txchainid/txchainid.go:parseField":                        true, // the node's own reply, read by a signer
	}
	var found []string
	err := filepath.Walk(".", func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(path)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "SetString" {
					return true
				}
				decimal := len(call.Args) == 1 // big.Float and big.Rat read decimals too
				if len(call.Args) == 2 {
					if lit, ok := call.Args[1].(*ast.BasicLit); ok {
						decimal = lit.Value == "10"
					} else {
						decimal = true // the base is not a literal, so it may be 10
					}
				}
				if decimal && !allowed[rel+":"+fn.Name.Name] {
					found = append(found, rel+":"+fn.Name.Name+" (line "+strconv.Itoa(fset.Position(call.Pos()).Line)+")")
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	sort.Strings(found)
	if len(found) > 0 {
		t.Fatalf("these functions read a decimal string with SetString, which takes quadratic time; a request-fed one must use types.ParseDecimal (or, for a float, check the length first), and one fed only by chain data or constants must be added to the list in this test with a reason:\n  %s", strings.Join(found, "\n  "))
	}
}

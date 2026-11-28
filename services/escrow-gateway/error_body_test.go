package main

// Ledger PL-EXT-104 point 18 (bug-bounty report of Khasbi Maulana, 2026-11-26): the error answers of the escrow gateway were
// built by formatting the message into a string, so a backslash or a control character in a message that carries caller
// input (a Go JSON syntax error quotes the offending byte as '\x01') made the answer invalid JSON, and the audit log received
// the same unescaped bytes. Every error body now goes through the JSON encoder.

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func decodeErrorBody(t *testing.T, body []byte) string {
	t.Helper()
	if !json.Valid(body) {
		t.Fatalf("the body is not valid JSON: %q", body)
	}
	var out map[string]string
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("the body is not an object of strings: %q: %v", body, err)
	}
	if len(out) != 1 {
		t.Fatalf("the body has %d keys, want exactly one (error): %q", len(out), body)
	}
	msg, ok := out["error"]
	if !ok {
		t.Fatalf("the body has no error key: %q", body)
	}
	return msg
}

func TestErrorBodyIsAlwaysValidJSONAndKeepsTheText(t *testing.T) {
	cases := []string{
		"missing X-Sig header",
		`ends with a backslash \`,
		"invalid character '\\x01' looking for beginning of value",
		"two\nlines and a\ttab",
		"a NUL \x00 byte and a bell \a",
		"</script> & <b>not escaped as HTML</b>",
		"invalid utf-8 \xff\xfe in the text",
		strings.Repeat("long ", 2000),
		"",
	}
	for _, msg := range cases {
		body := errorBody(errors.New(msg))
		got := decodeErrorBody(t, body)
		// the encoder replaces every invalid byte with U+FFFD; strings.Map does the same, one rune for each bad byte
		want := strings.Map(func(r rune) rune { return r }, msg)
		if got != want {
			t.Fatalf("message %q came back as %q", msg, got)
		}
		if bytes.ContainsAny(body, "\n\r") {
			t.Fatalf("the body for %q contains a raw line break: %q", msg, body)
		}
	}
	if got := decodeErrorBody(t, errorBody(nil)); got == "" {
		t.Fatal("a nil error produced an empty message")
	}
}

func TestErrorBodyKeepsTheShapeOfTheCommonMessages(t *testing.T) {
	if got := string(errorBody(errors.New("missing X-Sig header"))); got != `{"error":"missing X-Sig header"}` {
		t.Fatalf("plain message body = %s", got)
	}
	// a double quote is shown as a single quote, as it always was
	if got := string(errorBody(errors.New(`say "hi"`))); got != `{"error":"say 'hi'"}` {
		t.Fatalf("quoted message body = %s", got)
	}
	if got := string(errorBody(errors.New("a & b < c"))); got != `{"error":"a & b < c"}` {
		t.Fatalf("html characters were escaped: %s", got)
	}
}

func TestWriteErrorAndWriteAuthErrorAnswerInValidJSON(t *testing.T) {
	s := &Server{}
	nasty := errors.New("bad \\ input '\\x01' \n end \\")

	rec := httptest.NewRecorder()
	s.writeError(rec, http.StatusBadRequest, nasty)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("writeError status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("writeError content type = %q", ct)
	}
	if got := decodeErrorBody(t, rec.Body.Bytes()); got != nasty.Error() {
		t.Fatalf("writeError text = %q, want %q", got, nasty.Error())
	}

	rec = httptest.NewRecorder()
	s.writeError(rec, 0, errors.New("x"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("writeError with no status = %d, want 500", rec.Code)
	}

	rec = httptest.NewRecorder()
	s.writeAuthError(rec, nasty)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("writeAuthError status = %d", rec.Code)
	}
	if got := decodeErrorBody(t, rec.Body.Bytes()); got != nasty.Error() {
		t.Fatalf("writeAuthError text = %q, want %q", got, nasty.Error())
	}
}

// An authenticated request whose body starts with the control byte 0x01 makes the JSON parser say invalid character '\x01'.
// Neither the answer nor the copy the audit log receives may be broken JSON.
func TestControlByteInABodyGivesValidJSONInTheAnswerAndTheAuditRow(t *testing.T) {
	server, store, _ := newTestServer(t, &mockNodeClient{}, nil)
	defer store.Close()

	body := []byte{0x01}
	ts := time.Unix(1700000000, 0).UTC()
	timestamp, nonce, sig := signHeaders("secret", http.MethodPost, "/escrow/create", body, ts, "nonce-control-byte")
	req := httptest.NewRequest(http.MethodPost, "/escrow/create", bytes.NewReader(body))
	req.Header.Set(headerAPIKey, "test")
	req.Header.Set(headerTimestamp, timestamp)
	req.Header.Set(headerNonce, nonce)
	req.Header.Set(headerSignature, sig)
	req.Header.Set(headerIdempotencyKey, "control-byte")

	after := lastAuditID(t, store)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("a body of one control byte: HTTP %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	answer := decodeErrorBody(t, rec.Body.Bytes())
	if !strings.Contains(answer, "invalid JSON payload") {
		t.Fatalf("the answer %q does not name the invalid payload", answer)
	}

	var stored []byte
	if err := store.db.QueryRow(`SELECT response_body FROM audit_log WHERE id > ? AND api_key = ? ORDER BY id DESC LIMIT 1`, after, "test").Scan(&stored); err != nil {
		t.Fatalf("read the audit row: %v", err)
	}
	logged := decodeErrorBody(t, stored)
	if !strings.Contains(logged, `\x01`) {
		t.Fatalf("the audit copy %q does not carry the parser's description of the byte", logged)
	}
	if bytes.ContainsRune(stored, 0x01) {
		t.Fatalf("the raw control byte reached the audit log: %q", stored)
	}
}

// Timing and formatting cannot be seen from outside; the source is read so that a return to formatting the message into a
// string is caught at every call site.
func TestNoErrorBodyIsFormattedIntoAString(t *testing.T) {
	raw, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatalf("read server.go: %v", err)
	}
	src := string(raw)
	if n := strings.Count(src, `{"error":"%s"}`); n != 0 {
		t.Fatalf("server.go formats an error message into a JSON string %d time(s): use errorBody", n)
	}
	if !strings.Contains(src, "func errorBody(") {
		t.Fatal("server.go has no errorBody")
	}
	if n := strings.Count(src, "errorBody("); n < 40 {
		t.Fatalf("errorBody is used %d times; the audit copies and the two writers should all use it", n)
	}
}

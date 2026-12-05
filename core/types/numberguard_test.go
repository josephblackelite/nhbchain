package types

import (
	"errors"
	"math/rand"
	"strings"
	"testing"
	"time"
)

func TestCheckJSONNumbersBoundary(t *testing.T) {
	inside := strings.Repeat("9", MaxDecimalDigits)
	over := strings.Repeat("9", MaxDecimalDigits+1)
	cases := []struct {
		name string
		doc  string
		bad  bool
	}{
		{"a bare number of exactly the limit", `{"value":` + inside + `}`, false},
		{"a bare number one digit over", `{"value":` + over + `}`, true},
		{"over, at the very start of the document", over, true},
		{"over, at the very end of the document", `[1,` + over, true},
		{"over, inside an array", `[1,` + over + `,3]`, true},
		{"two numbers at the limit side by side are two numbers", `[` + inside + `,` + inside + `]`, false},
		{"digits split by a decimal point are two runs", `{"x":` + inside + `.` + inside + `}`, false},
		{"digits split by an exponent are two runs", `{"x":` + inside + `e` + inside + `}`, false},
		{"digits inside a string are text", `{"data":"` + over + over + `"}`, false},
		{"digits inside a string with an escaped quote are text", `{"data":"a\"` + over + `"}`, false},
		{"an escaped backslash does not hide the closing quote", `{"data":"a\\"}` + `{"value":` + over + `}`, true},
		{"a number after a string that ends the object", `{"a":"x","value":` + over + `}`, true},
		{"a run that straddles a string is two runs", `{"v":` + inside[:100] + `"` + "x" + `"` + inside[:100] + `}`, false},
		{"empty document", ``, false},
		{"not json at all", "\x00\xff\xfe not a document", false},
	}
	for _, tc := range cases {
		err := CheckJSONNumbers([]byte(tc.doc))
		if tc.bad && !errors.Is(err, ErrNumberTooLong) {
			t.Errorf("%s: expected ErrNumberTooLong, got %v", tc.name, err)
		}
		if !tc.bad && err != nil {
			t.Errorf("%s: expected no error, got %v", tc.name, err)
		}
	}
}

// A document the size of a peer-to-peer frame is scanned in a small fraction of
// the time its number would take to decode.
func TestCheckJSONNumbersIsLinear(t *testing.T) {
	doc := []byte(`{"value":` + strings.Repeat("7", 1<<20) + `}`)
	start := time.Now()
	err := CheckJSONNumbers(doc)
	elapsed := time.Since(start)
	if !errors.Is(err, ErrNumberTooLong) {
		t.Fatalf("expected ErrNumberTooLong, got %v", err)
	}
	if elapsed > 250*time.Millisecond {
		t.Fatalf("the scan of one mebibyte took %v", elapsed)
	}
	// And the whole megabyte of a well-formed document with no long number.
	clean := []byte(`[` + strings.Repeat(`123456789,`, 100_000) + `1]`)
	start = time.Now()
	if err := CheckJSONNumbers(clean); err != nil {
		t.Fatalf("a document of short numbers was refused: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("the scan of a megabyte of short numbers took %v", elapsed)
	}
}

// Whatever the bytes, the scan neither panics nor reads past the end.
func TestCheckJSONNumbersSurvivesRandomBytes(t *testing.T) {
	rng := rand.New(rand.NewSource(85))
	alphabet := []byte(`0123456789"\\ ,:[]{}eE+-.ab`)
	for i := 0; i < 2000; i++ {
		buf := make([]byte, rng.Intn(400))
		for j := range buf {
			if rng.Intn(4) == 0 {
				buf[j] = byte(rng.Intn(256))
			} else {
				buf[j] = alphabet[rng.Intn(len(alphabet))]
			}
		}
		_ = CheckJSONNumbers(buf)
	}
}

func TestParseDecimal(t *testing.T) {
	inside := strings.Repeat("9", MaxDecimalDigits)
	over := strings.Repeat("9", MaxDecimalDigits+1)
	for _, tc := range []struct {
		in string
		ok bool
	}{
		{"0", true},
		{"123456789012345678901234567890", true},
		{"+5", true},
		{"-5", true},
		{inside, true},
		{"-" + inside, true},
		{over, false},
		{"-" + over, false},
		{"+" + over, false},
		{"", false},
		{"12x", false},
		{strings.Repeat("7", 1_000_000), false},
		{strings.Repeat("7", 1_000_000) + "x", false},
	} {
		start := time.Now()
		got, ok := ParseDecimal(tc.in)
		if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
			t.Errorf("ParseDecimal of %d bytes took %v", len(tc.in), elapsed)
		}
		if ok != tc.ok {
			t.Errorf("ParseDecimal(%.20q, len %d): ok=%v, want %v", tc.in, len(tc.in), ok, tc.ok)
			continue
		}
		if ok && got == nil {
			t.Errorf("ParseDecimal(%.20q): ok with a nil number", tc.in)
		}
		if !ok && got != nil {
			t.Errorf("ParseDecimal(%.20q): refused with a non-nil number", tc.in)
		}
	}
	// The value itself is what SetString reads.
	if got, _ := ParseDecimal("  12"); got != nil {
		t.Errorf("surrounding space is the caller's to trim, as it is for SetString: got %v", got)
	}
	if got, ok := ParseDecimal(inside); !ok || got.String() != inside {
		t.Errorf("a number of exactly the limit must read back unchanged")
	}
}

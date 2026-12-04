package types

import (
	"errors"
	"math/big"
)

// MaxDecimalDigits is the longest run of decimal digits a node reads as one number
// when the number arrives from outside it: in a gossiped transaction, in an RPC
// request, in a decimal amount parameter. The widest number any field of a
// transaction can carry is 256 bits, which is 78 decimal digits; 128 leaves room
// above that and costs nothing to read.
//
// The limit exists because turning a decimal string into a big integer takes time
// quadratic in its length. One million digits, which fits in a single peer-to-peer
// frame or a single request body, took about a second of one core on the machine
// this was measured on (Go 1.26, 2026-12-04), 0.26 s for half a million and 11 ms
// for a hundred thousand, and the work is done before any digit is judged: a
// million digits followed by one stray byte cost the same. (A hexadecimal string
// does not have the problem: a million hex digits took under 4 ms.) The numbers of
// valid transactions are far below the limit, so it never refuses real traffic
// (ledger PL-EXT-85, claim 2).
//
// This is a limit of the node's own, applied where a message or request is first
// read; it is not a rule of the chain. It is not applied to the decoding of a
// block, which is a consensus path.
const MaxDecimalDigits = 128

// ErrNumberTooLong reports a number with more than MaxDecimalDigits digits.
var ErrNumberTooLong = errors.New("types: a number has too many digits")

// CheckJSONNumbers scans a JSON document once, in time linear in its length, and
// returns ErrNumberTooLong if a number written outside any string has more than
// MaxDecimalDigits consecutive digits. Digits inside a string are text and are
// never counted (a data field in base64 can hold any run of them). The scan does
// not validate the document; it only keeps the decoder from being handed a number
// that would take it seconds to read.
func CheckJSONNumbers(data []byte) error {
	run := 0
	inString := false
	escaped := false
	for _, c := range data {
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch {
		case c == '"':
			inString = true
			run = 0
		case c >= '0' && c <= '9':
			run++
			if run > MaxDecimalDigits {
				return ErrNumberTooLong
			}
		default:
			run = 0
		}
	}
	return nil
}

// ParseDecimal reads a base-10 integer written as text, as new(big.Int).SetString
// does, and refuses one with more than MaxDecimalDigits digits without reading it
// (see MaxDecimalDigits). A leading sign is not counted.
func ParseDecimal(s string) (*big.Int, bool) {
	digits := s
	if len(digits) > 0 && (digits[0] == '+' || digits[0] == '-') {
		digits = digits[1:]
	}
	if len(digits) > MaxDecimalDigits {
		return nil, false
	}
	return new(big.Int).SetString(s, 10)
}

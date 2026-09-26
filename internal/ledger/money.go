package ledger

import (
	"bytes"
	"math"
	"strconv"

	"github.com/suhaan-24/ledgerd/internal/apperr"
)

// Money is always an int64 number of paise (1 INR = 100 paise).
//
// Why not float64: 0.1 + 0.2 != 0.3 in binary floating point, so float
// balances drift by fractions of a paisa and two systems never agree.
// Integers are exact. int64 holds up to ~9.2e18 paise (~92 lakh crore INR),
// far beyond any wallet, and every arithmetic step below is overflow-checked
// anyway so a balance can never silently wrap around to a negative number.

// Amount validation errors. Each has its own code so a client can tell
// exactly what was wrong with the field.
var (
	ErrAmountMissing     = apperr.New(apperr.KindInvalid, "amount_missing", "amount is required")
	ErrAmountNull        = apperr.New(apperr.KindInvalid, "amount_null", "amount must not be null")
	ErrAmountWrongType   = apperr.New(apperr.KindInvalid, "amount_wrong_type", "amount must be a JSON number of paise, not a string or object")
	ErrAmountNotInteger  = apperr.New(apperr.KindInvalid, "amount_not_integer", "amount must be a whole number of paise (no decimals or exponents)")
	ErrAmountNotPositive = apperr.New(apperr.KindInvalid, "amount_not_positive", "amount must be greater than zero")
	ErrAmountOutOfRange  = apperr.New(apperr.KindInvalid, "amount_out_of_range", "amount does not fit in a 64-bit integer")
)

// ParseAmount validates the raw JSON value of an "amount" field and returns
// it in paise. raw is exactly the bytes json.RawMessage captured (nil when
// the field was absent).
//
// We parse the raw token ourselves instead of decoding into an int64 because
// encoding/json would accept 1e3 and would give one generic error for "100",
// 100.5 and null alike.
func ParseAmount(raw []byte) (int64, error) {
	// Trim only JSON whitespace (RFC 8259: space, tab, LF, CR). bytes.TrimSpace
	// would also strip \v, \f and Unicode spaces, which are not valid JSON.
	raw = bytes.Trim(raw, " \t\r\n")
	switch {
	case len(raw) == 0:
		return 0, ErrAmountMissing
	case string(raw) == "null":
		return 0, ErrAmountNull
	}
	if c := raw[0]; c != '-' && (c < '0' || c > '9') {
		return 0, ErrAmountWrongType // string, bool, object, array
	}

	digits := raw
	if digits[0] == '-' {
		digits = digits[1:]
	}
	if len(digits) == 0 {
		return 0, ErrAmountNotInteger
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, ErrAmountNotInteger // '.', 'e', 'E', '+'
		}
	}

	n, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil {
		return 0, ErrAmountOutOfRange
	}
	if n <= 0 {
		return 0, ErrAmountNotPositive
	}
	return n, nil
}

// errOverflow is returned by checked arithmetic. Callers turn it into a
// business error; it should be unreachable with sane balance limits.
var errOverflow = apperr.New(apperr.KindUnprocessable, "amount_overflow", "the resulting balance would overflow")

// addPaise returns a+b, or errOverflow if the result does not fit in int64.
func addPaise(a, b int64) (int64, error) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, errOverflow
	}
	return a + b, nil
}

// subPaise returns a-b, or errOverflow on overflow.
func subPaise(a, b int64) (int64, error) {
	if b == math.MinInt64 {
		return 0, errOverflow
	}
	return addPaise(a, -b)
}

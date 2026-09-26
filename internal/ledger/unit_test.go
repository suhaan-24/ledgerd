package ledger

import (
	"bytes"
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestParseAmount(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		want int64
		err  error
	}{
		{"positive", `100`, 100, nil},
		{"one paisa", `1`, 1, nil},
		{"whitespace", "  250 ", 250, nil},
		{"int64 max", `9223372036854775807`, math.MaxInt64, nil},
		{"missing", ``, 0, ErrAmountMissing},
		{"null", `null`, 0, ErrAmountNull},
		{"zero", `0`, 0, ErrAmountNotPositive},
		{"negative", `-5`, 0, ErrAmountNotPositive},
		{"negative zero", `-0`, 0, ErrAmountNotPositive},
		{"decimal", `100.5`, 0, ErrAmountNotInteger},
		{"decimal zero", `100.0`, 0, ErrAmountNotInteger},
		{"exponent", `1e3`, 0, ErrAmountNotInteger},
		{"bare minus", `-`, 0, ErrAmountNotInteger},
		{"string number", `"100"`, 0, ErrAmountWrongType},
		{"string decimal", `"100.5"`, 0, ErrAmountWrongType},
		{"bool", `true`, 0, ErrAmountWrongType},
		{"object", `{"v":1}`, 0, ErrAmountWrongType},
		{"array", `[1]`, 0, ErrAmountWrongType},
		{"int64 max + 1", `9223372036854775808`, 0, ErrAmountOutOfRange},
		{"huge", `999999999999999999999999`, 0, ErrAmountOutOfRange},
		{"int64 min", `-9223372036854775808`, 0, ErrAmountNotPositive},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var raw []byte
			if c.raw != "" {
				raw = []byte(c.raw)
			}
			got, err := ParseAmount(raw)
			if !errors.Is(err, c.err) {
				t.Fatalf("ParseAmount(%q) err = %v, want %v", c.raw, err, c.err)
			}
			if got != c.want {
				t.Fatalf("ParseAmount(%q) = %d, want %d", c.raw, got, c.want)
			}
		})
	}
}

var plainPositiveInt = regexp.MustCompile(`^[ \t\r\n]*[0-9]+[ \t\r\n]*$`)

// FuzzParseAmount: never panics, never returns a non-positive amount, and
// only ever accepts inputs that are plain integer literals.
func FuzzParseAmount(f *testing.F) {
	for _, s := range []string{"1", "0", "-1", "1.5", "1e3", `"1"`, "null", "", "9223372036854775808", " 42 ", "-", "00012"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		n, err := ParseAmount(raw)
		if err != nil {
			if n != 0 {
				t.Fatalf("error with non-zero amount %d", n)
			}
			return
		}
		if n <= 0 {
			t.Fatalf("accepted non-positive amount %d from %q", n, raw)
		}
		if !plainPositiveInt.Match(raw) {
			t.Fatalf("accepted non-integer literal %q", raw)
		}
		if want, _ := strconv.ParseInt(strings.Trim(string(raw), " \t\r\n"), 10, 64); want != n {
			t.Fatalf("ParseAmount(%q) = %d, want %d", raw, n, want)
		}
	})
}

func TestCheckedArithmeticNeverWraps(t *testing.T) {
	t.Parallel()
	if _, err := addPaise(math.MaxInt64, 1); !errors.Is(err, errOverflow) {
		t.Error("MaxInt64 + 1 must overflow")
	}
	if _, err := addPaise(math.MaxInt64-10, 11); !errors.Is(err, errOverflow) {
		t.Error("near-max add must overflow")
	}
	if v, err := addPaise(math.MaxInt64-10, 10); err != nil || v != math.MaxInt64 {
		t.Errorf("exact max: %d, %v", v, err)
	}
	if _, err := subPaise(math.MinInt64, 1); !errors.Is(err, errOverflow) {
		t.Error("MinInt64 - 1 must overflow")
	}
	if _, err := subPaise(0, math.MinInt64); !errors.Is(err, errOverflow) {
		t.Error("0 - MinInt64 must overflow")
	}
	if v, err := subPaise(100, 100); err != nil || v != 0 {
		t.Errorf("100-100 = %d, %v", v, err)
	}
}

func TestValidateIdempotencyKey(t *testing.T) {
	t.Parallel()
	cases := map[string]error{
		"":                                     ErrIdempotencyKeyMissing,
		"9b2f6c1e-3a5d-4c1e-8f7a-2d4b6e8a0c1f": nil,
		"a":                                    nil,
		strings.Repeat("k", 255):               nil,
		strings.Repeat("k", 256):               ErrIdempotencyKeyInvalid,
		"has space":                            ErrIdempotencyKeyInvalid,
		"tab\there":                            ErrIdempotencyKeyInvalid,
		"newline\n":                            ErrIdempotencyKeyInvalid,
		"unicodé":                              ErrIdempotencyKeyInvalid,
		"';DROP_TABLE_transfers;--":            nil, // just an opaque string
	}
	for key, want := range cases {
		if err := ValidateIdempotencyKey(key); !errors.Is(err, want) {
			t.Errorf("ValidateIdempotencyKey(%q) = %v, want %v", key, err, want)
		}
	}
}

func TestRequestHash(t *testing.T) {
	t.Parallel()
	a, b := uuid.New(), uuid.New()
	h1 := transferHash(a, b, 100)
	if len(h1) != 32 {
		t.Fatalf("hash length %d, want 32 (SHA-256)", len(h1))
	}
	if !bytes.Equal(h1, transferHash(a, b, 100)) {
		t.Error("hash is not deterministic")
	}
	distinct := [][]byte{
		transferHash(b, a, 100), // direction matters
		transferHash(a, b, 101), // amount matters
		depositHash(a, 100),     // operation matters
		depositHash(b, 100),
	}
	for i, h := range distinct {
		if bytes.Equal(h1, h) {
			t.Errorf("case %d collides with the original request", i)
		}
	}
	// Length prefixes prevent concatenation collisions.
	if bytes.Equal(requestHash("op", "ab", "c"), requestHash("op", "a", "bc")) {
		t.Error(`("ab","c") and ("a","bc") must hash differently`)
	}
}

func TestCursorRoundTripAndTamper(t *testing.T) {
	t.Parallel()
	codec := cursorCodec{key: []byte("test-cursor-key-0123456789abcdef")}
	acct := uuid.New()
	at := EntryCursor{CreatedAt: time.Date(2026, 11, 30, 10, 0, 0, 123456000, time.UTC), ID: uuid.New()}

	s := codec.encode(acct, at)
	got, err := codec.decode(acct, s)
	if err != nil || !got.CreatedAt.Equal(at.CreatedAt) || got.ID != at.ID {
		t.Fatalf("round trip: %+v, %v", got, err)
	}

	if _, err := codec.decode(uuid.New(), s); !errors.Is(err, ErrInvalidCursor) {
		t.Error("cursor from another account must be rejected")
	}
	// Changing any single character of any cursor must be rejected (bad
	// base64, non-canonical base64, or bad MAC). Many random cursors make
	// this deterministic: with non-strict base64, about 1 in 16 cursors
	// accepted a changed last character.
	alphabet := "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	for n := range 200 {
		c := codec.encode(acct, EntryCursor{CreatedAt: at.CreatedAt.Add(time.Duration(n) * time.Microsecond), ID: uuid.New()})
		for i := range c {
			for _, r := range alphabet {
				if byte(r) == c[i] {
					continue
				}
				b := []byte(c)
				b[i] = byte(r)
				if _, err := codec.decode(acct, string(b)); err == nil {
					t.Fatalf("cursor %d: changing byte %d to %q was accepted", n, i, r)
				}
			}
		}
	}
	for _, bad := range []string{"", "not-base64!!", "AAAA", strings.Repeat("A", 200)} {
		if _, err := codec.decode(acct, bad); !errors.Is(err, ErrInvalidCursor) {
			t.Errorf("decode(%q) err = %v", bad, err)
		}
	}
	other := cursorCodec{key: []byte("a-different-key-0123456789abcdef")}
	if _, err := other.decode(acct, s); !errors.Is(err, ErrInvalidCursor) {
		t.Error("cursor signed with another key must be rejected")
	}
}

func TestParseLimit(t *testing.T) {
	t.Parallel()
	ok := map[string]int{"": DefaultPageLimit, "1": 1, "100": 100, "37": 37}
	for in, want := range ok {
		if got, err := ParseLimit(in); err != nil || got != want {
			t.Errorf("ParseLimit(%q) = %d, %v", in, got, err)
		}
	}
	for _, in := range []string{"0", "-1", "101", "abc", "1.5", "99999999999999999999"} {
		if _, err := ParseLimit(in); !errors.Is(err, ErrInvalidLimit) {
			t.Errorf("ParseLimit(%q) err = %v, want ErrInvalidLimit", in, err)
		}
	}
}

func TestStoredOutcomeClassification(t *testing.T) {
	t.Parallel()
	stored := []error{ErrInsufficientFunds, ErrSourceAccountFrozen, ErrDestinationAccountClosed, ErrBalanceLimitExceeded, errOverflow}
	for _, e := range stored {
		if !isStoredOutcome(e) {
			t.Errorf("%v should be stored under the idempotency key", e)
		}
	}
	notStored := []error{ErrAmountNotPositive, ErrSameAccount, ErrAmountExceedsLimit, ErrIdempotencyKeyReused,
		ErrAccountNotFound, ErrSourceAccountNotFound, ErrDeadlock, errors.New("boom")}
	for _, e := range notStored {
		if isStoredOutcome(e) {
			t.Errorf("%v must not be stored", e)
		}
	}
}

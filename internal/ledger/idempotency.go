package ledger

import (
	"crypto/sha256"
	"encoding/binary"
	"strconv"

	"github.com/google/uuid"
)

// ValidateIdempotencyKey accepts 1-255 printable ASCII characters (0x21-0x7E).
// A UUID is the expected format, but any opaque token in that range works.
func ValidateIdempotencyKey(key string) error {
	if key == "" {
		return ErrIdempotencyKeyMissing
	}
	if len(key) > 255 {
		return ErrIdempotencyKeyInvalid
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x21 || key[i] > 0x7e {
			return ErrIdempotencyKeyInvalid
		}
	}
	return nil
}

// requestHash fingerprints the semantic content of a request: the operation
// and every validated field, each length-prefixed so that ("ab","c") and
// ("a","bc") can never collide.
//
// We hash the parsed request rather than the raw body bytes so that
// re-sending the same JSON with different whitespace or key order counts as
// the same request, while the same key on a different operation (a deposit
// vs a transfer, or a deposit to a different account) does not.
func requestHash(op string, fields ...string) []byte {
	h := sha256.New()
	write := func(s string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}
	write(op)
	for _, f := range fields {
		write(f)
	}
	return h.Sum(nil)
}

func transferHash(from, to uuid.UUID, amount int64) []byte {
	return requestHash("transfer", from.String(), to.String(), strconv.FormatInt(amount, 10))
}

func depositHash(account uuid.UUID, amount int64) []byte {
	return requestHash("deposit", account.String(), strconv.FormatInt(amount, 10))
}

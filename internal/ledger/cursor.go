package ledger

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"strconv"
	"time"

	"github.com/google/uuid"
)

const (
	DefaultPageLimit = 20
	MaxPageLimit     = 100
)

// ParseLimit validates the ?limit= query value. Empty means the default.
// Out-of-range values are rejected rather than silently clamped so a client
// bug (limit=0, limit=-5) is visible instead of returning surprising pages.
func ParseLimit(s string) (int, error) {
	if s == "" {
		return DefaultPageLimit, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > MaxPageLimit {
		return 0, ErrInvalidLimit
	}
	return n, nil
}

// Cursor pagination, not OFFSET:
//   - OFFSET 10000 makes Postgres read and discard 10000 rows; a cursor
//     seeks straight to the position through the (account_id, created_at, id)
//     index, so page 1000 costs the same as page 1.
//   - With OFFSET, a new entry inserted between two page requests shifts
//     every row by one, so the client sees a duplicate. A cursor says "rows
//     strictly older than this one", which new (newer) rows cannot affect.
//
// The cursor is opaque to clients: account ID + created_at + entry ID,
// signed with HMAC-SHA256. A client cannot forge or edit one, and a cursor
// from account A is rejected on account B.

const (
	cursorPayloadLen = 16 + 8 + 16 // account ID, unix micros, entry ID
	cursorMACLen     = 16          // truncated HMAC-SHA256; 128 bits is plenty
)

// cursorEncoding is URL-safe base64 without padding, in strict mode: the
// unused low bits of the last character must be zero. Without Strict(), a
// cursor has several valid spellings (the last character's 2 spare bits are
// ignored), so changing that character could still decode to the same bytes.
var cursorEncoding = base64.RawURLEncoding.Strict()

type cursorCodec struct{ key []byte }

func (c cursorCodec) encode(account uuid.UUID, at EntryCursor) string {
	buf := make([]byte, cursorPayloadLen, cursorPayloadLen+cursorMACLen)
	copy(buf[0:16], account[:])
	binary.BigEndian.PutUint64(buf[16:24], uint64(at.CreatedAt.UnixMicro())) //nolint:gosec // timestamps after 1970 are positive
	copy(buf[24:40], at.ID[:])
	buf = append(buf, c.mac(buf)...)
	return cursorEncoding.EncodeToString(buf)
}

func (c cursorCodec) decode(account uuid.UUID, s string) (*EntryCursor, error) {
	raw, err := cursorEncoding.DecodeString(s)
	if err != nil || len(raw) != cursorPayloadLen+cursorMACLen {
		return nil, ErrInvalidCursor
	}
	payload, mac := raw[:cursorPayloadLen], raw[cursorPayloadLen:]
	// hmac.Equal is constant-time, so response timing does not reveal how
	// many leading bytes of a forged MAC were correct.
	if !hmac.Equal(mac, c.mac(payload)) {
		return nil, ErrInvalidCursor
	}
	if uuid.UUID(payload[0:16]) != account {
		return nil, ErrInvalidCursor
	}
	micros := int64(binary.BigEndian.Uint64(payload[16:24])) //nolint:gosec // value was written from an int64 above
	return &EntryCursor{
		CreatedAt: time.UnixMicro(micros).UTC(),
		ID:        uuid.UUID(payload[24:40]),
	}, nil
}

func (c cursorCodec) mac(payload []byte) []byte {
	m := hmac.New(sha256.New, c.key)
	m.Write(payload)
	return m.Sum(nil)[:cursorMACLen]
}

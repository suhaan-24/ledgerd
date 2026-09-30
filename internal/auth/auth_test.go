package auth

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

// memStore is an in-memory UserStore.
type memStore struct {
	mu    sync.Mutex
	users map[string]User
}

func newMemStore() *memStore { return &memStore{users: map[string]User{}} }

func (m *memStore) CreateUser(_ context.Context, email, hash string) (User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.users[email]; ok {
		return User{}, ErrEmailTaken
	}
	u := User{ID: uuid.New(), Email: email, PasswordHash: hash, CreatedAt: time.Now()}
	m.users[email] = u
	return u, nil
}

func (m *memStore) GetUserByEmail(_ context.Context, email string) (User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[email]
	if !ok {
		return User{}, ErrUserNotFound
	}
	return u, nil
}

func (m *memStore) UserExists(_ context.Context, id uuid.UUID) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range m.users {
		if u.ID == id {
			return true, nil
		}
	}
	return false, nil
}

func (m *memStore) delete(email string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.users, email)
}

var secret = []byte("0123456789abcdef0123456789abcdef")

func newSvc(t *testing.T) (*Service, *memStore) {
	t.Helper()
	st := newMemStore()
	s, err := NewService(st, Config{JWTSecret: secret, TokenTTL: time.Hour, BcryptCost: bcrypt.MinCost})
	if err != nil {
		t.Fatal(err)
	}
	return s, st
}

func TestNormalizeEmail(t *testing.T) {
	t.Parallel()
	good := map[string]string{
		"Asha@Example.COM":    "asha@example.com",
		"  bob@example.in  ":  "bob@example.in",
		"o'brien@example.com": "o'brien@example.com",
	}
	for in, want := range good {
		if got, err := NormalizeEmail(in); err != nil || got != want {
			t.Errorf("NormalizeEmail(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "plain", "a@b", "Bob <bob@example.com>", "a@@b.com", strings.Repeat("a", 250) + "@x.com",
		"\u0430sha@example.com", // Cyrillic "а": looks exactly like asha@example.com
		"\u00c4bc@example.com",  // non-ASCII local part
		"asha@ex\u00e4mple.com", // non-ASCII domain
	} {
		if _, err := NormalizeEmail(in); !errors.Is(err, ErrInvalidEmail) {
			t.Errorf("NormalizeEmail(%q) err = %v, want ErrInvalidEmail", in, err)
		}
	}
}

func TestValidatePassword(t *testing.T) {
	t.Parallel()
	cases := map[string]bool{
		"correct-horse-42":       true,
		"short1":                 false, // < 10
		"alllettersnodigits":     false,
		"1234567890123":          false, // no letter
		strings.Repeat("a1", 36): true,  // 72 bytes: bcrypt's max
		strings.Repeat("a1", 37): false, // 74 bytes would be silently truncated by bcrypt
	}
	for pw, ok := range cases {
		if err := ValidatePassword(pw); (err == nil) != ok {
			t.Errorf("ValidatePassword(len %d) = %v, want ok=%v", len(pw), err, ok)
		}
	}
}

func TestSignupAndLogin(t *testing.T) {
	t.Parallel()
	s, _ := newSvc(t)
	ctx := context.Background()
	u, err := s.Signup(ctx, "Asha@Example.com", "correct-horse-42")
	if err != nil || u.Email != "asha@example.com" {
		t.Fatalf("signup: %+v %v", u, err)
	}
	if _, err := s.Signup(ctx, "ASHA@example.COM", "correct-horse-42"); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("duplicate email (different case): %v, want ErrEmailTaken", err)
	}
	if _, err := s.Signup(ctx, "new@example.com", "weak"); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("weak password: %v", err)
	}
	tok, err := s.Login(ctx, "asha@EXAMPLE.com", "correct-horse-42")
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.Authenticate(ctx, tok.Token)
	if err != nil || id != u.ID {
		t.Fatalf("authenticate: %v %v", id, err)
	}
	if _, err := s.Login(ctx, "asha@example.com", "wrong-password-1"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong password: %v", err)
	}
}

// TestLoginDoesConstantWork: unknown email, malformed email and wrong
// password must each run exactly one bcrypt comparison and return the same
// error, so neither the response nor its timing reveals which emails exist.
func TestLoginDoesConstantWork(t *testing.T) {
	t.Parallel()
	s, _ := newSvc(t)
	ctx := context.Background()
	if _, err := s.Signup(ctx, "known@example.com", "correct-horse-42"); err != nil {
		t.Fatal(err)
	}
	var compares int
	real := s.compare
	s.compare = func(h, p []byte) error { compares++; return real(h, p) }

	for _, email := range []string{"known@example.com", "unknown@example.com", "not-an-email"} {
		compares = 0
		_, err := s.Login(ctx, email, "wrong-password-1")
		if !errors.Is(err, ErrInvalidCredentials) {
			t.Errorf("%s: err = %v", email, err)
		}
		if compares != 1 {
			t.Errorf("%s: %d bcrypt comparisons, want exactly 1", email, compares)
		}
	}
}

func TestAuthenticateRejects(t *testing.T) {
	t.Parallel()
	s, st := newSvc(t)
	ctx := context.Background()
	u, _ := s.Signup(ctx, "victim@example.com", "correct-horse-42")

	sign := func(method jwt.SigningMethod, key any, c jwt.RegisteredClaims) string {
		tok, err := jwt.NewWithClaims(method, c).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	valid := jwt.RegisteredClaims{
		Subject: u.ID.String(), Issuer: "ledgerd",
		IssuedAt: jwt.NewNumericDate(time.Now()), ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}
	expired := valid
	expired.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-time.Minute))
	noExp := valid
	noExp.ExpiresAt = nil
	wrongIssuer := valid
	wrongIssuer.Issuer = "someone-else"
	badSubject := valid
	badSubject.Subject = "not-a-uuid"
	future := valid
	future.IssuedAt = jwt.NewNumericDate(time.Now().Add(time.Hour))

	good := sign(jwt.SigningMethodHS256, secret, valid)
	cases := map[string]string{
		"empty":                "",
		"garbage":              "not.a.jwt",
		"expired":              sign(jwt.SigningMethodHS256, secret, expired),
		"no exp claim":         sign(jwt.SigningMethodHS256, secret, noExp),
		"wrong issuer":         sign(jwt.SigningMethodHS256, secret, wrongIssuer),
		"subject not a uuid":   sign(jwt.SigningMethodHS256, secret, badSubject),
		"issued in the future": sign(jwt.SigningMethodHS256, secret, future),
		"wrong secret":         sign(jwt.SigningMethodHS256, []byte("another-secret-another-secret-xx"), valid),
		// alg=none: the classic attack. A token with no signature at all.
		"alg none": sign(jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, valid),
		// Same secret, different HMAC algorithm: still rejected, only HS256 is accepted.
		"alg HS512": sign(jwt.SigningMethodHS512, secret, valid),
		"tampered":  good[:len(good)-2] + "xx",
	}
	for name, tok := range cases {
		if _, err := s.Authenticate(ctx, tok); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("%s: err = %v, want ErrUnauthorized", name, err)
		}
	}
	if _, err := s.Authenticate(ctx, good); err != nil {
		t.Fatalf("control token rejected: %v", err)
	}
	st.delete("victim@example.com")
	if _, err := s.Authenticate(ctx, good); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("token of a deleted user: %v, want ErrUnauthorized", err)
	}
}

func TestNewServiceRequiresLongSecret(t *testing.T) {
	t.Parallel()
	if _, err := NewService(newMemStore(), Config{JWTSecret: []byte("short"), BcryptCost: bcrypt.MinCost}); err == nil {
		t.Fatal("short secret accepted")
	}
}

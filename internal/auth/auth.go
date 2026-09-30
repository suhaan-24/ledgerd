// Package auth handles signup, login, password hashing and JWTs.
package auth

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"
	"unicode"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/suhaan-24/ledgerd/internal/apperr"
)

var (
	ErrInvalidEmail       = apperr.New(apperr.KindInvalid, "invalid_email", "email must be a valid ASCII address like name@example.com (max 254 characters)")
	ErrWeakPassword       = apperr.New(apperr.KindInvalid, "weak_password", "password must be 10-72 bytes and contain at least one letter and one digit")
	ErrEmailTaken         = apperr.New(apperr.KindConflict, "email_taken", "an account with this email already exists")
	ErrInvalidCredentials = apperr.New(apperr.KindUnauthorized, "invalid_credentials", "email or password is incorrect")
	ErrUnauthorized       = apperr.New(apperr.KindUnauthorized, "unauthorized", "a valid bearer token is required")
)

// ErrUserNotFound is returned by UserStore for an unknown user.
var ErrUserNotFound = errors.New("user not found")

// User is an account holder.
type User struct {
	ID           uuid.UUID
	Email        string
	PasswordHash string
	CreatedAt    time.Time
}

// UserStore is what auth needs from persistence.
type UserStore interface {
	// CreateUser returns ErrEmailTaken if the email exists.
	CreateUser(ctx context.Context, email, passwordHash string) (User, error)
	GetUserByEmail(ctx context.Context, email string) (User, error)
	UserExists(ctx context.Context, id uuid.UUID) (bool, error)
}

// Config tunes the auth service.
type Config struct {
	JWTSecret  []byte
	TokenTTL   time.Duration
	BcryptCost int
	Issuer     string
}

// Service implements signup, login and token verification.
type Service struct {
	users UserStore
	cfg   Config
	now   func() time.Time

	// dummyHash is compared against when the email does not exist, so a
	// login for an unknown email costs one bcrypt comparison, exactly like
	// a wrong password. Without it, "no such user" answers in microseconds
	// and "wrong password" in ~100ms, and the timing reveals which emails
	// are registered.
	dummyHash []byte
	compare   func(hash, password []byte) error
}

// NewService builds a Service. It hashes a random dummy password once at
// startup at the configured cost.
func NewService(users UserStore, cfg Config) (*Service, error) {
	if len(cfg.JWTSecret) < 32 {
		return nil, errors.New("JWT secret must be at least 32 bytes")
	}
	if cfg.Issuer == "" {
		cfg.Issuer = "ledgerd"
	}
	dummy, err := bcrypt.GenerateFromPassword([]byte(uuid.NewString()), cfg.BcryptCost)
	if err != nil {
		return nil, fmt.Errorf("generate dummy hash: %w", err)
	}
	return &Service{
		users: users, cfg: cfg, now: time.Now,
		dummyHash: dummy, compare: bcrypt.CompareHashAndPassword,
	}, nil
}

// NormalizeEmail validates an email and lower-cases it. Emails are compared
// case-insensitively, so Alice@X.com and alice@x.com are the same user.
func NormalizeEmail(raw string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(raw))
	if email == "" || len(email) > 254 {
		return "", ErrInvalidEmail
	}
	// ASCII only. Unicode look-alikes (Cyrillic "а" vs Latin "a") would let
	// someone register an address that is visually identical to another
	// user's, and lower-casing non-ASCII is locale-dependent in Postgres.
	// Internationalised addresses are a deliberate non-goal.
	for i := 0; i < len(email); i++ {
		if email[i] >= 0x80 {
			return "", ErrInvalidEmail
		}
	}
	addr, err := mail.ParseAddress(email)
	// Reject display-name forms like "Bob <bob@x.com>": we want a bare address.
	if err != nil || addr.Address != email || !strings.Contains(email[strings.LastIndexByte(email, '@'):], ".") {
		return "", ErrInvalidEmail
	}
	return email, nil
}

// ValidatePassword enforces a minimal policy. The 72-byte cap is bcrypt's
// input limit: anything longer would be silently truncated.
func ValidatePassword(pw string) error {
	if len(pw) < 10 || len(pw) > 72 {
		return ErrWeakPassword
	}
	var letter, digit bool
	for _, r := range pw {
		letter = letter || unicode.IsLetter(r)
		digit = digit || unicode.IsDigit(r)
	}
	if !letter || !digit {
		return ErrWeakPassword
	}
	return nil
}

// Signup creates a user.
func (s *Service) Signup(ctx context.Context, email, password string) (User, error) {
	email, err := NormalizeEmail(email)
	if err != nil {
		return User{}, err
	}
	if err := ValidatePassword(password); err != nil {
		return User{}, err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), s.cfg.BcryptCost)
	if err != nil {
		return User{}, fmt.Errorf("hash password: %w", err)
	}
	return s.users.CreateUser(ctx, email, string(hash))
}

// Token is an issued access token.
type Token struct {
	Token     string
	ExpiresAt time.Time
}

// Login verifies credentials and issues a JWT. Unknown email and wrong
// password produce the same error after the same amount of bcrypt work.
func (s *Service) Login(ctx context.Context, email, password string) (Token, error) {
	normalized, emailErr := NormalizeEmail(email)
	var user User
	var err error
	if emailErr == nil {
		user, err = s.users.GetUserByEmail(ctx, normalized)
		if err != nil && !errors.Is(err, ErrUserNotFound) {
			return Token{}, err
		}
	}
	hash := s.dummyHash
	found := emailErr == nil && err == nil
	if found {
		hash = []byte(user.PasswordHash)
	}
	if cmpErr := s.compare(hash, []byte(password)); cmpErr != nil || !found {
		return Token{}, ErrInvalidCredentials
	}
	return s.issue(user.ID)
}

type claims struct {
	jwt.RegisteredClaims
}

func (s *Service) issue(userID uuid.UUID) (Token, error) {
	now := s.now()
	exp := now.Add(s.cfg.TokenTTL)
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims{jwt.RegisteredClaims{
		Subject:   userID.String(),
		Issuer:    s.cfg.Issuer,
		IssuedAt:  jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(exp),
		ID:        uuid.NewString(),
	}})
	signed, err := tok.SignedString(s.cfg.JWTSecret)
	if err != nil {
		return Token{}, fmt.Errorf("sign token: %w", err)
	}
	return Token{Token: signed, ExpiresAt: exp}, nil
}

// Authenticate verifies a bearer token and returns the user ID.
//
// The parser is pinned to HS256. Accepting whatever "alg" the token header
// claims is the classic JWT bug: an attacker sends alg "none" (no signature)
// or switches algorithms. WithValidMethods rejects both. Expiry and issuer
// are required, and the user must still exist (a token outlives a deleted
// user otherwise).
func (s *Service) Authenticate(ctx context.Context, token string) (uuid.UUID, error) {
	var c claims
	_, err := jwt.ParseWithClaims(token, &c,
		func(*jwt.Token) (any, error) { return s.cfg.JWTSecret, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(s.cfg.Issuer),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithTimeFunc(s.now),
	)
	if err != nil {
		return uuid.Nil, ErrUnauthorized
	}
	id, err := uuid.Parse(c.Subject)
	if err != nil {
		return uuid.Nil, ErrUnauthorized
	}
	ok, err := s.users.UserExists(ctx, id)
	if err != nil {
		return uuid.Nil, err
	}
	if !ok {
		return uuid.Nil, ErrUnauthorized
	}
	return id, nil
}

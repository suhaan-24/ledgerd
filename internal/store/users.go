package store

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/suhaan-24/ledgerd/internal/auth"
)

// Every query in this package uses $1-style placeholders. Values are sent to
// Postgres separately from the SQL text (the extended query protocol), so a
// value like `'; DROP TABLE users; --` is only ever data, never SQL.

// CreateUser inserts a user. A duplicate email returns auth.ErrEmailTaken.
// We rely on the UNIQUE constraint instead of "SELECT then INSERT", which
// would let two concurrent signups for the same email both pass the SELECT.
func (s *Store) CreateUser(ctx context.Context, email, passwordHash string) (auth.User, error) {
	u := auth.User{Email: email, PasswordHash: passwordHash}
	err := s.pool.QueryRow(ctx,
		`INSERT INTO users (email, password_hash) VALUES ($1, $2) RETURNING id, created_at`,
		email, passwordHash,
	).Scan(&u.ID, &u.CreatedAt)
	if isUniqueViolation(err) {
		return auth.User{}, auth.ErrEmailTaken
	}
	return u, mapErr(err)
}

// GetUserByEmail looks up a user by normalized email.
func (s *Store) GetUserByEmail(ctx context.Context, email string) (auth.User, error) {
	var u auth.User
	err := s.pool.QueryRow(ctx,
		`SELECT id, email, password_hash, created_at FROM users WHERE email = $1`, email,
	).Scan(&u.ID, &u.Email, &u.PasswordHash, &u.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.User{}, auth.ErrUserNotFound
	}
	return u, mapErr(err)
}

// UserExists reports whether the user still exists.
func (s *Store) UserExists(ctx context.Context, id uuid.UUID) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, id).Scan(&ok)
	return ok, mapErr(err)
}

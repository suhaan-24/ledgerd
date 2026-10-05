package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/suhaan-24/ledgerd/internal/apperr"
	"github.com/suhaan-24/ledgerd/internal/ledger"
)

// SQLSTATE codes we react to (https://www.postgresql.org/docs/current/errcodes-appendix.html).
const (
	codeUniqueViolation      = "23505"
	codeSerializationFailure = "40001"
	codeDeadlockDetected     = "40P01"
	codeQueryCanceled        = "57014" // statement_timeout fired
	codeAdminShutdown        = "57P01" // pg_terminate_backend, server shutting down
	codeCrashShutdown        = "57P02"
	codeCannotConnectNow     = "57P03"
	codeTooManyConnections   = "53300"
)

// mapErr translates driver errors into errors the rest of the program
// understands, keeping the original wrapped for logs:
//
//	deadlock / serialization failure -> ledger.ErrDeadlock / ErrSerializationFailure (retried)
//	statement timeout, ctx deadline  -> apperr.ErrTimeout (503)
//	connection lost / refused        -> apperr.ErrDBUnavailable (503)
//	client went away                 -> apperr.ErrCanceled
//
// Anything else (domain errors, constraint violations) passes through.
func mapErr(err error) error {
	if err == nil {
		return nil
	}
	var appErr *apperr.Error
	if errors.As(err, &appErr) || errors.Is(err, ledger.ErrNotFound) {
		return err // already meaningful
	}

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == codeDeadlockDetected:
			return fmt.Errorf("%w: %w", ledger.ErrDeadlock, err)
		case pgErr.Code == codeSerializationFailure:
			return fmt.Errorf("%w: %w", ledger.ErrSerializationFailure, err)
		case pgErr.Code == codeQueryCanceled:
			return fmt.Errorf("%w: %w", apperr.ErrTimeout, err)
		case strings.HasPrefix(pgErr.Code, "08"), // connection exception class
			pgErr.Code == codeAdminShutdown, pgErr.Code == codeCrashShutdown,
			pgErr.Code == codeCannotConnectNow, pgErr.Code == codeTooManyConnections:
			return fmt.Errorf("%w: %w", apperr.ErrDBUnavailable, err)
		}
		return err
	}

	switch {
	case errors.Is(err, context.DeadlineExceeded), pgconn.Timeout(err):
		return fmt.Errorf("%w: %w", apperr.ErrTimeout, err)
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%w: %w", apperr.ErrCanceled, err)
	case isConnectionError(err):
		return fmt.Errorf("%w: %w", apperr.ErrDBUnavailable, err)
	}
	return err
}

func isConnectionError(err error) bool {
	var netErr net.Error
	var connectErr *pgconn.ConnectError
	return errors.As(err, &netErr) || errors.As(err, &connectErr) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || pgconn.SafeToRetry(err) ||
		strings.Contains(err.Error(), "conn closed")
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == codeUniqueViolation
}

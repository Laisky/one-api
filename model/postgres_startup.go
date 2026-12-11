package model

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"math/rand/v2"
	"net"
	"syscall"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	postgresStartupAttempts       = 7
	postgresStartupTimeout        = 25 * time.Second
	postgresStartupAttemptTimeout = 3 * time.Second
	postgresStartupInitialBackoff = 250 * time.Millisecond
	postgresStartupMaxBackoff     = 2 * time.Second
)

// verifyPostgreSQLStartup accepts a startup context and one newly opened pool.
// It leaves a ready pool open, or closes it and returns a wrapped error.
func verifyPostgreSQLStartup(ctx context.Context, pool *sql.DB) error {
	if err := waitForPostgreSQLStartup(ctx, pool.PingContext); err != nil {
		return errors.Wrap(errors.Join(err, pool.Close()), "open a ready PostgreSQL connection")
	}
	return nil
}

// waitForPostgreSQLStartup pings one pool sequentially before migrations or
// application code can use it. Attempt and overall deadlines, capped backoff
// with jitter, and a finite attempt limit keep startup bursts bounded.
// It accepts a context and a ping function, and returns the final error, if any.
func waitForPostgreSQLStartup(ctx context.Context, ping func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, postgresStartupTimeout)
	defer cancel()

	backoff := postgresStartupInitialBackoff
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return errors.Wrap(err, "await PostgreSQL startup")
		}
		attemptCtx, stopAttempt := context.WithTimeout(ctx, postgresStartupAttemptTimeout)
		err := ping(attemptCtx)
		stopAttempt()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return errors.Wrap(errors.Join(ctx.Err(), err), "await PostgreSQL startup")
		}
		if attempt == postgresStartupAttempts || !retryablePostgreSQLStartupError(err) {
			return errors.Wrapf(err, "PostgreSQL startup ping failed after %d attempt(s)", attempt)
		}

		timer := time.NewTimer(backoff + rand.N(backoff))
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Wrap(errors.Join(ctx.Err(), err), "await PostgreSQL startup")
		case <-timer.C:
		}
		backoff = min(2*backoff, postgresStartupMaxBackoff)
	}
}

// retryablePostgreSQLStartupError admits connection loss, per-attempt timeouts,
// and explicit server availability failures. Authentication, configuration and
// other PostgreSQL errors fail immediately. It accepts a connection error and
// returns whether a later ping may succeed.
func retryablePostgreSQLStartupError(err error) bool {
	var serverErr *pgconn.PgError
	if errors.As(err, &serverErr) {
		switch serverErr.Code {
		case "57P01", "57P02", "57P03", "53300":
			return true
		default:
			return false
		}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return dnsErr.IsTemporary || dnsErr.IsTimeout
	}
	var networkErr *net.OpError
	if errors.As(err, &networkErr) {
		// The kernel rejects an invalid Unix socket address before contacting
		// PostgreSQL; no amount of waiting can make that address valid.
		return networkErr.Net != "unix" || !errors.Is(networkErr, syscall.EINVAL)
	}
	return errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, driver.ErrBadConn)
}

package model

import (
	"context"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common"
)

// startupFixture runs the PostgreSQL startup protocol against the actual adapter.
// It accepts a test and a rejection selector per attempt, and returns the DSN,
// number of socket attempts, and number of currently open sockets.
func startupFixture(t *testing.T, rejection func(int32) string) (string, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	var attempts, sessions atomic.Int32
	var workers sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			attempt := attempts.Add(1)
			workers.Go(func() {
				sessions.Add(1)
				defer sessions.Add(-1)
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				protocol := pgproto3.NewBackend(conn, conn)
				startup, err := protocol.ReceiveStartupMessage()
				if err != nil {
					return
				}
				if _, ok := startup.(*pgproto3.StartupMessage); !ok {
					return
				}
				if code := rejection(attempt); code != "" {
					if code == "reset" {
						return // The database closed the connection during initialization.
					}
					protocol.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: code, Message: "fixture startup rejection"})
					_ = protocol.Flush()
					return
				}
				protocol.Send(&pgproto3.AuthenticationOk{})
				protocol.Send(&pgproto3.ParameterStatus{Name: "server_version", Value: "17.12"})
				protocol.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
				if protocol.Flush() != nil {
					return
				}
				for {
					message, err := protocol.Receive()
					if err != nil {
						return
					}
					switch message.(type) {
					case *pgproto3.Query:
						protocol.Send(&pgproto3.EmptyQueryResponse{})
						protocol.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
						if protocol.Flush() != nil {
							return
						}
					case *pgproto3.Terminate:
						return
					default:
						return
					}
				}
			})
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
		workers.Wait()
	})
	return "postgres://relay:fixture@" + listener.Addr().String() + "/relay?sslmode=disable", &attempts, &sessions
}

// TestPostgreSQLStartupWaitsForAvailability checks recovery using the real
// adapter. It accepts a test and does not return a value.
func TestPostgreSQLStartupWaitsForAvailability(t *testing.T) {
	wasPostgreSQL := common.UsingPostgreSQL.Load()
	t.Cleanup(func() { common.UsingPostgreSQL.Store(wasPostgreSQL) })
	dsn, attempts, sessions := startupFixture(t, func(attempt int32) string {
		switch attempt {
		case 1:
			return "reset"
		case 2:
			return "57P03" // cannot_connect_now (server starting)
		default:
			return ""
		}
	})
	db, err := openPostgreSQL(dsn)
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	require.EqualValues(t, 3, attempts.Load())
	require.EqualValues(t, 1, sessions.Load(), "one successful pool connection remains")
	require.NoError(t, pool.Close())
	require.Eventually(t, func() bool { return sessions.Load() == 0 }, time.Second, time.Millisecond)
}

// TestPostgreSQLStartupDoesNotRetryAuthenticationFailure checks that bad
// credentials are terminal. It accepts a test and does not return a value.
func TestPostgreSQLStartupDoesNotRetryAuthenticationFailure(t *testing.T) {
	wasPostgreSQL := common.UsingPostgreSQL.Load()
	t.Cleanup(func() { common.UsingPostgreSQL.Store(wasPostgreSQL) })
	dsn, attempts, sessions := startupFixture(t, func(int32) string { return "28P01" })
	db, err := openPostgreSQL(dsn)
	require.Error(t, err)
	require.Nil(t, db, "do not expose a failed pool")
	require.EqualValues(t, 1, attempts.Load())
	require.Eventually(t, func() bool { return sessions.Load() == 0 }, time.Second, time.Millisecond)
}

// TestPostgreSQLStartupBoundsAttempts checks backoff and the retry cap with a
// simulated clock. It accepts a test and does not return a value.
func TestPostgreSQLStartupBoundsAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		start := time.Now()
		transient := &pgconn.PgError{Code: "57P03", Message: "server starting"}
		err := waitForPostgreSQLStartup(t.Context(), func(_ context.Context) error {
			attempts++
			return transient
		})
		require.ErrorIs(t, err, transient)
		require.Equal(t, postgresStartupAttempts, attempts)
		require.GreaterOrEqual(t, time.Since(start), 7750*time.Millisecond)
		require.Less(t, time.Since(start), 15500*time.Millisecond)
	})
}

// TestPostgreSQLStartupHonorsCallerDeadline checks that an in-flight ping stops
// immediately when its parent expires. It accepts a test and does not return a value.
func TestPostgreSQLStartupHonorsCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
		defer cancel()
		attempts := 0
		start := time.Now()
		err := waitForPostgreSQLStartup(ctx, func(attemptCtx context.Context) error {
			attempts++
			<-attemptCtx.Done()
			return attemptCtx.Err()
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 1, attempts)
		require.Equal(t, 25*time.Millisecond, time.Since(start))
	})
}

// TestPostgreSQLStartupClosesFailedPool checks cleanup at the adapter boundary.
// It accepts a test and does not return a value.
func TestPostgreSQLStartupClosesFailedPool(t *testing.T) {
	pool, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
	require.NoError(t, err)
	rejection := &pgconn.PgError{Code: "28P01", Message: "authentication failed"}
	mock.ExpectPing().WillReturnError(rejection)
	mock.ExpectClose()
	require.ErrorIs(t, verifyPostgreSQLStartup(t.Context(), pool), rejection)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestPostgreSQLStartupTreatsInvalidSocketAsTerminal uses the error from a
// real Linux Unix-socket dial and a virtual startup clock to verify no retry.
func TestPostgreSQLStartupTreatsInvalidSocketAsTerminal(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux Unix-socket path capacity")
	}
	dialer := net.Dialer{}
	conn, probe := dialer.DialContext(t.Context(), "unix", "/"+strings.Repeat("x", 256)+"/.s.PGSQL.5432")
	if conn != nil {
		t.Cleanup(func() { require.NoError(t, conn.Close()) })
	}
	require.ErrorIs(t, probe, syscall.EINVAL)
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		start := time.Now()
		err := waitForPostgreSQLStartup(t.Context(), func(context.Context) error {
			attempts++
			return probe
		})
		require.ErrorIs(t, err, syscall.EINVAL)
		require.Equal(t, 1, attempts)
		require.Zero(t, time.Since(start))
	})
}

// TestPostgreSQLStartupRetriesTemporaryDialErrors preserves startup recovery
// for refused/reset connections and transient DNS without needing a server.
func TestPostgreSQLStartupRetriesTemporaryDialErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"refused", &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}},
		{"reset", &net.OpError{Op: "read", Err: os.NewSyscallError("read", syscall.ECONNRESET)}},
		{"temporary DNS", &net.OpError{Op: "dial", Err: &net.DNSError{IsTemporary: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				attempts := 0
				err := waitForPostgreSQLStartup(t.Context(), func(context.Context) error {
					attempts++
					if attempts == 1 {
						return tc.err
					}
					return nil
				})
				require.NoError(t, err)
				require.Equal(t, 2, attempts)
			})
		})
	}
}

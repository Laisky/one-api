package model

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/Laisky/zap/zapcore"
	"github.com/Laisky/zap/zaptest/observer"
	miniredis "github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	gmw "github.com/Laisky/one-api/internal/requestctx"
)

const (
	debitUser    = 1001
	debitToken   = 1002
	debitChannel = 1003
	debitBalance = int64(1000000)
)

// forEachQuotaDebitStore runs one test on SQLite, MySQL and PostgreSQL. A backend
// without a configured DSN is skipped.
func forEachQuotaDebitStore(t *testing.T, run func(t *testing.T, backend string)) {
	t.Helper()
	for _, backend := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			quotaDebitStore(t, backend)
			run(t, backend)
		})
	}
}

// quotaDebitStore opens separate, disposable primary and log databases on backend
// with one user, token and channel, and gives the test an empty outbox.
func quotaDebitStore(t *testing.T, backend string) {
	t.Helper()
	if backend == "sqlite" {
		quotaDebitSQLiteStore(t)
	} else {
		asyncBillingLiveStore(t, backend)
	}
	require.NoError(t, DB.AutoMigrate(&QuotaDebit{}))
	resetQuotaDebitState(t)
}

// quotaDebitSQLiteStore is the SQLite part of quotaDebitStore.
func quotaDebitSQLiteStore(t *testing.T) {
	t.Helper()
	open := func(name string) *gorm.DB {
		db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), name)+"?_busy_timeout=5000&_journal_mode=WAL"),
			&gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
		require.NoError(t, err)
		pool, err := db.DB()
		require.NoError(t, err)
		pool.SetMaxOpenConns(1)
		t.Cleanup(func() { require.NoError(t, pool.Close()) })
		return db
	}
	oldDB, oldLogDB, oldRedis, oldLogging := DB, LOG_DB, common.IsRedisEnabled(), config.IsLogConsumeEnabled()
	oldSQLite, oldMySQL, oldPostgres := common.UsingSQLite.Load(), common.UsingMySQL.Load(), common.UsingPostgreSQL.Load()
	DB, LOG_DB = open("primary.db"), open("log.db")
	common.SetRedisEnabled(false)
	config.SetLogConsumeEnabled(true)
	common.UsingSQLite.Store(true)
	common.UsingMySQL.Store(false)
	common.UsingPostgreSQL.Store(false)
	t.Cleanup(func() {
		DB, LOG_DB = oldDB, oldLogDB
		common.SetRedisEnabled(oldRedis)
		config.SetLogConsumeEnabled(oldLogging)
		common.UsingSQLite.Store(oldSQLite)
		common.UsingMySQL.Store(oldMySQL)
		common.UsingPostgreSQL.Store(oldPostgres)
	})
	require.NoError(t, DB.AutoMigrate(&User{}, &Token{}, &Channel{}, &ChannelGroup{}, &UserRequestCost{}))
	require.NoError(t, LOG_DB.AutoMigrate(&Log{}, &AsyncTaskLogReceipt{}))
	require.NoError(t, DB.Create(&User{Id: debitUser, Username: "billing-live", Status: UserStatusEnabled, Quota: debitBalance}).Error)
	require.NoError(t, DB.Create(&Token{Id: debitToken, UserId: debitUser, Key: uuid.NewString(),
		Status: TokenStatusEnabled, RemainQuota: debitBalance, ExpiredTime: -1}).Error)
	require.NoError(t, DB.Create(&Channel{Id: debitChannel, Name: "debit-channel", Status: ChannelStatusEnabled}).Error)
}

// resetQuotaDebitState gives the test its own outbox and an unknown table state.
func resetQuotaDebitState(t *testing.T) {
	t.Helper()
	oldOutbox, oldTable := settlementOutbox, quotaDebitTable.Load()
	settlementOutbox = &quotaDebitOutbox{wake: make(chan struct{}, 1)}
	quotaDebitTable.Store(nil)
	t.Cleanup(func() {
		settlementOutbox = oldOutbox
		quotaDebitTable.Store(oldTable)
	})
}

// observedDebitContext returns a context whose logger records every entry.
func observedDebitContext(t *testing.T) (context.Context, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zapcore.DebugLevel)
	lg, err := glog.NewWithName("quota-debit-test", glog.LevelDebug, zap.WrapCore(func(zapcore.Core) zapcore.Core { return core }))
	require.NoError(t, err)
	return gmw.SetLogger(context.Background(), lg), logs
}

// criticalDebitLines returns the messages of the recorded CRITICAL lines.
func criticalDebitLines(logs *observer.ObservedLogs) []string {
	var lines []string
	for _, entry := range logs.All() {
		if strings.HasPrefix(entry.Message, "CRITICAL") {
			lines = append(lines, entry.Message)
		}
	}
	return lines
}

// testQuotaDebit returns a settlement of the fixture account with a request ID.
func testQuotaDebit(amount, total int64) (QuotaDebit, *Log) {
	requestID := "debit-" + uuid.NewString()[:8]
	return QuotaDebit{UserID: debitUser, TokenID: debitToken, ChannelID: debitChannel, Amount: amount,
			TotalQuota: total, RequestID: requestID, CountUsage: true},
		&Log{UserId: debitUser, ChannelId: debitChannel, ModelName: "debit-model", TokenName: "debit-token",
			Content: "debit content", RequestId: requestID, Quota: int(total)}
}

// savePendingQuotaDebit stores a settlement as a finished request would leave it
// after an outage. It returns the stored row.
func savePendingQuotaDebit(t *testing.T, debit QuotaDebit, entry *Log, tools *ToolUsageSummary) QuotaDebit {
	t.Helper()
	payload, err := encodeQuotaDebitPayload(entry, tools)
	require.NoError(t, err)
	debit.ID, debit.Payload = uuid.NewString(), payload
	status, err := saveQuotaDebit(context.Background(), debit)
	require.NoError(t, err)
	require.Equal(t, QuotaDebitPending, status)
	return readQuotaDebit(t, debit.ID)
}

// readQuotaDebit returns the stored row with the given id.
func readQuotaDebit(t *testing.T, id string) QuotaDebit {
	t.Helper()
	var row QuotaDebit
	require.NoError(t, DB.Where("id = ?", id).Take(&row).Error)
	return row
}

// requireDebitBalances checks how much the fixture user and token have paid.
func requireDebitBalances(t *testing.T, paid int64) {
	t.Helper()
	var user User
	var token Token
	require.NoError(t, DB.First(&user, debitUser).Error)
	require.NoError(t, DB.First(&token, debitToken).Error)
	require.Equal(t, debitBalance-paid, user.Quota)
	require.Equal(t, debitBalance-paid, token.RemainQuota)
	require.Equal(t, paid, token.UsedQuota)
}

// failQuotaDebitWrites makes every statement of kind ("create" or "update") on table
// fail until the returned function is called.
func failQuotaDebitWrites(t *testing.T, kind, table string) func() {
	t.Helper()
	db, hook, enabled := DB, "quota_debit:fail_"+kind+"_"+table, true
	fail := func(tx *gorm.DB) {
		if enabled && tx.Statement.Table == table {
			_ = tx.AddError(errors.New("injected statement failure"))
		}
	}
	remove := func() error { return db.Callback().Update().Remove(hook) }
	if kind == "create" {
		require.NoError(t, db.Callback().Create().Before("gorm:create").Register(hook, fail))
		remove = func() error { return db.Callback().Create().Remove(hook) }
	} else {
		require.NoError(t, db.Callback().Update().Before("gorm:update").Register(hook, fail))
	}
	t.Cleanup(func() { require.NoError(t, remove()) })
	return func() { enabled = false }
}

// TestSettleQuotaWithRecoveryMarksDirectCharge proves that a direct charge leaves
// exactly one marker, that zero needs none, and that a confirmed marker is deleted.
func TestSettleQuotaWithRecoveryMarksDirectCharge(t *testing.T) {
	forEachQuotaDebitStore(t, func(t *testing.T, _ string) {
		ctx := context.Background()
		for _, amount := range []int64{700, -200, 0} {
			debit, entry := testQuotaDebit(amount, 900)
			deferred, err := SettleQuotaWithRecovery(ctx, debit, entry, nil)
			require.NoError(t, err)
			require.False(t, deferred)
		}
		requireDebitBalances(t, 500)
		var markers []QuotaDebit
		require.NoError(t, DB.Order("id").Find(&markers).Error)
		require.Len(t, markers, 2, "a zero difference needs no marker")
		require.Equal(t, QuotaDebitApplied, markers[0].Status)
		require.EqualValues(t, 700, markers[0].Amount, "the IDs are ordered by time")
		require.NoError(t, RecoverQuotaDebits(ctx))
		requireDebitBalances(t, 500)
		require.NoError(t, FlushQuotaDebitOutbox(ctx))
		var left int64
		require.NoError(t, DB.Model(&QuotaDebit{}).Count(&left).Error)
		require.Zero(t, left)
	})
}

// TestSettleQuotaWithRecoveryPermanentErrors proves that a settlement which can
// never be made is reported at once and is neither saved, queued nor half applied.
func TestSettleQuotaWithRecoveryPermanentErrors(t *testing.T) {
	forEachQuotaDebitStore(t, func(t *testing.T, _ string) {
		require.NoError(t, DB.Create(&User{Id: 2001, Username: "debit-rich", AccessToken: "rich", AffCode: "rich", Quota: math.MaxInt64 - 5}).Error)
		require.NoError(t, DB.Create(&Token{Id: 2002, UserId: 2001, Key: "rich", RemainQuota: 10}).Error)
		require.NoError(t, DB.Create(&Token{Id: 2003, UserId: 2999, Key: "orphan", RemainQuota: 10}).Error)
		for name, change := range map[string]func(*QuotaDebit){
			"missing token":    func(d *QuotaDebit) { d.TokenID = 777777 },
			"foreign token":    func(d *QuotaDebit) { d.UserID = 2001 },
			"missing user":     func(d *QuotaDebit) { d.UserID, d.TokenID = 2999, 2003 },
			"balance overflow": func(d *QuotaDebit) { d.UserID, d.TokenID, d.Amount = 2001, 2002, -100 },
			"invalid amount":   func(d *QuotaDebit) { d.Amount = math.MinInt64 },
			"invalid token":    func(d *QuotaDebit) { d.TokenID = 0 },
		} {
			debit, entry := testQuotaDebit(100, 100)
			change(&debit)
			start := time.Now()
			deferred, err := SettleQuotaWithRecovery(context.Background(), debit, entry, nil)
			require.Error(t, err, name)
			require.False(t, deferred, name)
			require.Less(t, time.Since(start), 500*time.Millisecond, "%s must not be retried", name)
		}
		var rows int64
		require.NoError(t, DB.Model(&QuotaDebit{}).Count(&rows).Error)
		require.Zero(t, rows, "a rolled back charge leaves no marker")
		require.Empty(t, settlementOutbox.queue)
		require.Empty(t, settlementOutbox.confirmed)
		requireDebitBalances(t, 0)
	})
}

// TestSettleQuotaWithRecoveryWithoutTable proves the rolling upgrade: before the
// table exists a settlement works as it always did and a failure is reported, not
// silently queued; once the table appears it is used without a restart.
func TestSettleQuotaWithRecoveryWithoutTable(t *testing.T) {
	forEachQuotaDebitStore(t, func(t *testing.T, _ string) {
		require.NoError(t, DB.Migrator().DropTable(&QuotaDebit{}))
		ctx, logs := observedDebitContext(t)
		capture := installCompactStatementCapture(t, DB)
		for range 3 {
			debit, entry := testQuotaDebit(100, 100)
			deferred, err := SettleQuotaWithRecovery(ctx, debit, entry, nil)
			require.NoError(t, err)
			require.False(t, deferred)
		}
		requireDebitBalances(t, 300)
		probes := 0
		for _, statement := range capture.drain() {
			if statement.sql == "SELECT 1" {
				probes++
			}
		}
		require.Equal(t, 1, probes, "a missing table must not be looked for on every request")
		require.Len(t, logs.FilterMessageSnippet("quota_debits table is missing").All(), 1)
		require.NoError(t, RecoverQuotaDebits(ctx), "the worker has nothing to do before the migration")

		restore := failQuotaDebitWrites(t, "update", "users")
		debit, entry := testQuotaDebit(100, 100)
		deferred, err := SettleQuotaWithRecovery(ctx, debit, entry, nil)
		require.ErrorContains(t, err, "injected statement failure")
		require.False(t, deferred)
		require.Empty(t, settlementOutbox.queue)
		restore()
		requireDebitBalances(t, 300)

		require.NoError(t, DB.AutoMigrate(&QuotaDebit{}))
		known := *quotaDebitTable.Load()
		require.False(t, known.ready)
		known.checkedAt = known.checkedAt.Add(-2 * quotaDebitTableRecheck)
		quotaDebitTable.Store(&known)
		_, err = SettleQuotaWithRecovery(ctx, debit, entry, nil)
		require.NoError(t, err)
		requireDebitBalances(t, 400)
		var markers int64
		require.NoError(t, DB.Model(&QuotaDebit{}).Count(&markers).Error)
		require.EqualValues(t, 1, markers)
	})
}

// TestSettleQuotaWithRecoveryRefusedMarker proves that a table which exists but does
// not accept the marker cannot stop the charge, and that the charge stays single.
func TestSettleQuotaWithRecoveryRefusedMarker(t *testing.T) {
	forEachQuotaDebitStore(t, func(t *testing.T, _ string) {
		failQuotaDebitWrites(t, "create", "quota_debits")
		debit, entry := testQuotaDebit(100, 100)
		deferred, err := SettleQuotaWithRecovery(context.Background(), debit, entry, nil)
		require.NoError(t, err)
		require.False(t, deferred)
		requireDebitBalances(t, 100)
		require.Empty(t, settlementOutbox.queue)
	})
}

// TestQuotaDebitPayloadKeepsEveryLogField fills every stored log column and proves
// that it survives the payload, so that a new column cannot be lost silently.
func TestQuotaDebitPayloadKeepsEveryLogField(t *testing.T) {
	var entry Log
	value := reflect.ValueOf(&entry).Elem()
	for i := range value.NumField() {
		field, name := value.Field(i), value.Type().Field(i).Name
		switch field.Interface().(type) {
		case string:
			field.SetString("text of " + name)
		case *string:
			text := "pointer of " + name
			field.Set(reflect.ValueOf(&text))
		case int, int64:
			field.SetInt(int64(100 + i))
		case bool:
			field.SetBool(true)
		case LogMetadata:
			field.Set(reflect.ValueOf(LogMetadata{"number": json.Number("9007199254740993"), "text": "value"}))
		default:
			require.Failf(t, "unknown field type", "teach this test and the payload about %s", name)
		}
	}
	tools := &ToolUsageSummary{TotalCost: 5, Counts: map[string]int{"a": 2}, CostByTool: map[string]int64{"a": 5}}
	payload, err := encodeQuotaDebitPayload(&entry, tools)
	require.NoError(t, err)
	debit := &QuotaDebit{ID: uuid.NewString(), UserID: 41, ChannelID: 42, TotalQuota: 43, RequestID: "ignored", Payload: payload}
	decoded, err := decodeQuotaDebitPayload(debit)
	require.NoError(t, err)
	want := entry
	want.Id, want.UUID, want.UserId, want.ChannelId, want.Quota, want.Type = 0, debit.ID, 41, 42, 43, LogTypeConsume
	want.CreatedAt = decoded.Log.CreatedAt
	require.InDelta(t, time.Now().Unix(), decoded.Log.CreatedAt, 5, "the log keeps the time of the settlement")
	require.Equal(t, want, *decoded.Log)
	require.Equal(t, tools, decoded.Tools)
}

// TestQuotaDebitPayloadIsBounded proves that an oversized or damaged payload keeps
// the billing facts and still fits a MySQL TEXT column.
func TestQuotaDebitPayloadIsBounded(t *testing.T) {
	_, entry := testQuotaDebit(1, 900)
	entry.Content = "\x00broken \xff" + strings.Repeat("content \"quoted\" ", 20000)
	entry.PromptTokens = 17
	payload, err := encodeQuotaDebitPayload(entry, nil)
	require.NoError(t, err)
	require.LessOrEqual(t, len(payload), quotaDebitPayloadLimit)
	debit := &QuotaDebit{ID: uuid.NewString(), UserID: debitUser, ChannelID: debitChannel, TotalQuota: 900, Payload: payload}
	decoded, err := decodeQuotaDebitPayload(debit)
	require.NoError(t, err)
	require.Equal(t, 17, decoded.Log.PromptTokens)
	require.True(t, strings.HasPrefix(decoded.Log.Content, "broken content"))

	entry.Metadata = LogMetadata{"large": strings.Repeat("m", 100000)}
	payload, err = encodeQuotaDebitPayload(entry, nil)
	require.NoError(t, err)
	require.LessOrEqual(t, len(payload), quotaDebitPayloadLimit)

	for _, damaged := range []string{"", "{", "{}"} {
		debit.Payload = damaged
		decoded, err = decodeQuotaDebitPayload(debit)
		require.Error(t, err)
		require.Equal(t, 900, decoded.Log.Quota)
		require.Equal(t, debitUser, decoded.Log.UserId)
		require.NotEmpty(t, decoded.Log.Content)
	}
	_, err = encodeQuotaDebitPayload(nil, nil)
	require.Error(t, err)
}

// TestQuotaDebitToolRowsMatchRecordToolLogs proves that recovery writes the same
// tool rows as the direct path.
func TestQuotaDebitToolRowsMatchRecordToolLogs(t *testing.T) {
	quotaDebitStore(t, "sqlite")
	owner := "owner-uuid"
	base := &Log{UserId: debitUser, UserUUID: &owner, Username: "billing-live", ChannelId: debitChannel, TokenName: "name",
		ModelName: "model", OriginModelName: "alias", RequestId: "tools", TraceId: "trace", ElapsedTime: 12, CreatedAt: 99}
	for _, summary := range []*ToolUsageSummary{
		{Counts: map[string]int{"search": 3, "free": 1, " ": 4}, CostByTool: map[string]int64{"search": 11, "cost-only": 7}},
		{CostByTool: map[string]int64{"one": 5}},
		{}, nil,
	} {
		require.NoError(t, LOG_DB.Where("1 = 1").Delete(&Log{}).Error)
		RecordToolLogs(context.Background(), base, summary)
		var direct []*Log
		require.NoError(t, LOG_DB.Find(&direct).Error)
		describe := func(rows []*Log) []string {
			lines := []string{}
			for _, row := range rows {
				lines = append(lines, fmt.Sprintf("%d %s %s %d %s %s %s %s %d %s %s %s %d %t", row.UserId, *row.UserUUID,
					row.Username, row.Type, row.Content, row.TokenName, row.ModelName, row.OriginModelName, row.Quota,
					row.RequestId, row.TraceId, fmt.Sprint(row.ChannelId), row.ElapsedTime, row.IsStream))
			}
			return lines
		}
		require.ElementsMatch(t, describe(direct), describe(quotaDebitToolRows(base, summary)))
	}
}

// TestSettleQuotaWithRecoveryIgnoresCancelledCaller proves that neither the retries,
// nor the save, nor the bookkeeping depend on a context that has ended.
func TestSettleQuotaWithRecoveryIgnoresCancelledCaller(t *testing.T) {
	forEachQuotaDebitStore(t, func(t *testing.T, _ string) {
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		debit, entry := testQuotaDebit(100, 100)
		deferred, err := SettleQuotaWithRecovery(cancelled, debit, entry, nil)
		require.NoError(t, err)
		require.False(t, deferred)
		requireDebitBalances(t, 100)

		failQuotaDebitWrites(t, "update", "users")
		deferred, err = SettleQuotaWithRecovery(cancelled, debit, entry, nil)
		require.NoError(t, err)
		require.True(t, deferred)
		require.Empty(t, settlementOutbox.queue, "the settlement must be saved, not queued")
		var saved QuotaDebit
		require.NoError(t, DB.Where("status = ?", QuotaDebitPending).Take(&saved).Error)
		require.NoError(t, deferQuotaDebit(cancelled, &saved, errors.New("pass ended")))
		require.EqualValues(t, 1, readQuotaDebit(t, saved.ID).Attempts)

		usable, done := QuotaBookkeepingContext(cancelled)
		defer done()
		require.NoError(t, usable.Err())
		_, bounded := usable.Deadline()
		require.True(t, bounded)
		same, _ := QuotaBookkeepingContext(context.Background())
		require.Equal(t, context.Background(), same)
	})
}

// TestSaveQuotaDebitWaitsForInFlightCharge proves the claim that makes a save safe
// after an unanswered COMMIT: while the transaction of the charge is still open, the
// save of the same ID waits for it and then reports the charge instead of adding a
// second one.
func TestSaveQuotaDebitWaitsForInFlightCharge(t *testing.T) {
	forEachQuotaDebitStore(t, func(t *testing.T, backend string) {
		if backend == "sqlite" {
			t.Skip("SQLite has one writer, so there is no overlapping transaction")
		}
		debit, _ := testQuotaDebit(100, 100)
		debit.ID = uuid.NewString()
		type outcome struct {
			status string
			err    error
		}
		saved := make(chan outcome, 1)
		require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
			marker := debit
			marker.Status = QuotaDebitApplied
			require.NoError(t, tx.Create(&marker).Error)
			go func() {
				status, err := saveQuotaDebit(context.Background(), debit)
				saved <- outcome{status, err}
			}()
			select {
			case early := <-saved:
				require.Failf(t, "the save overtook an open charge", "%+v", early)
			case <-time.After(300 * time.Millisecond):
			}
			return nil
		}))
		result := <-saved
		require.NoError(t, result.err)
		require.Equal(t, QuotaDebitApplied, result.status)
	})
}

// TestSettleQuotaWithRecoveryClearsTokenCache proves that the cached token balance is
// dropped after a charge, also when only a later look at the marker revealed it.
func TestSettleQuotaWithRecoveryClearsTokenCache(t *testing.T) {
	quotaDebitStore(t, "sqlite")
	server := miniredis.RunT(t)
	oldClient, client := common.RDB, redis.NewClient(&redis.Options{Addr: server.Addr()})
	common.RDB = client
	common.SetRedisEnabled(true)
	t.Cleanup(func() {
		require.NoError(t, client.Close())
		common.RDB = oldClient
	})
	var token Token
	require.NoError(t, DB.First(&token, debitToken).Error)
	pool, err := DB.DB()
	require.NoError(t, err)
	for _, lose := range []bool{false, true} {
		var acknowledged atomic.Bool
		acknowledged.Store(!lose)
		original := DB.Statement.ConnPool
		DB.Statement.ConnPool = &refundLostAckPool{DB: pool, lost: &acknowledged}
		require.NoError(t, server.Set("token:"+token.Key, "stale"))
		debit, entry := testQuotaDebit(100, 100)
		_, err := SettleQuotaWithRecovery(context.Background(), debit, entry, nil)
		DB.Statement.ConnPool = original
		require.NoError(t, err)
		require.True(t, acknowledged.Load())
		require.False(t, server.Exists("token:"+token.Key), "lost acknowledgement: %t", lose)
	}
	requireDebitBalances(t, 200)
}

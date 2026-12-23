package controller_test

import (
	"context"
	"database/sql"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing"
)

const (
	settlementUser    = 96001
	settlementToken   = 96002
	settlementChannel = 96003
	// settlementBalance is the owner's balance before the reservation.
	settlementBalance = int64(100000)
	// settlementHold is the reservation taken before the provider was called.
	settlementHold = int64(1000)
)

// settlementFaults switches database failures on and off for one connection pool.
type settlementFaults struct {
	// down makes every statement and every new transaction fail.
	down atomic.Bool
	// loseAck is how many of the next COMMITs take effect but report an error.
	loseAck atomic.Int32
	// failCommit is how many of the next COMMITs roll back and report an error.
	failCommit atomic.Int32
	// dieAfterAck takes the database down together with a lost acknowledgement.
	dieAfterAck atomic.Bool
}

// errSettlementDatabaseDown is what every call returns while the database is down.
var errSettlementDatabaseDown = errors.New("injected outage: connection refused")

// take consumes one unit of a fault counter and reports whether one was left.
func (f *settlementFaults) take(counter *atomic.Int32) bool {
	for {
		left := counter.Load()
		if left <= 0 {
			return false
		}
		if counter.CompareAndSwap(left, left-1) {
			return true
		}
	}
}

// settlementFaultPool delegates to a real pool and injects the failures of faults.
type settlementFaultPool struct {
	*sql.DB
	faults *settlementFaults
}

// GetDBConn returns the real pool for GORM's lifecycle operations.
func (p *settlementFaultPool) GetDBConn() (*sql.DB, error) { return p.DB, nil }

// ExecContext runs a statement unless the database is down. Parameters and
// results are those of database/sql.
func (p *settlementFaultPool) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if p.faults.down.Load() {
		return nil, errSettlementDatabaseDown
	}
	return p.DB.ExecContext(ctx, query, args...)
}

// QueryContext runs a query unless the database is down. Parameters and results
// are those of database/sql.
func (p *settlementFaultPool) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if p.faults.down.Load() {
		return nil, errSettlementDatabaseDown
	}
	return p.DB.QueryContext(ctx, query, args...)
}

// QueryRowContext runs a single-row query; while the database is down the row
// reports an error. Parameters and results are those of database/sql.
func (p *settlementFaultPool) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if p.faults.down.Load() {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		return p.DB.QueryRowContext(cancelled, query, args...)
	}
	return p.DB.QueryRowContext(ctx, query, args...)
}

// BeginTx opens a real transaction whose COMMIT may be made to fail. Parameters
// are those of database/sql; it returns the wrapped transaction.
func (p *settlementFaultPool) BeginTx(ctx context.Context, options *sql.TxOptions) (gorm.ConnPool, error) {
	if p.faults.down.Load() {
		return nil, errSettlementDatabaseDown
	}
	tx, err := p.DB.BeginTx(ctx, options)
	if err != nil {
		return nil, errors.Wrap(err, "begin settlement fixture transaction")
	}
	return &settlementFaultTx{Tx: tx, faults: p.faults}, nil
}

// settlementFaultTx is a real transaction with an unreliable COMMIT.
type settlementFaultTx struct {
	*sql.Tx
	faults *settlementFaults
}

// Commit commits, or rolls back when failCommit is armed, and reports an error
// for either armed fault. It returns nil for an undisturbed commit.
func (t *settlementFaultTx) Commit() error {
	if t.faults.take(&t.faults.failCommit) {
		if err := t.Tx.Rollback(); err != nil {
			return errors.Wrap(err, "roll back settlement fixture")
		}
		return errors.New("injected commit failure: the transaction was rolled back")
	}
	if err := t.Tx.Commit(); err != nil {
		return errors.Wrap(err, "commit settlement fixture")
	}
	if t.faults.take(&t.faults.loseAck) {
		if t.faults.dieAfterAck.Load() {
			t.faults.down.Store(true)
		}
		return errors.New("injected lost acknowledgement: the transaction was committed")
	}
	return nil
}

// installSettlementFaults puts a fault switch in front of db and restores the
// real pool at the end of the test. It returns the switch.
func installSettlementFaults(t *testing.T, db *gorm.DB) *settlementFaults {
	t.Helper()
	pool, err := db.DB()
	require.NoError(t, err)
	faults := &settlementFaults{}
	original := db.Statement.ConnPool
	db.Statement.ConnPool = &settlementFaultPool{DB: pool, faults: faults}
	t.Cleanup(func() { db.Statement.ConnPool = original })
	return faults
}

// settlementFixture is one reserved request on disposable primary and log stores.
type settlementFixture struct {
	primary, logs *settlementFaults
	requestID     string
	provisional   int
	tools         *model.ToolUsageSummary
}

// newSettlementFixture creates a user, a finite token and a channel on backend,
// takes the reservation and, when provisional is true, writes the provisional
// consume log of the reservation. It returns the fixture.
func newSettlementFixture(t *testing.T, backend string, provisional bool) *settlementFixture {
	t.Helper()
	billingTransportAuditDrain(t)
	db, logDB := billingTransportAuditStores(t, backend)
	require.NoError(t, db.AutoMigrate(append([]any{&model.User{}, &model.Token{}, &model.Channel{},
		&model.ChannelGroup{}, &model.UserRequestCost{}, &model.QuotaRefund{}}, settlementRecoveryModels()...)...))
	require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.AsyncTaskLogReceipt{}))
	oldDB, oldLogDB := model.DB, model.LOG_DB
	oldSQLite, oldMySQL, oldPostgres := common.UsingSQLite.Load(), common.UsingMySQL.Load(), common.UsingPostgreSQL.Load()
	oldRedis, oldConsume, oldBatch := common.IsRedisEnabled(), config.IsLogConsumeEnabled(), config.BatchUpdateEnabled
	model.DB, model.LOG_DB = db, logDB
	common.UsingSQLite.Store(backend == "sqlite")
	common.UsingMySQL.Store(backend == "mysql")
	common.UsingPostgreSQL.Store(backend == "postgres")
	common.SetRedisEnabled(false)
	config.SetLogConsumeEnabled(true)
	config.BatchUpdateEnabled = false
	t.Cleanup(func() {
		billingTransportAuditDrain(t)
		model.DB, model.LOG_DB = oldDB, oldLogDB
		common.UsingSQLite.Store(oldSQLite)
		common.UsingMySQL.Store(oldMySQL)
		common.UsingPostgreSQL.Store(oldPostgres)
		common.SetRedisEnabled(oldRedis)
		config.SetLogConsumeEnabled(oldConsume)
		config.BatchUpdateEnabled = oldBatch
	})
	require.NoError(t, db.Create(&model.User{Id: settlementUser, Username: "settlement-owner",
		Quota: settlementBalance, Status: model.UserStatusEnabled, Group: "default"}).Error)
	require.NoError(t, db.Create(&model.Token{Id: settlementToken, UserId: settlementUser, Name: "settlement-token",
		Key: "synthetic-settlement-token", RemainQuota: settlementBalance, Status: model.TokenStatusEnabled}).Error)
	require.NoError(t, db.Create(&model.Channel{Id: settlementChannel, Name: "settlement-channel",
		Status: model.ChannelStatusEnabled}).Error)
	ctx := context.Background()
	require.NoError(t, model.PreConsumeTokenQuota(ctx, settlementToken, settlementHold))
	f := &settlementFixture{requestID: "st" + uuid.NewString()[:8]}
	if provisional {
		f.provisional = model.RecordProvisionalConsumeLog(ctx, &model.Log{UserId: settlementUser, ChannelId: settlementChannel,
			ModelName: "settlement-model", TokenName: "settlement-token", RequestId: f.requestID}, settlementHold)
		require.Positive(t, f.provisional)
	}
	require.NoError(t, model.UpdateUserRequestCostQuotaByRequestID(settlementUser, f.requestID, settlementHold))
	f.primary, f.logs = installSettlementFaults(t, db), installSettlementFaults(t, logDB)
	return f
}

// withTools adds two paid tool calls to the settled request and returns f.
func (f *settlementFixture) withTools() *settlementFixture {
	f.tools = &model.ToolUsageSummary{TotalCost: 31, Counts: map[string]int{"web_search": 2},
		CostByTool: map[string]int64{"web_search": 31}}
	return f
}

// settle bills the finished request the way the relay does: the detailed
// settlement first, then the request cost. Parameter total is the real charge.
// A request-cost write that fails during an outage is what production logs and
// ignores, so the fixture ignores it too. It returns how long settlement took.
func (f *settlementFixture) settle(ctx context.Context, total int64) time.Duration {
	start := time.Now()
	billing.PostConsumeQuotaDetailed(billing.QuotaConsumeDetail{
		Ctx: ctx, TokenId: settlementToken, QuotaDelta: total - settlementHold, TotalQuota: total,
		UserId: settlementUser, ChannelId: settlementChannel, PromptTokens: 11, CompletionTokens: 7,
		CachedPromptTokens: 3, ModelRatio: 1, GroupRatio: 1, CompletionRatio: 1, ModelName: "settlement-model",
		OriginModelName: "settlement-alias", TokenName: "settlement-token", StartTime: time.Now(),
		RequestId: f.requestID, ProvisionalLogId: f.provisional, ToolUsageSummary: f.tools,
		UserAPIFormat: "chat", UpstreamAPIFormat: "openai",
		Metadata: model.LogMetadata{"provider_request_id": "fixture-9007199254740993", "large": int64(9007199254740993)},
	})
	elapsed := time.Since(start)
	_ = model.UpdateUserRequestCostQuotaByRequestID(settlementUser, f.requestID, total)
	return elapsed
}

// requireHeld proves that only the reservation has been taken and that nothing
// claims the request is billed: no published consume log and no usage.
func (f *settlementFixture) requireHeld(t *testing.T) {
	t.Helper()
	f.requireBalances(t, settlementHold)
	var user model.User
	require.NoError(t, model.DB.First(&user, settlementUser).Error)
	require.Zero(t, user.UsedQuota)
	require.Zero(t, user.RequestCount)
	require.Empty(t, f.rows(t, model.LogTypeConsume), "a consume log must not be published before the money is taken")
}

// requireBalances proves what the owner and the token have paid so far.
func (f *settlementFixture) requireBalances(t *testing.T, paid int64) {
	t.Helper()
	var user model.User
	var token model.Token
	require.NoError(t, model.DB.First(&user, settlementUser).Error)
	require.NoError(t, model.DB.First(&token, settlementToken).Error)
	require.Equal(t, settlementBalance-paid, user.Quota, "user balance")
	require.Equal(t, settlementBalance-paid, token.RemainQuota, "token balance")
	require.Equal(t, paid, token.UsedQuota, "token usage")
}

// rows returns the log rows of the request that have the given type.
func (f *settlementFixture) rows(t *testing.T, logType int) []model.Log {
	t.Helper()
	var rows []model.Log
	require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", f.requestID, logType).Order("id").Find(&rows).Error)
	return rows
}

// requireSettled proves that the request was charged total exactly once and that
// every piece of bookkeeping is there exactly once.
func (f *settlementFixture) requireSettled(t *testing.T, total int64) {
	t.Helper()
	f.requireBalances(t, total)
	var user model.User
	var channel model.Channel
	require.NoError(t, model.DB.First(&user, settlementUser).Error)
	require.NoError(t, model.DB.First(&channel, settlementChannel).Error)
	require.Equal(t, total, user.UsedQuota, "user usage")
	require.Equal(t, 1, user.RequestCount, "request count")
	require.Equal(t, total, channel.UsedQuota, "channel usage")
	var cost model.UserRequestCost
	require.NoError(t, model.DB.Where("request_id = ?", f.requestID).Take(&cost).Error)
	require.Equal(t, total, cost.Quota, "request cost")
	require.Empty(t, f.rows(t, model.LogTypeProvisional), "the provisional row must be reconciled")
	logs := f.rows(t, model.LogTypeConsume)
	require.Len(t, logs, 1, "exactly one consume log per charge")
	require.EqualValues(t, total, logs[0].Quota)
	if f.provisional > 0 {
		require.Equal(t, f.provisional, logs[0].Id, "the provisional row is the consume log")
	}
	require.Equal(t, 11, logs[0].PromptTokens)
	require.Equal(t, 7, logs[0].CompletionTokens)
	require.Equal(t, 3, logs[0].CachedPromptTokens)
	require.Equal(t, "settlement-model", logs[0].ModelName)
	require.Equal(t, "settlement-owner", logs[0].Username)
	require.Contains(t, logs[0].Content, "model rate 1.00")
	require.Equal(t, "fixture-9007199254740993", logs[0].Metadata["provider_request_id"])
	require.Equal(t, "chat", logs[0].Metadata[model.LogMetadataKeyUserAPIFormat])
	require.NotContains(t, logs[0].Metadata, model.LogMetadataKeyProvisional)
	var raw string
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("id = ?", logs[0].Id).Select("metadata").Scan(&raw).Error)
	require.Contains(t, raw, `"large":9007199254740993`, "a large number must survive the recovery payload digit by digit")
	tools := f.rows(t, model.LogTypeTool)
	if f.tools == nil {
		require.Empty(t, tools)
		return
	}
	require.Len(t, tools, 2, "one row per tool call")
	require.Equal(t, 31, tools[0].Quota+tools[1].Quota)
	for _, row := range tools {
		require.Equal(t, "web_search", row.ModelName)
		require.Equal(t, "settlement-alias", row.OriginModelName)
		require.Equal(t, "settlement-owner", row.Username)
	}
}

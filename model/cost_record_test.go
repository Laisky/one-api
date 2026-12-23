package model

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common"
)

func setupCostTestDB(t *testing.T) *gorm.DB {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)

	err = db.AutoMigrate(&UserRequestCost{})
	require.NoError(t, err)

	return db
}

func TestUpdateUserRequestCostQuotaByRequestID_AllowsZeroQuotaRecords(t *testing.T) {
	testDB := setupCostTestDB(t)
	originalDB := DB
	DB = testDB
	defer func() { DB = originalDB }()

	originalUsingSQLite := common.UsingSQLite.Load()
	common.UsingSQLite.Store(true)
	defer func() { common.UsingSQLite.Store(originalUsingSQLite) }()

	userID := 42
	reqID := "test-request-0"

	require.NoError(t, UpdateUserRequestCostQuotaByRequestID(userID, reqID, 0))

	cost, err := GetCostByRequestId(reqID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), cost.Quota)
	assert.Equal(t, userID, cost.UserID)

	// Update to a non-zero quota then back to zero to ensure overrides are applied.
	require.NoError(t, UpdateUserRequestCostQuotaByRequestID(userID, reqID, 123))
	require.NoError(t, UpdateUserRequestCostQuotaByRequestID(userID, reqID, 0))

	cost, err = GetCostByRequestId(reqID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), cost.Quota)
	assert.Equal(t, userID, cost.UserID)
}

// TestCarryUserRequestCostKeepsEarlierAttempts verifies that the cost of a charged
// attempt survives the provisional, repeated and zero writes of the attempt after it.
func TestCarryUserRequestCostKeepsEarlierAttempts(t *testing.T) {
	originalDB, originalUsingSQLite := DB, common.UsingSQLite.Load()
	DB = setupCostTestDB(t)
	common.UsingSQLite.Store(true)
	t.Cleanup(func() {
		DB = originalDB
		common.UsingSQLite.Store(originalUsingSQLite)
	})
	requireCost := func(want int64) {
		t.Helper()
		cost, err := GetCostByRequestId("carried-request")
		require.NoError(t, err)
		require.Equal(t, want, cost.Quota)
	}

	require.NoError(t, CarryUserRequestCost(context.Background(), "carried-request"), "nothing is recorded yet")
	require.NoError(t, UpdateUserRequestCostQuotaByRequestID(7, "carried-request", 100))
	for range 2 { // a repeated call must not add the cost again
		require.NoError(t, CarryUserRequestCost(context.Background(), "carried-request"))
		requireCost(100)
	}
	for _, next := range []int64{40, 15, 15, 0} {
		require.NoError(t, UpdateUserRequestCostQuotaByRequestID(7, "carried-request", next))
		requireCost(100 + next)
	}
}

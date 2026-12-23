package model

import (
	"context"
	"math"

	"github.com/Laisky/errors/v2"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/identity"
)

// SettleConsumedTokenQuota durably applies the remaining charge for work already
// performed. Unlike admission, settlement can record debt when concurrent work
// exhausted a balance. Future admission still rejects insufficient funds. Both
// user and finite-token balances change in one transaction, never an in-memory
// batch; missing rows or arithmetic overflow return a wrapped error and roll back.
func SettleConsumedTokenQuota(ctx context.Context, tokenID int, userID int, quota int64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if tokenID <= 0 || userID <= 0 || quota == math.MinInt64 {
		return errors.New("invalid consumed quota settlement")
	}
	token, err := loadSettlementToken(ctx, tokenID, userID)
	if err != nil {
		return err
	}
	if quota == 0 {
		return nil
	}
	if err := runWithSQLiteBusyRetry(ctx, func() error {
		return errors.WithStack(DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return adjustSettledQuota(tx, token, quota)
		}))
	}); err != nil {
		return errors.Wrap(err, "commit consumed quota settlement")
	}
	clearTokenCache(ctx, token.Key)
	return nil
}

// permanentSettlementError marks a settlement failure that no retry can repair.
type permanentSettlementError struct{ error }

// Unwrap returns the marked error for errors.Is and errors.As.
func (e *permanentSettlementError) Unwrap() error { return e.error }

// permanentSettlement marks err as impossible to repair by a retry and returns it
// with an unchanged message.
func permanentSettlement(err error) error {
	return errors.WithStack(&permanentSettlementError{error: err})
}

// isPermanentSettlementError reports whether err, or an error it wraps, was marked
// by permanentSettlement.
func isPermanentSettlementError(err error) bool {
	var permanent *permanentSettlementError
	return errors.As(err, &permanent)
}

// loadSettlementToken reads the token that pays for finished work and checks that
// it belongs to userID. A missing token and a foreign token are permanent errors;
// a database failure is not.
func loadSettlementToken(ctx context.Context, tokenID int, userID int) (*Token, error) {
	token := Token{Id: tokenID}
	if err := DB.WithContext(ctx).First(&token, "id = ?", tokenID).Error; err != nil {
		wrapped := errors.Wrap(identity.Tag(
			errors.Wrapf(err, "failed to get token by id=%d", tokenID),
			identity.NewTokenRef(tokenID, "", "")), "load token for consumed quota settlement")
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, permanentSettlement(wrapped)
		}
		return nil, wrapped
	}
	if token.UserId != userID {
		return nil, permanentSettlement(errors.New("settlement token does not belong to the billed user"))
	}
	return &token, nil
}

// adjustSettledQuota applies a signed debit inside tx with representability
// guards. It permits debt, but never a partial write or integer wraparound. A
// missing row or an overflow is a permanent error; a failed statement is not.
func adjustSettledQuota(tx *gorm.DB, token *Token, quota int64) error {
	user := tx.Model(&User{}).Where("id = ?", token.UserId)
	if quota > 0 {
		user = user.Where("quota >= ?", int64(math.MinInt64)+quota)
	} else {
		user = user.Where("quota <= ?", int64(math.MaxInt64)+quota)
	}
	result := user.Update("quota", gorm.Expr("quota - ?", quota))
	if result.Error != nil {
		return errors.Wrap(result.Error, "settle user balance")
	}
	if result.RowsAffected != 1 {
		return permanentSettlement(errors.New("missing user or user balance overflow in settlement"))
	}
	if token.UnlimitedQuota {
		return nil
	}
	query := tx.Model(&Token{}).Where("id = ? AND user_id = ?", token.Id, token.UserId)
	if quota > 0 {
		query = query.Where("remain_quota >= ? AND used_quota <= ?", int64(math.MinInt64)+quota, int64(math.MaxInt64)-quota)
	} else {
		query = query.Where("remain_quota <= ? AND used_quota >= ?", int64(math.MaxInt64)+quota, int64(math.MinInt64)-quota)
	}
	result = query.Updates(map[string]any{"remain_quota": gorm.Expr("remain_quota - ?", quota),
		"used_quota": gorm.Expr("used_quota + ?", quota), "accessed_time": helper.GetTimestamp()})
	if result.Error != nil {
		return errors.Wrap(result.Error, "settle token balance")
	}
	if result.RowsAffected != 1 {
		return permanentSettlement(errors.New("missing token or token balance overflow in settlement"))
	}
	return nil
}

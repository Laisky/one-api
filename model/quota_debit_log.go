package model

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/logger"
)

const (
	// quotaDebitPayloadLimit keeps a payload inside a MySQL TEXT column.
	quotaDebitPayloadLimit = 60000
	// quotaDebitContentLimit is what remains of the log text of an oversized payload.
	quotaDebitContentLimit = 4000
	// quotaDebitLogRevision is the only revision of a recovered log delivery.
	quotaDebitLogRevision = 1
)

// quotaDebitPayload is what recovery needs to publish the logs of a settlement
// without the original request.
type quotaDebitPayload struct {
	// Log is the finished consume log, created at settlement time.
	Log *Log `json:"log"`
	// Tools describes the tool calls that get their own rows.
	Tools *ToolUsageSummary `json:"tools,omitempty"`
}

// encodeQuotaDebitPayload renders entry and tools for the database. Parameter entry
// must not be nil; it is not changed. A payload over quotaDebitPayloadLimit first
// loses most of its log text and then its metadata: the numbers always survive. It
// returns the text or a wrapped error.
func encodeQuotaDebitPayload(entry *Log, tools *ToolUsageSummary) (string, error) {
	if entry == nil {
		return "", errors.New("settlement has no consume log")
	}
	log := *entry
	log.CreatedAt = time.Now().UTC().Unix()
	log.Content = quotaDebitText(log.Content, len(log.Content))
	payload := quotaDebitPayload{Log: &log}
	if tools != nil && len(tools.Counts)+len(tools.CostByTool) > 0 {
		payload.Tools = &ToolUsageSummary{TotalCost: tools.TotalCost, Counts: tools.Counts, CostByTool: tools.CostByTool}
	}
	for step := 0; ; step++ {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return "", errors.Wrap(err, "encode settlement payload")
		}
		if len(encoded) <= quotaDebitPayloadLimit {
			return string(encoded), nil
		}
		switch step {
		case 0:
			log.Content = quotaDebitText(log.Content, quotaDebitContentLimit)
		case 1:
			log.Metadata = LogMetadata{"recovery_metadata_dropped": true}
		default:
			return "", errors.Errorf("settlement payload of %d bytes is too large", len(encoded))
		}
	}
}

// decodeQuotaDebitPayload reads the payload of debit. Large numbers in the metadata
// keep every digit. An unreadable payload must not hide a charge that was made, so
// it yields a consume log with the billing facts of the row itself; the returned
// error then says why and the returned payload is usable all the same.
func decodeQuotaDebitPayload(debit *QuotaDebit) (quotaDebitPayload, error) {
	var payload quotaDebitPayload
	decoder := json.NewDecoder(bytes.NewReader([]byte(debit.Payload)))
	decoder.UseNumber()
	err := decoder.Decode(&payload)
	if err == nil && payload.Log == nil {
		err = errors.New("payload has no consume log")
	}
	if err != nil {
		payload = quotaDebitPayload{Log: &Log{CreatedAt: debit.CreatedAt,
			Content: "Recovered settlement; the original log details could not be read"}}
		err = errors.Wrap(err, "decode settlement payload")
	}
	log := payload.Log
	log.Id, log.UUID = 0, debit.ID
	log.UserId, log.ChannelId = debit.UserID, debit.ChannelID
	log.Quota, log.Type = int(debit.TotalQuota), LogTypeConsume
	if log.RequestId == "" {
		log.RequestId = debit.RequestID
	}
	return payload, err
}

// deliverQuotaDebitLog publishes the consume log and the tool rows of a charged
// settlement exactly once. The rows are written in one transaction of the log
// database together with a receipt keyed by the settlement ID, so a repeat after a
// lost acknowledgement, a crash or a race finds the receipt and writes nothing.
// A provisional row is overwritten with final values, which may be repeated.
// It returns a wrapped error when the logs are not known to be stored.
func deliverQuotaDebitLog(ctx context.Context, debit *QuotaDebit) error {
	if !config.IsLogConsumeEnabled() {
		return nil
	}
	if LOG_DB == nil {
		return errors.New("log database is not open")
	}
	db := LOG_DB.WithContext(ctx)
	delivered, err := quotaDebitLogDelivered(db, debit.ID)
	if err != nil || delivered {
		return err
	}
	payload, decodeErr := decodeQuotaDebitPayload(debit)
	if decodeErr != nil {
		logger.FromContext(ctx).Error("settlement payload is unreadable; the consume log keeps only the billing facts",
			debit.zapFields(zap.Error(decodeErr))...)
	}
	entry := payload.Log
	if err := DB.WithContext(ctx).Model(&User{}).Where("id = ?", debit.UserID).Select("username").Find(&entry.Username).Error; err != nil {
		return errors.Wrap(err, "read the owner of a recovered consume log")
	}
	reconciled, err := reconcileQuotaDebitLog(ctx, debit.ProvisionalLogID, entry)
	if err != nil {
		return err
	}
	err = runWithSQLiteBusyRetryForDB(ctx, LOG_DB, func() error {
		return errors.WithStack(db.Transaction(func(tx *gorm.DB) error {
			receipt := AsyncTaskLogReceipt{TaskID: debit.ID, Revision: quotaDebitLogRevision, LogID: debit.ProvisionalLogID}
			if err := tx.Create(&receipt).Error; err != nil {
				return errors.Wrap(err, "write settlement log receipt")
			}
			if !reconciled {
				row := *entry
				ensureLogContent(&row)
				if err := tx.Create(&row).Error; err != nil {
					return errors.Wrap(err, "write recovered consume log")
				}
			}
			tools := quotaDebitToolRows(entry, payload.Tools)
			if len(tools) == 0 {
				return nil
			}
			return errors.Wrap(tx.CreateInBatches(tools, 100).Error, "write recovered tool logs")
		}))
	})
	if err == nil {
		return nil
	}
	// A lost acknowledgement and a faster worker both leave the receipt behind.
	if delivered, lookupErr := quotaDebitLogDelivered(db, debit.ID); lookupErr == nil && delivered {
		return nil
	}
	return errors.Wrap(err, "deliver recovered settlement logs")
}

// quotaDebitLogDelivered reports whether the logs of settlement id are stored in db.
func quotaDebitLogDelivered(db *gorm.DB, id string) (bool, error) {
	var count int64
	if err := db.Model(&AsyncTaskLogReceipt{}).Where("task_id = ?", id).Count(&count).Error; err != nil {
		return false, errors.Wrap(err, "read settlement log receipt")
	}
	return count > 0, nil
}

// reconcileQuotaDebitLog turns the provisional row logID into the consume log
// entry. It returns false when there is no such row, for example because log
// retention deleted it, so that the caller writes a new one.
func reconcileQuotaDebitLog(ctx context.Context, logID int, entry *Log) (bool, error) {
	if logID <= 0 {
		return false, nil
	}
	var count int64
	if err := LOG_DB.WithContext(ctx).Model(&Log{}).Where("id = ?", logID).Count(&count).Error; err != nil {
		return false, errors.Wrap(err, "look for the provisional consume log")
	}
	if count == 0 {
		return false, nil
	}
	return true, errors.Wrap(ReconcileConsumeLogDetailed(ctx, logID, ConsumeLogReconcileDetail{
		FinalQuota: int64(entry.Quota), Content: entry.Content, PromptTokens: entry.PromptTokens,
		CompletionTokens: entry.CompletionTokens, CachedPromptTokens: entry.CachedPromptTokens,
		ElapsedTime: entry.ElapsedTime, Metadata: CloneLogMetadata(entry.Metadata),
	}), "reconcile the provisional consume log")
}

// quotaDebitToolRows builds the rows that RecordToolLogs writes for the same base
// log and summary: one row per call, with the cost of a tool split evenly and the
// remainder on its first row. Parameter base must carry the user name and the
// settlement time. It returns nil when no tool was used.
func quotaDebitToolRows(base *Log, summary *ToolUsageSummary) []*Log {
	if summary == nil {
		return nil
	}
	names := make([]string, 0, len(summary.Counts)+len(summary.CostByTool))
	for name := range summary.Counts {
		names = append(names, name)
	}
	for name := range summary.CostByTool {
		names = append(names, name)
	}
	slices.Sort(names)
	origin := base.OriginModelName
	if origin == "" {
		origin = base.ModelName
	}
	var rows []*Log
	for _, name := range slices.Compact(names) {
		if strings.TrimSpace(name) == "" {
			continue
		}
		calls := max(summary.Counts[name], 1)
		cost := summary.CostByTool[name]
		for call := range calls {
			quota := cost / int64(calls)
			if call == 0 {
				quota += cost % int64(calls)
			}
			rows = append(rows, &Log{UserId: base.UserId, UserUUID: base.UserUUID, Username: base.Username,
				CreatedAt: base.CreatedAt, Type: LogTypeTool, Content: fmt.Sprintf("Tool invocation: %s", name),
				TokenName: base.TokenName, TokenUUID: base.TokenUUID, ModelName: name, OriginModelName: origin,
				Quota: int(quota), ChannelId: base.ChannelId, ChannelUUID: base.ChannelUUID,
				RequestId: base.RequestId, TraceId: base.TraceId, ElapsedTime: base.ElapsedTime})
		}
	}
	return rows
}

// recordQuotaDebitCost writes the final request cost of a charged settlement. The
// value is absolute, so it may be repeated. Work without a usable request ID has no
// cost row. It returns an error when the row is not known to be stored.
func recordQuotaDebitCost(ctx context.Context, debit *QuotaDebit) error {
	if debit.SkipRequestCost || debit.RequestID == "" || len(debit.RequestID) > RequestIDMaxLen {
		return nil
	}
	if err := UpdateUserRequestCostQuotaByRequestID(debit.UserID, debit.RequestID, debit.TotalQuota); err != nil {
		return errors.Wrap(err, "write recovered request cost")
	}
	// The write above takes a refused INSERT for a lost race and reports success.
	var count int64
	if err := DB.WithContext(ctx).Model(&UserRequestCost{}).Where("request_id = ?", debit.RequestID).Count(&count).Error; err != nil {
		return errors.Wrap(err, "check recovered request cost")
	}
	if count == 0 {
		return errors.New("recovered request cost was not stored")
	}
	return nil
}

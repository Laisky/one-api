package model

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/Laisky/zap/zapcore"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/identity"
	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/dto"
)

// Log represents a persisted usage or management entry emitted by the billing pipeline.
type Log struct {
	Id        int     `json:"id" gorm:"index:idx_logs_user_created_at_id,priority:3"`
	UserId    int     `json:"user_id" gorm:"index;index:idx_user_token,priority:1;index:idx_logs_user_created_at_id,priority:1"`
	UUID      string  `json:"uuid" gorm:"type:char(36);column:uuid"`
	UserUUID  *string `json:"user_uuid" gorm:"type:char(36);column:user_uuid;index"`
	CreatedAt int64   `json:"created_at" gorm:"bigint;index:idx_created_at_type;index:idx_logs_user_created_at_id,priority:2"`
	Type      int     `json:"type" gorm:"index:idx_created_at_type"`
	Content   string  `json:"content" gorm:"type:text"`
	Username  string  `json:"username" gorm:"index:index_username_model_name,priority:2;default:''"`
	TokenName string  `json:"token_name" gorm:"index;index:idx_user_token,priority:2;default:''"`
	TokenUUID *string `json:"token_uuid" gorm:"type:char(36);column:token_uuid;index"`
	ModelName string  `json:"model_name" gorm:"index;index:index_username_model_name,priority:1;default:''"`
	// OriginModelName records the model name as requested by the client before any mapping.
	// When a channel has model mapping configured (e.g., "my-model" -> "gpt-4"),
	// this field preserves the original model name requested ("my-model") while ModelName
	// holds the mapped model used for billing ("gpt-4").
	OriginModelName   string  `json:"origin_model_name" gorm:"index;default:''"`
	Quota             int     `json:"quota" gorm:"default:0;index"`             // Added index for sorting
	PromptTokens      int     `json:"prompt_tokens" gorm:"default:0;index"`     // Added index for sorting
	CompletionTokens  int     `json:"completion_tokens" gorm:"default:0;index"` // Added index for sorting
	ChannelId         int     `json:"channel" gorm:"index"`
	ChannelUUID       *string `json:"channel_uuid" gorm:"type:char(36);column:channel_uuid;index"`
	ChannelName       string  `json:"channel_name,omitempty" gorm:"-"`
	RequestId         string  `json:"request_id" gorm:"default:''"`
	TraceId           string  `json:"trace_id" gorm:"type:varchar(64);index;default:''"` // TraceID from gin-middlewares
	UpdatedAt         int64   `json:"updated_at" gorm:"bigint;autoUpdateTime:milli"`
	ElapsedTime       int64   `json:"elapsed_time" gorm:"default:0;index"` // Added index for sorting (unit is ms)
	IsStream          bool    `json:"is_stream" gorm:"default:false"`
	SystemPromptReset bool    `json:"system_prompt_reset" gorm:"default:false"`
	// Cached prompt tokens for cost transparency.
	CachedPromptTokens int `json:"cached_prompt_tokens" gorm:"default:0;index"`
	// Metadata holds provider-specific attributes serialized as JSON (e.g., cache write tokens).
	Metadata LogMetadata `json:"metadata,omitempty" gorm:"type:text"`
}

// LogMetadata stores structured provider-specific attributes associated with a log entry.
// It is serialized as JSON in the underlying database column to avoid schema churn when
// new adaptor-specific fields appear.
type LogMetadata map[string]any

// SetLogExternalUUIDs copies external UUIDs onto a log when they are available.
// Parameters:
//   - log: log row being prepared for persistence.
//   - userUUID: external UUID of the user associated with the log.
//   - channelUUID: external UUID of the channel associated with the log.
//   - tokenUUID: optional external UUID of the token associated with the log.
//
// Return values: none.
func SetLogExternalUUIDs(log *Log, userUUID string, channelUUID string, tokenUUID ...string) {
	if log == nil {
		return
	}
	if userUUID != "" {
		log.UserUUID = &userUUID
	}
	if channelUUID != "" {
		log.ChannelUUID = &channelUUID
	}
	if len(tokenUUID) > 0 && tokenUUID[0] != "" {
		log.TokenUUID = &tokenUUID[0]
	}
}

// FillLogUserUUIDByID fills log.UserUUID from log.UserId when it is missing.
// Parameters:
//   - ctx: context used for structured warning logs.
//   - log: log row being prepared for persistence.
//
// Return values: none. Lookup failures are logged and the log remains writable.
func FillLogUserUUIDByID(ctx context.Context, log *Log) {
	if log == nil || log.UserUUID != nil || log.UserId <= 0 {
		return
	}
	userUUID, err := GetUserUUIDByID(log.UserId)
	if err != nil {
		logger.FromContext(ctx).Warn("failed to fill log user uuid",
			append(log.Refs().User.Zap(), zap.Error(err))...)
		return
	}
	if userUUID != "" {
		log.UserUUID = &userUUID
	}
}

// StringPtrIfNotEmpty returns a pointer to value when value is non-empty.
// Parameters:
//   - value: candidate string value.
//
// Return values:
//   - *string: pointer to value, or nil when value is empty.
func StringPtrIfNotEmpty(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// logSortFields enumerates whitelisted columns for log sorting.
var logSortFields = map[string]string{
	"id":                "id",
	"created_time":      "created_at",
	"created_at":        "created_at",
	"prompt_tokens":     "prompt_tokens",
	"completion_tokens": "completion_tokens",
	"quota":             "quota",
	"elapsed_time":      "elapsed_time",
}

const (
	// LogMetadataKeyCacheWriteTokens groups cache write token counts recorded for billing transparency.
	LogMetadataKeyCacheWriteTokens = "cache_write_tokens"
	// LogMetadataKeyCacheWrite5m records the count of 5-minute window cache write tokens.
	LogMetadataKeyCacheWrite5m = "ephemeral_5m"
	// LogMetadataKeyCacheWrite1h records the count of 1-hour window cache write tokens.
	LogMetadataKeyCacheWrite1h = "ephemeral_1h"
	// LogMetadataKeyCacheWrite12h records the count of 12-hour window cache write tokens.
	LogMetadataKeyCacheWrite12h = "ephemeral_12h"
	// LogMetadataKeyServiceTier records the processing tier whose price was charged, when it is not the standard one.
	LogMetadataKeyServiceTier = "service_tier"
	// LogMetadataKeyProcessingMultiplier records the factor that processing tier, speed and location applied to the
	// standard token rates, when it is not 1.
	LogMetadataKeyProcessingMultiplier = "processing_multiplier"
	// LogMetadataKeyProvisional marks a consume log entry as provisional (pre-consumed, awaiting reconciliation).
	// Post-billing removes this flag when the log is reconciled with actual usage.
	LogMetadataKeyProvisional = "provisional"
	// LogMetadataKeyUserAPIFormat records the API format the end-user requested (e.g. "chat", "response_api").
	LogMetadataKeyUserAPIFormat = "user_api_format"
	// LogMetadataKeyUpstreamAPIFormat records the upstream provider's API format (e.g. "openai", "anthropic").
	LogMetadataKeyUpstreamAPIFormat = "upstream_api_format"
	// LogMetadataKeyUpstreamEndpoint records the final URL sent to the upstream provider.
	LogMetadataKeyUpstreamEndpoint = "upstream_endpoint"
	// LogMetadataKeyEstimatedCharge marks a consume log whose quota is the
	// pre-consumed estimate rather than measured usage, because the upstream
	// reported none. The charge is real and already debited; the flag tells an
	// operator the token counts on the row are not authoritative.
	LogMetadataKeyEstimatedCharge = "estimated_charge"
)

// ToolUsageEntry captures per-tool usage metadata for logging.
type ToolUsageEntry struct {
	Tool     string
	Source   string
	ServerID int
	Count    int
	Cost     int64
}

// ToolUsageSummary captures built-in tool invocation details for billing and logging purposes.
type ToolUsageSummary struct {
	TotalCost  int64            // Aggregated quota consumed by tools
	Counts     map[string]int   // Invocation counts per tool
	CostByTool map[string]int64 // Quota charged per tool
	Entries    []ToolUsageEntry // Optional detailed entries
}

// MarshalJSON renders an empty JSON object when the map is nil.
//
// Why: Scan leaves nil on NULL/empty columns; without this, default reflection
// emits JSON null which strict clients reject.
func (m LogMetadata) MarshalJSON() ([]byte, error) {
	if m == nil {
		return []byte("{}"), nil
	}
	payload, err := json.Marshal(map[string]any(SanitizeLogMetadata(m)))
	if err != nil {
		return nil, errors.Wrap(err, "marshal log metadata")
	}
	return payload, nil
}

// Value converts LogMetadata to a driver-compatible JSON representation.
func (m LogMetadata) Value() (driver.Value, error) {
	if len(m) == 0 {
		return nil, nil
	}

	payload, err := json.Marshal(map[string]any(SanitizeLogMetadata(m)))
	if err != nil {
		return nil, errors.Wrap(err, "marshal log metadata")
	}
	if string(payload) == "null" {
		return nil, nil
	}
	return string(payload), nil
}

// Scan populates LogMetadata from a database value.
func (m *LogMetadata) Scan(value any) error {
	if m == nil {
		return errors.New("log metadata scan: nil receiver")
	}
	if value == nil {
		*m = nil
		return nil
	}

	var data []byte
	switch v := value.(type) {
	case []byte:
		data = v
	case string:
		data = []byte(v)
	default:
		return errors.Errorf("log metadata scan: unsupported type %T", value)
	}

	if len(data) == 0 {
		*m = nil
		return nil
	}

	decoded := make(map[string]any)
	if err := json.Unmarshal(data, &decoded); err != nil {
		return errors.Wrap(err, "unmarshal log metadata")
	}
	if len(decoded) == 0 {
		*m = nil
		return nil
	}

	*m = LogMetadata(decoded)
	return nil
}

// CloneLogMetadata returns a shallow copy of the provided metadata map.
func CloneLogMetadata(src LogMetadata) LogMetadata {
	if len(src) == 0 {
		return nil
	}

	clone := LogMetadata{}
	maps.Copy(clone, src)
	return clone
}

// AppendCacheWriteTokensMetadata appends cache write token counts into the metadata map.
func AppendCacheWriteTokensMetadata(metadata LogMetadata, cacheWrite5m, cacheWrite1h int) LogMetadata {
	if cacheWrite5m == 0 && cacheWrite1h == 0 {
		return metadata
	}
	if metadata == nil {
		metadata = LogMetadata{}
	}

	existing, _ := metadata[LogMetadataKeyCacheWriteTokens].(map[string]any)
	if existing == nil {
		existing = map[string]any{}
	}
	if cacheWrite5m != 0 {
		existing[LogMetadataKeyCacheWrite5m] = cacheWrite5m
	}
	if cacheWrite1h != 0 {
		existing[LogMetadataKeyCacheWrite1h] = cacheWrite1h
	}
	if len(existing) == 0 {
		return metadata
	}

	metadata[LogMetadataKeyCacheWriteTokens] = existing
	return metadata
}

const (
	// LogTypeUnknown denotes an unspecified log category and should only appear in migration edge cases.
	LogTypeUnknown = iota
	// LogTypeTopup captures quota recharge operations initiated by administrators or redemption codes.
	LogTypeTopup
	// LogTypeConsume records quota deductions generated by upstream model invocations.
	LogTypeConsume
	// LogTypeManage tracks administrative changes to user profiles, quotas, or security settings.
	LogTypeManage
	// LogTypeSystem is reserved for automated system events such as welcome bonuses.
	LogTypeSystem
	// LogTypeTest stores synthetic traffic generated by channel testing utilities.
	LogTypeTest
	// LogTypeProvisional marks a pre-consumed quota log entry that is awaiting
	// post-billing reconciliation. Once reconciled, the type is changed to LogTypeConsume.
	LogTypeProvisional
	// LogTypeTool records a single built-in or external tool invocation as its
	// own row, separate from the model billing row. ModelName carries the tool
	// identifier (e.g. "web_search", "mcp", "extract_key_info") and Quota is
	// the cost charged for that invocation. Dashboard tool charts aggregate
	// strictly on this type.
	LogTypeTool
)

const manageLogRedactedPlaceholder = "[REDACTED]"

var manageLogRedactionKeywords = []string{"password", "secret", "credential"}

func ensureLogContent(log *Log) {
	if log == nil {
		return
	}

	if strings.TrimSpace(log.Content) != "" {
		return
	}

	switch log.Type {
	case LogTypeTopup:
		log.Content = buildTopupContent(log)
	case LogTypeConsume, LogTypeProvisional:
		log.Content = buildConsumeContent(log)
	case LogTypeManage:
		log.Content = buildManageFallbackContent(log)
	case LogTypeSystem:
		log.Content = buildSystemContent(log)
	case LogTypeTest:
		log.Content = buildTestContent(log)
	default:
		log.Content = buildGenericContent(log)
	}
}

func buildManageLogContent(field string, previous any, next any, note string) string {
	cleanField := strings.TrimSpace(field)
	if cleanField == "" {
		cleanField = "unspecified_field"
	}

	prevValue := sanitizeManageValue(cleanField, previous)
	nextValue := sanitizeManageValue(cleanField, next)
	content := fmt.Sprintf("Field %s changed from %s to %s", cleanField, prevValue, nextValue)
	if trimmedNote := strings.TrimSpace(note); trimmedNote != "" {
		content = fmt.Sprintf("%s (%s)", content, trimmedNote)
	}
	return content
}

func sanitizeManageValue(field string, value any) string {
	lowered := strings.ToLower(field)
	for _, keyword := range manageLogRedactionKeywords {
		if strings.Contains(lowered, keyword) {
			return manageLogRedactedPlaceholder
		}
	}

	text := strings.TrimSpace(fmt.Sprint(value))
	if text == "" {
		return "<empty>"
	}
	return text
}

// logUserDetails renders the user identity for a log content string using the
// external UUID and username only; the internal integer id never appears in
// user-visible content.
// Parameters:
//   - log: log row; UserUUID/Username are resolved best-effort from UserId
//     when missing and a database is available.
//
// Return values:
//   - []string: zero or more "user=<name>" / "user_uuid=<uuid>" fragments.
func logUserDetails(log *Log) []string {
	details := []string{}
	if log == nil {
		return details
	}
	username := strings.TrimSpace(log.Username)
	userUUID := ""
	if log.UserUUID != nil {
		userUUID = strings.TrimSpace(*log.UserUUID)
	}
	if log.UserId > 0 && DB != nil {
		if username == "" {
			username = strings.TrimSpace(GetUsernameById(log.UserId))
		}
		if userUUID == "" {
			if resolved, err := GetUserUUIDByID(log.UserId); err == nil {
				userUUID = strings.TrimSpace(resolved)
			}
		}
	}
	if username != "" {
		details = append(details, fmt.Sprintf("user=%s", username))
	}
	if userUUID != "" {
		details = append(details, fmt.Sprintf("user_uuid=%s", userUUID))
	}
	return details
}

// logChannelDetails renders the channel identity for a log content string
// using the channel name and external UUID only.
// Parameters:
//   - log: log row; ChannelUUID/ChannelName are resolved best-effort from
//     ChannelId when missing and a database is available.
//
// Return values:
//   - []string: zero or more "channel=<name>" / "channel_uuid=<uuid>" fragments.
func logChannelDetails(log *Log) []string {
	details := []string{}
	if log == nil {
		return details
	}
	name := strings.TrimSpace(log.ChannelName)
	channelUUID := ""
	if log.ChannelUUID != nil {
		channelUUID = strings.TrimSpace(*log.ChannelUUID)
	}
	if log.ChannelId > 0 && DB != nil && (name == "" || channelUUID == "") {
		var row struct {
			UUID string
			Name string
		}
		if err := DB.Model(&Channel{}).Select("uuid", "name").Where("id = ?", log.ChannelId).Take(&row).Error; err == nil {
			if name == "" {
				name = strings.TrimSpace(row.Name)
			}
			if channelUUID == "" {
				channelUUID = strings.TrimSpace(row.UUID)
			}
		}
	}
	if name != "" {
		details = append(details, fmt.Sprintf("channel=%s", name))
	}
	if channelUUID != "" {
		details = append(details, fmt.Sprintf("channel_uuid=%s", channelUUID))
	}
	return details
}

func buildManageFallbackContent(log *Log) string {
	details := logUserDetails(log)
	if log.RequestId != "" {
		details = append(details, fmt.Sprintf("request_id=%s", log.RequestId))
	}
	if log.TraceId != "" {
		details = append(details, fmt.Sprintf("trace_id=%s", log.TraceId))
	}
	if len(details) == 0 {
		return "Management action recorded."
	}
	return fmt.Sprintf("Management action recorded (%s).", strings.Join(details, ", "))
}

func buildTopupContent(log *Log) string {
	details := []string{}
	if log.Quota != 0 {
		details = append(details, fmt.Sprintf("amount=%s", common.LogQuota(int64(log.Quota))))
	}
	if log.TokenName != "" {
		details = append(details, fmt.Sprintf("token=%s", log.TokenName))
	}
	details = append(details, logChannelDetails(log)...)
	if len(details) == 0 {
		return "Top-up event recorded."
	}
	return fmt.Sprintf("Top-up event recorded: %s.", strings.Join(details, ", "))
}

func buildConsumeContent(log *Log) string {
	details := []string{}
	if log.ModelName != "" {
		details = append(details, fmt.Sprintf("model=%s", log.ModelName))
	}
	details = append(details, logChannelDetails(log)...)
	if log.Quota != 0 {
		details = append(details, fmt.Sprintf("quota=%s", common.LogQuota(int64(log.Quota))))
	}
	if log.PromptTokens != 0 || log.CompletionTokens != 0 {
		details = append(details, fmt.Sprintf("tokens=%d prompt/%d completion", log.PromptTokens, log.CompletionTokens))
	}
	if len(details) == 0 {
		return "Model invocation recorded."
	}
	return fmt.Sprintf("Model invocation recorded: %s.", strings.Join(details, ", "))
}

func buildSystemContent(log *Log) string {
	details := logUserDetails(log)
	if log.Quota != 0 {
		details = append(details, fmt.Sprintf("quota=%s", common.LogQuota(int64(log.Quota))))
	}
	if log.ModelName != "" {
		details = append(details, fmt.Sprintf("model=%s", log.ModelName))
	}
	if len(details) == 0 {
		return "System event recorded."
	}
	return fmt.Sprintf("System event recorded: %s.", strings.Join(details, ", "))
}

func buildTestContent(log *Log) string {
	details := []string{}
	if log.ModelName != "" {
		details = append(details, fmt.Sprintf("model=%s", log.ModelName))
	}
	details = append(details, logChannelDetails(log)...)
	if log.ElapsedTime != 0 {
		details = append(details, fmt.Sprintf("elapsed=%dms", log.ElapsedTime))
	}
	if log.PromptTokens != 0 || log.CompletionTokens != 0 {
		details = append(details, fmt.Sprintf("tokens=%d prompt/%d completion", log.PromptTokens, log.CompletionTokens))
	}
	if log.Quota != 0 {
		details = append(details, fmt.Sprintf("quota=%s", common.LogQuota(int64(log.Quota))))
	}
	if len(details) == 0 {
		return "Channel test executed."
	}
	return fmt.Sprintf("Channel test executed: %s.", strings.Join(details, ", "))
}

func buildGenericContent(log *Log) string {
	details := []string{fmt.Sprintf("type=%d", log.Type)}
	details = append(details, logUserDetails(log)...)
	if log.RequestId != "" {
		details = append(details, fmt.Sprintf("request_id=%s", log.RequestId))
	}
	if log.TraceId != "" {
		details = append(details, fmt.Sprintf("trace_id=%s", log.TraceId))
	}
	return fmt.Sprintf("Log entry recorded (%s).", strings.Join(details, ", "))
}

// excludeProvisionalScope adds a WHERE condition that filters out provisional
// (pre-consumed, not yet reconciled) log entries so they don't appear in user-facing queries.
func excludeProvisionalScope(tx *gorm.DB) *gorm.DB {
	return tx.Where("type != ?", LogTypeProvisional)
}

// GetLogOrderClause converts frontend sort preferences into a SQL ORDER clause.
func GetLogOrderClause(sortBy string, sortOrder string) string {
	return ValidateOrderClause(sortBy, sortOrder, logSortFields, "id desc")
}

// BUG: Session‑related variables like RequestId and TraceId are kept in `gin.Context`.
// However, logging can happen after the request’s Gin context has been closed,
// so `recordLogHelper` receives a standard `context.Context` rather than
// the original `gin.Context`. Consequently, many context values are lost.
// We need a systematic audit of every function that attempts to fetch values
// from `context.Context` and change the design to pass those values explicitly
// as parameters, rather than trying to read them from a generic `context.Context`.
// sameZapField reports whether two zap fields are identical for the field shapes
// identity references emit (zap.Int and zap.String).
func sameZapField(a, b zap.Field) bool {
	return a.Key == b.Key && a.Type == b.Type &&
		a.Integer == b.Integer && a.String == b.String
}

// logRowFields returns the log row's own reference (log_id/log_uuid) plus only
// the denormalised user/token/channel fields that ctx's request-scoped logger
// does not already carry.
//
// Rationale: on the billing hot path the logger bound by identity.Bind already
// emits the request's user/token/channel identity, and zap performs no key
// de-duplication, so emitting log.LogFields() there would repeat ~8 keys on every
// billed request. A row field whose value DIFFERS from the bound identity is
// kept: it means the row is about another entity (admin action, cron job), which
// is information rather than noise. This mirrors identity.ExtraFields.
//
// Parameters:
//   - ctx: request or background context; its bound identity is used to suppress duplicates.
//   - log: the row being reported; nil contributes only extra.
//   - extra: additional fields appended after the identity fields.
//
// Return values:
//   - []zap.Field: ready-to-log field slice.
func logRowFields(ctx context.Context, log *Log, extra ...zap.Field) []zap.Field {
	if log == nil {
		return extra
	}

	bound := identity.FromContext(ctx).Zap()
	if len(bound) == 0 {
		return log.LogFields(extra...)
	}

	fields := identity.NewLogRef(log.Id, log.UUID).Zap()
	for _, f := range log.Refs().Zap() {
		duplicate := false
		for _, b := range bound {
			if sameZapField(f, b) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			fields = append(fields, f)
		}
	}

	return append(fields, extra...)
}

func recordLogHelper(ctx context.Context, log *Log) {
	lg := logger.FromContext(ctx)
	// IDs must be pre-populated by the caller from gin.Context
	ensureLogContent(log)

	err := LOG_DB.Create(log).Error
	if err != nil {
		// For billing logs (consume type), this is critical as it means we sent upstream request but failed to log it
		if log.Type == LogTypeConsume {
			lg.Error("failed to record billing log - audit trail incomplete",
				logRowFields(ctx, log,
					zap.Error(err),
					zap.String("model", log.ModelName),
					zap.Int("quota", log.Quota),
					zap.String("log_request_id", log.RequestId),
					zap.String("note", "billing completed successfully but log recording failed"))...)
		} else {
			lg.Error("failed to record log", logRowFields(ctx, log, zap.Error(err))...)
		}

		return
	}

	// log_request_id / log_trace_id are the correlators stored ON THE ROW. They are
	// deliberately not called request_id / trace_id: the request-scoped logger already
	// carries those for the CURRENT request, and on the reconciliation path the row's
	// values belong to the earlier request that created it.
	//
	// The full form is DEBUG. It carries the rendered `content` string, which is
	// already persisted on the row this function just wrote, so duplicating it
	// into the log file once per request buys nothing. The INFO form keeps the
	// correlators and the billing numbers an operator actually greps for.
	//
	// Measured by BenchmarkRecordLogLineBytes, cross-tree against the pre-change
	// code (commit 397781e1), console encoding as production uses: this line
	// shrinks from 516/576/751 bytes to a flat 413 bytes for short/typical/long
	// content, i.e. 103-338 bytes saved per billed request (20-45% of the line).
	// At 10k requests per second and typical content that is ~141 GB/day of log
	// bytes not written WITH SAMPLING OFF. Under the scaled/external profiles,
	// which default LOG_SAMPLE_INITIAL=100, the sampler already thins this line
	// to ~199/s and the demotion is worth ~2.8 GB/day there. It is a large
	// saving on ONE line at volumes where sampling is off, not on total process
	// log volume.
	if lg.Level().Zap() <= zapcore.DebugLevel {
		lg.Debug("record log",
			logRowFields(ctx, log,
				zap.Int64("created_at", log.CreatedAt),
				zap.Int("type", log.Type),
				zap.String("content", log.Content),
				zap.String("log_request_id", log.RequestId),
				zap.String("log_trace_id", log.TraceId),
				zap.Int("quota", log.Quota),
				zap.Int("prompt_tokens", log.PromptTokens),
				zap.Int("completion_tokens", log.CompletionTokens),
			)...,
		)
		return
	}

	if config.LogRecordLineFormat == config.LogRecordLineFull {
		// Pre-proposal shape, kept as the standalone default so an existing
		// log-parsing pipeline does not break on upgrade.
		lg.Info("record log",
			logRowFields(ctx, log,
				zap.Int64("created_at", log.CreatedAt),
				zap.Int("type", log.Type),
				zap.String("content", log.Content),
				zap.String("log_request_id", log.RequestId),
				zap.String("log_trace_id", log.TraceId),
				zap.Int("quota", log.Quota),
				zap.Int("prompt_tokens", log.PromptTokens),
				zap.Int("completion_tokens", log.CompletionTokens),
			)...,
		)
		return
	}

	lg.Info("record log",
		logRowFields(ctx, log,
			zap.Int("type", log.Type),
			zap.String("log_request_id", log.RequestId),
			zap.String("log_trace_id", log.TraceId),
			zap.Int("quota", log.Quota),
			zap.Int("prompt_tokens", log.PromptTokens),
			zap.Int("completion_tokens", log.CompletionTokens),
		)...,
	)
}

// recordLogHelperWithTraceID removed: callers must set IDs directly on log

// RecordLog persists a generic log entry for the provided user and type.
func RecordLog(ctx context.Context, userId int, logType int, content string) {
	if logType == LogTypeConsume && !config.IsLogConsumeEnabled() {
		return
	}
	log := &Log{
		UserId:    userId,
		Username:  GetUsernameById(userId),
		CreatedAt: helper.GetTimestamp(),
		Type:      logType,
		Content:   content,
	}
	FillLogUserUUIDByID(ctx, log)
	recordLogHelper(ctx, log)
}

// RecordLogWithIDs records a generic log with explicit requestId/traceId.
func RecordLogWithIDs(ctx context.Context, userId int, logType int, content string, requestId string, traceId string) {
	log := &Log{
		UserId:    userId,
		Username:  GetUsernameById(userId),
		CreatedAt: helper.GetTimestamp(),
		Type:      logType,
		Content:   content,
		RequestId: requestId,
		TraceId:   traceId,
	}
	FillLogUserUUIDByID(ctx, log)
	recordLogHelper(ctx, log)
}

// RecordManageLog captures administrative modifications including the affected field and value changes.
func RecordManageLog(ctx context.Context, userId int, field string, previous any, next any, note string) {
	log := &Log{
		UserId:    userId,
		Username:  GetUsernameById(userId),
		CreatedAt: helper.GetTimestamp(),
		Type:      LogTypeManage,
		Content:   buildManageLogContent(field, previous, next, note),
	}
	FillLogUserUUIDByID(ctx, log)
	recordLogHelper(ctx, log)
}

// RecordTopupLog writes a quota recharge entry with the provided description and amount.
func RecordTopupLog(ctx context.Context, userId int, content string, quota int) {
	log := &Log{
		UserId:    userId,
		Username:  GetUsernameById(userId),
		CreatedAt: helper.GetTimestamp(),
		Type:      LogTypeTopup,
		Content:   content,
		Quota:     quota,
	}
	FillLogUserUUIDByID(ctx, log)
	recordLogHelper(ctx, log)
}

// RecordTopupLogWithIDs records a topup log with explicit requestId/traceId.
func RecordTopupLogWithIDs(ctx context.Context, userId int, content string, quota int, requestId string, traceId string) {
	log := &Log{
		UserId:    userId,
		Username:  GetUsernameById(userId),
		CreatedAt: helper.GetTimestamp(),
		Type:      LogTypeTopup,
		Content:   content,
		Quota:     quota,
		RequestId: requestId,
		TraceId:   traceId,
	}
	FillLogUserUUIDByID(ctx, log)
	recordLogHelper(ctx, log)
}

// RecordConsumeLog stores a model consumption log and populates audit fields automatically.
func RecordConsumeLog(ctx context.Context, log *Log) {
	if !config.IsLogConsumeEnabled() {
		return
	}
	log.Username = GetUsernameById(log.UserId)
	log.CreatedAt = helper.GetTimestamp()
	log.Type = LogTypeConsume
	recordLogHelper(ctx, log)
}

// RecordToolLog stores a single tool invocation log entry. It is used when the
// caller already has fully formed billing details for one invocation (for
// example the external `/api/token/consume` endpoint). The log row carries the
// tool identifier in ModelName and the charged quota in Quota.
func RecordToolLog(ctx context.Context, log *Log) {
	if !config.IsLogConsumeEnabled() {
		return
	}
	log.Username = GetUsernameById(log.UserId)
	log.CreatedAt = helper.GetTimestamp()
	log.Type = LogTypeTool
	recordLogHelper(ctx, log)
}

// RecordToolLogs emits one LogTypeTool row per tool invocation captured in the
// provided summary. Billing/audit fields are inherited from base, but
// model-specific fields (model_name, quota, prompt/completion tokens) are
// overwritten on each row to reflect the per-invocation tool data.
//
// When summary.CostByTool[tool] is set, that value is the total quota for the
// tool in this request and is split evenly across the count rows; the first
// row absorbs any rounding remainder so the per-tool sum is preserved exactly.
// When CostByTool is missing for a tool, rows are written with quota=0.
//
// The base.ModelName (the chat model that triggered the tools) is preserved
// on every emitted row as OriginModelName so dashboards can correlate tool
// invocations back to the originating model.
func RecordToolLogs(ctx context.Context, base *Log, summary *ToolUsageSummary) {
	if !config.IsLogConsumeEnabled() {
		return
	}
	if base == nil || summary == nil {
		return
	}
	if len(summary.Counts) == 0 && len(summary.CostByTool) == 0 {
		return
	}

	now := helper.GetTimestamp()
	username := base.Username
	if username == "" {
		username = GetUsernameById(base.UserId)
	}

	// Build the unique tool name set from both Counts and CostByTool so a
	// tool that has cost but no count (or vice versa) still gets one row.
	tools := map[string]struct{}{}
	for tool := range summary.Counts {
		if strings.TrimSpace(tool) != "" {
			tools[tool] = struct{}{}
		}
	}
	for tool := range summary.CostByTool {
		if strings.TrimSpace(tool) != "" {
			tools[tool] = struct{}{}
		}
	}

	originModelName := base.OriginModelName
	if originModelName == "" {
		originModelName = base.ModelName
	}

	lg := logger.FromContext(ctx)
	for tool := range tools {
		count := summary.Counts[tool]
		if count <= 0 {
			count = 1
		}
		totalCost := summary.CostByTool[tool]
		perCall := int64(0)
		remainder := int64(0)
		if count > 0 {
			perCall = totalCost / int64(count)
			remainder = totalCost % int64(count)
		}

		for i := 0; i < count; i++ {
			rowQuota := perCall
			if i == 0 {
				rowQuota += remainder
			}
			row := &Log{
				UserId:          base.UserId,
				UserUUID:        base.UserUUID,
				Username:        username,
				CreatedAt:       now,
				Type:            LogTypeTool,
				Content:         fmt.Sprintf("Tool invocation: %s", tool),
				TokenName:       base.TokenName,
				TokenUUID:       base.TokenUUID,
				ModelName:       tool,
				OriginModelName: originModelName,
				Quota:           int(rowQuota),
				ChannelId:       base.ChannelId,
				ChannelUUID:     base.ChannelUUID,
				RequestId:       base.RequestId,
				TraceId:         base.TraceId,
				ElapsedTime:     base.ElapsedTime,
				IsStream:        false,
			}
			ensureLogContent(row)
			if err := LOG_DB.Create(row).Error; err != nil {
				lg.Error("failed to record tool log",
					logRowFields(ctx, row,
						zap.Error(err),
						zap.String("tool", tool),
						zap.Int64("quota", rowQuota),
						zap.String("log_request_id", base.RequestId),
					)...,
				)
			}
		}
	}
}

// RecordProvisionalConsumeLog creates a consume log entry at pre-consume time
// with an estimated quota amount. The entry is marked as provisional via metadata
// so that post-billing can later reconcile it with the actual amount.
//
// Returns the log ID so that post-billing can update the record.
// If the log cannot be created (e.g., logging disabled), returns 0.
func RecordProvisionalConsumeLog(ctx context.Context, log *Log, estimatedQuota int64) int {
	if estimatedQuota <= 0 {
		return 0
	}
	if !config.IsLogConsumeEnabled() {
		return 0
	}

	log.Username = GetUsernameById(log.UserId)
	log.CreatedAt = helper.GetTimestamp()
	log.Type = LogTypeProvisional
	log.Quota = int(estimatedQuota)

	// Mark as provisional in metadata so it's visible in audit
	if log.Metadata == nil {
		log.Metadata = make(LogMetadata)
	}
	log.Metadata[LogMetadataKeyProvisional] = true

	// Append "[provisional]" to content for visibility
	if log.Content == "" {
		log.Content = "[provisional] pre-consumed quota, awaiting reconciliation"
	} else {
		log.Content = "[provisional] " + log.Content
	}

	ensureLogContent(log)
	lg := logger.FromContext(ctx)
	err := LOG_DB.Create(log).Error
	if err != nil {
		lg.Error("failed to record provisional billing log",
			logRowFields(ctx, log,
				zap.Error(err),
				zap.String("model", log.ModelName),
				zap.Int("quota", log.Quota),
				zap.String("log_request_id", log.RequestId),
			)...,
		)
		return 0
	}

	lg.Debug("recorded provisional consume log",
		logRowFields(ctx, log,
			zap.Int64("estimated_quota", estimatedQuota),
			zap.String("model", log.ModelName),
			zap.String("log_request_id", log.RequestId),
		)...,
	)

	return log.Id
}

// ConsumeLogReconcileDetail captures the finalized fields written back into a
// provisional consume log during post-billing reconciliation.
type ConsumeLogReconcileDetail struct {
	FinalQuota         int64
	Content            string
	PromptTokens       int
	CompletionTokens   int
	CachedPromptTokens int
	ElapsedTime        int64
	Metadata           LogMetadata
}

// ReconcileConsumeLog updates a provisional consume log entry with the final
// billing details after post-billing completes. This removes the provisional
// marker and updates quota, content, tokens, and elapsed_time.
func ReconcileConsumeLog(ctx context.Context, logID int, finalQuota int64, content string, promptTokens int, completionTokens int, elapsedTime int64, metadata LogMetadata) error {
	return ReconcileConsumeLogDetailed(ctx, logID, ConsumeLogReconcileDetail{
		FinalQuota:       finalQuota,
		Content:          content,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		ElapsedTime:      elapsedTime,
		Metadata:         metadata,
	})
}

// ReconcileConsumeLogDetailed updates a provisional consume log entry with the
// finalized billing data, including cached token columns used by the log UI.
func ReconcileConsumeLogDetailed(ctx context.Context, logID int, detail ConsumeLogReconcileDetail) error {
	if logID <= 0 {
		return nil // No provisional log to reconcile (e.g., logging disabled)
	}

	lg := logger.FromContext(ctx)

	// Log context state for diagnostics — helps identify context cancellation issues
	if ctx.Err() != nil {
		lg.Debug("ReconcileConsumeLog called with errored context",
			zap.Error(ctx.Err()),
			zap.Int("log_id", logID),
		)
	}

	updates := map[string]any{
		"type":                 LogTypeConsume,
		"quota":                int(detail.FinalQuota),
		"content":              detail.Content,
		"prompt_tokens":        detail.PromptTokens,
		"completion_tokens":    detail.CompletionTokens,
		"cached_prompt_tokens": detail.CachedPromptTokens,
		"elapsed_time":         detail.ElapsedTime,
	}

	// Remove the provisional flag from metadata
	metadata := detail.Metadata
	if metadata == nil {
		metadata = make(LogMetadata)
	}
	delete(metadata, LogMetadataKeyProvisional)
	metadataJSON, err := metadata.Value()
	if err != nil {
		lg.Warn("failed to serialize metadata for log reconciliation", zap.Error(err))
	} else {
		updates["metadata"] = metadataJSON
	}

	if err := LOG_DB.WithContext(ctx).Model(&Log{}).
		Where("id = ?", logID).
		Updates(updates).Error; err != nil {
		lg.Error("CRITICAL: failed to reconcile provisional consume log",
			zap.Error(err),
			zap.Int("log_id", logID),
			zap.Int64("final_quota", detail.FinalQuota),
			zap.NamedError("ctx_err", ctx.Err()),
		)
		return identity.Tag(
			errors.Wrapf(err, "failed to reconcile consume log: id=%d", logID),
			identity.NewLogRef(logID, ""), identity.FromContext(ctx))
	}

	lg.Debug("reconciled provisional consume log",
		zap.Int("log_id", logID),
		zap.Int64("final_quota", detail.FinalQuota),
		zap.Int("prompt_tokens", detail.PromptTokens),
		zap.Int("completion_tokens", detail.CompletionTokens),
		zap.Int("cached_prompt_tokens", detail.CachedPromptTokens),
	)
	return nil
}

// RecordConsumeLogWithTraceID removed: pass IDs directly and call RecordConsumeLog

// RecordTestLog persists a synthetic channel test log entry.
func RecordTestLog(ctx context.Context, log *Log) {
	log.CreatedAt = helper.GetTimestamp()
	log.Type = LogTypeTest
	recordLogHelper(ctx, log)
}

// RecordTestLogWithIDs records a test log with explicit requestId/traceId.
func RecordTestLogWithIDs(ctx context.Context, log *Log, requestId string, traceId string) {
	log.CreatedAt = helper.GetTimestamp()
	log.Type = LogTypeTest
	log.RequestId = requestId
	log.TraceId = traceId
	recordLogHelper(ctx, log)
}

// UpdateConsumeLogByID performs a partial update on an existing consume log entry.
// Parameters:
//   - ctx: request context used for cancellation propagation.
//   - logID: identifier of the log row to update.
//   - updates: column/value pairs to apply. When empty, the function is a no-op.
//
// Returns an error if the update fails.
var allowedConsumeLogUpdateFields = map[string]struct{}{
	"quota":                {},
	"content":              {},
	"elapsed_time":         {},
	"prompt_tokens":        {},
	"completion_tokens":    {},
	"cached_prompt_tokens": {},
	"metadata":             {},
}

func UpdateConsumeLogByID(ctx context.Context, logID int, updates map[string]any) error {
	if logID <= 0 {
		return errors.Errorf("log id must be positive: %d", logID)
	}
	if len(updates) == 0 {
		return nil
	}

	for field := range updates {
		if _, ok := allowedConsumeLogUpdateFields[field]; !ok {
			return errors.Errorf("unsupported consume log update field: %s", field)
		}
	}

	if err := LOG_DB.WithContext(ctx).Model(&Log{}).
		Where("id = ?", logID).
		Updates(updates).Error; err != nil {
		return identity.Tag(
			errors.Wrapf(err, "failed to update consume log: id=%d", logID),
			identity.NewLogRef(logID, ""), identity.FromContext(ctx))
	}
	return nil
}

// GetAllLogs retrieves logs filtered by type, time, model, username, token, and channel with pagination support.
func GetAllLogs(logType int, startTimestamp int64, endTimestamp int64, modelName string, username string, tokenName string, startIdx int, num int, channel int, sortBy string, sortOrder string) (logs []*Log, err error) {
	var tx *gorm.DB
	if logType == LogTypeUnknown {
		tx = LOG_DB
	} else {
		tx = LOG_DB.Where("type = ?", logType)
	}
	if modelName != "" {
		tx = tx.Where("model_name = ?", modelName)
	}
	if username != "" {
		tx = tx.Where("username = ?", username)
	}
	if tokenName != "" {
		tx = tx.Where("token_name = ?", tokenName)
	}
	if startTimestamp != 0 {
		tx = tx.Where("created_at >= ?", startTimestamp)
	}
	if endTimestamp != 0 {
		tx = tx.Where("created_at <= ?", endTimestamp)
	}
	if channel != 0 {
		tx = tx.Where("channel_id = ?", channel)
	}
	tx = excludeProvisionalScope(tx)

	// Apply sorting with timeout for sorting queries
	orderClause := GetLogOrderClause(sortBy, sortOrder)
	if sortBy != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err = tx.WithContext(ctx).Order(orderClause).Limit(num).Offset(startIdx).Find(&logs).Error
	} else {
		err = tx.Order(orderClause).Limit(num).Offset(startIdx).Find(&logs).Error
	}
	if err != nil {
		return nil, errors.Wrap(err, "get all logs")
	}
	if err := fillLogChannelNames(logs); err != nil {
		return nil, errors.Wrap(err, "fill all log channel names")
	}
	return logs, nil
}

// GetAllLogsCount returns the total number of logs matching the supplied filters.
func GetAllLogsCount(logType int, startTimestamp int64, endTimestamp int64, modelName string, username string, tokenName string, channel int) (count int64, err error) {
	var tx *gorm.DB
	if logType == LogTypeUnknown {
		tx = LOG_DB
	} else {
		tx = LOG_DB.Where("type = ?", logType)
	}
	if modelName != "" {
		tx = tx.Where("model_name = ?", modelName)
	}
	if username != "" {
		tx = tx.Where("username = ?", username)
	}
	if tokenName != "" {
		tx = tx.Where("token_name = ?", tokenName)
	}
	if startTimestamp != 0 {
		tx = tx.Where("created_at >= ?", startTimestamp)
	}
	if endTimestamp != 0 {
		tx = tx.Where("created_at <= ?", endTimestamp)
	}
	if channel != 0 {
		tx = tx.Where("channel_id = ?", channel)
	}
	tx = excludeProvisionalScope(tx)

	err = tx.Model(&Log{}).Count(&count).Error
	if err != nil {
		return 0, errors.Wrap(err, "count all logs")
	}
	return count, nil
}

// GetUserLogs lists logs belonging to a specific user with optional filtering and ordering.
func GetUserLogs(userId int, logType int, startTimestamp int64, endTimestamp int64, modelName string, tokenName string, startIdx int, num int, sortBy string, sortOrder string) (logs []*Log, err error) {
	var tx *gorm.DB
	if logType == LogTypeUnknown {
		tx = LOG_DB.Where("user_id = ?", userId)
	} else {
		tx = LOG_DB.Where("user_id = ? and type = ?", userId, logType)
	}
	if modelName != "" {
		tx = tx.Where("model_name = ?", modelName)
	}
	if tokenName != "" {
		tx = tx.Where("token_name = ?", tokenName)
	}
	if startTimestamp != 0 {
		tx = tx.Where("created_at >= ?", startTimestamp)
	}
	if endTimestamp != 0 {
		tx = tx.Where("created_at <= ?", endTimestamp)
	}
	tx = excludeProvisionalScope(tx)

	// Apply sorting with timeout for sorting queries
	orderClause := GetLogOrderClause(sortBy, sortOrder)
	if sortBy != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err = tx.WithContext(ctx).Order(orderClause).Limit(num).Offset(startIdx).Find(&logs).Error
	} else {
		err = tx.Order(orderClause).Limit(num).Offset(startIdx).Find(&logs).Error
	}
	if err != nil {
		return nil, identity.Tag(errors.Wrapf(err, "get user %d logs", userId), LookupUserRef(context.Background(), userId))
	}
	if err := fillLogChannelNames(logs); err != nil {
		return nil, identity.Tag(errors.Wrapf(err, "fill user %d log channel names", userId), LookupUserRef(context.Background(), userId))
	}
	return logs, nil
}

// GetUserLogsCount provides the number of logs for a user that satisfy the given filters.
func GetUserLogsCount(userId int, logType int, startTimestamp int64, endTimestamp int64, modelName string, tokenName string) (count int64, err error) {
	var tx *gorm.DB
	if logType == LogTypeUnknown {
		tx = LOG_DB.Where("user_id = ?", userId)
	} else {
		tx = LOG_DB.Where("user_id = ? and type = ?", userId, logType)
	}
	if modelName != "" {
		tx = tx.Where("model_name = ?", modelName)
	}
	if tokenName != "" {
		tx = tx.Where("token_name = ?", tokenName)
	}
	if startTimestamp != 0 {
		tx = tx.Where("created_at >= ?", startTimestamp)
	}
	if endTimestamp != 0 {
		tx = tx.Where("created_at <= ?", endTimestamp)
	}
	tx = excludeProvisionalScope(tx)

	err = tx.Model(&Log{}).Count(&count).Error
	if err != nil {
		return 0, identity.Tag(errors.Wrapf(err, "count user %d logs", userId), LookupUserRef(context.Background(), userId))
	}
	return count, nil
}

// SearchAllLogs performs a keyword search across all log entries with pagination.
func SearchAllLogs(keyword string, startIdx int, num int, sortBy string, sortOrder string) (logs []*Log, total int64, err error) {
	db := excludeProvisionalScope(LOG_DB.Model(&Log{}))
	db = applyLogKeyword(db, keyword)
	orderClause := GetLogOrderClause(sortBy, sortOrder)
	db = db.Order(orderClause)
	err = db.Count(&total).Limit(num).Offset(startIdx).Find(&logs).Error
	if err != nil {
		return nil, 0, errors.Wrap(err, "search all logs")
	}
	if err := fillLogChannelNames(logs); err != nil {
		return nil, 0, errors.Wrap(err, "fill searched all log channel names")
	}
	return logs, total, nil
}

// SearchUserLogs searches logs owned by a specific user using a keyword filter.
func SearchUserLogs(userId int, keyword string, startIdx int, num int, sortBy string, sortOrder string) (logs []*Log, total int64, err error) {
	db := excludeProvisionalScope(LOG_DB.Model(&Log{}).Where("user_id = ?", userId))
	db = applyLogKeyword(db, keyword)
	orderClause := GetLogOrderClause(sortBy, sortOrder)
	db = db.Order(orderClause)
	err = db.Count(&total).Limit(num).Offset(startIdx).Find(&logs).Error
	if err != nil {
		return nil, 0, identity.Tag(errors.Wrapf(err, "search user %d logs", userId), LookupUserRef(context.Background(), userId))
	}
	if err := fillLogChannelNames(logs); err != nil {
		return nil, 0, identity.Tag(errors.Wrapf(err, "fill searched user %d log channel names", userId), LookupUserRef(context.Background(), userId))
	}
	return logs, total, nil
}

// SumUsedQuota aggregates quota consumption over matching logs, scoped by model, user, token, or channel.
func SumUsedQuota(logType int, startTimestamp int64, endTimestamp int64, modelName string, username string, tokenName string, channel int) (quota int64) {
	ifnull := "ifnull"
	if common.UsingPostgreSQL.Load() {
		ifnull = "COALESCE"
	}
	tx := LOG_DB.Table("logs").Select(fmt.Sprintf("%s(sum(quota),0)", ifnull))
	if username != "" {
		tx = tx.Where("username = ?", username)
	}
	if tokenName != "" {
		tx = tx.Where("token_name = ?", tokenName)
	}
	if startTimestamp != 0 {
		tx = tx.Where("created_at >= ?", startTimestamp)
	}
	if endTimestamp != 0 {
		tx = tx.Where("created_at <= ?", endTimestamp)
	}
	if modelName != "" {
		tx = tx.Where("model_name = ?", modelName)
	}
	if channel != 0 {
		tx = tx.Where("channel_id = ?", channel)
	}
	tx.Where("type = ?", LogTypeConsume).Scan(&quota)
	return quota
}

// SumUsedToken returns the total number of prompt and completion tokens consumed within the filter scope.
func SumUsedToken(logType int, startTimestamp int64, endTimestamp int64, modelName string, username string, tokenName string) (token int) {
	ifnull := "ifnull"
	if common.UsingPostgreSQL.Load() {
		ifnull = "COALESCE"
	}
	tx := LOG_DB.Table("logs").Select(fmt.Sprintf("%s(sum(prompt_tokens),0) + %s(sum(completion_tokens),0)", ifnull, ifnull))
	if username != "" {
		tx = tx.Where("username = ?", username)
	}
	if tokenName != "" {
		tx = tx.Where("token_name = ?", tokenName)
	}
	if startTimestamp != 0 {
		tx = tx.Where("created_at >= ?", startTimestamp)
	}
	if endTimestamp != 0 {
		tx = tx.Where("created_at <= ?", endTimestamp)
	}
	if modelName != "" {
		tx = tx.Where("model_name = ?", modelName)
	}
	tx.Where("type = ?", LogTypeConsume).Scan(&token)
	return token
}

// DeleteOldLog removes log entries older than the provided timestamp.
//
// The signature is unchanged from before the chunked-retention work so existing
// callers keep compiling; DeleteOldLogContext is the variant to prefer in new
// code, because a cancelled request can then stop a long purge.
//
// Parameters:
//   - targetTimestamp: exclusive upper bound on created_at.
//
// Return values:
//   - int64: rows removed.
//   - error: wrapped failure from the chunk that could not complete.
func DeleteOldLog(targetTimestamp int64) (int64, error) {
	return DeleteOldLogContext(context.Background(), targetTimestamp)
}

// DeleteOldLogContext removes log entries older than the provided timestamp, in
// bounded chunks.
//
// This is an operator-triggered purge over the largest table in the system, and
// a single unbounded DELETE would lock it for the duration. Chunking makes the
// purge take longer in wall-clock terms but keeps the gateway serving
// throughout.
//
// Parameters:
//   - ctx: cancellation scope; a cancelled purge returns what it already removed.
//   - targetTimestamp: exclusive upper bound on created_at.
//
// Return values:
//   - int64: rows removed.
//   - error: wrapped failure from the chunk that could not complete.
func DeleteOldLogContext(ctx context.Context, targetTimestamp int64) (int64, error) {
	// This purge is operator-triggered rather than periodic, but it is the same
	// bounded sweep over the same allow-listed table, so it feeds the same
	// throughput series (W3.3). A purge abandoned when the operator's request
	// context ends is reported as `canceled`, not as a completed purge.
	started := time.Now()
	stats, err := ChunkedDeleteWithStats(ctx, LOG_DB, ChunkedDeleteOptions{
		Table: "logs",
		Where: "created_at < ?",
		Args:  []any{targetTimestamp},
		Pause: config.RetentionDeletePause(),
	})
	recordRetentionSweep("logs", stats, err, time.Since(started))
	if err != nil {
		return stats.Deleted, errors.Wrap(err, "purge expired logs")
	}
	return stats.Deleted, nil
}

// GetLogById retrieves a log entry by its ID
func GetLogById(id int) (*Log, error) {
	var log Log
	if err := LOG_DB.Where("id = ?", id).First(&log).Error; err != nil {
		return nil, identity.Tag(
			errors.Wrapf(err, "get log by id %d", id),
			identity.NewLogRef(id, ""))
	}
	return &log, nil
}

// dayAggregationSelect returns the SQL expression that normalizes log timestamps
// into UTC YYYY-MM-DD strings for the engine that owns the given handle.
//
// Two properties matter here, and the pre-W2 implementation had neither.
//
// The dialect is read from the HANDLE, not from the process-global
// common.UsingPostgreSQL / UsingSQLite flags. Those flags are set as a side
// effect of opening any handle, so a deployment that points LOG_SQL_DSN at a
// different engine from SQL_DSN leaves them describing whichever handle was
// opened last. These queries run on LOG_DB, so reading the globals could emit
// one engine's date syntax against another's.
//
// The expressions are also independent of the database session time zone.
// `to_timestamp()` on PostgreSQL and `FROM_UNIXTIME()` on MySQL both resolve in
// the session zone, while SQLite's `unixepoch` modifier is unconditionally UTC:
// on a server whose zone is not UTC the same row landed in different days on
// different engines. Verified: at session zone +09:00 both engines bucketed
// epoch second 1767225540 as 2026-01-01, where UTC is 2025-12-31. The forms
// below build the timestamp from a zone-free epoch literal instead, so every
// engine agrees on the UTC day.
//
// Parameters:
//   - db: the handle the query will run on; its dialector names the engine.
//
// Return values:
//   - string: the aliased `day` select expression.
func dayAggregationSelect(db *gorm.DB) string {
	switch dialectName(db) {
	case "postgres":
		return "TO_CHAR(TIMESTAMP 'epoch' + created_at * INTERVAL '1 second', 'YYYY-MM-DD') as day"
	case "mysql":
		return "DATE_FORMAT(DATE_ADD('1970-01-01', INTERVAL created_at SECOND), '%Y-%m-%d') as day"
	default:
		return "strftime('%Y-%m-%d', datetime(created_at, 'unixepoch')) as day"
	}
}

// SearchToolLogsByDayAndTool returns per-day, per-tool aggregates of tool
// invocation logs (Type == LogTypeTool). request_count is the number of
// invocations (one log row per invocation) and quota is the sum of the
// charged quota.
func SearchToolLogsByDayAndTool(userId, start, endExclusive int) ([]*dto.ToolLogStatistic, error) {
	return SearchToolLogsByDayAndToolWithContext(context.Background(), userId, start, endExclusive)
}

// SearchToolLogsByDayAndToolWithContext returns per-day tool aggregates using ctx.
//
// Parameters: ctx scopes the database query; userId, start and endExclusive select the window.
// Return values: the aggregate rows and a wrapped query error.
func SearchToolLogsByDayAndToolWithContext(ctx context.Context, userId, start, endExclusive int) ([]*dto.ToolLogStatistic, error) {
	groupSelect := dayAggregationSelect(LOG_DB)

	var query string
	var args []any

	if userId == 0 {
		query = `
			SELECT ` + groupSelect + `,
			COALESCE(model_name, '') as tool_name,
			count(1) as request_count,
			COALESCE(sum(quota), 0) as quota
			FROM logs
			WHERE type = ?
			AND created_at >= ? AND created_at < ?
			GROUP BY day, tool_name
			ORDER BY day, tool_name
		`
		args = []any{LogTypeTool, start, endExclusive}
	} else {
		query = `
			SELECT ` + groupSelect + `,
			COALESCE(model_name, '') as tool_name,
			count(1) as request_count,
			COALESCE(sum(quota), 0) as quota
			FROM logs
			WHERE type = ?
			AND user_id = ?
			AND created_at >= ? AND created_at < ?
			GROUP BY day, tool_name
			ORDER BY day, tool_name
		`
		args = []any{LogTypeTool, userId, start, endExclusive}
	}

	var stats []*dto.ToolLogStatistic
	if err := LOG_DB.WithContext(ctx).Raw(query, args...).Scan(&stats).Error; err != nil {
		return nil, errors.Wrap(err, "search tool logs by day and tool")
	}
	return stats, nil
}

// SearchToolLogsByDayAndUser returns per-day, per-user aggregates of tool
// invocation logs (Type == LogTypeTool).
func SearchToolLogsByDayAndUser(userId, start, endExclusive int) ([]*dto.ToolLogStatisticByUser, error) {
	return SearchToolLogsByDayAndUserWithContext(context.Background(), userId, start, endExclusive)
}

// SearchToolLogsByDayAndUserWithContext returns per-day tool user aggregates using ctx.
//
// Parameters: ctx scopes the database query; userId, start and endExclusive select the window.
// Return values: the aggregate rows and a wrapped query error.
func SearchToolLogsByDayAndUserWithContext(ctx context.Context, userId, start, endExclusive int) ([]*dto.ToolLogStatisticByUser, error) {
	groupSelect := dayAggregationSelect(LOG_DB)

	var query string
	var args []any

	if userId == 0 {
		query = `
			SELECT ` + groupSelect + `,
			COALESCE(username, '') as username,
			user_id,
			COALESCE(user_uuid, '') as user_uuid,
			count(1) as request_count,
			COALESCE(sum(quota), 0) as quota
			FROM logs
			WHERE type = ?
			AND created_at >= ? AND created_at < ?
			GROUP BY day, username, user_id, user_uuid
			ORDER BY day, username, user_id
		`
		args = []any{LogTypeTool, start, endExclusive}
	} else {
		query = `
			SELECT ` + groupSelect + `,
			COALESCE(username, '') as username,
			user_id,
			COALESCE(user_uuid, '') as user_uuid,
			count(1) as request_count,
			COALESCE(sum(quota), 0) as quota
			FROM logs
			WHERE type = ?
			AND user_id = ?
			AND created_at >= ? AND created_at < ?
			GROUP BY day, username, user_id, user_uuid
			ORDER BY day, username, user_id
		`
		args = []any{LogTypeTool, userId, start, endExclusive}
	}

	var stats []*dto.ToolLogStatisticByUser
	if err := LOG_DB.WithContext(ctx).Raw(query, args...).Scan(&stats).Error; err != nil {
		return nil, errors.Wrap(err, "search tool logs by day and user")
	}
	return stats, nil
}

// SearchToolLogsByDayAndToken returns per-day, per-token aggregates of tool
// invocation logs (Type == LogTypeTool).
func SearchToolLogsByDayAndToken(userId, start, endExclusive int) ([]*dto.ToolLogStatisticByToken, error) {
	return SearchToolLogsByDayAndTokenWithContext(context.Background(), userId, start, endExclusive)
}

// SearchToolLogsByDayAndTokenWithContext returns per-day tool token aggregates using ctx.
//
// Parameters: ctx scopes the database query; userId, start and endExclusive select the window.
// Return values: the aggregate rows and a wrapped query error.
func SearchToolLogsByDayAndTokenWithContext(ctx context.Context, userId, start, endExclusive int) ([]*dto.ToolLogStatisticByToken, error) {
	groupSelect := dayAggregationSelect(LOG_DB)

	var query string
	var args []any

	if userId == 0 {
		query = `
			SELECT ` + groupSelect + `,
			COALESCE(username, '') as username,
			user_id,
			COALESCE(user_uuid, '') as user_uuid,
			COALESCE(token_name, '') as token_name,
			count(1) as request_count,
			COALESCE(sum(quota), 0) as quota
			FROM logs
			WHERE type = ?
			AND created_at >= ? AND created_at < ?
			GROUP BY day, username, user_id, user_uuid, token_name
			ORDER BY day, username, user_id, token_name
		`
		args = []any{LogTypeTool, start, endExclusive}
	} else {
		query = `
			SELECT ` + groupSelect + `,
			COALESCE(username, '') as username,
			user_id,
			COALESCE(user_uuid, '') as user_uuid,
			COALESCE(token_name, '') as token_name,
			count(1) as request_count,
			COALESCE(sum(quota), 0) as quota
			FROM logs
			WHERE type = ?
			AND user_id = ?
			AND created_at >= ? AND created_at < ?
			GROUP BY day, username, user_id, user_uuid, token_name
			ORDER BY day, username, user_id, token_name
		`
		args = []any{LogTypeTool, userId, start, endExclusive}
	}

	var stats []*dto.ToolLogStatisticByToken
	if err := LOG_DB.WithContext(ctx).Raw(query, args...).Scan(&stats).Error; err != nil {
		return nil, errors.Wrap(err, "search tool logs by day and token")
	}
	return stats, nil
}

// SearchLogsByDayAndModel returns per-day, per-model aggregates for logs in the
// half-open timestamp range [start, endExclusive). `start` and `endExclusive`
// are Unix seconds.
func SearchLogsByDayAndModel(userId, start, endExclusive int) (LogStatistics []*dto.LogStatistic, err error) {
	return SearchLogsByDayAndModelWithContext(context.Background(), userId, start, endExclusive)
}

// SearchLogsByDayAndModelWithContext returns per-day model aggregates using ctx.
//
// Parameters: ctx scopes the database query; userId, start and endExclusive select the window.
// Return values: the aggregate rows and a wrapped query error.
func SearchLogsByDayAndModelWithContext(ctx context.Context, userId, start, endExclusive int) (LogStatistics []*dto.LogStatistic, err error) {
	groupSelect := dayAggregationSelect(LOG_DB)

	// If userId is 0, query all users (site-wide statistics)
	var query string
	var args []any

	// We switch to explicit >= start AND < endExclusive to avoid relying on BETWEEN inclusive semantics.
	if userId == 0 {
		query = `
			SELECT ` + groupSelect + `,
			model_name, count(1) as request_count,
			sum(quota) as quota,
			sum(prompt_tokens) as prompt_tokens,
			sum(completion_tokens) as completion_tokens,
			sum(cached_prompt_tokens) as cached_prompt_tokens,
			sum(CASE WHEN cached_prompt_tokens > 0 THEN 1 ELSE 0 END) as cache_hit_count,
			sum(CASE WHEN cached_prompt_tokens > 0 THEN quota ELSE 0 END) as cache_hit_quota
			FROM logs
			WHERE type=2
			AND created_at >= ? AND created_at < ?
			GROUP BY day, model_name
			ORDER BY day, model_name
		`
		args = []any{start, endExclusive}
	} else {
		query = `
			SELECT ` + groupSelect + `,
			model_name, count(1) as request_count,
			sum(quota) as quota,
			sum(prompt_tokens) as prompt_tokens,
			sum(completion_tokens) as completion_tokens,
			sum(cached_prompt_tokens) as cached_prompt_tokens,
			sum(CASE WHEN cached_prompt_tokens > 0 THEN 1 ELSE 0 END) as cache_hit_count,
			sum(CASE WHEN cached_prompt_tokens > 0 THEN quota ELSE 0 END) as cache_hit_quota
			FROM logs
			WHERE type=2
			AND user_id= ?
			AND created_at >= ? AND created_at < ?
			GROUP BY day, model_name
			ORDER BY day, model_name
		`
		args = []any{userId, start, endExclusive}
	}

	err = LOG_DB.WithContext(ctx).Raw(query, args...).Scan(&LogStatistics).Error
	if err != nil {
		return nil, errors.Wrap(err, "search logs by day and model")
	}
	return LogStatistics, nil
}

// SearchLogsByDayAndUser returns per-day, per-user aggregates for logs within
// the half-open timestamp range [start, endExclusive).
func SearchLogsByDayAndUser(userId, start, endExclusive int) ([]*dto.LogStatisticByUser, error) {
	return SearchLogsByDayAndUserWithContext(context.Background(), userId, start, endExclusive)
}

// SearchLogsByDayAndUserWithContext returns per-day user aggregates using ctx.
//
// Parameters: ctx scopes the database query; userId, start and endExclusive select the window.
// Return values: the aggregate rows and a wrapped query error.
func SearchLogsByDayAndUserWithContext(ctx context.Context, userId, start, endExclusive int) ([]*dto.LogStatisticByUser, error) {
	groupSelect := dayAggregationSelect(LOG_DB)

	var query string
	var args []any

	if userId == 0 {
		query = `
			SELECT ` + groupSelect + `,
			username, user_id, COALESCE(user_uuid, '') as user_uuid,
			count(1) as request_count,
			sum(quota) as quota,
			sum(prompt_tokens) as prompt_tokens,
			sum(completion_tokens) as completion_tokens,
			sum(cached_prompt_tokens) as cached_prompt_tokens,
			sum(CASE WHEN cached_prompt_tokens > 0 THEN 1 ELSE 0 END) as cache_hit_count,
			sum(CASE WHEN cached_prompt_tokens > 0 THEN quota ELSE 0 END) as cache_hit_quota
			FROM logs
			WHERE type=2
			AND created_at >= ? AND created_at < ?
			GROUP BY day, username, user_id, user_uuid
			ORDER BY day, username
		`
		args = []any{start, endExclusive}
	} else {
		query = `
			SELECT ` + groupSelect + `,
			username, user_id, COALESCE(user_uuid, '') as user_uuid,
			count(1) as request_count,
			sum(quota) as quota,
			sum(prompt_tokens) as prompt_tokens,
			sum(completion_tokens) as completion_tokens,
			sum(cached_prompt_tokens) as cached_prompt_tokens,
			sum(CASE WHEN cached_prompt_tokens > 0 THEN 1 ELSE 0 END) as cache_hit_count,
			sum(CASE WHEN cached_prompt_tokens > 0 THEN quota ELSE 0 END) as cache_hit_quota
			FROM logs
			WHERE type=2
			AND user_id = ?
			AND created_at >= ? AND created_at < ?
			GROUP BY day, username, user_id, user_uuid
			ORDER BY day, username
		`
		args = []any{userId, start, endExclusive}
	}

	var stats []*dto.LogStatisticByUser
	err := LOG_DB.WithContext(ctx).Raw(query, args...).Scan(&stats).Error
	if err != nil {
		return nil, errors.Wrap(err, "search logs by day and user")
	}
	return stats, nil
}

// SearchLogsByDayAndToken returns per-day, per-token aggregates (scoped by
// username to disambiguate tokens with identical names) for the half-open
// range [start, endExclusive).
func SearchLogsByDayAndToken(userId, start, endExclusive int) ([]*dto.LogStatisticByToken, error) {
	return SearchLogsByDayAndTokenWithContext(context.Background(), userId, start, endExclusive)
}

// SearchLogsByDayAndTokenWithContext returns per-day token aggregates using ctx.
//
// Parameters: ctx scopes the database query; userId, start and endExclusive select the window.
// Return values: the aggregate rows and a wrapped query error.
func SearchLogsByDayAndTokenWithContext(ctx context.Context, userId, start, endExclusive int) ([]*dto.LogStatisticByToken, error) {
	groupSelect := dayAggregationSelect(LOG_DB)

	var query string
	var args []any

	if userId == 0 {
		query = `
			SELECT ` + groupSelect + `,
			COALESCE(token_name, '') as token_name,
			username, user_id, COALESCE(user_uuid, '') as user_uuid,
			count(1) as request_count,
			sum(quota) as quota,
			sum(prompt_tokens) as prompt_tokens,
			sum(completion_tokens) as completion_tokens,
			sum(cached_prompt_tokens) as cached_prompt_tokens,
			sum(CASE WHEN cached_prompt_tokens > 0 THEN 1 ELSE 0 END) as cache_hit_count,
			sum(CASE WHEN cached_prompt_tokens > 0 THEN quota ELSE 0 END) as cache_hit_quota
			FROM logs
			WHERE type=2
			AND created_at >= ? AND created_at < ?
			GROUP BY day, token_name, username, user_id, user_uuid
			ORDER BY day, username, token_name
		`
		args = []any{start, endExclusive}
	} else {
		query = `
			SELECT ` + groupSelect + `,
			COALESCE(token_name, '') as token_name,
			username, user_id, COALESCE(user_uuid, '') as user_uuid,
			count(1) as request_count,
			sum(quota) as quota,
			sum(prompt_tokens) as prompt_tokens,
			sum(completion_tokens) as completion_tokens,
			sum(cached_prompt_tokens) as cached_prompt_tokens,
			sum(CASE WHEN cached_prompt_tokens > 0 THEN 1 ELSE 0 END) as cache_hit_count,
			sum(CASE WHEN cached_prompt_tokens > 0 THEN quota ELSE 0 END) as cache_hit_quota
			FROM logs
			WHERE type=2
			AND user_id = ?
			AND created_at >= ? AND created_at < ?
			GROUP BY day, token_name, username, user_id, user_uuid
			ORDER BY day, username, token_name
		`
		args = []any{userId, start, endExclusive}
	}

	var stats []*dto.LogStatisticByToken
	err := LOG_DB.WithContext(ctx).Raw(query, args...).Scan(&stats).Error
	if err != nil {
		return nil, errors.Wrap(err, "search logs by day and token")
	}
	return stats, nil
}

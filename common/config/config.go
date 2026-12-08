// Package config provides centralized configuration management for one-api.
//
// This file defines all environment variables and runtime configuration options
// used throughout the application. Variables are organized into logical groups
// based on their functionality. Each group contains a header comment explaining
// its purpose and usage context.
//
// # Environment Variable Loading
//
// Environment variables are loaded at package initialization time using the
// env helper package. Default values are provided for all variables to ensure
// the application can start with minimal configuration.
//
// # Configuration Groups
//
// The configuration is organized into the following groups:
//   - Server Configuration: Core server settings (port, mode, node type)
//   - Session & Cookie Security: Authentication session management
//   - Database Configuration: Primary and logging database settings
//   - Redis Configuration: Cache and distributed state settings
//   - API Format Detection: Automatic request format handling
//   - Channel Management: Upstream provider channel settings
//   - Rate Limiting: Request throttling at various levels
//   - Billing & Quota: Token consumption and quota management
//   - Relay & Timeout: Upstream request handling
//   - Batch Update System: Background usage aggregation
//   - Metrics & Monitoring: Prometheus and health monitoring
//   - Logging Configuration: Log rotation and retention
//   - Proxy Configuration: HTTP proxy settings for requests
//   - Provider-Specific Settings: Gemini, OpenRouter, etc.
//   - UI & Theme: Frontend appearance settings
//   - Token & API Key: Token generation settings
//   - Testing Configuration: Smoke test settings
//   - Runtime Variables: Dynamic settings modified at runtime
//   - Authentication Providers: Login method configurations
//   - Email Configuration: SMTP and email settings
//   - Push Notifications: External notification settings
//   - Security Features: Turnstile and related security
//   - User Quota Settings: Registration and referral quotas
package config

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Laisky/one-api/common/env"
)

// =============================================================================
// SERVER CONFIGURATION
// =============================================================================
// Core server settings that control how the one-api process runs, including
// the HTTP server port, Gin framework mode, and cluster node type.
// These settings are typically configured once at deployment time.

var (
	// ServerPort overrides the --port flag when running inside container or
	// PaaS environments. When set, the HTTP server listens on this port instead
	// of the command-line argument.
	//
	// Environment variable: PORT
	// Default: "" (uses command-line --port flag, typically 3000)
	// Example: "8080", "3000"
	ServerPort = strings.TrimSpace(env.String("PORT", ""))

	// GinMode controls the Gin HTTP framework's operating mode.
	// Use "release" for production deployments to disable debug features.
	//
	// Environment variable: GIN_MODE
	// Default: "release"
	// Allowed values: "debug", "release", "test"
	GinMode = strings.TrimSpace(env.String("GIN_MODE", "release"))

	// IsMasterNode determines whether this process should serve the web UI.
	// In multi-node deployments, only master nodes serve the dashboard while
	// slave nodes handle only API traffic.
	//
	// Environment variable: NODE_TYPE
	// Default: true (master node)
	// Set to "slave" to disable dashboard serving
	IsMasterNode = !strings.EqualFold(env.String("NODE_TYPE", ""), "slave")

	// ShutdownTimeoutSec specifies the graceful shutdown timeout for the HTTP
	// server and background workers. During shutdown, the server stops accepting
	// new requests and waits up to this duration for in-flight requests to complete.
	//
	// Environment variable: SHUTDOWN_TIMEOUT
	// Default: 360 (6 minutes)
	// Unit: seconds
	ShutdownTimeoutSec = env.Int("SHUTDOWN_TIMEOUT", 360)

	// FrontendBaseURL redirects dashboard traffic to an external frontend.
	// Useful when hosting the UI separately from the API server.
	// Follower/slave nodes ignore this setting.
	//
	// Environment variable: FRONTEND_BASE_URL
	// Default: "" (serve embedded frontend)
	// Example: "https://dashboard.example.com"
	FrontendBaseURL = strings.TrimSuffix(strings.TrimSpace(env.String("FRONTEND_BASE_URL", "")), "/")

	// MaxItemsPerPage caps paginated API and UI responses to keep database
	// queries predictable and prevent excessive memory usage.
	//
	// Environment variable: MAX_ITEMS_PER_PAGE
	// Default: 100
	// Range: positive integer
	MaxItemsPerPage = env.Int("MAX_ITEMS_PER_PAGE", 100)

	// TokenTransactionsMaxHistory caps the maximum number of historical
	// transactions retrievable for a token via the API.
	//
	// Environment variable: TOKEN_TRANSACTIONS_MAX_HISTORY
	// Default: 1000
	// Range: positive integer
	TokenTransactionsMaxHistory = env.Int("TOKEN_TRANSACTIONS_MAX_HISTORY", 1000)
)

// =============================================================================
// SESSION & COOKIE SECURITY
// =============================================================================
// Settings that control user session management, including session encryption
// and cookie behavior. These settings are critical for security and should be
// configured appropriately for production deployments.

var (
	// SessionSecretEnvValue keeps the raw SESSION_SECRET input so other packages
	// can warn about placeholder values. This is the unprocessed environment value.
	//
	// Environment variable: SESSION_SECRET
	// Default: "" (will generate random secret)
	SessionSecretEnvValue = strings.TrimSpace(env.String("SESSION_SECRET", ""))

	// SessionSecret stores the effective session secret used for encrypting
	// session data. When the provided secret is absent or has an unsupported
	// length (not 16, 24, or 32 bytes), it is replaced with a random secret
	// or hashed to a 32-byte base64 token in init().
	//
	// IMPORTANT: Set a stable secret in production to preserve sessions across restarts.
	//
	// Environment variable: SESSION_SECRET
	// Default: randomly generated 32-byte base64 string
	// Recommended lengths: 16, 24, or 32 bytes
	SessionSecret = SessionSecretEnvValue

	// CookieMaxAgeHours controls how long session cookies stay valid.
	// The value is interpreted in hours by the session store.
	// Users will need to re-authenticate after this period.
	//
	// Environment variable: COOKIE_MAXAGE_HOURS
	// Default: 168 (7 days)
	// Unit: hours
	CookieMaxAgeHours = env.Int("COOKIE_MAXAGE_HOURS", 168)

	// EnableCookieSecure forces the browser to send session cookies only over
	// HTTPS. Defaults to `true` because that is what production deployments
	// must use — without it, Safari/iOS Chrome may evict the cookie under ITP
	// while `localStorage` survives, producing repeated logout/redirect cycles
	// on mobile even when the site is served over HTTPS.
	//
	// Local HTTP development should explicitly set ENABLE_COOKIE_SECURE=false.
	// Tying the flag to DEBUG was considered and rejected: operators sometimes
	// enable DEBUG in production for log verbosity during incident response,
	// and the cookie posture must not change in that case.
	//
	// Environment variable: ENABLE_COOKIE_SECURE
	// Default: true
	// Allowed values: true, false
	EnableCookieSecure = env.Bool("ENABLE_COOKIE_SECURE", true)
)

// =============================================================================
// WEBAUTHN / PASSKEY CONFIGURATION
// =============================================================================
// Settings for WebAuthn (Passkey) authentication.  The Relying Party (RP)
// values must match the domain that serves the login page.

var (
	// WebAuthnRPID is the Relying Party Identifier, typically the domain
	// name without port (e.g. "example.com").  When empty the RP ID is
	// derived from ServerAddress at runtime.
	//
	// Environment variable: WEBAUTHN_RP_ID
	// Default: "" (derived from ServerAddress)
	WebAuthnRPID = strings.TrimSpace(env.String("WEBAUTHN_RP_ID", ""))

	// WebAuthnRPOrigins lists the allowed origins for WebAuthn ceremonies,
	// comma-separated (e.g. "https://example.com,https://www.example.com").
	// When empty the origin is derived from ServerAddress at runtime.
	//
	// Environment variable: WEBAUTHN_RP_ORIGINS
	// Default: "" (derived from ServerAddress)
	WebAuthnRPOrigins = strings.TrimSpace(env.String("WEBAUTHN_RP_ORIGINS", ""))
)

// =============================================================================
// DATABASE CONFIGURATION
// =============================================================================
// Settings for the primary database and optional logging database connections.
// One-api supports both MySQL/PostgreSQL (via SQL_DSN) and SQLite (via SQLITE_PATH).
// Connection pool settings should be tuned based on expected load.

var (
	// SQLDSN provides the primary database DSN (Data Source Name).
	// When empty, SQLite is used with the path specified by SQLITE_PATH.
	// For MySQL/PostgreSQL, provide a full connection string.
	//
	// Environment variable: SQL_DSN
	// Default: "" (uses SQLite)
	// MySQL example: "user:password@tcp(localhost:3306)/oneapi?charset=utf8mb4&parseTime=True&loc=Local"
	// PostgreSQL example: "host=localhost user=postgres password=secret dbname=oneapi port=5432 sslmode=disable"
	SQLDSN = strings.TrimSpace(env.String("SQL_DSN", ""))

	// SQLitePath specifies the SQLite database file path when SQL_DSN is absent.
	// The file will be created if it doesn't exist.
	//
	// Environment variable: SQLITE_PATH
	// Default: "one-api.db"
	// Example: "/var/lib/one-api/data.db"
	SQLitePath = env.String("SQLITE_PATH", "one-api.db")

	// SQLiteBusyTimeout configures SQLite busy timeout to mitigate locking errors
	// during concurrent access. Higher values reduce lock errors but increase latency.
	//
	// Environment variable: SQLITE_BUSY_TIMEOUT
	// Default: 10000 (10 seconds) — long enough to absorb write bursts without
	// surfacing transient lock errors; pairs with WAL journaling and the
	// sqlite_retry helper for production-grade resilience.
	// Unit: milliseconds
	SQLiteBusyTimeout = env.Int("SQLITE_BUSY_TIMEOUT", 10000)

	// SQLMaxIdleConns controls the primary database pool's idle connection count.
	// The default targets one instance serving about 100 requests per second
	// while limiting the memory retained by idle database backends.
	//
	// Environment variable: SQL_MAX_IDLE_CONNS
	// Default: 10
	SQLMaxIdleConns = env.Int("SQL_MAX_IDLE_CONNS", defaultSQLMaxIdleConns)

	// SQLMaxOpenConns controls the primary database pool's maximum open connections.
	// The default provides burst headroom for short database operations without
	// allowing one pool to consume a typical PostgreSQL server's entire capacity.
	//
	// Environment variable: SQL_MAX_OPEN_CONNS
	// Default: 50
	SQLMaxOpenConns = env.Int("SQL_MAX_OPEN_CONNS", defaultSQLMaxOpenConns)

	// SQLMaxLifetimeSeconds sets how long database connections live before being
	// recycled. Helps balance connection freshness with connection setup overhead.
	//
	// Environment variable: SQL_MAX_LIFETIME
	// Default: 300 (5 minutes)
	// Unit: seconds
	SQLMaxLifetimeSeconds = env.Int("SQL_MAX_LIFETIME", defaultSQLMaxLifetimeSeconds)

	// LogSQLDSN overrides the DSN used for the logging database.
	// Useful for separating high-volume logging writes from transactional data.
	// Falls back to SQL_DSN when empty.
	//
	// Environment variable: LOG_SQL_DSN
	// Default: "" (uses SQL_DSN)
	LogSQLDSN = env.String("LOG_SQL_DSN", "")
)

// =============================================================================
// REDIS CONFIGURATION
// =============================================================================
// Redis is used for distributed caching, rate limiting, and session storage
// in multi-node deployments. When Redis is not configured, the application
// falls back to in-memory caching (suitable for single-node deployments).

var (
	// RedisConnString defines the Redis connection string.
	// Leaving it empty disables Redis features and uses in-memory alternatives.
	//
	// Environment variable: REDIS_CONN_STRING
	// Default: "" (Redis disabled)
	// Standalone example: "localhost:6379"
	// With database: "localhost:6379/0"
	RedisConnString = strings.TrimSpace(env.String("REDIS_CONN_STRING", ""))

	// RedisMasterName enables Redis Sentinel/Cluster discovery when provided.
	// Use this for high-availability Redis deployments.
	//
	// Environment variable: REDIS_MASTER_NAME
	// Default: "" (standalone mode)
	// Example: "mymaster"
	RedisMasterName = strings.TrimSpace(env.String("REDIS_MASTER_NAME", ""))

	// RedisPassword supplies the Redis authentication password when required.
	//
	// Environment variable: REDIS_PASSWORD
	// Default: "" (no authentication)
	RedisPassword = env.String("REDIS_PASSWORD", "")

	// MemoryCacheEnabled forces the in-process cache to stay enabled even with Redis.
	// Useful for reducing Redis load with a local cache layer.
	//
	// Environment variable: MEMORY_CACHE_ENABLED
	// Default: false
	MemoryCacheEnabled = env.Bool("MEMORY_CACHE_ENABLED", false)

	// RateLimitKeyExpirationDuration controls how long Redis keys for rate limiting
	// remain valid. Should be longer than the longest rate limit window.
	RateLimitKeyExpirationDuration = 20 * time.Minute
)

// =============================================================================
// DEBUG CONFIGURATION
// =============================================================================
// Settings for development and debugging. These should generally be disabled
// in production for security and performance reasons.

var (
	// DebugEnabled toggles verbose structured logging when DEBUG=true.
	// Adds detailed request/response logging useful for troubleshooting.
	//
	// Environment variable: DEBUG
	// Default: false
	// WARNING: May log sensitive information; disable in production
	DebugEnabled = env.Bool("DEBUG", false)

	// DebugSQLEnabled toggles per-query SQL logging when DEBUG_SQL=true.
	// Useful for debugging database queries but generates high log volume.
	//
	// Environment variable: DEBUG_SQL
	// Default: false
	// WARNING: High log volume; disable in production
	DebugSQLEnabled = env.Bool("DEBUG_SQL", false)
)

// =============================================================================
// API FORMAT DETECTION
// =============================================================================
// One-api supports multiple API formats (ChatCompletion, Response API, Claude
// Messages). These settings control automatic format detection and handling
// when clients send requests to incorrect endpoints.

var (
	// AutoDetectAPIFormat enables automatic detection of API request format when
	// a client sends a request to an incorrect endpoint (e.g., Response API format
	// to /v1/chat/completions). This provides seamless compatibility with
	// misbehaving clients.
	//
	// Environment variable: AUTO_DETECT_API_FORMAT
	// Default: true
	AutoDetectAPIFormat = env.Bool("AUTO_DETECT_API_FORMAT", true)

	// AutoDetectAPIFormatAction specifies the action when a format mismatch is detected.
	//
	// Environment variable: AUTO_DETECT_API_FORMAT_ACTION
	// Default: "transparent"
	// Allowed values:
	//   - "transparent": process the request transparently in the correct format
	//   - "redirect": return a 302 redirect to the correct endpoint
	AutoDetectAPIFormatAction = strings.ToLower(strings.TrimSpace(env.String("AUTO_DETECT_API_FORMAT_ACTION", "transparent")))
)

// =============================================================================
// RESPONSE STATE (STATEFUL RESPONSES)
// =============================================================================
// Settings for the gateway-owned Responses state layer, which virtualizes
// response/conversation IDs, hydrates previous_response_id / conversation
// selectors before conversion, and stores an encrypted lossless item ledger.
// The feature is OFF by default and refuses to enable without a healthy Redis
// backend and a stable, explicitly configured encryption key. When disabled,
// one-api behaves exactly as before (proposal row O01).

var (
	// ResponseStateEnabled turns on the gateway state layer. It is validated at
	// startup and forced back off when Redis is unavailable or no stable
	// encryption key is configured.
	//
	// When RESPONSE_STATE_ENABLED is not set explicitly, the state layer
	// auto-enables at startup once both prerequisites are present: a stable
	// RESPONSE_STATE_ENCRYPTION_KEYS and a healthy Redis. Setting the variable
	// explicitly (true or false) always overrides that default. Either way, one
	// INFO line at startup reports the resolved state and the reason.
	//
	// Environment variable: RESPONSE_STATE_ENABLED
	// Default: false, or true when Redis + RESPONSE_STATE_ENCRYPTION_KEYS are set
	ResponseStateEnabled = env.Bool("RESPONSE_STATE_ENABLED", false)

	// ResponseStateShadow computes hydration/portability without altering the
	// upstream payload or routing, emitting mismatch metrics only (row O02).
	//
	// Environment variable: RESPONSE_STATE_SHADOW
	// Default: false
	ResponseStateShadow = env.Bool("RESPONSE_STATE_SHADOW", false)

	// ResponseStateAllowlist restricts gateway state behavior to a comma-separated
	// set of user IDs, token IDs, or channel IDs (row O03). Empty means all when
	// the feature is enabled.
	//
	// Environment variable: RESPONSE_STATE_ALLOWLIST
	// Default: "" (all)
	ResponseStateAllowlist = strings.TrimSpace(env.String("RESPONSE_STATE_ALLOWLIST", ""))

	// ResponseStateLegacyPassthrough is retained for configuration compatibility.
	// It never bypasses owner-scoped lookup: unknown IDs are not forwarded, and
	// unavailable ownership storage causes object operations to fail closed.
	//
	// Environment variable: RESPONSE_STATE_LEGACY_PASSTHROUGH
	// Default: false
	ResponseStateLegacyPassthrough = env.Bool("RESPONSE_STATE_LEGACY_PASSTHROUGH", false)

	// ResponseStateEncryptionKeys carries the versioned AES-256 keys used to
	// encrypt state payloads before Redis storage, newest first, as
	// "<version>:<base64-key>" entries separated by commas or whitespace.
	//
	// When this is empty but SESSION_SECRET was set EXPLICITLY by the operator
	// (SessionSecretEnvValue), the encryption key is derived from SESSION_SECRET
	// instead. This is safe only because an explicitly configured SESSION_SECRET is
	// stable across restarts; an AUTO-GENERATED per-boot SESSION_SECRET is never
	// used, because it would orphan durable ciphertext after a restart (Section 5.4).
	//
	// Environment variable: RESPONSE_STATE_ENCRYPTION_KEYS
	// Default: "" (falls back to an explicit SESSION_SECRET; else feature cannot enable)
	ResponseStateEncryptionKeys = strings.TrimSpace(env.String("RESPONSE_STATE_ENCRYPTION_KEYS", ""))

	// State limit knobs (rows L01-L05). A non-positive value disables that bound.
	ResponseStateMaxChainDepth     = env.Int("RESPONSE_STATE_MAX_CHAIN_DEPTH", 64)
	ResponseStateMaxItemCount      = env.Int("RESPONSE_STATE_MAX_ITEM_COUNT", 2048)
	ResponseStateMaxRecordBytes    = env.Int("RESPONSE_STATE_MAX_RECORD_BYTES", 8<<20)
	ResponseStateMaxHydratedBytes  = env.Int("RESPONSE_STATE_MAX_HYDRATED_BYTES", 32<<20)
	ResponseStateMaxHydratedTokens = env.Int("RESPONSE_STATE_MAX_HYDRATED_TOKENS", 1_000_000)

	// ResponseStateResponseTTLDays is the default lifetime of a stored response
	// node. Conversations do not inherit this TTL (rows S02, S03).
	//
	// Environment variable: RESPONSE_STATE_RESPONSE_TTL_DAYS
	// Default: 30
	ResponseStateResponseTTLDays = env.Int("RESPONSE_STATE_RESPONSE_TTL_DAYS", 30)

	// Per-user aggregate governance caps (rows L06-L10). They bound the state a
	// single authenticated user can accumulate so an abusive token cannot grow
	// gateway state without bound (the state Redis runs `noeviction`, so these
	// caps and TTLs are the operative bound). A non-positive value disables that
	// particular cap. When the feature is disabled the caps are inert (row L05).

	// ResponseStateMaxResponsesPerUser bounds the number of stored response
	// records one user may retain. On overflow the user's OLDEST records are
	// pruned first (TTL+LRU); an evicted parent then degrades to the standard
	// previous_response_not_found contract (row L06). 0 disables the cap.
	//
	// Environment variable: RESPONSE_STATE_MAX_RESPONSES_PER_USER
	// Default: 20000
	ResponseStateMaxResponsesPerUser = env.Int("RESPONSE_STATE_MAX_RESPONSES_PER_USER", 20000)

	// ResponseStateMaxConversationsPerUser bounds the number of active
	// conversations one user may hold. Creating beyond the cap fails with
	// state_limit_exceeded (413); existing conversations are unaffected. Silent
	// conversation eviction is forbidden — it corrupts continuation semantics
	// (row L07). 0 disables the cap.
	//
	// Environment variable: RESPONSE_STATE_MAX_CONVERSATIONS_PER_USER
	// Default: 2000
	ResponseStateMaxConversationsPerUser = env.Int("RESPONSE_STATE_MAX_CONVERSATIONS_PER_USER", 2000)

	// ResponseStateConversationIdleTTLDays is the idle time-to-live for a
	// conversation. Expiration is SLIDING: every read or append refreshes it, so
	// only an abandoned conversation expires. The next access to an expired
	// conversation returns conversation_not_found (row L08). 0 retains a
	// conversation until explicit deletion (today's S03 default).
	//
	// Environment variable: RESPONSE_STATE_CONVERSATION_IDLE_TTL_DAYS
	// Default: 0 (retain until explicit deletion)
	ResponseStateConversationIdleTTLDays = env.Int("RESPONSE_STATE_CONVERSATION_IDLE_TTL_DAYS", 0)
)

var (
	// ConversationRateLimitNum bounds how many gateway Conversations API calls a
	// single authenticated token may make within ConversationRateLimitDuration.
	// Conversation CRUD is a quota-free store-write path, so it must be throttled
	// before any store write to prevent a cheap unbounded-growth denial of
	// service (row L09). A non-positive value disables the limit.
	//
	// Environment variable: CONVERSATION_RATE_LIMIT
	// Default: 240
	ConversationRateLimitNum = env.Int("CONVERSATION_RATE_LIMIT", 240)

	// ConversationRateLimitDuration is the Conversations API rate-limit window in
	// seconds.
	//
	// Environment variable: CONVERSATION_RATE_LIMIT_DURATION
	// Default: 60
	ConversationRateLimitDuration = int64(env.Int("CONVERSATION_RATE_LIMIT_DURATION", 60))
)

// =============================================================================
// CHANNEL MANAGEMENT
// =============================================================================
// Settings for managing upstream provider channels, including suspension
// behavior after errors, automatic health testing, and channel disabling.
// Channels represent connections to AI providers like OpenAI, Anthropic, etc.

var (
	// ChannelSuspendSecondsFor429 defines the per-ability suspension window after
	// hitting upstream 429 (rate limiting) errors. The ability (model on channel)
	// is temporarily paused to avoid further throttling.
	//
	// Environment variable: CHANNEL_SUSPEND_SECONDS_FOR_429
	// Default: 60 seconds
	ChannelSuspendSecondsFor429 = time.Second * time.Duration(env.Int("CHANNEL_SUSPEND_SECONDS_FOR_429", 60))

	// ChannelSuspendSecondsFor5XX defines how long an ability is paused after
	// upstream 5xx (server error) failures. Prevents hammering failing providers.
	//
	// Environment variable: CHANNEL_SUSPEND_SECONDS_FOR_5XX
	// Default: 30 seconds
	ChannelSuspendSecondsFor5XX = time.Second * time.Duration(env.Int("CHANNEL_SUSPEND_SECONDS_FOR_5XX", 30))

	// ChannelSuspendSecondsForAuth defines the backoff window applied after
	// quota/auth/permission errors (e.g., invalid API key, exceeded quota).
	//
	// Environment variable: CHANNEL_SUSPEND_SECONDS_FOR_AUTH
	// Default: 60 seconds
	ChannelSuspendSecondsForAuth = time.Second * time.Duration(env.Int("CHANNEL_SUSPEND_SECONDS_FOR_AUTH", 60))

	// ChannelSuspensionSyncInterval controls how often each replica with the memory
	// cache enabled mirrors the active ability cooldowns (both the fixed and the
	// adaptive deadline, two indexed range reads in one statement) from the
	// database. A cooldown, or a lift, persisted by another replica takes effect
	// here within this interval instead of at the next full cache rebuild
	// (SYNC_FREQUENCY), which is longer than the adaptive ladder's first rungs
	// (10s, 30s). The default keeps the average unseen part of the 10s first rung
	// at 10% (worst case 20%) for one round trip per replica every 2s. Values <= 0
	// disable the mirror.
	//
	// Environment variable: CHANNEL_SUSPENSION_SYNC_SECONDS
	// Default: 2 seconds
	ChannelSuspensionSyncInterval = time.Second * time.Duration(env.Int("CHANNEL_SUSPENSION_SYNC_SECONDS", 2))

	// ChannelTestFrequencyRaw retains the raw CHANNEL_TEST_FREQUENCY input for
	// validation and documentation purposes.
	//
	// Environment variable: CHANNEL_TEST_FREQUENCY
	// Default: "" (disabled)
	ChannelTestFrequencyRaw = strings.TrimSpace(env.String("CHANNEL_TEST_FREQUENCY", ""))

	// ChannelTestFrequency triggers automatic channel health probes when greater
	// than zero. The value specifies seconds between probes.
	//
	// Environment variable: CHANNEL_TEST_FREQUENCY
	// Default: 0 (disabled)
	// Unit: seconds
	// Example: 3600 (test every hour)
	ChannelTestFrequency = func() int {
		if ChannelTestFrequencyRaw == "" {
			return 0
		}
		v, err := strconv.Atoi(ChannelTestFrequencyRaw)
		if err != nil {
			panic(fmt.Sprintf("invalid CHANNEL_TEST_FREQUENCY: %q", ChannelTestFrequencyRaw))
		}
		if v < 0 {
			return 0
		}
		return v
	}()

	// ChannelDisableThreshold is the channel-test RESPONSE TIME limit, in seconds.
	// A channel whose health check takes longer than this is disabled even when the
	// probe itself succeeded (see controller.testChannels). It is NOT a failure
	// ratio: the failure-rate mechanism is MetricSuccessRateThreshold, consumed by
	// monitor/metric.go. A value of 0 disables the latency check entirely.
	//
	// Runtime variable (set via admin UI)
	// Default: 5.0 seconds
	ChannelDisableThreshold = 5.0

	// AutomaticDisableChannelEnabled enables automatic channel disabling when a
	// health check fails with a credential, quota or permission error, when the
	// upstream cannot be reached, or when it exceeds ChannelDisableThreshold.
	// Channels skipped by the health check are never auto-disabled.
	//
	// Runtime variable (set via admin UI)
	// Default: false
	AutomaticDisableChannelEnabled = false

	// AutomaticEnableChannelEnabled re-enables channels automatically when
	// their health recovers and they pass health checks.
	//
	// Runtime variable (set via admin UI)
	// Default: false
	AutomaticEnableChannelEnabled = false

	// SyncFrequency controls how frequently option/channel caches refresh from
	// the database. Set to 0 to disable automatic syncing.
	//
	// Environment variable: SYNC_FREQUENCY
	// Default: 120 (2 minutes)
	// Unit: seconds
	SyncFrequency = env.Int("SYNC_FREQUENCY", 2*60)
)

// =============================================================================
// RATE LIMITING
// =============================================================================
// Rate limiting settings protect the service from abuse and ensure fair usage.
// Different limits apply to different endpoint types (API, web UI, relay).
// Rate limits use sliding window counters in Redis (or memory if Redis unavailable).

var (
	// RateLimitDisabled turns off ALL rate limiting (global web/API/relay,
	// critical, upload/download, per-channel, low-balance relay, and TOTP) when
	// RATE_LIMIT_DISABLED=true. This is a behavioral toggle intended for local
	// development and tests; it is deliberately independent of DEBUG so that
	// DEBUG only affects logging and never changes runtime behavior.
	//
	// Environment variable: RATE_LIMIT_DISABLED
	// Default: false
	// WARNING: never enable in production; it removes all abuse protection.
	RateLimitDisabled = env.Bool("RATE_LIMIT_DISABLED", false)

	// GlobalApiRateLimitNum bounds the number of REST API requests per IP
	// within the GlobalApiRateLimitDuration window.
	//
	// Environment variable: GLOBAL_API_RATE_LIMIT
	// Default: 480 requests per 3 minutes
	GlobalApiRateLimitNum = env.Int("GLOBAL_API_RATE_LIMIT", 480)

	// GlobalApiRateLimitDuration sets the duration of the API rate limit window.
	// Combined with GlobalApiRateLimitNum to define the rate.
	//
	// Default: 180 seconds (3 minutes)
	// Unit: seconds
	GlobalApiRateLimitDuration int64 = 3 * 60

	// GlobalWebRateLimitNum bounds the number of dashboard/web UI requests per IP
	// within the GlobalWebRateLimitDuration window.
	//
	// Environment variable: GLOBAL_WEB_RATE_LIMIT
	// Default: 240 requests per 3 minutes
	GlobalWebRateLimitNum = env.Int("GLOBAL_WEB_RATE_LIMIT", 240)

	// GlobalWebRateLimitDuration sets the duration of the dashboard rate limit window.
	//
	// Default: 180 seconds (3 minutes)
	// Unit: seconds
	GlobalWebRateLimitDuration int64 = 3 * 60

	// GlobalRelayRateLimitNum bounds the number of relay API calls per token
	// within the GlobalRelayRateLimitDuration window. This limits AI API requests.
	//
	// Environment variable: GLOBAL_RELAY_RATE_LIMIT
	// Default: 480 requests per 3 minutes
	GlobalRelayRateLimitNum = env.Int("GLOBAL_RELAY_RATE_LIMIT", 480)

	// GlobalRelayRateLimitDuration sets the duration of the relay token rate limit window.
	//
	// Default: 180 seconds (3 minutes)
	// Unit: seconds
	GlobalRelayRateLimitDuration int64 = 3 * 60

	// LowBalanceThreshold is the account balance, in USD, below which a stricter
	// relay rate limit is applied. It targets free users who never top up but keep
	// hammering free models. Users whose balance is at or above this value keep the
	// standard GlobalRelayRateLimitNum limit.
	//
	// Environment variable: LOW_BALANCE_RATE_LIMIT_THRESHOLD
	// Default: 0.5 (USD)
	LowBalanceThreshold = env.Float64("LOW_BALANCE_RATE_LIMIT_THRESHOLD", 0.5)

	// LowBalanceRelayRateLimitNum bounds the number of relay API calls allowed for a
	// low-balance user (balance below LowBalanceThreshold) within
	// LowBalanceRelayRateLimitDuration. It defaults to GlobalRelayRateLimitNum so the
	// out-of-the-box behavior is identical to the standard relay limit; operators
	// lower it (or lengthen the window) to throttle users who have not topped up.
	// The limiter engages only when its effective rate (this count divided by
	// LowBalanceRelayRateLimitDuration) is stricter than the global relay rate;
	// otherwise it stays a transparent no-op.
	//
	// Environment variable: LOW_BALANCE_RELAY_RATE_LIMIT
	// Default: same as GlobalRelayRateLimitNum
	LowBalanceRelayRateLimitNum = env.Int("LOW_BALANCE_RELAY_RATE_LIMIT", GlobalRelayRateLimitNum)

	// LowBalanceRelayRateLimitDuration sets the window for the low-balance relay limit.
	// Together with LowBalanceRelayRateLimitNum it defines the effective rate compared
	// against the global relay rate to decide whether the low-balance limiter engages.
	//
	// Environment variable: LOW_BALANCE_RELAY_RATE_LIMIT_DURATION
	// Default: same as GlobalRelayRateLimitDuration
	// Unit: seconds
	LowBalanceRelayRateLimitDuration = int64(env.Int("LOW_BALANCE_RELAY_RATE_LIMIT_DURATION", int(GlobalRelayRateLimitDuration)))

	// ChannelRateLimitEnabled toggles per-channel rate limiting when true.
	// When enabled, each channel has its own request limit defined in channel settings.
	//
	// Environment variable: GLOBAL_CHANNEL_RATE_LIMIT
	// Default: false
	ChannelRateLimitEnabled = env.Bool("GLOBAL_CHANNEL_RATE_LIMIT", false)

	// ChannelRateLimitDuration sets the duration of the per-channel rate limit window.
	//
	// Default: 180 seconds (3 minutes)
	// Unit: seconds
	ChannelRateLimitDuration int64 = 3 * 60

	// CriticalRateLimitNum defines the burst control for high sensitivity endpoints
	// like password reset, registration, and other security-critical operations.
	//
	// Environment variable: CRITICAL_RATE_LIMIT
	// Default: 20 requests per 20 minutes
	CriticalRateLimitNum = env.Int("CRITICAL_RATE_LIMIT", 20)

	// CriticalRateLimitDuration sets the window for critical rate limiting.
	//
	// Default: 1200 seconds (20 minutes)
	// Unit: seconds
	CriticalRateLimitDuration int64 = 20 * 60

	// RedeemFailureRateLimitNum bounds the number of FAILED redemption attempts a
	// single authenticated user may make within RedeemFailureRateLimitDuration
	// before further attempts are rejected with HTTP 429. This throttles
	// enumeration/brute-force of redemption codes from a logged-in account.
	// Successful redemptions never count toward this limit, so a legitimate user
	// is unaffected. Set to 0 to disable.
	//
	// Environment variable: REDEEM_FAILURE_RATE_LIMIT
	// Default: 5 failed attempts per 5 minutes
	RedeemFailureRateLimitNum = env.Int("REDEEM_FAILURE_RATE_LIMIT", 5)

	// RedeemFailureRateLimitDuration sets the window for redeem-failure rate limiting.
	//
	// Default: 600 seconds (10 minutes)
	// Unit: seconds
	RedeemFailureRateLimitDuration int64 = 10 * 60

	// UploadRateLimitNum bounds the number of file uploads allowed per client
	// within UploadRateLimitDuration.
	//
	// Default: 10 uploads per minute
	UploadRateLimitNum = 10

	// UploadRateLimitDuration sets the upload rate limit window.
	//
	// Default: 60 seconds
	// Unit: seconds
	UploadRateLimitDuration int64 = 60

	// DownloadRateLimitNum bounds the number of file downloads allowed per client
	// within DownloadRateLimitDuration.
	//
	// Default: 10 downloads per minute
	DownloadRateLimitNum = 10

	// DownloadRateLimitDuration sets the download rate limit window.
	//
	// Default: 60 seconds
	// Unit: seconds
	DownloadRateLimitDuration int64 = 60
)

// =============================================================================
// BILLING & QUOTA
// =============================================================================
// Settings related to token consumption tracking, quota management, and billing.
// These control how usage is measured, reserved, and reconciled.

var (
	// PreconsumeTokenForBackgroundRequest reserves quota for asynchronous
	// background requests that only report usage after completion (e.g., video
	// generation tasks). Prevents quota overrun during long-running operations.
	//
	// Environment variable: PRECONSUME_TOKEN_FOR_BACKGROUND_REQUEST
	// Default: 15000 tokens
	PreconsumeTokenForBackgroundRequest = env.Int("PRECONSUME_TOKEN_FOR_BACKGROUND_REQUEST", 15000)

	// PreConsumedQuota sets the default quota reservation for requests to avoid
	// race conditions where multiple concurrent requests could exceed quota.
	//
	// Runtime variable (set via admin UI)
	// Default: 500
	PreConsumedQuota int64 = 500

	// BillingTimeoutSec is the maximum time allowed for billing reconciliation
	// before failing the request. Long timeouts support streaming responses.
	//
	// Environment variable: BILLING_TIMEOUT
	// Default: 300 (5 minutes)
	// Unit: seconds
	BillingTimeoutSec = env.Int("BILLING_TIMEOUT", 300)

	// StreamingBillingIntervalSec determines how frequently streaming sessions
	// checkpoint usage. More frequent checkpoints reduce data loss on disconnection.
	//
	// Environment variable: STREAMING_BILLING_INTERVAL
	// Default: 3 seconds
	// Unit: seconds
	StreamingBillingIntervalSec = env.Int("STREAMING_BILLING_INTERVAL", 3)

	// ExternalBillingDefaultTimeoutSec sets the default hold duration for external
	// billing reserves. Used when integrating with external billing systems.
	//
	// Environment variable: EXTERNAL_BILLING_DEFAULT_TIMEOUT
	// Default: 600 (10 minutes)
	// Unit: seconds
	ExternalBillingDefaultTimeoutSec = env.Int("EXTERNAL_BILLING_DEFAULT_TIMEOUT", 600)

	// ExternalBillingMaxTimeoutSec caps user-supplied external billing hold durations
	// to prevent indefinite quota locks.
	//
	// Environment variable: EXTERNAL_BILLING_MAX_TIMEOUT
	// Default: 3600 (1 hour)
	// Unit: seconds
	ExternalBillingMaxTimeoutSec = env.Int("EXTERNAL_BILLING_MAX_TIMEOUT", 3600)

	// EnforceIncludeUsage forces upstream adapters to return usage accounting.
	// Requests without usage information are rejected when true.
	//
	// Environment variable: ENFORCE_INCLUDE_USAGE
	// Default: true
	EnforceIncludeUsage = env.Bool("ENFORCE_INCLUDE_USAGE", true)

	// ApproximateTokenEnabled toggles approximate token counting when exact counts
	// are unavailable from upstream providers.
	//
	// Runtime variable (set via admin UI)
	// Default: false
	ApproximateTokenEnabled = false

	// QuotaRemindThreshold determines when low quota notifications are sent to users.
	//
	// Runtime variable (set via admin UI)
	// Default: 1000
	QuotaRemindThreshold int64 = 1000
)

// =============================================================================
// RELAY & TIMEOUT CONFIGURATION
// =============================================================================
// Settings controlling how one-api communicates with upstream AI providers.
// Includes timeout settings and proxy configuration for outbound requests.

var (
	// RelayTimeout bounds upstream HTTP requests before aborting them.
	// Set to 0 for no timeout (not recommended for production).
	//
	// Environment variable: RELAY_TIMEOUT
	// Default: 0 (no timeout)
	// Unit: seconds
	// Recommended: 300 for most use cases
	RelayTimeout = env.Int("RELAY_TIMEOUT", 0)

	// IdleTimeout controls how long to keep streaming connections alive without
	// traffic before closing them. Prevents connection leaks from stalled streams.
	//
	// Environment variable: IDLE_TIMEOUT
	// Default: 30 seconds
	// Unit: seconds
	IdleTimeout = env.Int("IDLE_TIMEOUT", 30)

	// RequestInterval throttles billing/channel polling loops.
	// Set to 0 to disable throttling.
	//
	// Environment variable: POLLING_INTERVAL
	// Default: 0 (no throttling)
	// Unit: seconds
	RequestInterval = time.Duration(env.Int("POLLING_INTERVAL", 0)) * time.Second

	// RelayProxy provides an HTTP proxy for outbound relay requests to upstream
	// providers. Useful for environments that require proxy for external access.
	//
	// Environment variable: RELAY_PROXY
	// Default: "" (no proxy)
	// Example: "http://proxy.example.com:8080"
	RelayProxy = env.String("RELAY_PROXY", "")

	// MCPMaxToolRounds bounds how many MCP tool execution rounds are allowed per request.
	//
	// Environment variable: MCP_MAX_TOOL_ROUNDS
	// Default: 10
	// Unit: rounds
	MCPMaxToolRounds = env.Int("MCP_MAX_TOOL_ROUNDS", 10)

	// MCPToolCallTimeoutSec limits how long one-api will wait for a single MCP tool call.
	//
	// Environment variable: MCP_TOOL_CALL_TIMEOUT
	// Default: 60 seconds
	// Unit: seconds
	MCPToolCallTimeoutSec = env.Int("MCP_TOOL_CALL_TIMEOUT", 60)

	// UserContentRequestProxy provides an HTTP proxy when fetching user-supplied
	// assets like external images. Separate from relay proxy for security isolation.
	//
	// Environment variable: USER_CONTENT_REQUEST_PROXY
	// Default: "" (no proxy)
	// Example: "http://proxy.example.com:8080"
	UserContentRequestProxy = env.String("USER_CONTENT_REQUEST_PROXY", "")

	// UserContentRequestTimeout limits fetch time for user-supplied assets.
	// Prevents slow external resources from blocking requests.
	//
	// Environment variable: USER_CONTENT_REQUEST_TIMEOUT
	// Default: 30 seconds
	// Unit: seconds
	UserContentRequestTimeout = env.Int("USER_CONTENT_REQUEST_TIMEOUT", 30)

	// MaxRequestBodySizeMB caps how many bytes a single relay request body may
	// contribute, both as uploaded bytes and as gzip-decompressed bytes.
	//
	// Without a cap, GzipDecodeMiddleware hands downstream readers an unbounded
	// compress/gzip stream and common.GetRequestBody reads it fully into memory, so
	// a ~1 MB upload of compressed zeros expands to ~1 GB of resident heap. The cap
	// has to be generous because relay payloads legitimately carry base64 media.
	//
	// Environment variable: MAX_REQUEST_BODY_SIZE_MB
	// Default: 128 MB
	// Unit: megabytes; 0 or negative disables the limit
	MaxRequestBodySizeMB = env.Int("MAX_REQUEST_BODY_SIZE_MB", 128)

	// MaxInlineImageSizeMB limits the size of images that can be inlined as base64
	// to prevent oversized payloads from overwhelming upstream providers.
	//
	// Environment variable: MAX_INLINE_IMAGE_SIZE_MB
	// Default: 16 MB
	// Unit: megabytes
	MaxInlineImageSizeMB = func() int {
		v := env.Int("MAX_INLINE_IMAGE_SIZE_MB", 16)
		if v < 0 {
			panic("MAX_INLINE_IMAGE_SIZE_MB must not be negative")
		}
		return v
	}()
)

// =============================================================================
// BATCH UPDATE SYSTEM
// =============================================================================
// Settings for the background usage batch updater. When enabled, usage data
// is aggregated and flushed to the database periodically rather than per-request.
// This reduces database load at the cost of potential data loss on crash.

var (
	// BatchUpdateEnabled turns on the background usage batch updater.
	// When true, usage data is aggregated in memory and flushed periodically.
	//
	// Environment variable: BATCH_UPDATE_ENABLED
	// Default: false
	BatchUpdateEnabled = env.Bool("BATCH_UPDATE_ENABLED", false)

	// BatchUpdateInterval sets the flush cadence for the batch updater.
	// Lower values reduce data loss risk; higher values reduce database load.
	//
	// Environment variable: BATCH_UPDATE_INTERVAL
	// Default: 5 seconds
	// Unit: seconds
	BatchUpdateInterval = env.Int("BATCH_UPDATE_INTERVAL", 5)

	// BatchUpdateTimeoutSec is the maximum time allowed for a single batch
	// update cycle. Prevents batch updates from blocking indefinitely.
	//
	// Environment variable: BATCH_UPDATE_TIMEOUT
	// Default: 180 (3 minutes)
	// Unit: seconds
	BatchUpdateTimeoutSec = env.Int("BATCH_UPDATE_TIMEOUT", 180)
)

// =============================================================================
// METRICS & MONITORING
// =============================================================================
// Settings for health monitoring, Prometheus metrics export, and channel
// failure rate tracking. These help operators monitor service health.

var (
	// EnableMetric toggles the failure rate monitor that can automatically
	// disable unstable channels based on success rate.
	//
	// Environment variable: ENABLE_METRIC
	// Default: false
	EnableMetric = env.Bool("ENABLE_METRIC", false)

	// EnablePrometheusMetrics exposes the /metrics endpoint for Prometheus
	// scrapers when true. Provides detailed service metrics.
	//
	// Environment variable: ENABLE_PROMETHEUS_METRICS
	// Default: true
	EnablePrometheusMetrics = env.Bool("ENABLE_PROMETHEUS_METRICS", true)

	// MetricsToken is the Bearer token required to access the /metrics endpoint.
	// When empty (default), the endpoint returns 403 until configured.
	//
	// Environment variable: METRICS_TOKEN
	// Default: "" (metrics endpoint blocked)
	MetricsToken = strings.TrimSpace(env.String("METRICS_TOKEN", ""))

	// MetricsMaxPathLabels bounds how many distinct normalized request paths
	// may become HTTP metric "path" label values per process; further paths are
	// recorded under "/other". Legitimate traffic uses a few hundred distinct
	// normalized paths, while vulnerability scanners probe thousands, each of
	// which would otherwise create permanent time series. Non-positive values
	// fall back to the default.
	//
	// Environment variable: METRICS_MAX_PATH_LABELS
	// Default: 1000
	MetricsMaxPathLabels = env.Int("METRICS_MAX_PATH_LABELS", 1000)

	// EnablePprof exposes the Go net/http/pprof profiling endpoints on a
	// dedicated listener (see PprofListen) when true. Use it to debug live
	// memory/CPU/goroutine usage with `go tool pprof`. Disabled by default
	// because the profiling surface can leak internal data and add load.
	//
	// Environment variable: ENABLE_PPROF
	// Default: false
	EnablePprof = env.Bool("ENABLE_PPROF", false)

	// PprofListen is the bind address for the pprof listener. It defaults to
	// loopback so the profiling endpoints are only reachable locally (e.g. via
	// an SSH tunnel: `ssh -L 6060:localhost:6060 <host>`). Bind it to a
	// non-loopback address only behind a firewall/auth proxy, since pprof has
	// no built-in authentication.
	//
	// Environment variable: PPROF_LISTEN
	// Default: "localhost:6060"
	// Example: "0.0.0.0:6060"
	PprofListen = strings.TrimSpace(env.String("PPROF_LISTEN", "localhost:6060"))

	// MetricQueueSize configures the buffered queue that aggregates success/failure
	// events before processing. Larger queues handle burst traffic better.
	//
	// Environment variable: METRIC_QUEUE_SIZE
	// Default: 10
	MetricQueueSize = env.Int("METRIC_QUEUE_SIZE", 10)

	// MetricSuccessRateThreshold defines the minimum acceptable success ratio
	// before a channel is flagged as unhealthy. Used with EnableMetric.
	//
	// Environment variable: METRIC_SUCCESS_RATE_THRESHOLD
	// Default: 0.8 (80%)
	// Range: 0.0 to 1.0
	MetricSuccessRateThreshold = env.Float64("METRIC_SUCCESS_RATE_THRESHOLD", 0.8)

	// MetricSuccessChanSize sizes the buffered success event channel.
	// Increase for high-throughput deployments.
	//
	// Environment variable: METRIC_SUCCESS_CHAN_SIZE
	// Default: 1024
	MetricSuccessChanSize = env.Int("METRIC_SUCCESS_CHAN_SIZE", 1024)

	// MetricFailChanSize sizes the buffered failure event channel.
	// Usually smaller than success channel as failures should be less common.
	//
	// Environment variable: METRIC_FAIL_CHAN_SIZE
	// Default: 128
	MetricFailChanSize = env.Int("METRIC_FAIL_CHAN_SIZE", 128)
)

// =============================================================================
// OPEN TELEMETRY
// =============================================================================
// Settings for exporting traces and metrics to an OpenTelemetry collector.
// When enabled, the application will create OTLP HTTP exporters for traces
// and metrics and attach middleware/instrumentation across Gin and GORM.

var (
	// OpenTelemetryEnabled toggles OpenTelemetry tracing and metrics export.
	// When true, OTLP exporters are initialized using the settings below.
	//
	// Environment variable: OTEL_ENABLED
	// Default: false
	OpenTelemetryEnabled = env.Bool("OTEL_ENABLED", false)

	// OpenTelemetryEndpoint sets the OTLP collector host:port for both traces
	// and metrics. Accepts host:port without scheme (e.g., "localhost:4318").
	//
	// Environment variable: OTEL_EXPORTER_OTLP_ENDPOINT
	// Default: ""
	// Example: "100.97.108.34:4318"
	OpenTelemetryEndpoint = func() string {
		return normalizeOTLPEndpoint(env.String(EnvOpenTelemetryEndpoint, ""))
	}()

	// OpenTelemetryInsecure determines whether the OTLP exporters should skip
	// TLS. Set to true for plain HTTP collectors (common for internal clusters).
	//
	// Environment variable: OTEL_EXPORTER_OTLP_INSECURE
	// Default: true
	OpenTelemetryInsecure = env.Bool(EnvOpenTelemetryInsecure, true)

	// OpenTelemetryServiceName labels emitted telemetry with the logical
	// service identifier. This appears in tracing backends and metrics UIs.
	//
	// Environment variable: OTEL_SERVICE_NAME
	// Default: "one-api"
	OpenTelemetryServiceName = strings.TrimSpace(env.String("OTEL_SERVICE_NAME", "one-api"))

	// OpenTelemetryEnvironment labels telemetry with the deployment environment
	// (e.g., production, staging). Useful for filtering dashboards.
	//
	// Environment variable: OTEL_ENVIRONMENT
	// Default: "debug"
	OpenTelemetryEnvironment = strings.TrimSpace(env.String("OTEL_ENVIRONMENT", "debug"))
)

// =============================================================================
// LOGGING CONFIGURATION
// =============================================================================
// Settings for application logging, log rotation, and log retention.
// Also includes settings for external log push integrations.

var (
	// OnlyOneLogFile merges all rotated logs into a single file when true.
	// Simplifies log management but loses rotation benefits.
	//
	// Environment variable: ONLY_ONE_LOG_FILE
	// Default: false
	OnlyOneLogFile = env.Bool("ONLY_ONE_LOG_FILE", false)

	// LogRotationInterval selects how frequently the application rotates log files.
	//
	// Environment variable: LOG_ROTATION_INTERVAL
	// Default: "daily"
	// Allowed values: "hourly", "daily", "weekly"
	LogRotationInterval = strings.TrimSpace(strings.ToLower(env.String("LOG_ROTATION_INTERVAL", "daily")))

	// LogRetentionDays determines how many days log FILES are kept before the
	// retention worker purges them. Set to 0 to disable cleanup.
	//
	// The default stays 0 (never delete) under the standalone profile. Enabling
	// it by default was considered and rejected: an existing deployment that
	// upgrades without changing its configuration would have had years of
	// accumulated log files deleted on first start, which is exactly the kind
	// of surprise this project's backward-compatibility rules forbid. The
	// unbounded-growth problem is real at high volume, so the scaled and
	// external profiles enable retention -- but reaching those profiles is an
	// explicit operator decision.
	//
	// Operators who leave every disk guard off are warned once at startup; see
	// logger.StartLogRetentionCleaner.
	//
	// See also LOG_MAX_TOTAL_SIZE_MB and LOG_MIN_FREE_DISK_MB, which bound disk
	// even when a single retention window does not fit on the volume.
	//
	// Environment variable: LOG_RETENTION_DAYS
	// Default: 0 (disabled) for standalone, 3 for scaled, 1 for external
	// Unit: days
	LogRetentionDays = func() int {
		v := env.Int("LOG_RETENTION_DAYS", profileInt(ObservabilityProfile, 0, 3, 1))
		if v < 0 {
			return 0
		}
		return v
	}()

	// TraceRetentionDays controls how long trace records are kept before the
	// retention worker removes them. Set to 0 to disable cleanup.
	//
	// Environment variable: TRACE_RETENTION_DAYS
	// Default: 30 days
	// Unit: days
	TraceRetentionDays = func() int {
		v := env.Int("TRACE_RETENTION_DAYS", 30)
		if v < 0 {
			return 0
		}
		return v
	}()

	// AsyncTaskRetentionDays controls how long asynchronous task bindings
	// (e.g., video generation jobs) are retained before cleanup.
	// Set to 0 to disable cleanup.
	//
	// Environment variable: ASYNC_TASK_RETENTION_DAYS
	// Default: 7 days
	// Unit: days
	AsyncTaskRetentionDays = func() int {
		v := env.Int("ASYNC_TASK_RETENTION_DAYS", 7)
		if v < 0 {
			return 0
		}
		return v
	}()

	// LogPushAPI defines the webhook endpoint for escalated log alerts.
	// Leave empty to disable log push.
	//
	// Environment variable: LOG_PUSH_API
	// Default: "" (disabled)
	// Example: "https://gq.laisky.com/query/"
	//
	// More info: https://github.com/Laisky/laisky-blog-graphql/blob/master/internal/web/telegram/README.md
	LogPushAPI = env.String("LOG_PUSH_API", "")

	// LogPushType labels outbound log alerts so downstream processors can route them.
	//
	// Environment variable: LOG_PUSH_TYPE
	// Default: ""
	// Example: "one-api-alerts"
	LogPushType = env.String("LOG_PUSH_TYPE", "")

	// LogPushToken authenticates outbound log alert requests.
	//
	// Environment variable: LOG_PUSH_TOKEN
	// Default: "" (no authentication)
	LogPushToken = env.String("LOG_PUSH_TOKEN", "")
)

// =============================================================================
// PROVIDER-SPECIFIC SETTINGS
// =============================================================================
// Configuration specific to individual AI providers. These settings customize
// behavior when communicating with specific upstream services.

var (
	// GeminiSafetySetting defines the default Gemini safety preset applied to
	// requests without explicit overrides. Controls content filtering level.
	//
	// Environment variable: GEMINI_SAFETY_SETTING
	// Default: "BLOCK_NONE"
	// Allowed values: "BLOCK_NONE", "BLOCK_LOW_AND_ABOVE", "BLOCK_MEDIUM_AND_ABOVE", "BLOCK_ONLY_HIGH"
	GeminiSafetySetting = env.String("GEMINI_SAFETY_SETTING", "BLOCK_NONE")

	// GeminiVersion selects the default Gemini API version when callers omit it.
	//
	// Environment variable: GEMINI_VERSION
	// Default: "v1"
	// Allowed values: "v1", "v1beta"
	GeminiVersion = env.String("GEMINI_VERSION", "v1")

	// OpenrouterProviderSort selects the ordering strategy when listing
	// OpenRouter providers. Affects model selection priority.
	//
	// Environment variable: OPENROUTER_PROVIDER_SORT
	// Default: "" (use OpenRouter default)
	// Example: "price", "quality"
	OpenrouterProviderSort = env.String("OPENROUTER_PROVIDER_SORT", "")

	// DefaultMaxToken is the output-token limit the gateway sends upstream when
	// the client set none and the converter fills one. Every converter sends
	// min(model maximum output, DefaultMaxToken), with the model maximum read
	// from the channel model config, then the provider and global catalogs, so
	// models that publish a smaller maximum are never asked for more.
	//
	// Environment variable: DEFAULT_MAX_TOKEN
	// Default: 2048
	DefaultMaxToken = env.Int("DEFAULT_MAX_TOKEN", 2048)

	// DefaultUseMinMaxTokensModel controls whether new channels use the
	// min/max token scheme by default for output token control.
	//
	// Environment variable: DEFAULT_USE_MIN_MAX_TOKENS_MODEL
	// Default: false
	DefaultUseMinMaxTokensModel = env.Bool("DEFAULT_USE_MIN_MAX_TOKENS_MODEL", false)
)

// =============================================================================
// UI & THEME CONFIGURATION
// =============================================================================
// Settings controlling the frontend appearance and user interface.

var (
	// Theme chooses which bundled frontend theme to render.
	//
	// Environment variable: THEME
	// Default: "modern"
	// Allowed values: "berry", "air", "modern"
	// Note: "default" is no longer supported and will be automatically
	// redirected to "modern" for backward compatibility.
	Theme = env.String("THEME", "modern")

	// ValidThemes enumerates the built-in frontend themes.
	// Used for validation when changing themes.
	ValidThemes = map[string]bool{
		"berry":  true,
		"air":    true,
		"modern": true,
	}
)

// =============================================================================
// TOKEN & API KEY CONFIGURATION
// =============================================================================
// Settings related to API token generation and management.

var (
	// TokenKeyPrefix configures the prefix returned when new API tokens are created.
	// Helps users identify one-api tokens.
	//
	// Environment variable: TOKEN_KEY_PREFIX
	// Default: "sk-"
	// Example: "oneapi-", "myservice-"
	TokenKeyPrefix = env.String("TOKEN_KEY_PREFIX", "sk-")

	// InitialRootToken seeds an initial personal token for the root user on first boot.
	// Useful for automated deployments that need immediate API access.
	//
	// Environment variable: INITIAL_ROOT_TOKEN
	// Default: "" (no initial token)
	// Example: "sk-root-token-12345"
	InitialRootToken = env.String("INITIAL_ROOT_TOKEN", "")

	// InitialRootAccessToken seeds an initial access token for the root user on first boot.
	// Access tokens have different permissions than personal tokens.
	//
	// Environment variable: INITIAL_ROOT_ACCESS_TOKEN
	// Default: "" (no initial access token)
	InitialRootAccessToken = env.String("INITIAL_ROOT_ACCESS_TOKEN", "")
)

// =============================================================================
// CHANNEL TESTING CONFIGURATION
// =============================================================================
// Settings for automated channel health testing and diagnostics.

var (
	// TestPrompt holds the default test prompt used in automated channel diagnostics.
	// Should be a simple prompt that all models can answer.
	//
	// Environment variable: TEST_PROMPT
	// Default: "2 + 2 = ?"
	TestPrompt = env.String("TEST_PROMPT", "2 + 2 = ?")

	// TestMaxTokens caps the tokens requested by the diagnostic test prompt.
	// Keep low to minimize test costs while ensuring response is complete.
	//
	// Environment variable: TEST_MAX_TOKENS
	// Default: 1024
	TestMaxTokens = env.Int("TEST_MAX_TOKENS", 1024)
)

// =============================================================================
// SMOKE TEST CONFIGURATION
// =============================================================================
// Settings used by the cmd/test smoke tester for end-to-end testing.
// These are typically only set in testing/CI environments.

var (
	// APIBase configures the base URL used by the cmd/test smoke tester.
	//
	// Environment variable: API_BASE
	// Default: "" (disabled)
	// Example: "http://localhost:3000"
	APIBase = strings.TrimSpace(env.String("API_BASE", ""))

	// APIToken configures the API token consumed by the cmd/test smoke tester.
	//
	// Environment variable: API_TOKEN
	// Default: "" (disabled)
	APIToken = strings.TrimSpace(env.String("API_TOKEN", ""))

	// OneAPITestModels lists comma-separated models exercised by the smoke tester.
	//
	// Environment variable: ONEAPI_TEST_MODELS
	// Default: "" (test all available models)
	// Example: "gpt-4,gpt-3.5-turbo,claude-3-opus"
	OneAPITestModels = strings.TrimSpace(env.String("ONEAPI_TEST_MODELS", ""))

	// OneAPITestVariants limits the smoke tester to specific API formats (variants).
	//
	// Environment variable: ONEAPI_TEST_VARIANTS
	// Default: "" (test all variants)
	// Example: "chat,response,claude"
	OneAPITestVariants = strings.TrimSpace(env.String("ONEAPI_TEST_VARIANTS", ""))
)

// =============================================================================
// RUNTIME VARIABLES (Modified at runtime via admin UI)
// =============================================================================
// These variables are typically modified at runtime through the admin interface.
// They have default values but can be changed without restarting the server.
// Changes are persisted to the database options table.

var (
	// SystemName is displayed in the dashboard header and email templates.
	//
	// Runtime variable (set via admin UI)
	// Default: "One API"
	SystemName = "One API"

	// ServerAddress forms absolute URLs in email templates and redirect flows.
	// Must include protocol (http:// or https://).
	//
	// Runtime variable (set via admin UI)
	// Default: "http://localhost:3000"
	// Example: "https://api.example.com"
	ServerAddress = "http://localhost:3000"

	// Footer supplies custom HTML appended to the dashboard footer.
	// Supports HTML for links and formatting.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (no custom footer)
	Footer = ""

	// Logo provides the dashboard logo URL.
	// Can be an absolute URL or relative path.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (use default logo)
	Logo = ""

	// TopUpLink points users to the recharge page referenced in quota notifications.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (no top-up link)
	// Example: "https://billing.example.com/topup"
	TopUpLink = ""

	// ChatLink links to the default chat UI shown in the dashboard shortcuts.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (no chat link)
	// Example: "https://chat.example.com"
	ChatLink = ""

	// QuotaPerUnit defines the legacy conversion rate between quota and USD for display.
	// Used to show users their balance in a more familiar currency format.
	//
	// Runtime variable (set via admin UI)
	// Default: 500000 (quota units per USD)
	QuotaPerUnit = 500 * 1000.0

	// DisplayInCurrencyEnabled toggles quota display in currency instead of raw tokens.
	// When true, quota is shown as currency using QuotaPerUnit conversion.
	//
	// Runtime variable (set via admin UI)
	// Default: true
	DisplayInCurrencyEnabled = true

	// DisplayTokenStatEnabled toggles the token statistics card on the dashboard.
	// Shows users their token consumption metrics when enabled.
	//
	// Runtime variable (set via admin UI)
	// Default: true
	DisplayTokenStatEnabled = true
)

// =============================================================================
// OPTIONS CACHE
// =============================================================================
// Internal state for caching database options. Used to reduce database queries
// for frequently accessed configuration values.

var (
	// OptionMap caches key/value pairs loaded from the database options table.
	// Updated periodically based on SyncFrequency.
	OptionMap map[string]string

	// OptionMapRWMutex guards concurrent reads/writes to OptionMap.
	OptionMapRWMutex sync.RWMutex
)

// =============================================================================
// PAGINATION DEFAULTS
// =============================================================================
// Default pagination settings for UI tables and API responses.

var (
	// DefaultItemsPerPage controls pagination defaults for tables that do not
	// override the value. Used when page size is not specified.
	//
	// Default: 10
	DefaultItemsPerPage = 10

	// MaxRecentItems limits the number of recent actions retained in memory
	// for widgets like Recent Logs on the dashboard.
	//
	// Default: 100
	MaxRecentItems = 100
)

// =============================================================================
// AUTHENTICATION PROVIDERS
// =============================================================================
// Settings controlling available login methods. These are typically configured
// via environment variables or the admin UI. Multiple providers can be enabled
// simultaneously.

var (
	// PasswordLoginEnabled toggles email/password login support.
	// When false, users must use OAuth or other methods.
	//
	// Runtime variable (set via admin UI)
	// Default: true
	PasswordLoginEnabled = true

	// PasswordRegisterEnabled toggles self-service registration with password.
	// Independent of PasswordLoginEnabled - can disable registration while
	// allowing existing users to log in.
	//
	// Runtime variable (set via admin UI)
	// Default: true
	PasswordRegisterEnabled = true

	// EmailVerificationEnabled forces email verification during registration.
	// New users must verify email before accessing the service.
	//
	// Runtime variable (set via admin UI)
	// Default: false
	EmailVerificationEnabled = false

	// GitHubOAuthEnabled toggles GitHub OAuth login.
	// Requires GitHubClientId and GitHubClientSecret to be set.
	//
	// Runtime variable (set via admin UI)
	// Default: false
	GitHubOAuthEnabled = false

	// OidcEnabled toggles generic OIDC login.
	// Supports any OIDC-compliant identity provider.
	//
	// Runtime variable (set via admin UI)
	// Default: false
	OidcEnabled = false

	// WeChatAuthEnabled toggles WeChat login support.
	// Requires WeChat server configuration.
	//
	// Runtime variable (set via admin UI)
	// Default: false
	WeChatAuthEnabled = false

	// TurnstileCheckEnabled toggles Cloudflare Turnstile verification on the login UI.
	// Helps prevent automated abuse of registration/login.
	//
	// Runtime variable (set via admin UI)
	// Default: false
	TurnstileCheckEnabled = false

	// RegisterEnabled disables all new-user registration when set to false.
	// Master switch that overrides all other registration settings.
	//
	// Runtime variable (set via admin UI)
	// Default: true
	RegisterEnabled = true
)

// =============================================================================
// EMAIL CONFIGURATION
// =============================================================================
// Settings for outbound email functionality including SMTP server configuration
// and email domain restrictions for registration.

var (
	// ForceEmailTLSVerify enforces SMTP TLS certificate validation when sending email.
	// Disable only for testing with self-signed certificates.
	//
	// Environment variable: FORCE_EMAIL_TLS_VERIFY
	// Default: false
	// WARNING: Disabling reduces security
	ForceEmailTLSVerify = env.Bool("FORCE_EMAIL_TLS_VERIFY", false)

	// EmailDomainRestrictionEnabled allows limiting registrations to EmailDomainWhitelist.
	// Useful for enterprise deployments to restrict to company domains.
	//
	// Runtime variable (set via admin UI)
	// Default: false
	EmailDomainRestrictionEnabled = false

	// EmailDomainWhitelist lists domains allowed when EmailDomainRestrictionEnabled is true.
	// Users can only register with email addresses from these domains.
	//
	// Runtime variable (set via admin UI)
	// Default: common email providers
	EmailDomainWhitelist = []string{
		"gmail.com",
		"163.com",
		"126.com",
		"qq.com",
		"outlook.com",
		"hotmail.com",
		"icloud.com",
		"yahoo.com",
		"foxmail.com",
	}
)

const (
	// EnvResendAPIKey names the environment variable that provides the Resend API key.
	EnvResendAPIKey = "RESEND_API_KEY"
	// EnvEmailProvider names the environment variable that forces the email backend.
	EnvEmailProvider = "EMAIL_PROVIDER"
)

// SMTP server settings for outbound email (password reset, verification, alerts).
// All settings are runtime variables configured via admin UI.
var (
	// SMTPServer holds the SMTP hostname for outbound email.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (email disabled)
	// Example: "smtp.gmail.com"
	SMTPServer = ""

	// SMTPPort holds the SMTP port.
	// Common ports: 25 (unencrypted), 465 (SSL), 587 (TLS/STARTTLS)
	//
	// Runtime variable (set via admin UI)
	// Default: 587
	SMTPPort = 587

	// SMTPAccount stores the SMTP username for authentication.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (no authentication)
	SMTPAccount = ""

	// SMTPFrom defines the From address used in outbound email.
	// Should match SMTPAccount in most cases.
	//
	// Runtime variable (set via admin UI)
	// Default: ""
	// Example: "noreply@example.com"
	SMTPFrom = ""

	// SMTPToken stores the SMTP password or app-specific password.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (no authentication)
	SMTPToken = ""

	// ResendAPIKey holds the API key for Resend.com email service.
	// Used when EmailProvider is set to "resend".
	//
	// Runtime variable (set via admin UI; non-empty env value takes precedence)
	// Default: ""
	// Example: "re_123456789"
	ResendAPIKey = env.String(EnvResendAPIKey, "")

	// EmailProvider selects the outbound email backend.
	// Valid values: "smtp" (default), "resend".
	// When unset, the backend falls back to "resend" if ResendAPIKey is configured,
	// otherwise "smtp" — preserving behaviour for installations upgraded from older versions.
	//
	// Runtime variable (set via admin UI; non-empty env value takes precedence)
	// Default: "" (auto-detected as described above)
	EmailProvider = strings.ToLower(strings.TrimSpace(env.String(EnvEmailProvider, "")))

	// StripeSecretKey is the Stripe API secret key (sk_live_... or sk_test_...).
	// Environment variable: STRIPE_SECRET_KEY
	StripeSecretKey = env.String("STRIPE_SECRET_KEY", "")

	// StripeWebhookSecret verifies incoming Stripe webhook signatures (whsec_...).
	// Environment variable: STRIPE_WEBHOOK_SECRET
	StripeWebhookSecret = env.String("STRIPE_WEBHOOK_SECRET", "")

	// StripePublicBaseURL is the trusted public origin for Checkout success/cancel URLs.
	// Prefer this over request Host headers. Example: https://oneapi.example.com
	// Environment variable: STRIPE_PUBLIC_BASE_URL
	// Default: "" (falls back to ServerAddress)
	StripePublicBaseURL = strings.TrimRight(strings.TrimSpace(env.String("STRIPE_PUBLIC_BASE_URL", "")), "/")

	// MinTopUpUSD is the minimum freeform USD top-up amount accepted via Stripe.
	// Environment variable: MIN_TOPUP_USD. Default: 5.
	MinTopUpUSD = env.Int("MIN_TOPUP_USD", 5)
)

// =============================================================================
// GITHUB OAUTH CONFIGURATION
// =============================================================================
// Settings for GitHub OAuth login integration.

var (
	// GitHubClientId stores the OAuth client ID for GitHub login.
	// Obtain from GitHub Developer Settings.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (disabled)
	GitHubClientId = ""

	// GitHubClientSecret stores the OAuth client secret for GitHub login.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (disabled)
	GitHubClientSecret = ""
)

// =============================================================================
// LARK (FEISHU) OAUTH CONFIGURATION
// =============================================================================
// Settings for Lark/Feishu OAuth login integration.

var (
	// LarkClientId stores the OAuth client ID for Lark login.
	// Obtain from Lark Open Platform.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (disabled)
	LarkClientId = ""

	// LarkClientSecret stores the OAuth client secret for Lark login.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (disabled)
	LarkClientSecret = ""
)

// =============================================================================
// OIDC (OPENID CONNECT) CONFIGURATION
// =============================================================================
// Settings for generic OIDC login integration. Supports any OIDC-compliant
// identity provider (Okta, Auth0, Keycloak, Azure AD, etc.).

var (
	// OidcClientId stores the client ID for generic OIDC login.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (disabled)
	OidcClientId = ""

	// OidcClientSecret stores the client secret for generic OIDC login.
	//
	// Runtime variable (set via admin UI)
	// Default: ""
	OidcClientSecret = ""

	// OidcWellKnown caches the OIDC discovery endpoint (.well-known/openid-configuration).
	// When set, endpoints are automatically discovered.
	//
	// Runtime variable (set via admin UI)
	// Default: ""
	// Example: "https://accounts.google.com/.well-known/openid-configuration"
	OidcWellKnown = ""

	// OidcAuthorizationEndpoint overrides the authorization endpoint when
	// discovery is unavailable or needs customization.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (use discovery)
	OidcAuthorizationEndpoint = ""

	// OidcTokenEndpoint overrides the token endpoint when discovery is unavailable.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (use discovery)
	OidcTokenEndpoint = ""

	// OidcUserinfoEndpoint overrides the userinfo endpoint when discovery is unavailable.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (use discovery)
	OidcUserinfoEndpoint = ""
)

// =============================================================================
// WECHAT AUTHENTICATION CONFIGURATION
// =============================================================================
// Settings for WeChat login integration (primarily for China deployments).

var (
	// WeChatServerAddress stores the WeChat auth server URL.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (disabled)
	WeChatServerAddress = ""

	// WeChatServerToken stores the WeChat auth token.
	//
	// Runtime variable (set via admin UI)
	// Default: ""
	WeChatServerToken = ""

	// WeChatAccountQRCodeImageURL points to the QR code image shown during
	// WeChat login onboarding for users to scan.
	//
	// Runtime variable (set via admin UI)
	// Default: ""
	WeChatAccountQRCodeImageURL = ""
)

// =============================================================================
// PUSH NOTIFICATIONS CONFIGURATION
// =============================================================================
// Settings for optional push notification integrations (e.g., message pusher services).

var (
	// MessagePusherAddress is the endpoint for optional push notification integrations.
	// Used for sending alerts and notifications to external services.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (disabled)
	MessagePusherAddress = ""

	// MessagePusherToken authenticates optional push notification requests.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (no authentication)
	MessagePusherToken = ""
)

// =============================================================================
// CLOUDFLARE TURNSTILE CONFIGURATION
// =============================================================================
// Settings for Cloudflare Turnstile bot protection on login/registration pages.

var (
	// TurnstileSiteKey holds the Cloudflare Turnstile site key for frontend validation.
	// Obtain from Cloudflare Dashboard.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (disabled)
	TurnstileSiteKey = ""

	// TurnstileSecretKey holds the Cloudflare Turnstile secret for server-side verification.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (disabled)
	TurnstileSecretKey = ""
)

// =============================================================================
// USER QUOTA & REFERRAL SETTINGS
// =============================================================================
// Settings for initial user quotas and referral program rewards.

var (
	// QuotaForNewUser awards quota when a new user registers.
	// Set to 0 to disable welcome quota.
	//
	// Runtime variable (set via admin UI)
	// Default: 0
	QuotaForNewUser int64 = 0

	// QuotaForInviter awards quota to the inviter when a referral activates.
	// Encourages users to invite others.
	//
	// Runtime variable (set via admin UI)
	// Default: 0
	QuotaForInviter int64 = 0

	// QuotaForInvitee awards quota to the invitee when they register via referral.
	// Provides incentive for new users to use referral links.
	//
	// Runtime variable (set via admin UI)
	// Default: 0
	QuotaForInvitee int64 = 0

	// RetryTimes configures the base number of relay retries.
	//
	// Runtime variable (set via admin UI)
	// Default: 3; an explicit zero disables ordinary cross-channel retries.
	RetryTimes = DefaultRetryTimes
)

// DefaultRetryTimes is the relay retry budget before persisted options load.
const DefaultRetryTimes = 3

// =============================================================================
// ROOT USER CONFIGURATION
// =============================================================================
// Settings for the built-in root/admin account.

var (
	// RootUserEmail records the email for the built-in root account when seeded manually.
	// Used for password reset and notifications.
	//
	// Runtime variable (set via admin UI)
	// Default: "" (no email set)
	RootUserEmail = ""
)

// =============================================================================
// INTERNAL STATE
// =============================================================================
// Internal variables for runtime state management. These are not directly
// configurable but are modified through API calls or admin actions.

var (
	// logConsumeEnabled toggles quota consumption logging and is mutated at
	// runtime via SetLogConsumeEnabled. When disabled, usage is still tracked
	// but not persisted to the log table.
	logConsumeEnabled atomic.Bool
)

// =============================================================================
// INITIALIZATION
// =============================================================================
// Package initialization that sets up session secrets, validates configuration,
// and initializes default states.

func init() {
	// Generate or normalize session secret
	if SessionSecretEnvValue == "" {
		fmt.Println("SESSION_SECRET not set, using random secret")
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			panic(fmt.Sprintf("failed to generate random secret: %v", err))
		}

		SessionSecret = base64.StdEncoding.EncodeToString(key)
	} else if !slices.Contains([]int{16, 24, 32}, len(SessionSecretEnvValue)) {
		// Hash non-standard length secrets to 32 bytes
		hashed := sha256.Sum256([]byte(SessionSecretEnvValue))
		SessionSecret = base64.StdEncoding.EncodeToString(hashed[:32])
	}

	// Enable consumption logging by default
	logConsumeEnabled.Store(true)

	// Load the external UUID backfill settings. These are parsed strictly rather
	// than through the silently-defaulting env helpers, so an out-of-range or
	// unparseable value fails configuration loading instead of starting the
	// backfill worker on an unintended budget or timeout.
	MustLoadExternalUUIDBackfillSettings()

	// Load the compact UUID storage settings under the same strict contract, so an
	// invalid budget, interval, or timeout fails startup before the compact
	// migration worker is created rather than after it has begun DDL.
	MustLoadCompactUUIDSettings()

	// Validate all environment variables with constraints
	// This will panic if any validation fails, ensuring fast failure on misconfiguration
	MustValidateEnvVars()
}

// =============================================================================
// PUBLIC FUNCTIONS
// =============================================================================
// Functions for runtime configuration access and modification.

// IsLogConsumeEnabled reports whether consumption logging is enabled.
// Used to conditionally skip logging in high-throughput scenarios.
func IsLogConsumeEnabled() bool {
	return logConsumeEnabled.Load()
}

// SetLogConsumeEnabled toggles consumption logging in a concurrency-safe way.
// Can be called at runtime to enable/disable logging without restart.
func SetLogConsumeEnabled(enabled bool) {
	logConsumeEnabled.Store(enabled)
}

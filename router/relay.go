package router

import (
	"slices"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/graceful"
	"github.com/Laisky/one-api/controller"
	"github.com/Laisky/one-api/middleware"
	relaycontroller "github.com/Laisky/one-api/relay/controller"
)

// SetRelayRouter registers the public inference and MCP relay endpoints.
func SetRelayRouter(router *gin.Engine) {
	// Rewrite various Claude Code prefixes to the canonical /v1/messages path.
	// Put this before other middlewares to avoid double-running them on redispatch.
	router.Use(
		middleware.RewriteClaudeMessagesPrefix("/v1/v1/messages", router),
		middleware.RewriteClaudeMessagesPrefix("/openai/v1/messages", router),
		middleware.RewriteClaudeMessagesPrefix("/openai/v1/v1/messages", router),
		middleware.RewriteClaudeMessagesPrefix("/api/v1/v1/messages", router),
	)

	router.Use(middleware.CORS())
	// Bound the upload before anything reads it, then bound the decompressed stream
	// inside the gzip middleware. Order matters: the cap has to be installed on the
	// raw body first.
	router.Use(middleware.RequestBodyLimit())
	router.Use(middleware.GzipDecodeMiddleware())
	// Detection reads the decoded body, so both byte limits must already be active.
	// Redispatch sees normalized, uncompressed metadata and applies the same limits.
	router.Use(middleware.APIFormatAutoDetect(router))

	// OpenRouter provider listing endpoint. Public (no auth) since OpenRouter
	// scrapes this during onboarding and periodic refresh. Returns the model
	// catalog in the OpenRouter upstream-provider schema described at
	// https://openrouter.ai/docs/guides/get-started/for-providers.
	openRouterRouter := router.Group("/openrouter/v1")
	{
		openRouterRouter.GET("/models", controller.OpenRouterListModels)
	}

	// https://platform.openai.com/docs/api-reference/introduction
	modelsRouter := router.Group("/v1/models")
	modelsRouter.Use(middleware.TokenAuth())
	{
		modelsRouter.GET("", controller.ListModels)
		modelsRouter.GET("/:model", controller.RetrieveModel)
	}

	// MCP Streamable HTTP transport: a single endpoint serves MCP 2026-07-28
	// requests and transparently delegates legacy initialize/session clients.
	router.Any("/mcp", middleware.TokenAuth(), controller.MCPProxyLatest)

	relayEntryMws := []gin.HandlerFunc{
		// Track in-flight requests for graceful shutdown/drain
		func(c *gin.Context) { done := graceful.BeginRequest(); defer done(); c.Next() },
		middleware.RelayPanicRecover(),
	}
	tokenAuth := middleware.TokenAuth()
	relayDistributionMws := []gin.HandlerFunc{
		middleware.GlobalRelayRateLimit(),
		relaycontroller.ReplayAsyncVideoTask,
		middleware.BindAsyncTaskChannel(),
		middleware.Distribute(),
		middleware.LowBalanceRelayRateLimit(),
		middleware.ChannelRateLimit(),
	}
	relayMws := slices.Concat(relayEntryMws, []gin.HandlerFunc{tokenAuth}, relayDistributionMws)

	// Claude token counting (used by Claude Code for /context) is free. It runs
	// the same authentication, model permission, rate limit and channel
	// selection as POST /v1/messages but its handler never reserves or settles
	// quota and never calls a generation endpoint. Its body is bounded before
	// authentication reads it, and a body without a usable model is rejected in
	// Anthropic format before distribution.
	countTokensMws := slices.Concat(relayEntryMws,
		[]gin.HandlerFunc{
			middleware.ClaudeCountTokensBodyLimit(),
			tokenAuth,
			middleware.ClaudeCountTokensRequestGuard(),
		},
		relayDistributionMws)
	router.POST(middleware.ClaudeCountTokensPath, append(countTokensMws, relaycontroller.RelayClaudeCountTokens)...)

	// -------------------------------------
	relayV1Router := router.Group("/v1")
	relayV1Router.Use(relayMws...)

	relayV1Router.POST("/systemone", relaycontroller.RelaySystemOne)
	relayV1Router.GET("/realtime", controller.RelayRealtime)
	// GPT-Live WebSocket transport. Official SDKs connect with no query string and
	// name the model in the first session.start frame, so Distribute defers channel
	// selection to the handler for a model-less handshake.
	relayV1Router.GET("/live/sessions", controller.RelayLiveSession)
	// GPT-Live WebRTC session creation. The model is read from session.model of the
	// JSON body, so TokenAuth enforces the token allow-list and Distribute selects a
	// live-capable channel before the handler creates and meters the session.
	relayV1Router.POST("/live/sessions", controller.RelayLiveWebRTCSession)
	// Ephemeral credentials authorize upstream usage that this gateway cannot bill.
	// Keep Realtime traffic on the metered WebSocket relay only.
	relayV1Router.Any("/oneapi/proxy/:channelid/*target", controller.Relay)
	relayV1Router.POST("/completions", controller.Relay)
	relayV1Router.POST("/chat/completions", controller.Relay)
	relayV1Router.GET("/responses", controller.Relay)
	relayV1Router.POST("/responses", controller.Relay)
	relayV1Router.GET("/responses/:response_id", controller.RelayResponseGet)
	relayV1Router.DELETE("/responses/:response_id", controller.RelayResponseDelete)
	relayV1Router.POST("/responses/:response_id/cancel", controller.RelayResponseCancel)
	relayV1Router.POST("/messages", controller.Relay)
	relayV1Router.POST("/edits", controller.Relay)
	relayV1Router.POST("/images/generations", controller.Relay)
	relayV1Router.POST("/images/edits", controller.Relay)
	relayV1Router.POST("/images/variations", controller.RelayNotImplemented)
	relayV1Router.POST("/videos", controller.Relay)
	relayV1Router.POST("/videos/generations", controller.Relay)
	relayV1Router.GET("/videos", controller.Relay)
	relayV1Router.GET("/videos/:video_id", controller.Relay)
	relayV1Router.GET("/videos/:video_id/content", controller.Relay)
	relayV1Router.DELETE("/videos/:video_id", controller.Relay)
	relayV1Router.POST("/async/videos", controller.Relay)
	asyncRead := router.Group("/v1/async/videos")
	asyncRead.Use(func(c *gin.Context) { done := graceful.BeginRequest(); defer done(); c.Next() }, middleware.RelayPanicRecover(), middleware.TokenAuth(), middleware.GlobalRelayRateLimit())
	asyncRead.GET("/:video_id", relaycontroller.GetAsyncVideoTask)
	relayV1Router.POST("/voice/clones", controller.Relay)
	relayV1Router.POST("/voice/clone", controller.Relay)
	relayV1Router.POST("/embeddings", controller.Relay)
	relayV1Router.POST("/rerank", controller.Relay)
	relayV1Router.POST("/engines/:model/embeddings", controller.Relay)
	relayV1Router.POST("/audio/transcriptions", controller.Relay)
	relayV1Router.POST("/audio/translations", controller.Relay)
	relayV1Router.POST("/audio/speech", controller.Relay)
	relayV1Router.GET("/files", controller.RelayNotImplemented)
	relayV1Router.POST("/files", controller.RelayNotImplemented)
	relayV1Router.DELETE("/files/:id", controller.RelayNotImplemented)
	relayV1Router.GET("/files/:id", controller.RelayNotImplemented)
	relayV1Router.GET("/files/:id/content", controller.RelayNotImplemented)
	relayV1Router.POST("/fine_tuning/jobs", controller.RelayNotImplemented)
	relayV1Router.GET("/fine_tuning/jobs", controller.RelayNotImplemented)
	relayV1Router.GET("/fine_tuning/jobs/:id", controller.RelayNotImplemented)
	relayV1Router.POST("/fine_tuning/jobs/:id/cancel", controller.RelayNotImplemented)
	relayV1Router.GET("/fine_tuning/jobs/:id/events", controller.RelayNotImplemented)
	relayV1Router.DELETE("/models/:model", controller.RelayNotImplemented)
	relayV1Router.POST("/moderations", controller.Relay)
	relayV1Router.POST("/assistants", controller.RelayNotImplemented)
	relayV1Router.GET("/assistants/:id", controller.RelayNotImplemented)
	relayV1Router.POST("/assistants/:id", controller.RelayNotImplemented)
	relayV1Router.DELETE("/assistants/:id", controller.RelayNotImplemented)
	relayV1Router.GET("/assistants", controller.RelayNotImplemented)
	relayV1Router.POST("/assistants/:id/files", controller.RelayNotImplemented)
	relayV1Router.GET("/assistants/:id/files/:fileId", controller.RelayNotImplemented)
	relayV1Router.DELETE("/assistants/:id/files/:fileId", controller.RelayNotImplemented)
	relayV1Router.GET("/assistants/:id/files", controller.RelayNotImplemented)
	relayV1Router.POST("/threads", controller.RelayNotImplemented)
	relayV1Router.GET("/threads/:id", controller.RelayNotImplemented)
	relayV1Router.POST("/threads/:id", controller.RelayNotImplemented)
	relayV1Router.DELETE("/threads/:id", controller.RelayNotImplemented)
	relayV1Router.POST("/threads/:id/messages", controller.RelayNotImplemented)
	relayV1Router.GET("/threads/:id/messages/:messageId", controller.RelayNotImplemented)
	relayV1Router.POST("/threads/:id/messages/:messageId", controller.RelayNotImplemented)
	relayV1Router.GET("/threads/:id/messages/:messageId/files/:filesId", controller.RelayNotImplemented)
	relayV1Router.GET("/threads/:id/messages/:messageId/files", controller.RelayNotImplemented)
	relayV1Router.POST("/threads/:id/runs", controller.RelayNotImplemented)
	relayV1Router.GET("/threads/:id/runs/:runsId", controller.RelayNotImplemented)
	relayV1Router.POST("/threads/:id/runs/:runsId", controller.RelayNotImplemented)
	relayV1Router.GET("/threads/:id/runs", controller.RelayNotImplemented)
	relayV1Router.POST("/threads/:id/runs/:runsId/submit_tool_outputs", controller.RelayNotImplemented)
	relayV1Router.POST("/threads/:id/runs/:runsId/cancel", controller.RelayNotImplemented)
	relayV1Router.GET("/threads/:id/runs/:runsId/steps/:stepId", controller.RelayNotImplemented)
	relayV1Router.GET("/threads/:id/runs/:runsId/steps", controller.RelayNotImplemented)

	// -------------------------------------
	// Every other GPT-Live endpoint is refused before authentication, body parsing
	// or channel selection. SIP calls, sideband attach, forks, Instant Connect
	// connections, call control and recording download would act on or read
	// provider sessions with the channel's upstream key, or create billable time
	// outside the gateway's metering, so the gateway could neither bill nor stop
	// it. Only the WebSocket transport and WebRTC session creation (GET and POST
	// /v1/live/sessions, above) are served.
	liveUnsupported := append(slices.Clone(relayEntryMws), controller.RelayLiveUnsupportedTransport)
	router.Any("/v1/live/sessions/:session_id", liveUnsupported...)
	router.Any("/v1/live/sessions/:session_id/*action", liveUnsupported...)
	router.Any("/v1/live/connections", liveUnsupported...)
	router.Any("/v1/live/connections/:connection_id", liveUnsupported...)

	// -------------------------------------
	// Gateway Conversations API. These endpoints are owner-scoped state CRUD that
	// perform no upstream call and must NOT enter channel distribution (proposal
	// row V11), so they use token auth but not the Distribute middleware. When the
	// response-state feature is disabled the handlers report not-found.
	conversationsMws := []gin.HandlerFunc{
		func(c *gin.Context) { done := graceful.BeginRequest(); defer done(); c.Next() },
		middleware.RelayPanicRecover(),
		middleware.TokenAuth(),
		// Throttle the quota-free Conversations write path per token so it cannot be
		// abused into unbounded gateway-state growth (proposal row L09, ST-019).
		middleware.ConversationsRateLimit(),
	}
	conversationsRouter := router.Group("/v1/conversations")
	conversationsRouter.Use(conversationsMws...)
	conversationsRouter.POST("", controller.RelayConversationCreate)
	conversationsRouter.GET("/:conversation_id", controller.RelayConversationGet)
	conversationsRouter.POST("/:conversation_id", controller.RelayConversationUpdate)
	conversationsRouter.DELETE("/:conversation_id", controller.RelayConversationDelete)
	conversationsRouter.POST("/:conversation_id/items", controller.RelayConversationItemsCreate)
	conversationsRouter.GET("/:conversation_id/items", controller.RelayConversationItemsList)
	conversationsRouter.GET("/:conversation_id/items/:item_id", controller.RelayConversationItemGet)
	conversationsRouter.DELETE("/:conversation_id/items/:item_id", controller.RelayConversationItemDelete)

	// -------------------------------------
	relayV2Router := router.Group("/v2")
	relayV2Router.Use(relayMws...)
	relayV2Router.POST("/rerank", controller.Relay)

	// -------------------------------------
	// Zhipu-compatible OCR endpoint: /api/paas/v4/layout_parsing
	relayZhipuRouter := router.Group("/api/paas/v4")
	relayZhipuRouter.Use(relayMws...)
	relayZhipuRouter.POST("/layout_parsing", controller.Relay)
	relayZhipuRouter.POST("/voice/clone", controller.Relay)
}

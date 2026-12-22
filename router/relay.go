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
	relayEntryMws := []gin.HandlerFunc{
		// Track in-flight requests for graceful shutdown/drain
		func(c *gin.Context) { done := graceful.BeginRequest(); defer done(); c.Next() },
		middleware.RelayPanicRecover(),
	}
	// The provider signs the raw bytes of a GPT-Live webhook. The route is therefore
	// registered before the middlewares below, which decode, detect or rewrite bodies.
	router.POST("/v1/live/webhooks/:channel_uuid", append(slices.Clone(relayEntryMws), controller.RelayLiveWebhook)...)

	// Rewrite various Claude Code prefixes to the canonical /v1/messages path.
	// Put this before other middlewares to avoid double-running them on redispatch.
	router.Use(
		middleware.RewriteClaudeMessagesPrefix("/v1/v1/messages", router),
		middleware.RewriteClaudeMessagesPrefix("/openai/v1/messages", router),
		middleware.RewriteClaudeMessagesPrefix("/openai/v1/v1/messages", router),
		middleware.RewriteClaudeMessagesPrefix("/api/v1/v1/messages", router),
	)

	router.Use(middleware.CORS())
	// The WebRTC side of Realtime translation cannot be metered. The answer is the same
	// for everybody, so it needs neither the body nor a channel.
	for _, resource := range []string{"calls", "client_secrets"} {
		router.POST("/v1/realtime/translations/"+resource, append(slices.Clone(relayEntryMws), controller.RefuseRealtimeTranslationWebRTC)...)
	}
	// The same holds for the ephemeral tokens of Gemini Live, at the paths that Google's
	// SDKs request.
	for _, version := range []string{"v1beta", "v1alpha"} {
		router.POST("/"+version+"/auth_tokens", append(slices.Clone(relayEntryMws), controller.RefuseGeminiLiveTokens)...)
	}
	// An ephemeral credential would let a browser start calls that the gateway never sees.
	// The refusal names the metered endpoints.
	for _, resource := range []string{"client_secrets", "sessions", "transcription_sessions"} {
		router.POST("/v1/realtime/"+resource, append(slices.Clone(relayEntryMws), controller.RelayRealtimeSessions)...)
	}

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
	relayV1Router.GET("/realtime/translations", controller.RelayRealtimeTranslation)
	// GPT-Live WebSocket transport. Official SDKs connect with no query string and
	// name the model in the first session.start frame, so Distribute defers channel
	// selection to the handler for a model-less handshake.
	relayV1Router.GET("/live/sessions", controller.RelayLiveSession)
	// GPT-Live creation of WebRTC sessions and outbound SIP calls. The model is read
	// from session.model of the JSON body, so TokenAuth enforces the token allow-list
	// and Distribute selects a live-capable channel before the handler creates and
	// meters the session.
	relayV1Router.POST("/live/sessions", controller.RelayLiveCreateSession)
	// GPT-Live Instant Connect tickets name their model the same way.
	relayV1Router.POST("/live/connections", controller.RelayLiveConnect)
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
	relayV1Router.POST("/decisions", controller.Relay)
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
	// Realtime over WebSocket. With ?call_id= it connects to a running call of the caller,
	// which belongs to the channel that started it, so no channel is selected.
	router.GET("/v1/realtime", slices.Concat(relayEntryMws, []gin.HandlerFunc{tokenAuth, middleware.GlobalRelayRateLimit(), divertRealtimeCall},
		relayDistributionMws[1:], []gin.HandlerFunc{controller.RelayRealtime})...)
	// Realtime calls over WebRTC and SIP. The handlers read the model from the form or the
	// session and select a channel themselves, or use the channel of the caller's call.
	realtimeCallRouter := router.Group("/v1/realtime/calls")
	realtimeCallRouter.Use(slices.Concat(relayEntryMws, []gin.HandlerFunc{tokenAuth, middleware.BindUserGroup(), middleware.GlobalRelayRateLimit()})...)
	{
		// These start billable calls.
		realtimeCallRouter.POST("", middleware.LowBalanceRelayRateLimit(), controller.RelayRealtimeCall)
		realtimeCallRouter.POST("/:call_id/accept", middleware.LowBalanceRelayRateLimit(), controller.RelayRealtimeCallAccept)
		realtimeCallRouter.POST("/:call_id/reject", controller.RelayRealtimeCallReject)
		realtimeCallRouter.POST("/:call_id/refer", controller.RelayRealtimeCallRefer)
		realtimeCallRouter.POST("/:call_id/hangup", controller.RelayRealtimeCallHangup)
	}

	// -------------------------------------
	// GPT-Live operations on an existing session. They name no model, and every
	// session belongs to the channel that created it, so they authenticate without
	// channel distribution: the handlers check the owner and use that channel, or
	// select one for an inbound call.
	liveSessionRouter := router.Group("/v1/live/sessions/:session_id")
	liveSessionRouter.Use(slices.Concat(relayEntryMws, []gin.HandlerFunc{tokenAuth, middleware.BindUserGroup(), middleware.GlobalRelayRateLimit()})...)
	{
		liveSessionRouter.GET("/attach", controller.RelayLiveAttach)
		liveSessionRouter.GET("/content", controller.RelayLiveContent)
		liveSessionRouter.POST("/reject", controller.RelayLiveReject)
		liveSessionRouter.POST("/refer", controller.RelayLiveRefer)
		liveSessionRouter.POST("/hangup", controller.RelayLiveHangup)
		// These start billable sessions.
		liveSessionRouter.POST("/accept", middleware.LowBalanceRelayRateLimit(), controller.RelayLiveAccept)
		liveSessionRouter.POST("/fork", middleware.LowBalanceRelayRateLimit(), controller.RelayLiveFork)
		liveSessionRouter.GET("/fork", middleware.LowBalanceRelayRateLimit(), controller.RelayLiveForkWebSocket)
	}
	// A refreshed ticket stays with the channel that issued it.
	router.POST("/v1/live/connections/:connection_id", slices.Concat(relayEntryMws, []gin.HandlerFunc{tokenAuth, middleware.BindUserGroup(),
		middleware.GlobalRelayRateLimit(), middleware.LowBalanceRelayRateLimit(), controller.RelayLiveRefreshConnection})...)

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

// divertRealtimeCall serves a Realtime WebSocket that names a running call and ends the
// chain, so that no channel is selected for it. Parameters: c is the authenticated request.
// Returns: none; every other request continues.
func divertRealtimeCall(c *gin.Context) {
	if c.Query("call_id") != "" {
		controller.RelayRealtimeCallAttach(c)
		c.Abort()
	}
}

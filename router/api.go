package router

import (
	"net/http"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/controller"
	"github.com/Laisky/one-api/controller/auth"
	"github.com/Laisky/one-api/middleware"
)

// postOnlyActionPaths lists state-changing actions, relative to /api, that
// accepted GET before issue #479 and now require POST.
var postOnlyActionPaths = []string{
	"/oauth/wechat",
	"/oauth/wechat/bind",
	"/oauth/email/bind",
	"/user/logout",
	"/user/token",
	"/user/aff",
	"/user/totp/setup",
	"/channel/test",
	"/channel/test/:id",
	"/channel/update_balance",
	"/channel/update_balance/:id",
}

// rejectLegacyActionGET answers a GET to a POST-only action with 405 and an
// Allow header so legacy clients learn the migration. It performs no
// authentication, session write or other side effect.
func rejectLegacyActionGET(c *gin.Context) {
	gmw.GetLogger(c).Debug("rejected legacy GET to POST-only action", zap.String("route", c.FullPath()))
	c.Header("Allow", http.MethodPost)
	c.JSON(http.StatusMethodNotAllowed, gin.H{
		"success": false,
		"message": "This endpoint requires POST; GET no longer performs this action",
	})
}

// SetApiRouter registers the management and dashboard API routes on router.
func SetApiRouter(router *gin.Engine) {
	apiRouter := router.Group("/api")
	apiRouter.Use(gzip.Gzip(gzip.DefaultCompression))
	apiRouter.Use(middleware.GlobalAPIRateLimit())
	{
		apiRouter.GET("/status", controller.GetStatus)
		apiRouter.GET("/browser-config", controller.GetBrowserConfig)
		apiRouter.GET("/status/channel", controller.GetChannelStatus)
		apiRouter.GET("/models", middleware.AdminAuth(), controller.DashboardListModels)
		// Zero-config default models per channel type, the lists new channels and resets use.
		apiRouter.GET("/models/defaults", middleware.AdminAuth(), controller.DashboardListDefaultModels)
		// Public endpoint: anonymous users see all supported models; logged-in users see only allowed models
		apiRouter.GET("/models/display", middleware.OptionalUserAuth(), controller.GetModelsDisplay)
		// Public endpoint: list enabled MCP servers and their enabled tools
		apiRouter.GET("/tools/display", controller.GetToolsDisplay)
		apiRouter.GET("/notice", controller.GetNotice)
		apiRouter.GET("/about", controller.GetAbout)
		apiRouter.GET("/home_page_content", controller.GetHomePageContent)
		apiRouter.GET("/verification", middleware.CriticalRateLimit(), middleware.TurnstileCheck(), controller.SendEmailVerification)
		apiRouter.GET("/reset_password", middleware.CriticalRateLimit(), middleware.TurnstileCheck(), controller.SendPasswordResetEmail)
		apiRouter.GET("/user/get-by-token", middleware.TokenAuth(), controller.GetSelfByToken)
		apiRouter.GET("/available_models", middleware.TokenAuth(), controller.GetAvailableModelsByToken)
		apiRouter.POST("/user/reset", middleware.CriticalRateLimit(), controller.ResetPassword)
		apiRouter.POST("/payment/stripe/webhook", controller.StripeWebhook)
		apiRouter.GET("/oauth/github", middleware.CriticalRateLimit(), auth.GitHubOAuth)
		apiRouter.GET("/oauth/oidc", middleware.CriticalRateLimit(), auth.OidcAuth)
		apiRouter.GET("/oauth/lark", middleware.CriticalRateLimit(), auth.LarkOAuth)
		apiRouter.GET("/oauth/state", middleware.CriticalRateLimit(), middleware.SessionWriteNavigationGuard(), auth.GenerateOAuthCode)
		apiRouter.POST("/oauth/wechat", middleware.CriticalRateLimit(), middleware.SessionMutationGuard(), auth.WeChatAuth)
		// Completes an OAuth/WeChat login of a TOTP-enabled account; the pending
		// marker lives in the session cookie, so provenance is always required.
		apiRouter.POST("/oauth/totp", middleware.CriticalRateLimit(), middleware.PendingLoginMutationGuard(), controller.OAuthTotpLogin)
		apiRouter.POST("/oauth/wechat/bind", middleware.CriticalRateLimit(), middleware.UserAuth(), auth.WeChatBind)
		apiRouter.POST("/oauth/email/bind", middleware.CriticalRateLimit(), middleware.UserAuth(), controller.EmailBind)
		apiRouter.POST("/topup", middleware.AdminAuth(), controller.AdminTopUp)
		// Former GET actions answer GET with 405 before any authentication or
		// side effect, instead of falling through to parameterized read routes.
		for _, path := range postOnlyActionPaths {
			apiRouter.GET(path, rejectLegacyActionGET)
		}

		userRoute := apiRouter.Group("/user")
		{
			userRoute.POST("/register", middleware.CriticalRateLimit(), middleware.TurnstileCheck(), controller.Register)
			userRoute.POST("/login", middleware.CriticalRateLimit(), middleware.SessionMutationGuard(), controller.Login)
			userRoute.POST("/passkey/login/begin", middleware.CriticalRateLimit(), middleware.SessionMutationGuard(), controller.PasskeyLoginBegin)
			userRoute.POST("/passkey/login/finish", middleware.CriticalRateLimit(), middleware.SessionMutationGuard(), controller.PasskeyLoginFinish)
			userRoute.POST("/logout", middleware.SessionMutationGuard(), controller.Logout)

			selfRoute := userRoute.Group("/")
			selfRoute.Use(middleware.UserAuth())
			{
				selfRoute.GET("/dashboard", controller.GetUserDashboard)
				selfRoute.GET("/dashboard/users", controller.GetDashboardUsers)
				selfRoute.GET("/self", controller.GetSelf)
				selfRoute.PUT("/self", controller.UpdateSelf)
				selfRoute.DELETE("/self", controller.DeleteSelf)
				selfRoute.POST("/token", controller.GenerateAccessToken)
				selfRoute.POST("/aff", controller.GetAffCode)
				selfRoute.POST("/topup", controller.TopUp)
				selfRoute.POST("/topup/stripe", controller.CreateStripeCheckout)
				selfRoute.GET("/topup/stripe/orders", controller.ListStripePaymentOrders)
				selfRoute.GET("/topup/stripe/orders/:session_id", controller.GetStripePaymentOrder)
				selfRoute.GET("/available_models", controller.GetUserAvailableModels)
				selfRoute.GET("/totp/status", controller.GetTotpStatus)
				selfRoute.POST("/totp/setup", controller.SetupTotp)
				selfRoute.POST("/totp/confirm", controller.ConfirmTotp)
				selfRoute.POST("/totp/disable", controller.DisableTotp)

				// Passkey (WebAuthn) management – authenticated users
				selfRoute.GET("/passkey", controller.PasskeyList)
				selfRoute.POST("/passkey/register/begin", controller.PasskeyRegisterBegin)
				selfRoute.POST("/passkey/register/finish", controller.PasskeyRegisterFinish)
				selfRoute.DELETE("/passkey/:id", controller.PasskeyDelete)
				selfRoute.PUT("/passkey/:id", controller.PasskeyRename)
			}

			adminRoute := userRoute.Group("/")
			adminRoute.Use(middleware.AdminAuth())
			{
				adminRoute.GET("/", controller.GetAllUsers)
				adminRoute.GET("/search", controller.SearchUsers)
				adminRoute.GET("/:id", controller.GetUser)
				adminRoute.POST("/", controller.CreateUser)
				adminRoute.POST("/manage", controller.ManageUser)
				adminRoute.PUT("/", controller.UpdateUser)
				adminRoute.DELETE("/:id", controller.DeleteUser)
				adminRoute.GET("/totp/status/:id", controller.AdminGetUserTotpStatus)
				adminRoute.POST("/totp/disable/:id", controller.AdminDisableUserTotp)
			}
		}
		optionRoute := apiRouter.Group("/option")
		optionRoute.Use(middleware.RootAuth())
		{
			optionRoute.GET("/", controller.GetOptions)
			optionRoute.PUT("/", controller.UpdateOption)
		}
		channelRoute := apiRouter.Group("/channel")
		channelRoute.Use(middleware.AdminAuth())
		{
			channelRoute.GET("/", controller.GetAllChannels)
			channelRoute.GET("/search", controller.SearchChannels)
			channelRoute.GET("/models", controller.ListAllModels)
			channelRoute.GET("/metadata", controller.GetChannelMetadata)
			channelRoute.GET("/:id", controller.GetChannel)
			channelRoute.POST("/test", controller.TestChannels)
			channelRoute.POST("/test/:id", controller.TestChannel)
			channelRoute.POST("/update_balance", controller.UpdateAllChannelsBalance)
			channelRoute.POST("/update_balance/:id", controller.UpdateChannelBalance)
			channelRoute.GET("/pricing/:id", controller.GetChannelPricing)
			channelRoute.GET("/default-pricing", controller.GetChannelDefaultPricing)
			channelRoute.POST("/pricing-readiness", controller.CheckChannelPricingReadiness)
			channelRoute.POST("/", controller.AddChannel)
			channelRoute.POST("/:id/duplicate", controller.DuplicateChannel)
			channelRoute.POST("/:id/reset_models", controller.ResetChannelModels)
			channelRoute.POST("/reset_models", controller.ResetSelectedChannelModels)
			channelRoute.POST("/selection", controller.ResolveChannelSelection)
			channelRoute.POST("/delete_selected_disabled", controller.DeleteSelectedDisabledChannels)
			channelRoute.PUT("/", controller.UpdateChannel)
			channelRoute.PUT("/pricing/:id", controller.UpdateChannelPricing)
			channelRoute.DELETE("/disabled", controller.DeleteDisabledChannel)
			channelRoute.DELETE("/:id", controller.DeleteChannel)
		}
		debugRoute := apiRouter.Group("/debug")
		debugRoute.Use(middleware.AdminAuth())
		{
			debugRoute.POST("/channel/:id/debug", controller.DebugChannelModelConfigs)
			debugRoute.GET("/channels", controller.DebugAllChannelModelConfigs)
			debugRoute.POST("/channel/:id/fix", controller.FixChannelModelConfigs)
			debugRoute.GET("/channels/validate", controller.ValidateAllChannelModelConfigs)
			debugRoute.POST("/channels/remigrate", controller.RemigratAllChannels)
			debugRoute.GET("/channel/:id/migration-status", controller.GetChannelMigrationStatus)
			debugRoute.POST("/channels/clean", controller.CleanAllMixedModelData)
		}
		tokenRoute := apiRouter.Group("/token")
		tokenRoute.Use(middleware.UserAuth())
		{
			tokenRoute.GET("/", controller.GetAllTokens)
			tokenRoute.GET("/search", controller.SearchTokens)
			tokenRoute.GET("/:id", controller.GetToken)
			tokenRoute.POST("/", controller.AddToken)
			tokenRoute.PUT("/", controller.UpdateToken)
			tokenRoute.DELETE("/:id", controller.DeleteToken)
			apiRouter.POST("/token/consume", middleware.TokenAuth(), controller.ConsumeToken)
			apiRouter.GET("/token/balance", middleware.TokenAuth(), controller.GetTokenBalance)
			apiRouter.GET("/token/identity", middleware.TokenIdentityAuth(), controller.GetTokenIdentity)
			apiRouter.GET("/token/transactions", middleware.TokenAuth(), controller.GetTokenTransactions)
			apiRouter.GET("/token/logs", middleware.TokenAuth(), controller.GetTokenLogs)
		}
		// Admin-scoped read-only token visibility (cross-user). Write ops stay on /api/token
		// under UserAuth so admins can never silently mutate another user's credentials.
		adminTokenRoute := apiRouter.Group("/admin/tokens")
		adminTokenRoute.Use(middleware.AdminAuth())
		{
			adminTokenRoute.GET("/", controller.AdminGetAllTokens)
			adminTokenRoute.GET("/search", controller.AdminSearchTokens)
			adminTokenRoute.GET("/:id", controller.AdminGetToken)
		}
		costRoute := apiRouter.Group("/cost")
		{
			costRoute.GET("/request/:request_id", controller.GetRequestCost)
		}
		redemptionRoute := apiRouter.Group("/redemption")
		redemptionRoute.Use(middleware.AdminAuth())
		{
			redemptionRoute.GET("/", controller.GetAllRedemptions)
			redemptionRoute.GET("/search", controller.SearchRedemptions)
			redemptionRoute.GET("/:id", controller.GetRedemption)
			redemptionRoute.POST("/", controller.AddRedemption)
			redemptionRoute.PUT("/", controller.UpdateRedemption)
			redemptionRoute.DELETE("/:id", controller.DeleteRedemption)
		}
		logRoute := apiRouter.Group("/log")
		logRoute.POST("/selection", middleware.UserAuth(), controller.ResolveLogSelection)
		logRoute.POST("/delete_selected", middleware.AdminAuth(), controller.DeleteSelectedLogs)
		logRoute.GET("/", middleware.AdminAuth(), controller.GetAllLogs)
		logRoute.DELETE("/", middleware.AdminAuth(), controller.DeleteHistoryLogs)
		logRoute.GET("/stat", middleware.AdminAuth(), controller.GetLogsStat)
		logRoute.GET("/self/stat", middleware.UserAuth(), controller.GetLogsSelfStat)
		logRoute.GET("/search", middleware.AdminAuth(), controller.SearchAllLogs)
		logRoute.GET("/self", middleware.UserAuth(), controller.GetUserLogs)
		// Additive keyset routes. They are siblings of the offset routes above,
		// never a mode of them, so the legacy response envelope stays frozen.
		logRoute.GET("/cursor", middleware.AdminAuth(), controller.GetAllLogsCursor)
		logRoute.GET("/self/cursor", middleware.UserAuth(), controller.GetUserLogsCursor)
		logRoute.GET("/self/search", middleware.UserAuth(), controller.SearchUserLogs)

		// Tracing routes
		traceRoute := apiRouter.Group("/trace")
		traceRoute.Use(middleware.UserAuth()) // Users can view traces for their own logs
		{
			traceRoute.GET("/log/:log_id", controller.GetTraceByLogId)
			traceRoute.GET("/:trace_id", controller.GetTraceByTraceId)
		}
		groupRoute := apiRouter.Group("/group")
		groupRoute.Use(middleware.AdminAuth())
		{
			groupRoute.GET("/", controller.GetGroups)
		}

		mcpServerRoute := apiRouter.Group("/mcp_servers")
		mcpServerRoute.Use(middleware.AdminAuth())
		{
			mcpServerRoute.GET("/", controller.GetMCPServers)
			mcpServerRoute.GET("", controller.GetMCPServers)
			mcpServerRoute.GET("/:id", controller.GetMCPServer)
			mcpServerRoute.POST("/", controller.CreateMCPServer)
			mcpServerRoute.POST("", controller.CreateMCPServer)
			mcpServerRoute.PUT("/:id", controller.UpdateMCPServer)
			mcpServerRoute.DELETE("/:id", controller.DeleteMCPServer)
			mcpServerRoute.POST("/:id/sync", controller.SyncMCPServer)
			mcpServerRoute.POST("/:id/test", controller.TestMCPServer)
			mcpServerRoute.GET("/:id/tools", controller.ListMCPServerTools)
		}

		mcpToolRoute := apiRouter.Group("/mcp_tools")
		mcpToolRoute.Use(middleware.AdminAuth())
		{
			mcpToolRoute.GET("/", controller.GetMCPTools)
			mcpToolRoute.GET("", controller.GetMCPTools)
		}
	}
}

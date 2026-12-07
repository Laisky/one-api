/*
Package requestctx owns One API's request context contract: Zap logging,
legacy HTTP trace IDs, and the strictly synchronous Gin adapter.
*/
package requestctx

import (
	"context"

	errors "github.com/Laisky/errors/v2"
	ginmw "github.com/Laisky/gin-middlewares/v8"
	gutils "github.com/Laisky/go-utils/v7"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
)

type loggerKey struct{}
type ginKey struct{}

// LoggerFromContext looks up the Zap logger bound to ctx without falling back.
func LoggerFromContext(ctx context.Context) (glog.Logger, bool) {
	if c, ok := ctx.(*gin.Context); ok {
		ctx = ginmw.Ctx(c)
	}
	if ctx == nil {
		return nil, false
	}
	logger, ok := ctx.Value(loggerKey{}).(glog.Logger)
	return logger, ok && logger != nil
}

// GetLogger returns the Zap logger bound to ctx, or the shared application fallback.
func GetLogger(ctx context.Context) glog.Logger {
	if logger, ok := LoggerFromContext(ctx); ok {
		return logger
	}
	return glog.Shared.Named("gin")
}

// SetLogger returns ctx with logger attached. For Gin input it also updates the request.
func SetLogger(ctx context.Context, logger glog.Logger) context.Context {
	c, ginContext := ctx.(*gin.Context)
	if ginContext {
		ctx = ginmw.Ctx(c)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, loggerKey{}, logger)
	if c != nil && c.Request != nil {
		c.Request = c.Request.WithContext(ctx)
	}
	return ctx
}

// Ctx returns the live request context for synchronous relay adapters only. It
// retains Gin for existing adapters that read per-request policy; background
// work must take a value-only snapshot instead.
func Ctx(c *gin.Context) context.Context {
	ctx := SetLogger(ginmw.Ctx(c), GetLogger(c))
	if c != nil {
		ctx = context.WithValue(ctx, ginKey{}, c)
	}
	return withTraceID(ctx, c)
}

// BackgroundCtx returns cancellation-independent observability values for c.
// It does not retain pooled Gin state or arbitrary request values.
func BackgroundCtx(c *gin.Context) context.Context {
	return withTraceID(SetLogger(ginmw.BackgroundCtx(c), GetLogger(c)), c)
}

// GetGinCtxFromStdCtx returns the live Gin request only for synchronous consumers.
func GetGinCtxFromStdCtx(ctx context.Context) (*gin.Context, bool) {
	if ctx == nil {
		return nil, false
	}
	if c, ok := ctx.(*gin.Context); ok {
		return c, c != nil
	}
	c, ok := ctx.Value(ginKey{}).(*gin.Context)
	return c, ok && c != nil
}

// TraceID returns the legacy trace ID for c and stores a generated ID when absent.
func TraceID(c *gin.Context) (gutils.JaegerTracingID, error) {
	var val string
	if c != nil {
		val = c.GetString(gutils.TracingKey)
		if val == "" && c.Request != nil {
			val = c.Request.Header.Get(gutils.TracingKey.String())
		}
	}
	if val == "" {
		tid, err := gutils.NewJaegerTracingID(0, 0, 0, 0)
		if err != nil {
			return tid, errors.Wrap(err, "create trace ID")
		}
		val = tid.String()
	}
	if c != nil {
		c.Set(gutils.TracingKey, val)
	}
	return gutils.JaegerTracingID(val), nil
}

// withTraceID copies c's legacy correlation value to ctx by value.
func withTraceID(ctx context.Context, c *gin.Context) context.Context {
	tid, err := TraceID(c)
	if err != nil {
		GetLogger(ctx).Error("failed to resolve request trace ID", zap.Error(err))
		return ctx
	}
	return context.WithValue(ctx, gutils.TracingKey, tid.String())
}

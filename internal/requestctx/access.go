package requestctx

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	gutils "github.com/Laisky/go-utils/v7"
	gcommon "github.com/Laisky/go-utils/v7/common"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
)

type accessOptions struct {
	logger glog.Logger
	level  string
	color  bool
}

// LoggerMwOptFunc configures the application's Zap HTTP access log.
type LoggerMwOptFunc func(*accessOptions)

// WithLogger returns an option that uses logger for access events.
func WithLogger(logger glog.Logger) LoggerMwOptFunc {
	return func(o *accessOptions) { o.logger = logger }
}

// WithLevel returns an option that controls the access event's level.
func WithLevel(level string) LoggerMwOptFunc {
	return func(o *accessOptions) { o.level = level }
}

// WithLoggerMwColored returns an option that retains ANSI status colors.
func WithLoggerMwColored() LoggerMwOptFunc {
	return func(o *accessOptions) { o.color = true }
}

// NewLoggerMiddleware returns the One API access logger. It retains the
// legacy wire header and stable Zap message and fields used by the sampling,
// OTLP and file sinks, independent of upstream middleware log schema changes.
func NewLoggerMiddleware(opts ...LoggerMwOptFunc) gin.HandlerFunc {
	o := accessOptions{logger: glog.Shared.Named("gin-middlewares"), level: glog.LevelDebug.String()}
	for _, apply := range opts {
		apply(&o)
	}
	return func(c *gin.Context) {
		start := time.Now()
		logger, _ := LoggerFromContext(c)
		if logger == nil {
			logger = o.logger
		}
		tid, err := TraceID(c)
		if err != nil {
			logger.Error("failed to resolve request trace ID", zap.Error(err))
		}
		req := c.Request
		logger = logger.With(
			zap.String("url", redactURLForLogging(req.URL)),
			zap.String("remote", req.RemoteAddr),
			zap.String("host", req.Host),
			zap.String("trace_id", tid.String()),
			zap.String("cost", gutils.CostSecs(time.Since(start))),
		)
		switch req.Method {
		case http.MethodHead, http.MethodGet, http.MethodOptions:
		default:
			logger = logger.With(zap.String("request_size", gcommon.HumanReadableByteCount(req.ContentLength, true)))
		}

		SetLogger(c, logger)
		c.Header(gutils.TracingKey.String(), tid.String())
		c.Next()

		logger = logger.With(zap.String("response_size", gcommon.HumanReadableByteCount(int64(c.Writer.Size()), true)))
		message := accessMessage(c.Writer.Status(), req.Method, o.color)
		if o.level == glog.LevelInfo.String() {
			logger.Info(message)
		} else {
			logger.Debug(message)
		}
	}
}

// accessMessage returns the stable status and method key used by Zap sampling.
func accessMessage(status int, method string, colored bool) string {
	message := strconv.Itoa(status) + " " + method
	if !colored {
		return message
	}
	switch status / 100 {
	case 2:
		return gutils.Color(gutils.ANSIColorFgGreen, message)
	case 4:
		return gutils.Color(gutils.ANSIColorFgYellow, message)
	case 5:
		return gutils.Color(gutils.ANSIColorFgRed, message)
	default:
		return gutils.Color(gutils.ANSIColorFgCyan, message)
	}
}

// redactURLForLogging preserves the access URL field and hides credential query values.
func redactURLForLogging(u *url.URL) string {
	if u == nil {
		return ""
	}
	if u.RawQuery == "" {
		return u.String()
	}
	query := u.Query()
	redacted := false
	for name := range query {
		switch strings.ToLower(name) {
		case "access_token", "api_key", "authorization", "client_secret", "code", "id_token", "key",
			"password", "passwd", "refresh_token", "secret", "sig", "signature", "token":
			query.Set(name, "[REDACTED]")
			redacted = true
		}
	}
	if !redacted {
		return u.String()
	}
	copy := *u
	copy.RawQuery = query.Encode()
	return copy.String()
}

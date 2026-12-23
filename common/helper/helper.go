package helper

import (
	"fmt"
	"html/template"
	"math"

	"net"
	"net/http"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/identity"
	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/common/random"
)

// OpenBrowser attempts to launch the system browser pointing at the provided URL.
// Any failure is logged but not returned to the caller.
func OpenBrowser(url string) {
	var err error

	switch runtime.GOOS {
	case "linux":
		err = exec.Command("xdg-open", url).Start()
	case "windows":
		err = exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	case "darwin":
		err = exec.Command("open", url).Start()
	}
	if err != nil {
		logger.Logger.Error("failed to open browser", zap.Error(err))
	}
}

// RespondError logs the error with a context-aware logger (preserving trace info)
// and returns HTTP 200 with {success:false, message: err.Error()}. This is the
// canonical helper for error responses from controllers — prefer this over
// inlining the JSON body so every error response gets logged with request context.
func RespondError(c *gin.Context, err error) {
	RespondErrorWithStatus(c, http.StatusOK, err)
}

// RespondErrorWithStatus is the status-code-aware variant of RespondError, for
// callers that need to return a non-200 status (e.g. 4xx in middleware).
// It logs the error with the context-aware logger and writes the standard
// {success:false, message: err.Error()} body.
func RespondErrorWithStatus(c *gin.Context, status int, err error) {
	if err == nil {
		err = errors.New("unknown error")
	}

	log := gmw.GetLogger(c)
	fields := []zap.Field{
		zap.Int("status", status),
		zap.String("method", c.Request.Method),
		zap.String("url", common.SanitizeURLForLogging(c.Request.URL.String())),
	}
	// Identity the bound request logger does not already carry: values published
	// on the gin context after the last bind, plus identity tagged onto the error
	// where the entity struct was in hand. Duplicates are suppressed.
	fields = append(fields, identity.ExtraFields(c, err)...)

	// Client-caused conditions — bad input, an expired token, a user out of quota —
	// are expected in normal operation and are logged at WARN without the verbose
	// stack trace, to avoid alert noise. ERROR is reserved for genuine server-side
	// faults, which page an on-call engineer.
	//
	// The decision comes from the error itself (errkind), NOT from the status code:
	// this helper answers /api/* with HTTP 200 plus {"success":false,...}, so a
	// status-derived rule logged every client mistake — including running out of
	// quota — at ERROR with a full stack.
	if errkind.LogAsWarn(status, err) {
		log.Warn("http handler client error",
			append(fields,
				zap.String("error_kind", errkind.Of(err).String()),
				zap.String("error", err.Error()))...)
	} else {
		log.Error("http handler error",
			append(fields,
				zap.String("error_kind", errkind.Of(err).String()),
				zap.Error(err))...)
	}

	c.JSON(status, gin.H{
		"success": false,
		"message": err.Error(),
	})
}

// GetIp returns the first detected non-loopback IPv4 address for the host, preferring private ranges.
func GetIp() (ip string) {
	ips, err := net.InterfaceAddrs()
	if err != nil {
		logger.Logger.Error("failed to get IP addresses", zap.Error(err))
		return ip
	}

	for _, a := range ips {
		if ipNet, ok := a.(*net.IPNet); ok && !ipNet.IP.IsLoopback() {
			if ipNet.IP.To4() != nil {
				ip = ipNet.IP.String()
				if strings.HasPrefix(ip, "10") {
					return
				}
				if strings.HasPrefix(ip, "172") {
					return
				}
				if strings.HasPrefix(ip, "192.168") {
					return
				}
				ip = ""
			}
		}
	}
	return
}

var sizeKB = 1024
var sizeMB = sizeKB * 1024
var sizeGB = sizeMB * 1024

// Bytes2Size converts a byte count into a human-readable string using the largest appropriate unit.
func Bytes2Size(num int64) string {
	numStr := ""
	unit := "B"
	if num/int64(sizeGB) > 1 {
		numStr = fmt.Sprintf("%.2f", float64(num)/float64(sizeGB))
		unit = "GB"
	} else if num/int64(sizeMB) > 1 {
		numStr = fmt.Sprintf("%d", int(float64(num)/float64(sizeMB)))
		unit = "MB"
	} else if num/int64(sizeKB) > 1 {
		numStr = fmt.Sprintf("%d", int(float64(num)/float64(sizeKB)))
		unit = "KB"
	} else {
		numStr = fmt.Sprintf("%d", num)
	}
	return numStr + " " + unit
}

// Interface2String converts primitive types into their string representation, returning a default marker otherwise.
func Interface2String(inter any) string {
	switch inter := inter.(type) {
	case string:
		return inter
	case int:
		return fmt.Sprintf("%d", inter)
	case float64:
		return fmt.Sprintf("%f", inter)
	}
	return "Not Implemented"
}

// UnescapeHTML marks the string as trusted HTML so it bypasses escaping in templates.
func UnescapeHTML(x string) any {
	return template.HTML(x)
}

// IntMax returns the greater of the two integer arguments.
func IntMax(a int, b int) int {
	if a >= b {
		return a
	} else {
		return b
	}
}

// GenRequestID generates a request identifier combining time-based and random components.
func GenRequestID() string {
	return GetTimeString() + random.GetRandomNumberString(8)
}

// Removed std context ID extractors; callers must pass IDs explicitly via gin.Context

// GetResponseID formats the gin context request ID into an OpenAI-style response identifier.
func GetResponseID(c *gin.Context) string {
	logID := c.GetString(RequestIdKey)
	return fmt.Sprintf("chatcmpl-%s", logID)
}

// Max returns the greater of the two integer arguments.
func Max(a int, b int) int {
	if a >= b {
		return a
	} else {
		return b
	}
}

// AssignOrDefault returns value when non-empty, otherwise defaultValue.
func AssignOrDefault(value string, defaultValue string) string {
	if len(value) != 0 {
		return value
	}
	return defaultValue
}

// MessageWithRequestId appends the request identifier to the supplied message for log clarity.
func MessageWithRequestId(message string, id string) string {
	return fmt.Sprintf("%s (request id: %s)", message, id)
}

// String2Int converts the string into an integer, returning zero on parse failure.
func String2Int(str string) int {
	num, err := strconv.Atoi(str)
	if err != nil {
		return 0
	}
	return num
}

// Float64PtrMax caps the referenced float64 at maxValue while preserving nil pointers.
func Float64PtrMax(p *float64, maxValue float64) *float64 {
	if p == nil {
		return nil
	}
	if *p > maxValue {
		return &maxValue
	}
	return p
}

// Float64PtrMin raises the referenced float64 to at least minValue while preserving nil pointers.
func Float64PtrMin(p *float64, minValue float64) *float64 {
	if p == nil {
		return nil
	}
	if *p < minValue {
		return &minValue
	}
	return p
}

// SaturatingAdd adds two nonnegative quantities, such as quotas or token counts. It returns
// their sum, or math.MaxInt64 when that overflows.
func SaturatingAdd(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

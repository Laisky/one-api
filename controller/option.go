package controller

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing/ratio"
)

// isSensitiveOptionKey reports whether the option key holds a secret value
// (e.g. tokens, secrets, passwords, secret keys, API keys) and should never be
// echoed back to the client or overwritten with an empty value submitted by a UI form.
func isSensitiveOptionKey(key string) bool {
	return strings.HasSuffix(key, "Token") ||
		strings.HasSuffix(key, "Secret") ||
		strings.HasSuffix(key, "SecretKey") ||
		strings.HasSuffix(key, "Password") ||
		strings.HasSuffix(key, "APIKey")
}

// GetOptions returns the current configuration options excluding sensitive values.
func GetOptions(c *gin.Context) {
	options := make([]*model.Option, 0)
	config.OptionMapRWMutex.Lock()
	for k, v := range config.OptionMap {
		if isSensitiveOptionKey(k) {
			continue
		}
		if k == "BrowserSentryConfig" {
			parsed, err := config.ParseBrowserSentryConfig(v)
			v = ""
			if err == nil && parsed != nil {
				encoded, err := json.Marshal(parsed)
				if err == nil {
					v = string(encoded)
				}
			}
		}
		options = append(options, &model.Option{
			Key:   k,
			Value: helper.Interface2String(v),
		})
	}
	config.OptionMapRWMutex.Unlock()
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    options,
	})
}

// UpdateOption persists a configuration option after validating prerequisite fields for feature toggles.
func UpdateOption(c *gin.Context) {
	lg := gmw.GetLogger(c)
	var req struct {
		Key   string `json:"key"`
		Value string `json:"value"`
		// Clear explicitly removes a stored secret, distinguishing an intentional
		// wipe from an empty form submission (which is ignored for sensitive keys).
		Clear bool `json:"clear"`
	}
	if err := json.NewDecoder(c.Request.Body).Decode(&req); err != nil {
		helper.RespondErrorWithStatus(c, http.StatusBadRequest, errors.New(invalidParameterMessage))
		return
	}
	option := model.Option{Key: req.Key, Value: req.Value}
	// Protect sensitive options from accidental
	// overwrite when the client submits an empty string. GetOptions strips these values
	// before returning them, so a UI form will always render them empty; saving the form
	// must therefore treat empty as "no change" rather than wiping the stored secret —
	// unless the client explicitly asks to clear it. NEVER log the value itself.
	if req.Clear && isSensitiveOptionKey(option.Key) {
		option.Value = ""
	} else if strings.TrimSpace(option.Value) == "" && isSensitiveOptionKey(option.Key) {
		lg.Debug("ignored empty value for sensitive option to prevent overwrite",
			zap.String("key", option.Key))
		c.JSON(http.StatusOK, gin.H{
			"success": true,
			"message": "empty value ignored for sensitive option",
		})
		return
	}
	switch option.Key {
	case "BrowserSentryConfig":
		value, err := config.ParseBrowserSentryConfig(option.Value)
		if err != nil {
			helper.RespondErrorWithStatus(c, http.StatusBadRequest, err)
			return
		}
		option.Value = ""
		if value != nil {
			encoded, err := json.Marshal(value)
			if err != nil {
				helper.RespondError(c, errors.Wrap(err, "encode public browser configuration"))
				return
			}
			option.Value = string(encoded)
		}
	case "Theme":
		// Backward compatibility: redirect "default" to "modern"
		if option.Value == "default" {
			option.Value = "modern"
		}
		if !config.ValidThemes[option.Value] {
			helper.RespondError(c, errkind.InvalidRequestErr(errors.New("invalid theme")))
			return
		}
	case "EmailProvider":
		// Normalize and reject typos before they are persisted. An empty value is
		// accepted and means "auto" (Resend when an API key is set, otherwise SMTP).
		val := strings.ToLower(strings.TrimSpace(option.Value))
		if val != "" && val != "smtp" && val != "resend" {
			helper.RespondError(c, errkind.InvalidRequestErr(errors.Errorf("invalid email provider %q (expected \"smtp\", \"resend\", or empty)", val)))
			return
		}
		option.Value = val
	case "GroupRatio":
		// Settings is the only place groups are created, so validate the whole
		// catalog before model.UpdateOption persists it: a rejected value must
		// leave both the stored option and the live catalog unchanged.
		if err := ratio.ValidateGroupRatioUpdate(option.Value); err != nil {
			helper.RespondError(c, errkind.InvalidRequestErr(err))
			return
		}
	case "GitHubOAuthEnabled":
		if option.Value == "true" && config.GitHubClientId == "" {
			helper.RespondError(c, errkind.InvalidRequestErr(errors.New("Unable to enable GitHub OAuth, please fill in the GitHub Client Id and GitHub Client Secret first!")))
			return
		}
	case "EmailDomainRestrictionEnabled":
		if option.Value == "true" && len(config.EmailDomainWhitelist) == 0 {
			helper.RespondError(c, errkind.InvalidRequestErr(errors.New("Unable to enable email domain restriction, please fill in the restricted email domains first!")))
			return
		}
	case "WeChatAuthEnabled":
		if option.Value == "true" && config.WeChatServerAddress == "" {
			helper.RespondError(c, errkind.InvalidRequestErr(errors.New("Unable to enable WeChat login, please fill in the relevant configuration information for WeChat login first!")))
			return
		}
	case "TurnstileCheckEnabled":
		if option.Value == "true" && config.TurnstileSiteKey == "" {
			helper.RespondError(c, errkind.InvalidRequestErr(errors.New("Unable to enable Turnstile verification, please fill in the relevant configuration information for Turnstile verification first!")))
			return
		}
	}
	if err := model.UpdateOption(option.Key, option.Value); err != nil {
		helper.RespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
	})
}

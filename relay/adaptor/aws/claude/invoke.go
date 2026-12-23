package aws

import (
	"encoding/json"
	"net/http"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// invokeError wraps an SDK, protocol, or delivery failure once for the relay.
// It retains real AWS HTTP status codes when available and never logs payloads.
func invokeError(err error) *relaymodel.ErrorWithStatusCode {
	wrapped := utils.WrapErr(errors.Wrap(err, "AWS Claude Invoke"))
	wrapped.StatusCode = http.StatusBadGateway
	var status interface{ HTTPStatusCode() int }
	if errors.As(err, &status) && status.HTTPStatusCode() >= 400 && status.HTTPStatusCode() <= 599 {
		wrapped.StatusCode = status.HTTPStatusCode()
	}
	return wrapped
}

// Handler executes one non-streaming Claude Invoke request. It returns the last
// verified receipt even when response conversion or client delivery fails, so
// the existing controller can settle consumed tokens rather than refund them.
func Handler(c *gin.Context, client *bedrockruntime.Client, modelName string) (result *relaymodel.ErrorWithStatusCode, usage *relaymodel.Usage) {
	target, err := resolveClaudeInvokeModel(c, client)
	if err != nil {
		return invokeError(err), nil
	}
	body, err := claudeInvokeBody(c)
	if err != nil {
		return invokeError(err), nil
	}
	utils.MarkInvocation(c)
	response, err := client.InvokeModel(gmw.Ctx(c), &bedrockruntime.InvokeModelInput{
		ModelId: aws.String(target), Accept: aws.String("application/json"), ContentType: aws.String("application/json"), Body: body,
	})
	if err != nil {
		return utils.InvocationError(c, err), nil
	}
	// HTTP success proves AWS accepted the invocation, not that zero tokens
	// were billed. Preserve the existing estimated-settlement path when a
	// malformed response prevents receipt recovery, and forbid paid replay.
	defer func() {
		if result != nil && usage == nil {
			usage = &relaymodel.Usage{BillingEstimateReason: "missing_usage_after_accepted_aws_claude_invoke"}
		}
	}()
	if response == nil {
		return invokeError(errors.New("missing Claude Invoke response")), nil
	}
	gmw.GetLogger(c).Debug("received AWS Claude Invoke response", zap.Int("body_bytes", len(response.Body)))
	var envelope struct {
		Type  string          `json:"type"`
		Model string          `json:"model"`
		Usage json.RawMessage `json:"usage"`
		Error anthropic.Error `json:"error"`
	}
	if !json.Valid(response.Body) {
		return invokeError(errors.New("invalid Claude response JSON")), nil
	}
	if err := json.Unmarshal(response.Body, &envelope); err != nil {
		return invokeError(errors.Wrap(err, "decode Claude response")), nil
	}
	usage, complete, err := anthropic.MessageUsage(c, envelope.Model, envelope.Usage)
	if err != nil {
		return invokeError(err), nil
	}
	if envelope.Type != "message" || envelope.Error.Type != "" {
		return invokeError(errors.New("Claude Invoke returned an error or invalid message envelope")), usage
	}
	if !complete {
		return invokeError(errors.New("Claude Invoke response has no complete token receipt")), usage
	}
	var answer []byte
	if c.GetBool(ctxkey.ClaudeMessagesNative) {
		answer, err = nativeAnswer(response.Body, modelName)
	} else {
		answer, err = anthropic.ConvertAnswer(c, response.Body, modelName, usage)
	}
	if err != nil {
		return invokeError(err), usage
	}
	c.Header("Content-Type", "application/json")
	c.Status(http.StatusOK)
	if err := anthropic.WriteAnswer(c, answer); err != nil {
		return invokeError(err), usage
	}
	return nil, usage
}

// nativeAnswer names the requested model in a native answer and keeps every other field.
// Parameters: raw is the answer and name the model. Returns: the new JSON.
func nativeAnswer(raw []byte, name string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, errors.Wrap(err, "decode native Claude response")
	}
	encoded, err := json.Marshal(name)
	if err != nil {
		return nil, errors.Wrap(err, "encode Claude model name")
	}
	fields["model"] = encoded
	answer, err := json.Marshal(fields)
	return answer, errors.Wrap(err, "encode native Claude response")
}

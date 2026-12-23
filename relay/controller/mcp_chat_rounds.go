package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	awsutils "github.com/Laisky/one-api/relay/adaptor/aws/utils"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/tooling"
)

// chatToolRounds is the Chat Completions format of the rounds of a gateway tool loop.
type chatToolRounds struct {
	*mcpToolLoop
	provider adaptor.Adaptor
	request  *relaymodel.GeneralOpenAIRequest
	tariff   quotautil.ComputeInput
	response *openai.TextResponse
}

// executeChatMCPToolLoop answers a Chat request whose tools the gateway runs. Parameters:
// request declares the tools of registry as functions and is changed by every round, and
// hold is the opening reservation. Returns: the answer without a failure, the usage of all
// rounds, which is nil when no provider did any work, the tools that ran, the quota held
// for the rounds in addition to hold, and the failure.
func executeChatMCPToolLoop(c *gin.Context, meta *metalib.Meta, request *relaymodel.GeneralOpenAIRequest, registry *mcpToolRegistry, hold int64) (*openai.TextResponse, *relaymodel.Usage, *model.ToolUsageSummary, int64, *relaymodel.ErrorWithStatusCode) {
	provider := adaptorForServerTools(meta, relay.GetAdaptor(meta.APIType), chatDeclaresServerTool(request))
	provider.Init(meta)
	registry.limits.limitTotal(request.MaxToolCalls)
	tooling.StartHostedToolRounds(c)

	loop := newMCPToolLoop(c, meta, registry, hold)
	loop.failedReason, loop.mergeReason = "mcp_accepted_response_failed", "invalid_mcp_aggregate_after_accepted_upstream"
	loop.callFailedCode = "mcp_tool_call_failed"
	rounds := &chatToolRounds{mcpToolLoop: loop, provider: provider, request: request, tariff: channelTariff(c, meta, request.Model)}
	answered, failure := loop.run(rounds)
	if failure == nil && !answered {
		failure = openai.ErrorWrapper(errors.New("mcp tool rounds exceeded"), "mcp_tool_rounds_exceeded", http.StatusBadRequest)
	}
	if failure != nil {
		return nil, loop.usage, loop.summary, loop.added, failure
	}
	return rounds.response, loop.usage, loop.summary, loop.added, nil
}

// prepare converts the request for the provider and counts its prompt, with the
// provider's own rules where it has any. It implements mcpRoundFormat.
func (r *chatToolRounds) prepare() (mcpRound, *relaymodel.ErrorWithStatusCode) {
	body, failure := prepareMCPChatRound(r.c, r.meta, r.provider, r.request)
	if failure != nil {
		return mcpRound{}, failure
	}
	quoted := preparedChatQuotaRequest(r.c, r.request)
	round := mcpRound{body: body, model: r.request.Model, maxOutput: quoted.ExplicitMaxOutputTokens(), count: 1}
	converted, _ := r.c.Get(ctxkey.ConvertedRequest)
	if _, ok := converted.(*anthropic.Request); ok {
		// The conversion rebuilt history and tools, and Claude writes one answer only.
		var native ClaudeMessagesRequest
		err := errors.Wrap(json.Unmarshal(body, &native), "parse prepared MCP Claude prompt")
		if err == nil {
			round.promptTokens, err = getClaudeMessagesPromptTokens(gmw.Ctx(r.c), &native)
		}
		if err != nil {
			return mcpRound{}, openai.ErrorWrapper(err, "invalid_mcp_tier_quote", http.StatusBadRequest)
		}
		return round, nil
	}
	if quoted.N != nil {
		round.count = *quoted.N
	}
	measured, handled, failure := countPreparedGoogleMedia(r.c, r.meta, converted, r.provider)
	switch {
	case failure != nil:
	case handled:
		round.promptTokens = measured.PromptTokens
		r.meta.PromptTokens = measured.PromptTokens
	default:
		round.promptTokens, failure = chatAdmissionPromptTokens(r.c, r.meta, r.request)
	}
	return round, failure
}

// send implements mcpRoundFormat.
func (r *chatToolRounds) send(round mcpRound) (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	logMCPRequestToolSchemas(r.c, r.request)
	response, usage, failure := sendChatRound(r.c, r.meta, r.provider, round.body)
	r.response = response
	return usage, failure
}

// settle estimates what the provider did not report. It implements mcpRoundFormat.
func (r *chatToolRounds) settle(round mcpRound, usage *relaymodel.Usage, started time.Time) {
	if isNativeGoogleChannel(r.meta) {
		// Check each receipt before merging. A later complete audio receipt
		// must not hide a missing modality breakdown in an earlier round.
		applyNativeGoogleUsageEvidence(r.c, usage)
	}
	settleRoundEstimate(r.c, r.meta, r.request.Model, usage, round.promptTokens, r.base+r.added, started)
	priceUnreportedRound(r.priced(usage))
}

// priced returns the settlement input of usage at the tariff of the request. A round can
// change the stated service tier, the audio of the prompt and the model's name.
func (r *chatToolRounds) priced(usage *relaymodel.Usage) quotautil.ComputeInput {
	input := r.tariff
	input.Usage, input.ModelName = usage, r.request.Model
	input.ServiceTier, input.RequestAudio = r.meta.ServiceTier, r.meta.RequestAudio
	return input
}

// calls implements mcpRoundFormat. A turn that also calls a tool of the client goes to
// the client as a whole, and so does an incomplete turn, whose tool call may look complete.
func (r *chatToolRounds) calls(usage *relaymodel.Usage) ([]mcpToolCall, *relaymodel.ErrorWithStatusCode) {
	lg := gmw.GetLogger(r.c)
	stateRoundEstimate(r.response, usage)
	if err := r.reported.countChat(r.response); err != nil {
		lg.Warn("the answer states the usage of its last tool round only", zap.Error(err))
	}
	updateMCPRequestCostEstimate(r.c, r.priced(r.usage))

	if len(r.response.Choices) == 0 || len(r.response.Choices[0].Message.ToolCalls) == 0 {
		return nil, nil
	}
	choice := r.response.Choices[0]
	switch strings.ToLower(strings.TrimSpace(choice.FinishReason)) {
	case "length", "max_tokens", "max_output_tokens", "content_filter", "refusal":
		return nil, nil
	}
	calls := make([]mcpToolCall, 0, len(choice.Message.ToolCalls))
	var foreign []string
	for _, call := range choice.Message.ToolCalls {
		name := call.FunctionName()
		if !r.registry.isMCPTool(name) {
			foreign = append(foreign, name)
			continue
		}
		calls = append(calls, mcpToolCall{ID: call.Id, Name: name, Arguments: call.Function.Arguments})
	}
	lg.Debug("mcp tool calls received", zap.Strings("tool_calls", calledTools(calls)), zap.Strings("unmatched_tools", foreign))
	if r.request.ToolChoice == "none" {
		return nil, openai.ErrorWrapper(errors.New("provider returned a tool call with tool_choice none"), "invalid_upstream_response", http.StatusBadGateway)
	}
	if len(foreign) > 0 {
		return nil, nil
	}
	return calls, nil
}

// offerSchema implements mcpRoundFormat.
func (r *chatToolRounds) offerSchema(*mcpToolSchemaMismatchError) error {
	return r.registry.rebuildRequestTools(r.request)
}

// reply implements mcpRoundFormat. An answer that only repeats finished calls ends the loop.
func (r *chatToolRounds) reply(calls []mcpToolCall, results []relaymodel.Message) bool {
	updateMCPRequestCostEstimate(r.c, r.priced(r.usage))
	if len(results) == 0 {
		return false
	}
	message := r.response.Choices[0].Message
	r.request.Messages = append(append(r.request.Messages, message), results...)
	if r.registry.discoveryNames != nil {
		// The first successful round fulfilled the forced choice. Requiring
		// another call would prevent the model from answering.
		r.request.ToolChoice = nil
		return true
	}
	called := calledTools(calls)
	if len(message.WebSearchCalls) > 0 {
		called = append(called, tooling.BuiltinWebSearch) // Claude ran it
	}
	r.request.ToolChoice = releaseChatToolChoice(r.request.ToolChoice, called)
	return true
}

// prepareMCPChatRound converts and serializes one Chat round before its reservation, which
// needs the converted output limit that it stores in c. Returns: the exact provider bytes,
// or a preparation error.
func prepareMCPChatRound(c *gin.Context, meta *metalib.Meta, provider adaptor.Adaptor, request *relaymodel.GeneralOpenAIRequest) ([]byte, *relaymodel.ErrorWithStatusCode) {
	scopeChatRequestForDestination(c, meta, request)
	typedTools := tooling.CollectTypedTools(request.Tools, request.Messages...)
	converted, err := provider.ConvertRequest(c, meta.Mode, request)
	if err != nil {
		return nil, wrapConvertRequestError(err)
	}
	converted = scopeReplayedReasoning(c, meta, sanitizeConvertedChatFields(converted))
	c.Set(ctxkey.ConvertedRequest, converted)
	body, err := json.Marshal(converted)
	if err != nil {
		return nil, openai.ErrorWrapper(err, "marshal_converted_request_failed", http.StatusInternalServerError)
	}
	if err := typedTools.Require(body); err != nil {
		return nil, wrapConvertRequestError(err)
	}
	if body, err = applyClientPromptCacheOptions(c, meta, body); err != nil {
		return nil, wrapConvertRequestError(err)
	}
	if body, err = applyAttemptFields(meta, body); err != nil {
		return nil, openai.ErrorWrapper(err, "marshal_converted_request_failed", http.StatusInternalServerError)
	}
	recordStatedServiceTier(meta, body)
	return body, nil
}

// sendChatRound sends the prepared Chat request body and captures the answer in Chat
// format. Returns: the answer without a failure, the usage of the round, which is nil when
// the provider did no paid work, and the failure.
func sendChatRound(c *gin.Context, meta *metalib.Meta, provider adaptor.Adaptor, body []byte) (*openai.TextResponse, *relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	resp, unanswered, err := dispatchMCPRound(c, provider, meta, bytes.NewReader(body))
	if err != nil {
		return nil, unanswered, wrapDoRequestError(err)
	}
	if isErrorHappened(meta, resp) {
		usage, failure := failedMCPRound(c, meta, provider, resp)
		return nil, usage, failure
	}

	client := c.Writer
	capture := newResponseCaptureWriter(client)
	c.Writer = capture
	c.Set(ctxkey.SkipAdaptorResponseBodyLog, true)
	tooling.ObserveHostedTools(c, meta, resp)
	answer := observeAnswer(meta, resp)
	usage, failure := provider.DoResponse(c, resp, meta)
	tooling.FinishHostedToolRound(c, meta)
	answer.attach(c, meta, usage)
	c.Writer = client
	if failure != nil {
		if anthropic.IsAdmissionRejection(failure) || awsutils.IsAdmissionRejection(failure) {
			return nil, nil, failure
		}
		return nil, retainMCPAcceptedUsage(usage, "mcp_accepted_response_failed"), failure
	}
	if usage == nil {
		usage = retainMCPAcceptedUsage(nil, "mcp_accepted_response_missing_usage")
		answer.attach(c, meta, usage)
	}
	var response openai.TextResponse
	if err := json.Unmarshal(capture.BodyBytes(), &response); err != nil {
		return nil, retainMCPAcceptedUsage(usage, "mcp_accepted_response_invalid_body"), openai.ErrorWrapper(err, "parse_chat_response_failed", http.StatusInternalServerError)
	}
	return &response, usage, nil
}

// logMCPRequestToolSchemas records MCP tool schema presence before upstream dispatch.
func logMCPRequestToolSchemas(c *gin.Context, request *relaymodel.GeneralOpenAIRequest) {
	if c == nil || request == nil || len(request.Tools) == 0 {
		return
	}
	lg := gmw.GetLogger(c)
	entries := make([]zap.Field, 0, len(request.Tools))
	for idx, tool := range request.Tools {
		if tool.Function == nil {
			entries = append(entries, zap.Bool("tool_"+strconv.Itoa(idx)+"_has_function", false))
			entries = append(entries, zap.String("tool_"+strconv.Itoa(idx)+"_type", tool.Type))
			continue
		}
		params, _ := tool.Function.Parameters.(map[string]any)
		paramKeys := make([]string, 0, len(params))
		for key := range params {
			paramKeys = append(paramKeys, key)
		}
		entries = append(entries,
			zap.String("tool_"+strconv.Itoa(idx)+"_type", tool.Type),
			zap.String("tool_"+strconv.Itoa(idx)+"_name", tool.Function.Name),
			zap.Bool("tool_"+strconv.Itoa(idx)+"_has_parameters", tool.Function.Parameters != nil),
			zap.Strings("tool_"+strconv.Itoa(idx)+"_parameter_keys", paramKeys),
		)
	}
	lg.Debug("mcp tool schema snapshot", entries...)
}

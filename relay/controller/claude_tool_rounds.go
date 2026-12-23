package controller

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// incompleteClaudeRound is the estimate reason of an accepted native round whose usage is
// unknown or incomplete.
const incompleteClaudeRound = "incomplete_claude_mcp_usage_after_accepted_upstream"

// claudeToolRounds is the Messages format of the rounds of a gateway tool loop.
type claudeToolRounds struct {
	*mcpToolLoop
	provider adaptor.Adaptor
	request  *ClaudeMessagesRequest
	wire     *claudeNativeLoopWire
	response *anthropic.Response
	turn     relaymodel.ClaudeMessage // response as a turn of the history
}

// executeClaudeToolSearchMCPLoop answers a Messages request to a Claude upstream whose
// tools the gateway runs, whether the request names them or its tool search can discover
// them. Parameters: request declares the tools of registry and is changed by every round,
// provider is the initialized adaptor and hold the opening reservation. Returns: the same
// values as executeChatMCPToolLoop.
func executeClaudeToolSearchMCPLoop(c *gin.Context, meta *metalib.Meta, request *ClaudeMessagesRequest, registry *mcpToolRegistry, provider adaptor.Adaptor, hold int64) (*anthropic.Response, *relaymodel.Usage, *model.ToolUsageSummary, int64, *relaymodel.ErrorWithStatusCode) {
	wire, err := newClaudeNativeLoopWire(c, request, registry)
	if err != nil {
		return nil, nil, nil, 0, openai.ErrorWrapper(err, "invalid_claude_mcp_wire", http.StatusBadRequest)
	}
	loop := newMCPToolLoop(c, meta, registry, hold)
	loop.failedReason, loop.mergeReason = incompleteClaudeRound, "invalid_claude_mcp_aggregate_after_accepted_upstream"
	loop.explainsFailures, loop.callFailedCode = true, "tool_search_mcp_call_failed"
	rounds := &claudeToolRounds{mcpToolLoop: loop, provider: provider, request: request, wire: wire}
	answered, failure := loop.run(rounds)
	if failure == nil && !answered {
		code := "mcp_tool_rounds_exceeded"
		if hasToolSearchInClaudeRequest(request) {
			code = "tool_search_mcp_rounds_exceeded"
		}
		failure = openai.ErrorWrapper(errors.New("MCP tool rounds exceeded"), code, http.StatusBadRequest)
	}
	if failure != nil {
		return nil, loop.usage, loop.summary, loop.added, failure
	}
	return rounds.response, loop.usage, loop.summary, loop.added, nil
}

// prepare implements mcpRoundFormat.
func (r *claudeToolRounds) prepare() (mcpRound, *relaymodel.ErrorWithStatusCode) {
	body, err := r.wire.prepare(r.request)
	if err == nil {
		body, err = applyModelChoice(r.meta, body)
	}
	if err != nil {
		return mcpRound{}, openai.ErrorWrapper(err, "invalid_claude_mcp_wire", http.StatusBadRequest)
	}
	promptTokens, err := getClaudeMessagesPromptTokens(gmw.Ctx(r.c), r.request)
	if err != nil {
		return mcpRound{}, openai.ErrorWrapper(err, "invalid_claude_prompt_quote", http.StatusBadRequest)
	}
	return mcpRound{body: body, model: r.request.Model, promptTokens: promptTokens, maxOutput: r.request.MaxTokens, count: 1}, nil
}

// send implements mcpRoundFormat.
func (r *claudeToolRounds) send(round mcpRound) (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	r.response = nil
	resp, unanswered, err := dispatchMCPRound(r.c, r.provider, r.meta, bytes.NewReader(round.body))
	if err != nil {
		if refusal, ok := unbillableRequestControlError(err); ok {
			return nil, refusal
		}
		return unanswered, openai.ErrorWrapper(err, "do_claude_request_failed", http.StatusInternalServerError)
	}
	if resp != nil && resp.StatusCode != http.StatusOK {
		if replay := claudeReplayWithoutThinking(r.c, resp, r.request, round.body); replay != nil {
			return r.send(mcpRound{body: replay})
		}
		return failedMCPRound(r.c, r.meta, r.provider, resp)
	}

	var body []byte
	var usage *relaymodel.Usage
	var failure *relaymodel.ErrorWithStatusCode
	if resp == nil {
		// An SDK-backed provider is called while its response is read.
		body, usage, failure = receiveClaudeSDKRound(r.c, r.meta, r.provider)
	} else {
		body, usage, failure = readClaudeRound(resp)
	}
	if failure != nil {
		return usage, failure
	}
	answer := &anthropic.Response{}
	if err := json.Unmarshal(body, answer); err != nil {
		return brokenClaudeRound(usage, err, "parse_claude_response_failed", http.StatusInternalServerError)
	}
	answer.Received = body
	if resp != nil {
		lg := gmw.GetLogger(r.c)
		if err := anthropic.RecordServerToolUseFromJSON(r.c, body); err != nil {
			lg.Warn("malformed Claude server tool receipt in tool search round; billing observed invocations", zap.Error(err))
		}
		if usage, err = anthropic.ParseClaudeMessageUsage(r.c, body); err != nil {
			return brokenClaudeRound(nil, err, "invalid_claude_mcp_usage", http.StatusBadGateway)
		}
	}
	r.response = answer
	return usage, nil
}

// brokenClaudeRound returns the outcome of a round that Claude accepted and whose answer
// is unusable: usage, which may be nil, marked as incomplete, and err with code and status.
func brokenClaudeRound(usage *relaymodel.Usage, err error, code string, status int) (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	return retainMCPAcceptedUsage(usage, incompleteClaudeRound), openai.ErrorWrapper(err, code, status)
}

// readClaudeRound reads the success answer resp up to maxClaudeMCPLoopBody. Returns: the
// message, or a failure with a usage unless Claude refused the request in its answer.
func readClaudeRound(resp *http.Response) ([]byte, *relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxClaudeMCPLoopBody+1))
	closeErr := resp.Body.Close()
	code := "read_claude_response_failed"
	switch {
	case err != nil:
	case len(body) > maxClaudeMCPLoopBody:
		code, err = "claude_mcp_response_too_large", errors.New("Claude MCP response exceeds 32 MiB limit")
	default:
		if refusal := anthropic.ParseClaudeMessageAdmissionRejection(body, resp.StatusCode, closeErr); refusal != nil {
			return nil, nil, refusal
		}
		err = closeErr
	}
	if err != nil {
		usage, failure := brokenClaudeRound(nil, err, code, http.StatusBadGateway)
		return nil, usage, failure
	}
	return body, nil, nil
}

// settle names the model that answered. It implements mcpRoundFormat.
func (r *claudeToolRounds) settle(_ mcpRound, usage *relaymodel.Usage, _ time.Time) {
	attachAnsweringModels(r.c, r.meta, usage, claudeAnswerModels(r.response))
}

// calls implements mcpRoundFormat.
func (r *claudeToolRounds) calls(*relaymodel.Usage) ([]mcpToolCall, *relaymodel.ErrorWithStatusCode) {
	lg := gmw.GetLogger(r.c)
	if err := r.reported.countClaude(r.response); err != nil {
		lg.Warn("the answer states the usage of its last tool round only", zap.Error(err))
	}
	calls, err := claudeGatewayCalls(r.response, r.registry)
	if err != nil {
		return nil, openai.ErrorWrapper(err, "invalid_claude_mcp_tool_input", http.StatusBadGateway)
	}
	if len(calls) == 0 {
		return nil, nil
	}
	lg.Debug("claude tool search MCP tool calls detected", zap.Strings("tool_calls", calledTools(calls)))
	if r.turn, err = buildClaudeAssistantMessage(r.response); err != nil {
		return nil, openai.ErrorWrapper(err, "claude_mcp_content_failed", http.StatusBadGateway)
	}
	return calls, nil
}

// offerSchema implements mcpRoundFormat.
func (r *claudeToolRounds) offerSchema(mismatch *mcpToolSchemaMismatchError) error {
	return r.registry.offerNextClaudeSchema(r.request, mismatch)
}

// reply implements mcpRoundFormat.
func (r *claudeToolRounds) reply(calls []mcpToolCall, results []relaymodel.Message) bool {
	r.request.Messages = append(r.request.Messages, r.turn)
	r.request.Messages = append(r.request.Messages, buildClaudeToolResultMessage(r.response, results)...)
	r.request.ToolChoice = releaseClaudeToolChoice(r.request.ToolChoice, calledTools(calls))
	return true
}

// claudeGatewayCalls returns the tool calls of resp when the tools of registry answer all
// of them. A turn that also calls a tool of the client goes to the client as a whole.
// Returns: the calls, none for any other turn, or an error for an input that is no object.
func claudeGatewayCalls(resp *anthropic.Response, registry *mcpToolRegistry) ([]mcpToolCall, error) {
	if resp.StopReason == nil || *resp.StopReason != "tool_use" {
		return nil, nil
	}
	var calls []mcpToolCall
	var invalid error
	for _, block := range resp.Content {
		if block.Type != "tool_use" {
			continue
		}
		if !registry.isMCPTool(block.Name) {
			return nil, nil
		}
		arguments, err := claudeMCPExecutionArguments(block)
		if invalid == nil {
			invalid = err
		}
		calls = append(calls, mcpToolCall{ID: block.Id, Name: block.Name, Arguments: arguments})
	}
	return calls, invalid
}

// claudeMCPExecutionArguments decodes the input of a tool_use block with the exact numbers
// of the provider. A missing input is an empty object. Returns: an error for any other value.
func claudeMCPExecutionArguments(block anthropic.Content) (map[string]any, error) {
	raw, err := json.Marshal(block)
	if err != nil {
		return nil, errors.Wrap(err, "encode native Claude tool input")
	}
	var wire struct {
		Input json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, errors.Wrap(err, "decode native Claude tool input")
	}
	arguments := map[string]any{}
	if len(wire.Input) == 0 || bytes.Equal(wire.Input, []byte("null")) {
		return arguments, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(wire.Input))
	decoder.UseNumber()
	return arguments, errors.Wrap(decoder.Decode(&arguments), "native Claude tool input must be an object")
}

// buildClaudeAssistantMessage returns resp as a turn of the history, with every block as
// the provider wrote it and an object as the input of every tool call.
func buildClaudeAssistantMessage(resp *anthropic.Response) (relaymodel.ClaudeMessage, error) {
	blocks := append([]anthropic.Content(nil), resp.Content...)
	for index := range blocks {
		if (blocks[index].Type == "tool_use" || blocks[index].Type == "server_tool_use") && blocks[index].Input == nil {
			blocks[index].Input = map[string]any{}
		}
	}
	encoded, err := json.Marshal(blocks)
	if err != nil {
		return relaymodel.ClaudeMessage{}, errors.Wrap(err, "encode native Claude assistant content")
	}
	var content []any
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	if err := decoder.Decode(&content); err != nil {
		return relaymodel.ClaudeMessage{}, errors.Wrap(err, "decode native Claude assistant content")
	}
	return relaymodel.ClaudeMessage{Role: "assistant", Content: content}, nil
}

// buildClaudeToolResultMessage returns the user turn that answers the tool_use blocks of
// resp with results, or no turn when none of the results belongs to a block.
func buildClaudeToolResultMessage(resp *anthropic.Response, results []relaymodel.Message) []relaymodel.ClaudeMessage {
	contents := make(map[string]any, len(results))
	for _, result := range results {
		contents[strings.TrimSpace(result.ToolCallId)] = result.Content
	}
	var blocks []any
	for _, block := range resp.Content {
		if content, ok := contents[block.Id]; ok && block.Type == "tool_use" {
			blocks = append(blocks, map[string]any{"type": "tool_result", "tool_use_id": block.Id, "content": content})
		}
	}
	if len(blocks) == 0 {
		return nil
	}
	return []relaymodel.ClaudeMessage{{Role: "user", Content: blocks}}
}

// writeClaudeResponse sends the final message of a native loop to the client as the
// provider wrote it, naming the model like the direct route. Parameters: c owns the
// client response, resp is the message, modelName the provider model and stream sends it
// as the events of a Messages stream. Returns: an encoding or delivery error.
func writeClaudeResponse(c *gin.Context, resp *anthropic.Response, modelName string, stream bool) error {
	body := resp.Received
	if resp.Model != modelName {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			return errors.Wrap(err, "decode claude response")
		}
		var err error
		if fields["model"], err = json.Marshal(modelName); err != nil {
			return errors.Wrap(err, "encode claude response model")
		}
		if body, err = encodeClaudeRawJSONObject(fields); err != nil {
			return errors.Wrap(err, "marshal claude response")
		}
	}
	return writeClaudeMessage(c, body, stream)
}

// marshalStringJSON returns s as a JSON string.
func marshalStringJSON(s string) string {
	encoded, err := json.Marshal(s)
	if err != nil {
		return `"unknown error"`
	}
	return string(encoded)
}

package converse

import (
	"encoding/json"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/image"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// Request is the part of a Chat request that a family uses. Quota admission reads its
// JSON; the provider request is built from it only when the call is made.
type Request struct {
	Messages        []relaymodel.Message `json:"messages"`
	MaxTokens       int                  `json:"max_tokens,omitempty"`
	Temperature     *float64             `json:"temperature,omitempty"`
	TopP            *float64             `json:"top_p,omitempty"`
	Stop            []string             `json:"stop,omitempty"`
	ReasoningEffort *string              `json:"reasoning_effort,omitempty"`
	Tools           []relaymodel.Tool    `json:"tools,omitempty"`
	ToolChoice      any                  `json:"tool_choice,omitempty"`
}

// ConvertRequest reduces a Chat request to the family's Request and stores it for
// DoResponse. Parameters: c is the request context and request the client request, whose
// unsupported parameters are already refused. Returns: the *Request.
func (f *Family) ConvertRequest(c *gin.Context, _ int, request *relaymodel.GeneralOpenAIRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	converted := &Request{
		Messages:        request.Messages,
		MaxTokens:       request.MaxTokens,
		Temperature:     request.Temperature,
		TopP:            request.TopP,
		Stop:            f.stopSequences(request.Stop),
		ReasoningEffort: request.ReasoningEffort,
	}
	if converted.MaxTokens == 0 {
		converted.MaxTokens = request.FallbackMaxTokens()
	}
	if !f.partsContent {
		converted.Messages = f.textMessages(request.Messages)
	}
	for _, tool := range request.Tools {
		if tool.Function != nil {
			converted.Tools = append(converted.Tools, relaymodel.Tool{Type: "function", Function: &relaymodel.Function{
				Name: tool.Function.Name, Description: tool.Function.Description, Parameters: tool.Function.Parameters}})
			converted.ToolChoice = request.ToolChoice
		}
	}
	c.Set(ctxkey.RequestModel, request.Model)
	c.Set(ctxkey.ConvertedRequest, converted)
	return converted, nil
}

// stopSequences reads the client's stop parameter. Parameters: stop is a string or a
// list; list items of another type count as empty. Returns: the sequences to send.
func (f *Family) stopSequences(stop any) []string {
	var sequences []string
	switch stop := stop.(type) {
	case string:
		sequences = []string{stop}
	case []string:
		sequences = stop
	case []any:
		for _, item := range stop {
			text, _ := item.(string)
			sequences = append(sequences, text)
		}
	}
	var kept []string
	for _, sequence := range sequences {
		if !f.ignoresStop && (sequence != "" || !f.dropsBlankStops) {
			kept = append(kept, sequence)
		}
	}
	return kept
}

// textMessages reduces messages to their text and, for families with tools, their tool
// calls and results. Parameters: messages is the client's history. Returns: the copy.
func (f *Family) textMessages(messages []relaymodel.Message) []relaymodel.Message {
	reduced := make([]relaymodel.Message, 0, len(messages))
	for _, message := range messages {
		text := relaymodel.Message{Role: message.Role, Content: message.StringContent()}
		switch {
		case f.tools == noTools:
		case message.Role == "tool": // Bedrock takes tool results as user messages.
			text.Role, text.ToolCallId = "user", message.ToolCallId
		case message.Role == "assistant":
			for _, call := range message.ToolCalls {
				text.ToolCalls = append(text.ToolCalls, relaymodel.Tool{Id: call.Id, Type: "function", Function: &relaymodel.Function{
					Name: call.Function.Name, Arguments: f.argumentsText(call.Function.Arguments)}})
			}
		}
		reduced = append(reduced, text)
	}
	return reduced
}

// argumentsText returns the arguments of an earlier tool call as JSON text. Parameters:
// arguments is the client's value. Returns: the text, or "", which the conversion of the
// message refuses.
func (f *Family) argumentsText(arguments any) string {
	if text, ok := arguments.(string); ok {
		return text
	}
	if arguments == nil || f.tools != fullTools {
		return ""
	}
	raw, err := json.Marshal(arguments)
	if err != nil {
		return ""
	}
	return string(raw)
}

// input builds the provider request from the stored Request. Parameters: c is the
// request context, region the client's region and stream the transport mode. Returns:
// the Converse input, whose members ConverseStream shares.
func (f *Family) input(c *gin.Context, region string, stream bool) (*bedrockruntime.ConverseInput, error) {
	model := c.GetString(ctxkey.RequestModel)
	id, ok := f.ModelIDs[model]
	if !ok {
		return nil, errors.Errorf("awsModelID: model %s not found", model)
	}
	if utils.IsErgoModel(model) {
		override := ""
		if m := metalib.GetByContext(c); m != nil {
			override = m.InferenceProfile
		}
		var err error
		id, err = utils.ErgoTarget(model, override, region)
		if err != nil {
			return nil, err
		}
	} else {
		id = utils.ConvertModelID2CrossRegionProfile(gmw.Ctx(c), id, region)
	}
	stored, _ := c.Get(ctxkey.ConvertedRequest)
	request, ok := stored.(*Request)
	if !ok {
		return nil, errors.New("request not found")
	}
	if f.needsMessages && len(request.Messages) == 0 {
		return nil, errors.New("empty messages")
	}

	input := &bedrockruntime.ConverseInput{
		ModelId:         aws.String(id),
		InferenceConfig: &types.InferenceConfiguration{MaxTokens: utils.OutputTokenLimit(request.MaxTokens), StopSequences: request.Stop},
		ToolConfig:      toolConfig(request),
	}
	if request.Temperature != nil {
		input.InferenceConfig.Temperature = aws.Float32(float32(*request.Temperature))
	}
	if request.TopP != nil {
		input.InferenceConfig.TopP = aws.Float32(float32(*request.TopP))
	}
	if request.ReasoningEffort != nil {
		input.AdditionalModelRequestFields = document.NewLazyDocument(map[string]string{"reasoning_config": *request.ReasoningEffort})
	}
	for _, message := range request.Messages {
		switch message.Role {
		case "system":
			input.System = append(input.System, &types.SystemContentBlockMemberText{Value: message.StringContent()})
		case "user", "assistant":
			blocks, err := f.contentBlocks(c, message)
			if err != nil {
				mode := ""
				if stream {
					mode = "stream "
				}
				return nil, errors.Wrapf(err, "convert to converse request: convert messages for %s %srequest", f.name, mode)
			}
			if len(blocks) > 0 {
				input.Messages = append(input.Messages, types.Message{Role: types.ConversationRole(message.Role), Content: blocks})
			}
		}
	}
	return input, nil
}

// contentBlocks converts the content of one user or assistant message. Parameters: c is
// the request context and message the message. Returns: its blocks; an empty text is a
// block only for families without tools.
func (f *Family) contentBlocks(c *gin.Context, message relaymodel.Message) ([]types.ContentBlock, error) {
	if f.images && message.Role == "user" {
		return partBlocks(c, message), nil
	}
	content := message.StringContent()
	if message.ToolCallId != "" && f.tools != noTools {
		return []types.ContentBlock{&types.ContentBlockMemberToolResult{Value: types.ToolResultBlock{
			ToolUseId: aws.String(message.ToolCallId),
			Content:   []types.ToolResultContentBlock{&types.ToolResultContentBlockMemberText{Value: content}},
			Status:    types.ToolResultStatusSuccess,
		}}}, nil
	}
	var blocks []types.ContentBlock
	if content != "" || f.tools == noTools {
		blocks = append(blocks, &types.ContentBlockMemberText{Value: content})
	}
	if f.tools == noTools {
		return blocks, nil
	}
	for _, call := range message.ToolCalls {
		text, _ := call.Function.Arguments.(string)
		var arguments map[string]any
		if err := json.Unmarshal([]byte(text), &arguments); err != nil {
			return nil, errors.Wrapf(err, "unmarshal tool call arguments for tool %s", call.Function.Name)
		}
		blocks = append(blocks, &types.ContentBlockMemberToolUse{Value: types.ToolUseBlock{
			ToolUseId: aws.String(call.Id), Name: aws.String(call.Function.Name), Input: document.NewLazyDocument(arguments)}})
	}
	return blocks, nil
}

// partBlocks converts the texts and images of a user message. Parameters: c is the
// request context and message the message. Returns: one block for each part.
func partBlocks(c *gin.Context, message relaymodel.Message) []types.ContentBlock {
	parts := message.ParseContent()
	if len(parts) == 0 {
		return []types.ContentBlock{&types.ContentBlockMemberText{Value: message.StringContent()}}
	}
	var blocks []types.ContentBlock
	for _, part := range parts {
		switch part.Type {
		case relaymodel.ContentTypeText:
			if part.Text != nil {
				blocks = append(blocks, &types.ContentBlockMemberText{Value: *part.Text})
			}
		case relaymodel.ContentTypeImageURL:
			if part.ImageURL != nil {
				blocks = append(blocks, imageBlock(c, part.ImageURL.Url))
			}
		default:
			blocks = append(blocks, &types.ContentBlockMemberText{Value: message.StringContent()})
		}
	}
	return blocks
}

// imageBlock downloads an image. Parameters: c is the request context and url the
// client's address. Returns: the image, or a picture of the error text for the model.
func imageBlock(c *gin.Context, url string) types.ContentBlock {
	data, format, err := utils.DownloadImageFromURL(gmw.Ctx(c), url)
	if err != nil {
		gmw.GetLogger(c).Warn("image download failed", zap.Error(err))
		note := "Image download failed: " + err.Error()
		if data, _, err = image.GenerateTextImage(note); err != nil {
			return &types.ContentBlockMemberText{Value: note}
		}
		format = types.ImageFormatPng
	}
	return &types.ContentBlockMemberImage{Value: types.ImageBlock{Format: format, Source: &types.ImageSourceMemberBytes{Value: data}}}
}

// toolConfig converts the tool definitions and the tool choice. Parameters: request is
// the converted request. Returns: the configuration, or nil without tools.
func toolConfig(request *Request) *types.ToolConfiguration {
	if len(request.Tools) == 0 {
		return nil
	}
	config := &types.ToolConfiguration{}
	for _, tool := range request.Tools {
		var schema document.Interface
		if tool.Function.Parameters != nil {
			schema = document.NewLazyDocument(tool.Function.Parameters)
		}
		config.Tools = append(config.Tools, &types.ToolMemberToolSpec{Value: types.ToolSpecification{
			Name:        aws.String(tool.Function.Name),
			Description: aws.String(tool.Function.Description),
			InputSchema: &types.ToolInputSchemaMemberJson{Value: schema},
		}})
	}
	switch choice := request.ToolChoice.(type) {
	case nil:
		config.ToolChoice = &types.ToolChoiceMemberAuto{}
	case string:
		switch choice {
		case "auto":
			config.ToolChoice = &types.ToolChoiceMemberAuto{}
		case "any":
			config.ToolChoice = &types.ToolChoiceMemberAny{}
		}
	case map[string]any:
		function, _ := choice["function"].(map[string]any)
		if name, ok := function["name"].(string); ok {
			config.ToolChoice = &types.ToolChoiceMemberTool{Value: types.SpecificToolChoice{Name: aws.String(name)}}
		}
	}
	return config
}

package aws

import (
	"encoding/json"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// AwsModelIDMap provides mapping for Mistral Large models via InvokeModel API
// https://docs.aws.amazon.com/bedrock/latest/userguide/model-ids.html
var AwsModelIDMap = map[string]string{
	"mistral-small-2402":         "mistral.mistral-small-2402-v1:0",
	"mistral-large-2402":         "mistral.mistral-large-2402-v1:0",
	"mistral-pixtral-large-2502": "mistral.pixtral-large-2502-v1:0",
}

func awsModelID(requestModel string) (string, error) {
	if awsModelID, ok := AwsModelIDMap[requestModel]; ok {
		return awsModelID, nil
	}
	return "", errors.Errorf("model %s not found", requestModel)
}

// ConvertMessages converts OpenAI messages to Mistral messages
func ConvertMessages(messages []relaymodel.Message) []Message {
	var mistralMessages []Message

	for _, msg := range messages {
		mistralMsg := Message{
			Role: msg.Role,
		}

		// Handle different message types
		switch msg.Role {
		case "tool":
			// Tool result message
			if msg.ToolCallId != "" {
				mistralMsg.ToolCallID = msg.ToolCallId
			}
			mistralMsg.Content = msg.StringContent()
		case "assistant":
			// Assistant message with potential tool calls
			mistralMsg.Content = msg.StringContent()
			if len(msg.ToolCalls) > 0 {
				mistralMsg.ToolCalls = make([]ToolCall, len(msg.ToolCalls))
				for i, tc := range msg.ToolCalls {
					// Convert arguments from any to string
					var argsStr string
					if tc.Function != nil && tc.Function.Arguments != nil {
						if str, ok := tc.Function.Arguments.(string); ok {
							argsStr = str
						}
					}
					mistralMsg.ToolCalls[i] = ToolCall{
						ID: tc.Id,
						Function: Function{
							Name:      tc.Function.Name,
							Arguments: argsStr,
						},
					}
				}
			}
		default:
			// System, user, or other message types
			mistralMsg.Content = msg.StringContent()
		}

		mistralMessages = append(mistralMessages, mistralMsg)
	}

	return mistralMessages
}

// ConvertTools converts OpenAI tools to Mistral tools
func ConvertTools(tools []relaymodel.Tool) []Tool {
	if len(tools) == 0 {
		return nil
	}

	mistralTools := make([]Tool, len(tools))
	for i, tool := range tools {
		mistralTools[i] = Tool{
			Type: tool.Type,
			Function: ToolSpec{
				Name:        tool.Function.Name,
				Description: tool.Function.Description,
				Parameters:  tool.Function.Parameters,
			},
		}
	}

	return mistralTools
}

// ConvertRequest converts OpenAI request to Mistral request
func ConvertRequest(textRequest relaymodel.GeneralOpenAIRequest) *Request {
	mistralReq := &Request{
		Messages: ConvertMessages(textRequest.Messages),
	}

	// Handle tools
	if len(textRequest.Tools) > 0 {
		mistralReq.Tools = ConvertTools(textRequest.Tools)
	}

	// Handle tool choice
	if textRequest.ToolChoice != nil {
		mistralReq.ToolChoice = textRequest.ToolChoice
	}

	// Handle inference parameters
	//
	// Set max tokens for legacy compatibility: handles clients (chatbots, git commit message generators) that don't specify max_tokens
	if textRequest.MaxTokens == 0 {
		mistralReq.MaxTokens = textRequest.FallbackMaxTokens()
	} else {
		mistralReq.MaxTokens = textRequest.MaxTokens
	}

	if textRequest.Temperature != nil {
		mistralReq.Temperature = textRequest.Temperature
	}

	if textRequest.TopP != nil {
		mistralReq.TopP = textRequest.TopP
	}

	return mistralReq
}

// Handler handles non-streaming requests using appropriate API
func Handler(c *gin.Context, awsCli *bedrockruntime.Client, modelName string) (*relaymodel.ErrorWithStatusCode, *relaymodel.Usage) {
	awsModelName, err := awsModelID(c.GetString(ctxkey.RequestModel))
	if err != nil {
		return utils.WrapErr(errors.Wrap(err, "awsModelID")), nil
	}
	awsModelName = utils.ConvertModelID2CrossRegionProfile(gmw.Ctx(c), awsModelName, awsCli.Options().Region)

	mistralReq, ok := c.Get(ctxkey.ConvertedRequest)
	if !ok {
		return utils.WrapErr(errors.New("request not found")), nil
	}

	req := mistralReq.(*Request)

	// Use InvokeModel API when tools are present, Converse API otherwise
	if len(req.Tools) > 0 {
		return handleWithInvokeModel(c, awsCli, req, awsModelName, modelName)
	}

	// Use Converse API for regular requests
	return handleWithConverseAPI(c, awsCli, req, awsModelName)
}

// handleWithInvokeModel handles requests with tools using InvokeModel API.
// Parameters: c is the request context, awsCli the Bedrock client, mistralReq the
// converted request, awsModelName the Bedrock model and modelName the name shown
// to the client. Returns: the failure, nil on success, and the billable usage of a
// finished generation, which is returned even when the answer cannot be decoded or
// delivered.
func handleWithInvokeModel(c *gin.Context, awsCli *bedrockruntime.Client, mistralReq *Request, awsModelName, modelName string) (*relaymodel.ErrorWithStatusCode, *relaymodel.Usage) {
	// Convert request to JSON for InvokeModel
	requestJSON, err := json.Marshal(mistralReq)
	if err != nil {
		return utils.WrapErr(errors.Wrap(err, "marshal request")), nil
	}

	// Make the API call to Bedrock using InvokeModel
	input := &bedrockruntime.InvokeModelInput{
		ModelId:     aws.String(awsModelName),
		ContentType: aws.String("application/json"),
		Accept:      aws.String("application/json"),
		Body:        requestJSON,
	}

	utils.MarkInvocation(c)
	awsResp, err := awsCli.InvokeModel(gmw.Ctx(c), input, utils.NoInferenceRetry)
	if err != nil {
		return utils.InvocationError(c, errors.Wrap(err, "InvokeModel")), nil
	}

	// Parse the response
	size := utils.WorkSize{PromptBytes: len(requestJSON), OutputBytes: len(awsResp.Body), MaxOutputTokens: mistralReq.MaxTokens}
	var mistralResp Response
	err = json.Unmarshal(awsResp.Body, &mistralResp)
	if err != nil {
		return utils.WrapErr(errors.Wrap(err, "unmarshal response")), invokeUsage(c, awsResp, size)
	}

	// Convert to OpenAI format
	openaiResp := ResponseMistral2OpenAI(c, &mistralResp, modelName)
	usage := invokeUsage(c, awsResp, size)
	openaiResp.Usage = *usage

	return utils.DeliverJSON(c, openaiResp, usage)
}

// invokeUsage returns the billable usage of a finished InvokeModel generation: the
// receipt in Bedrock's response headers, else the usage object of the answer, else
// an upper bound of the request and the answer, tool schemas and tool calls
// included. Bedrock's CountTokens is not an alternative: the model cards of the
// Mistral models list it as unsupported, so it rejects the call after the
// generation was already paid for. Parameters: c is the request context, output the
// SDK result and size the byte sizes of request and answer. Returns: the usage,
// labelled when it is estimated.
func invokeUsage(c *gin.Context, output *bedrockruntime.InvokeModelOutput, size utils.WorkSize) *relaymodel.Usage {
	if usage := utils.InvokeModelUsage(output.ResultMetadata); usage != nil {
		return usage
	}
	var answer struct {
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(output.Body, &answer); err != nil {
		gmw.GetLogger(c).Debug("Bedrock answer has no readable usage object", zap.Error(err))
	} else if prompt, completion := answer.Usage.PromptTokens, answer.Usage.CompletionTokens; prompt > 0 && completion > 0 {
		return &relaymodel.Usage{PromptTokens: prompt, CompletionTokens: completion, TotalTokens: prompt + completion}
	}
	return utils.UpperBoundUsage(c, size, utils.InvokeUsageMissing)
}

// handleWithConverseAPI handles regular requests using Converse API.
// Parameters: c is the request context, awsCli the Bedrock client, mistralReq the
// converted request and awsModelName the Bedrock model. Returns: the failure, nil
// on success, and the billable usage of a finished generation, which is returned
// even when the answer cannot be delivered.
func handleWithConverseAPI(c *gin.Context, awsCli *bedrockruntime.Client, mistralReq *Request, awsModelName string) (*relaymodel.ErrorWithStatusCode, *relaymodel.Usage) {
	// Convert Mistral request to Converse API format
	converseReq, err := convertMistralToConverseRequest(mistralReq, awsModelName)
	if err != nil {
		return utils.WrapErr(errors.Wrap(err, "convert to converse request")), nil
	}

	// Use Converse API to get actual token counts
	utils.MarkInvocation(c)
	awsResp, err := awsCli.Converse(gmw.Ctx(c), converseReq, utils.NoInferenceRetry)
	if err != nil {
		return utils.InvocationError(c, errors.Wrap(err, "Converse")), nil
	}

	// Convert Converse response to OpenAI format
	openaiResp := convertConverseResponseToOpenAI(c, awsResp, c.GetString(ctxkey.RequestModel))
	usage := utils.ConverseUsage(c, converseReq, awsResp)
	openaiResp.Usage = *usage

	return utils.DeliverJSON(c, openaiResp, usage)
}

// ResponseMistral2OpenAI converts Mistral response to OpenAI format
func ResponseMistral2OpenAI(c *gin.Context, mistralResponse *Response, modelName string) *openai.TextResponse {
	var responseText string
	var finishReason string
	var toolCalls []relaymodel.Tool

	if len(mistralResponse.Choices) > 0 {
		responseText = mistralResponse.Choices[0].Message.Content
		if stopReason := convertStopReason(mistralResponse.Choices[0].StopReason); stopReason != nil {
			finishReason = *stopReason
		}

		// Convert tool calls from Mistral to OpenAI format
		if len(mistralResponse.Choices[0].Message.ToolCalls) > 0 {
			toolCalls = make([]relaymodel.Tool, len(mistralResponse.Choices[0].Message.ToolCalls))
			for i, tc := range mistralResponse.Choices[0].Message.ToolCalls {
				toolCalls[i] = relaymodel.Tool{
					Id:   tc.ID,
					Type: "function",
					Function: &relaymodel.Function{
						Name:      tc.Function.Name,
						Arguments: tc.Function.Arguments,
					},
				}
			}
		}
	}

	choice := openai.TextResponseChoice{
		Index: 0,
		Message: relaymodel.Message{
			Role:      "assistant",
			Content:   responseText,
			ToolCalls: toolCalls,
		},
		FinishReason: finishReason,
	}

	return &openai.TextResponse{
		Id:      tracing.GenerateChatCompletionID(c),
		Object:  "chat.completion",
		Created: helper.GetTimestamp(),
		Model:   modelName,
		Choices: []openai.TextResponseChoice{choice},
	}
}

// convertToolCalls converts Mistral tool calls to OpenAI format
func convertToolCalls(mistralToolCalls []ToolCall) []relaymodel.Tool {
	if len(mistralToolCalls) == 0 {
		return nil
	}

	toolCalls := make([]relaymodel.Tool, len(mistralToolCalls))
	for i, tc := range mistralToolCalls {
		toolCalls[i] = relaymodel.Tool{
			Id:   tc.ID,
			Type: "function",
			Function: &relaymodel.Function{
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			},
		}
	}

	return toolCalls
}

// convertStopReason converts Mistral stop reason to OpenAI format
func convertStopReason(mistralReason string) *string {
	if mistralReason == "" {
		return nil
	}

	var result string
	switch mistralReason {
	case "stop":
		result = "stop"
	case "length":
		result = "length"
	case "tool_calls":
		result = "tool_calls"
	default:
		result = "stop"
	}
	return &result
}

// convertMistralToConverseRequest converts Mistral request to Converse API format for non-streaming
func convertMistralToConverseRequest(mistralReq *Request, modelID string) (*bedrockruntime.ConverseInput, error) {
	var converseMessages []types.Message
	var systemMessages []types.SystemContentBlock

	// Convert messages
	for _, msg := range mistralReq.Messages {
		switch msg.Role {
		case "system":
			// System messages go to the system field in Converse API
			systemMessages = append(systemMessages, &types.SystemContentBlockMemberText{
				Value: msg.Content,
			})
		case "user", "assistant":
			// Convert to Converse API message format
			contentBlocks := []types.ContentBlock{
				&types.ContentBlockMemberText{
					Value: msg.Content,
				},
			}

			converseMessages = append(converseMessages, types.Message{
				Role:    types.ConversationRole(msg.Role),
				Content: contentBlocks,
			})
		}
	}

	// Create inference configuration
	inferenceConfig := &types.InferenceConfiguration{}
	if mistralReq.MaxTokens != 0 {
		inferenceConfig.MaxTokens = utils.OutputTokenLimit(mistralReq.MaxTokens)
		// If-else statement removed as it is already handled in the caller during request conversion
	}

	if mistralReq.Temperature != nil {
		inferenceConfig.Temperature = aws.Float32(float32(*mistralReq.Temperature))
	}
	if mistralReq.TopP != nil {
		inferenceConfig.TopP = aws.Float32(float32(*mistralReq.TopP))
	}

	converseReq := &bedrockruntime.ConverseInput{
		ModelId:         aws.String(modelID),
		Messages:        converseMessages,
		InferenceConfig: inferenceConfig,
	}

	// Add system messages if any
	if len(systemMessages) > 0 {
		converseReq.System = systemMessages
	}

	return converseReq, nil
}

// convertConverseResponseToOpenAI converts AWS Converse response to OpenAI format
func convertConverseResponseToOpenAI(c *gin.Context, converseResp *bedrockruntime.ConverseOutput, modelName string) *openai.TextResponse {
	var responseText string
	var finishReason string

	// Extract response content from Converse API response
	if converseResp.Output != nil {
		switch outputValue := converseResp.Output.(type) {
		case *types.ConverseOutputMemberMessage:
			if len(outputValue.Value.Content) > 0 {
				// Get the first content block (assuming text)
				switch contentValue := outputValue.Value.Content[0].(type) {
				case *types.ContentBlockMemberText:
					responseText = contentValue.Value
				}
			}
			// Convert stop reason
			if stopReason := convertStopReason(string(converseResp.StopReason)); stopReason != nil {
				finishReason = *stopReason
			}
		}
	}

	choice := openai.TextResponseChoice{
		Index: 0,
		Message: relaymodel.Message{
			Role:    "assistant",
			Content: responseText,
		},
		FinishReason: finishReason,
	}

	return &openai.TextResponse{
		Id:      tracing.GenerateChatCompletionID(c),
		Object:  "chat.completion",
		Created: helper.GetTimestamp(),
		Model:   modelName,
		Choices: []openai.TextResponseChoice{choice},
	}
}

// convertMistralToConverseStreamRequest converts Mistral request to Converse API format for streaming
func convertMistralToConverseStreamRequest(mistralReq *Request, modelID string) (*bedrockruntime.ConverseStreamInput, error) {
	var converseMessages []types.Message
	var systemMessages []types.SystemContentBlock

	// Convert messages
	for _, msg := range mistralReq.Messages {
		switch msg.Role {
		case "system":
			// System messages go to the system field in Converse API
			systemMessages = append(systemMessages, &types.SystemContentBlockMemberText{
				Value: msg.Content,
			})
		case "user", "assistant":
			// Convert to Converse API message format
			contentBlocks := []types.ContentBlock{
				&types.ContentBlockMemberText{
					Value: msg.Content,
				},
			}

			converseMessages = append(converseMessages, types.Message{
				Role:    types.ConversationRole(msg.Role),
				Content: contentBlocks,
			})
		}
	}

	// Create inference configuration
	inferenceConfig := &types.InferenceConfiguration{}
	if mistralReq.MaxTokens != 0 {
		inferenceConfig.MaxTokens = utils.OutputTokenLimit(mistralReq.MaxTokens)
	} else {
		inferenceConfig.MaxTokens = utils.OutputTokenLimit(config.DefaultMaxToken)
	}

	if mistralReq.Temperature != nil {
		inferenceConfig.Temperature = aws.Float32(float32(*mistralReq.Temperature))
	}
	if mistralReq.TopP != nil {
		inferenceConfig.TopP = aws.Float32(float32(*mistralReq.TopP))
	}

	converseReq := &bedrockruntime.ConverseStreamInput{
		ModelId:         aws.String(modelID),
		Messages:        converseMessages,
		InferenceConfig: inferenceConfig,
	}

	// Add system messages if any
	if len(systemMessages) > 0 {
		converseReq.System = systemMessages
	}

	return converseReq, nil
}

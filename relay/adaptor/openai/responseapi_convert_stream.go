package openai

import (
	"strings"

	"github.com/Laisky/one-api/relay/model"
)

// ConvertResponseAPIStreamToChatCompletion converts a Response API streaming response chunk back to ChatCompletion streaming format
// This function handles individual streaming chunks from the Response API
func ConvertResponseAPIStreamToChatCompletion(responseAPIChunk *ResponseAPIResponse) *ChatCompletionsStreamResponse {
	return ConvertResponseAPIStreamToChatCompletionWithIndex(responseAPIChunk, nil)
}

// ConvertResponseAPIStreamToChatCompletionWithIndex converts a Response API streaming response chunk back to ChatCompletion streaming format
// with optional output_index from streaming events for proper tool call index assignment
func ConvertResponseAPIStreamToChatCompletionWithIndex(responseAPIChunk *ResponseAPIResponse, outputIndex *int) *ChatCompletionsStreamResponse {
	text := responseOutputText(responseAPIChunk.Output)
	var finishReason *string
	var toolCalls []model.Tool
	toolCallSeen := make(map[string]bool)

	for _, outputItem := range responseAPIChunk.Output {
		switch outputItem.Type {
		case "function_call":
			// Handle function call items
			if outputItem.CallId != "" && outputItem.Name != "" {
				// Set index for streaming tool calls
				// Use the provided outputIndex from streaming events if available, otherwise use position in slice
				var index int
				if outputIndex != nil {
					index = *outputIndex
				} else {
					index = len(toolCalls)
				}
				tool := model.Tool{
					Id:   outputItem.CallId,
					Type: "function",
					Function: &model.Function{
						Name:      outputItem.Name,
						Arguments: outputItem.Arguments,
					},
					Index: &index, // Set index for streaming delta accumulation
				}
				toolCalls = append(toolCalls, tool)
				toolCallSeen[outputItem.CallId] = true
			}
		}
	}

	// Include required_action tool calls in the streaming delta when present
	if responseAPIChunk.RequiredAction != nil && responseAPIChunk.RequiredAction.SubmitToolOutputs != nil {
		for _, call := range responseAPIChunk.RequiredAction.SubmitToolOutputs.ToolCalls {
			if call.Function == nil {
				continue
			}
			identifier := call.Id
			if identifier == "" {
				identifier = call.Function.Name
			}
			if identifier != "" && toolCallSeen[identifier] {
				continue
			}

			idx := len(toolCalls)
			tool := model.Tool{
				Id:   call.Id,
				Type: strings.ToLower(strings.TrimSpace(call.Type)),
				Function: sanitizeDecodedFunction(&model.Function{
					Name:      call.Function.Name,
					Arguments: call.Function.Arguments,
				}),
				Index: &idx,
			}
			if tool.Type == "" {
				tool.Type = "function"
			}
			toolCalls = append(toolCalls, tool)
			if identifier != "" {
				toolCallSeen[identifier] = true
			}
		}
	}

	// Convert status to finish reason for final chunks
	switch responseAPIChunk.Status {
	case "completed":
		reason := "stop"
		finishReason = &reason
	case "failed":
		reason := "stop"
		finishReason = &reason
	case "incomplete":
		reason := "length"
		finishReason = &reason
	}

	// Create the streaming choice
	choice := ChatCompletionsStreamResponseChoice{
		Index: 0,
		Delta: model.Message{
			Role: "assistant",
		},
		FinishReason: finishReason,
	}

	// Set tool calls if present
	if len(toolCalls) > 0 {
		choice.Delta.ToolCalls = toolCalls
	}

	text.fill(&choice.Delta)

	// Create the streaming response
	streamResponse := ChatCompletionsStreamResponse{
		Id:      responseAPIChunk.Id,
		Object:  "chat.completion.chunk",
		Created: responseAPIChunk.CreatedAt,
		Model:   responseAPIChunk.Model,
		Choices: []ChatCompletionsStreamResponseChoice{choice},
	}

	// Add usage if available (typically only in the final chunk)
	if responseAPIChunk.Usage != nil {
		streamResponse.Usage = responseAPIChunk.Usage.ToModelUsage()
	}

	return &streamResponse
}

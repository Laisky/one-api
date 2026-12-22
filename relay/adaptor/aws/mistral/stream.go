package aws

import (
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/relay/adaptor/aws/internal/streamfinalizer"
	"github.com/Laisky/one-api/relay/adaptor/aws/internal/streamusage"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// StreamHandler handles streaming requests using appropriate API
func StreamHandler(c *gin.Context, awsCli *bedrockruntime.Client) (*relaymodel.ErrorWithStatusCode, *relaymodel.Usage) {
	createdTime := helper.GetTimestamp()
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

	// Use InvokeModelWithResponseStream when tools are present, ConverseStream otherwise
	if len(req.Tools) > 0 {
		return handleStreamWithInvokeModel(c, awsCli, req, awsModelName, createdTime)
	}

	// Use ConverseStream API for regular requests
	return handleStreamWithConverseAPI(c, awsCli, req, awsModelName, createdTime)
}

// handleStreamWithInvokeModel handles streaming requests with tools using
// InvokeModelWithResponseStream. Bedrock adds the billed token counts to the last
// chunk; a stream that finishes without them is billed by the observed output.
// Parameters: c is the request context, awsCli the Bedrock client, mistralReq the
// converted request, awsModelName the Bedrock model and createdTime the timestamp
// of the chunks. Returns: the failure, nil for a complete stream, and the receipt
// or the labelled estimate of the work observed so far.
func handleStreamWithInvokeModel(c *gin.Context, awsCli *bedrockruntime.Client, mistralReq *Request, awsModelName string, createdTime int64) (*relaymodel.ErrorWithStatusCode, *relaymodel.Usage) {
	// Convert request to JSON for InvokeModelWithResponseStream
	requestJSON, err := json.Marshal(mistralReq)
	if err != nil {
		return utils.WrapErr(errors.Wrap(err, "marshal request")), nil
	}

	awsReq := &bedrockruntime.InvokeModelWithResponseStreamInput{
		ModelId:     aws.String(awsModelName),
		Accept:      aws.String("application/json"),
		ContentType: aws.String("application/json"),
		Body:        requestJSON,
	}

	utils.MarkInvocation(c)
	awsResp, err := awsCli.InvokeModelWithResponseStream(gmw.Ctx(c), awsReq, utils.NoInferenceRetry)
	if err != nil {
		return utils.InvocationError(c, errors.Wrap(err, "InvokeModelWithResponseStream")), nil
	}
	stream := awsResp.GetStream()
	defer stream.Close()

	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.Header().Set("Pragma", "no-cache")

	var usage relaymodel.Usage
	observer := streamusage.New(c, &usage)
	var id string
	var stopped, finished bool

	// Gin checks CloseNotify only between callbacks. A callback waiting for
	// an SDK event must also select cancellation so idle providers are closed.
	streamContext := gmw.Ctx(c)
	clientClosed := c.Writer.CloseNotify()
	disconnected := c.Stream(func(w io.Writer) bool {
		var event types.ResponseStream
		var ok bool
		select {
		case <-streamContext.Done():
			observer.Fail(streamContext.Err())
			return false
		case <-clientClosed:
			observer.Fail(context.Canceled)
			return false
		case event, ok = <-stream.Events():
		}
		if !ok {
			// An end after the stop chunk is a finished answer even when its receipt is
			// missing: the client gets it whole and the estimate is billed. The SDK
			// reports a lost connection as such an end too, without an error.
			finished = stopped && stream.Err() == nil
			if finished {
				openai_compatible.FinalizeStreamWithBridge(c, &usage)
			}
			return false
		}

		chunk, ok := event.(*types.ResponseStreamMemberChunk)
		if !ok {
			observer.Fail(errors.Errorf("unexpected event %T in Bedrock stream", event))
			return false
		}
		var mistralResp StreamResponse
		if err := json.Unmarshal(chunk.Value.Bytes, &mistralResp); err != nil {
			observer.Fail(errors.Wrap(err, "unmarshal stream chunk"))
			return false
		}
		if mistralResp.finished() {
			stopped = true
			observer.RecordStop()
		}

		// Convert Mistral streaming response to OpenAI format
		delivered := true
		if openaiResp := StreamResponseMistral2OpenAI(c, &mistralResp, c.GetString(ctxkey.RequestModel)); openaiResp != nil {
			if id == "" {
				id = openaiResp.Id
			}
			openaiResp.Id = id
			openaiResp.Created = createdTime
			// The observer retains a render failure and reports it below.
			delivered = observer.Render(c, openaiResp) == nil
		}
		// The receipt covers the whole generation, so it is recorded after the output
		// of its chunk and also when that output could not be delivered.
		if receipt := mistralResp.receipt(); receipt != nil {
			return observer.RecordMetadata(receipt) && delivered
		}
		return delivered
	})

	failure, observed := observer.Finish(disconnected, stream.Err())
	if finished {
		return nil, observed
	}
	return failure, observed
}

// handleStreamWithConverseAPI handles streaming requests using ConverseStream API.
// Parameters: c is the request context, awsCli the Bedrock client, mistralReq the
// converted request, awsModelName the Bedrock model and createdTime the timestamp
// of the chunks. Returns: the failure, nil for a complete stream, and the receipt
// or the labelled estimate of the work observed so far.
func handleStreamWithConverseAPI(c *gin.Context, awsCli *bedrockruntime.Client, mistralReq *Request, awsModelName string, createdTime int64) (*relaymodel.ErrorWithStatusCode, *relaymodel.Usage) {
	lg := gmw.GetLogger(c)
	// Convert Mistral request to Converse API format
	converseReq, err := convertMistralToConverseStreamRequest(mistralReq, awsModelName)
	if err != nil {
		return utils.WrapErr(errors.Wrap(err, "convert to converse request")), nil
	}

	utils.MarkInvocation(c)
	awsResp, err := awsCli.ConverseStream(gmw.Ctx(c), converseReq, utils.NoInferenceRetry)
	if err != nil {
		return utils.InvocationError(c, errors.Wrap(err, "ConverseStream")), nil
	}
	stream := awsResp.GetStream()
	defer stream.Close()

	// Set response headers for SSE
	common.SetEventStreamHeaders(c)

	var usage relaymodel.Usage
	observer := streamusage.New(c, &usage)
	var id string
	finalizer := streamfinalizer.NewFinalizer(
		c.GetString(ctxkey.RequestModel),
		createdTime,
		&usage,
		lg,
		func(payload []byte) bool {
			// The finalizer marshals an openai.ChatCompletionsStreamResponse to
			// bytes; decode it back into the chunk object so it can be routed
			// through the Response API rewrite bridge (the /v1/responses chat
			// fallback) when one is installed, instead of emitting raw
			// chat-completion SSE.
			var chunk openai.ChatCompletionsStreamResponse
			if err := json.Unmarshal(payload, &chunk); err != nil {
				lg.Error("error unmarshalling final stream response", zap.Error(err))
				return false
			}
			// The observer retains a render failure and reports it once the stream ends.
			return observer.Render(c, &chunk) == nil
		},
	)

	// Gin checks CloseNotify only between callbacks. A callback waiting for
	// an SDK event must also select cancellation so idle providers are closed.
	streamContext := gmw.Ctx(c)
	clientClosed := c.Writer.CloseNotify()
	disconnected := c.Stream(func(w io.Writer) bool {
		var event types.ConverseStreamOutput
		var ok bool
		select {
		case <-streamContext.Done():
			observer.Fail(streamContext.Err())
			return false
		case <-clientClosed:
			observer.Fail(context.Canceled)
			return false
		case event, ok = <-stream.Events():
		}
		if !ok {
			observer.Fail(stream.Err())
			if !observer.Complete() {
				return false
			}
			if !finalizer.FinalizeOnClose() {
				return false
			}
			openai_compatible.FinalizeStreamWithBridge(c, &usage)
			return false
		}

		switch v := event.(type) {
		case *types.ConverseStreamOutputMemberMessageStart:
			// Handle message start
			id = tracing.GenerateChatCompletionIDFromContext(c)
			finalizer.SetID(id)
			return true

		case *types.ConverseStreamOutputMemberContentBlockDelta:
			// Handle content delta - this is where the actual text content comes from ConverseStream
			if v.Value.Delta != nil {
				var response *openai.ChatCompletionsStreamResponse

				// Check if this is a text delta (AWS SDK union type pattern)
				switch deltaValue := v.Value.Delta.(type) {
				case *types.ContentBlockDeltaMemberText:
					if textDelta := deltaValue.Value; textDelta != "" {
						// Create OpenAI-compatible streaming response with simple string content
						response = &openai.ChatCompletionsStreamResponse{
							Id:      id,
							Object:  "chat.completion.chunk",
							Created: createdTime,
							Model:   c.GetString(ctxkey.RequestModel),
							Choices: []openai.ChatCompletionsStreamResponseChoice{
								{
									Index: 0,
									Delta: relaymodel.Message{
										Role:    "assistant",
										Content: textDelta,
									},
								},
							},
						}
					}
				}

				// Send the response if we have one
				if response != nil {
					if err := observer.Render(c, response); err != nil {
						return false // the observer retains and reports the failure
					}
				}
			}
			return true

		case *types.ConverseStreamOutputMemberMessageStop:
			observer.RecordStop()
			return finalizer.RecordStop(convertStopReason(string(v.Value.StopReason)))

		case *types.ConverseStreamOutputMemberMetadata:
			if !observer.RecordMetadata(v.Value.Usage) {
				return false
			}
			return finalizer.RecordMetadata(v.Value.Usage)

		default:
			// Handle other event types
			return true
		}
	})

	return observer.Finish(disconnected, stream.Err())
}

// StreamResponseMistral2OpenAI converts Mistral streaming response to OpenAI format
func StreamResponseMistral2OpenAI(c *gin.Context, mistralResponse *StreamResponse, modelName string) *openai.ChatCompletionsStreamResponse {
	if len(mistralResponse.Choices) == 0 {
		return nil
	}

	choice := mistralResponse.Choices[0]

	return &openai.ChatCompletionsStreamResponse{
		Id:      tracing.GenerateChatCompletionID(c),
		Object:  "chat.completion.chunk",
		Created: time.Now().Unix(),
		Model:   modelName,
		Choices: []openai.ChatCompletionsStreamResponseChoice{
			{
				Index: choice.Index,
				Delta: relaymodel.Message{
					Role:      choice.Delta.Role,
					Content:   choice.Delta.Content,
					ToolCalls: convertToolCalls(choice.Delta.ToolCalls),
				},
				FinishReason: convertStopReason(choice.StopReason),
			},
		},
	}
}

package aws

import (
	"context"
	"io"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// StreamHandler reads AWS EventStream frames synchronously with cancellation.
// It returns SDK/protocol/write failures with any verified receipt. Successful
// terminal markers are withheld until message_stop AND a clean SDK EOF.
func StreamHandler(c *gin.Context, client *bedrockruntime.Client) (result *relaymodel.ErrorWithStatusCode, usage *relaymodel.Usage) {
	target, err := resolveClaudeInvokeModel(c, client)
	if err != nil {
		return invokeError(err), nil
	}
	body, err := claudeInvokeBody(c)
	if err != nil {
		return invokeError(err), nil
	}
	utils.MarkInvocation(c)
	response, err := client.InvokeModelWithResponseStream(gmw.Ctx(c), &bedrockruntime.InvokeModelWithResponseStreamInput{
		ModelId: aws.String(target), Accept: aws.String("application/json"), ContentType: aws.String("application/json"), Body: body,
	})
	if err != nil {
		return utils.InvocationError(c, err), nil
	}
	// An accepted stream with no readable receipt is unknown cost, not a
	// confirmed free rejection. A non-nil estimated receipt makes existing
	// controller settlement retain the reservation and prevent replay.
	defer func() {
		if result != nil && usage == nil {
			usage = &relaymodel.Usage{BillingEstimateReason: "missing_usage_after_accepted_aws_claude_invoke"}
		}
	}()
	if response == nil || response.GetStream() == nil {
		return invokeError(errors.New("missing Claude EventStream")), nil
	}
	stream, answer := response.GetStream(), anthropic.NewBedrockStream(c)
	defer func() {
		if result != nil && !answer.Finished() {
			if usage == nil {
				usage = &relaymodel.Usage{}
			}
			usage.BillingEstimateReason = "incomplete_stream_usage_after_accepted_aws_claude_invoke"
		}
	}()
	defer anthropic.WatchClient(c)()
	common.SetEventStreamHeaders(c)
	err = consumeEvents(gmw.Ctx(c), c, stream, answer)
	if err == nil && !answer.Complete() {
		err = errors.Wrap(io.ErrUnexpectedEOF, "incomplete Claude stream")
	}
	if closeErr := stream.Close(); err == nil {
		err = errors.Wrap(closeErr, "close Claude EventStream")
	}
	if err == nil {
		err = errors.WithStack(gmw.Ctx(c).Err())
	}
	usage = answer.Usage()
	if err == nil {
		err = answer.Finish(c, usage)
	}
	if err != nil {
		return invokeError(err), usage
	}
	return nil, usage
}

// consumeEvents feeds the frames of an EventStream to answer. Parameters: ctx is the
// context of the request c, stream the frames and answer the answer. Returns: the first
// failure, nil at the end of the stream.
func consumeEvents(ctx context.Context, c *gin.Context, stream *bedrockruntime.InvokeModelWithResponseStreamEventStream, answer *anthropic.Stream) error {
	for {
		if err := ctx.Err(); err != nil {
			return errors.WithStack(err)
		}
		select {
		case <-ctx.Done():
			return errors.WithStack(ctx.Err())
		case event, ok := <-stream.Events():
			if !ok {
				return errors.Wrap(stream.Err(), "read Claude EventStream")
			}
			chunk, ok := event.(*types.ResponseStreamMemberChunk)
			if !ok {
				return errors.New("unsupported Claude EventStream frame")
			}
			if err := answer.Consume(c, chunk.Value.Bytes); err != nil {
				return err
			}
		}
	}
}

// Package converse serves the Bedrock model families that are called through the
// Converse API. One implementation serves them all; a Family holds what differs.
package converse

import (
	"cmp"

	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	relaymodel "github.com/Laisky/one-api/relay/model"
)

// toolSupport tells how much of tool calling works for a family.
type toolSupport int

const (
	// noTools drops the tool calls and tool results of the history. Definitions are
	// refused before the conversion.
	noTools toolSupport = iota
	// bufferedTools sends definitions and history, but leaves the tool calls out of a
	// streamed answer and refuses history arguments that are not a JSON string.
	bufferedTools
	// fullTools supports tool calls everywhere.
	fullTools
)

// Family is a group of Bedrock models with the same request and answer format.
type Family struct {
	// ModelIDs maps public model names to Bedrock model ids.
	ModelIDs map[string]string
	// name is the provider's name in conversion errors.
	name  string
	tools toolSupport
	// partsContent keeps the content parts of messages in the converted request.
	partsContent bool
	// images sends the images of user messages, not only the text.
	images bool
	// needsMessages refuses a request without messages.
	needsMessages bool
	// ignoresStop drops the client's stop sequences, dropsBlankStops only the empty ones.
	ignoresStop, dropsBlankStops bool

	// answer builds the assistant message from the blocks of a buffered answer.
	answer func(blocks []types.ContentBlock) message
	// finishReasons maps Bedrock stop reasons to Chat finish reasons. An unlisted one
	// becomes otherFinish, or stays as it is when that is empty.
	finishReasons map[types.StopReason]string
	otherFinish   string
	// finishWithoutMessage reports the finish reason also when the answer has no message.
	finishWithoutMessage bool
	// streamsReasoning forwards the reasoning of a streamed answer.
	streamsReasoning bool
	// modelFirst puts the model before the object type in a buffered answer.
	modelFirst bool
	// distributedID derives the id of a buffered answer from the distributed trace, when
	// there is one, instead of the request's own trace.
	distributedID bool
	// usage builds the usage member of a buffered answer.
	usage func(usage *relaymodel.Usage) any
}

// chatFinishReasons is the mapping of the families that keep unknown reasons.
var chatFinishReasons = map[types.StopReason]string{
	types.StopReasonMaxTokens:       "length",
	types.StopReasonEndTurn:         "stop",
	types.StopReasonStopSequence:    "stop",
	types.StopReasonContentFiltered: "content_filter",
}

// Ergo uses the documented fixed-residency Converse profiles, without
// implicit cross-region profile selection or configurable reasoning effort.
var Ergo = &Family{
	ModelIDs: map[string]string{utils.ErgoGlobal: utils.ErgoGlobal, utils.ErgoUS: utils.ErgoUS},
	name:     "Amazon Ergo", tools: fullTools, needsMessages: true, answer: reasoningMessage,
	finishReasons: map[types.StopReason]string{
		types.StopReasonMaxTokens: "length", types.StopReasonEndTurn: "stop",
		types.StopReasonContentFiltered: "content_filter", types.StopReasonToolUse: "tool_calls",
	},
	streamsReasoning: true, usage: chatUsage,
}

// Cohere serves the Command R models.
var Cohere = &Family{
	ModelIDs: map[string]string{
		"command-r":      "cohere.command-r-v1:0",
		"command-r-plus": "cohere.command-r-plus-v1:0",
	},
	name:          "Cohere",
	tools:         bufferedTools,
	answer:        chatMessage,
	finishReasons: chatFinishReasons,
	distributedID: true,
	usage:         chatUsage,
}

// DeepSeek serves the DeepSeek models. Its buffered answer keeps Bedrock's own shape.
var DeepSeek = &Family{
	ModelIDs: map[string]string{
		"deepseek-r1":   "deepseek.r1-v1:0",
		"deepseek-v3.1": "deepseek.v3-v1:0",
	},
	needsMessages:    true,
	answer:           blocksMessage,
	finishReasons:    map[types.StopReason]string{types.StopReasonMaxTokens: "length", "length": "length"},
	otherFinish:      "stop",
	streamsReasoning: true,
	modelFirst:       true,
	usage:            bedrockUsage,
}

// Llama3 serves the Llama models, the only family that receives images.
var Llama3 = &Family{
	ModelIDs: map[string]string{
		"llama3-8b-8192":           "meta.llama3-8b-instruct-v1:0",
		"llama3-70b-8192":          "meta.llama3-70b-instruct-v1:0",
		"llama3-1-8b-128k":         "meta.llama3-1-8b-instruct-v1:0",
		"llama3-1-70b-128k":        "meta.llama3-1-70b-instruct-v1:0",
		"llama3-2-90b-128k":        "meta.llama3-2-90b-instruct-v1:0",
		"llama3-2-3b-131k":         "meta.llama3-2-3b-instruct-v1:0",
		"llama3-2-1b-131k":         "meta.llama3-2-1b-instruct-v1:0",
		"llama3-2-11b-vision-131k": "meta.llama3-2-11b-instruct-v1:0",
		"llama3-3-70b-128k":        "meta.llama3-3-70b-instruct-v1:0",
		"llama4-scout-17b-3.5m":    "meta.llama4-scout-17b-instruct-v1:0",
		"llama4-maverick-17b-1m":   "meta.llama4-maverick-17b-instruct-v1:0",
	},
	partsContent:    true,
	images:          true,
	dropsBlankStops: true,
	answer:          lastTextMessage,
	finishReasons:   chatFinishReasons,
	modelFirst:      true,
	usage:           chatUsage,
}

// Mistral serves the Mistral models.
var Mistral = &Family{
	ModelIDs: map[string]string{
		"mistral-small-2402":         "mistral.mistral-small-2402-v1:0",
		"mistral-large-2402":         "mistral.mistral-large-2402-v1:0",
		"mistral-pixtral-large-2502": "mistral.pixtral-large-2502-v1:0",
	},
	ignoresStop:   true,
	answer:        firstTextMessage,
	finishReasons: map[types.StopReason]string{"length": "length", "tool_calls": "tool_calls"},
	otherFinish:   "stop",
	modelFirst:    true,
	distributedID: true,
	usage:         chatUsage,
}

// OpenAI serves the open-weight GPT models.
var OpenAI = &Family{
	ModelIDs: map[string]string{
		"gpt-oss-20b":            "openai.gpt-oss-20b-1:0",
		"gpt-oss-120b":           "openai.gpt-oss-120b-1:0",
		"gpt-oss-safeguard-120b": "openai.gpt-oss-safeguard-120b",
		"gpt-oss-safeguard-20b":  "openai.gpt-oss-safeguard-20b",
	},
	needsMessages:        true,
	answer:               joinedMessage,
	finishReasons:        chatFinishReasons,
	finishWithoutMessage: true,
	streamsReasoning:     true,
	usage:                countedUsage,
}

// Qwen serves the Qwen3 models.
var Qwen = &Family{
	ModelIDs: map[string]string{
		"qwen3-235b":       "qwen.qwen3-235b-a22b-2507-v1:0",
		"qwen3-32b":        "qwen.qwen3-32b-v1:0",
		"qwen3-coder-30b":  "qwen.qwen3-coder-30b-a3b-v1:0",
		"qwen3-coder-480b": "qwen.qwen3-coder-480b-a35b-v1:0",
	},
	name:             "Qwen",
	tools:            fullTools,
	answer:           reasoningMessage,
	finishReasons:    chatFinishReasons,
	streamsReasoning: true,
	distributedID:    true,
	usage:            chatUsage,
}

// Writer serves the Palmyra models.
var Writer = &Family{
	ModelIDs: map[string]string{
		"palmyra-x4":        "writer.palmyra-x4-v1:0",
		"palmyra-x5":        "writer.palmyra-x5-v1:0",
		"palmyra-vision-7b": "writer.palmyra-vision-7b",
	},
	partsContent:    true,
	dropsBlankStops: true,
	answer:          lastTextMessage,
	finishReasons: map[types.StopReason]string{
		"":                              "",
		types.StopReasonMaxTokens:       "length",
		types.StopReasonEndTurn:         "stop",
		types.StopReasonStopSequence:    "stop",
		types.StopReasonContentFiltered: "content_filter",
		types.StopReasonToolUse:         "tool_calls",
	},
	modelFirst: true,
	usage:      chatUsage,
}

// finishReason translates a stop reason. Parameters: reason is Bedrock's value.
// Returns: the Chat finish reason, or nil when Bedrock gave none.
func (f *Family) finishReason(reason types.StopReason) *string {
	if mapped, known := f.finishReasons[reason]; known {
		return &mapped
	}
	if reason == "" {
		return nil
	}
	return new(cmp.Or(f.otherFinish, string(reason)))
}

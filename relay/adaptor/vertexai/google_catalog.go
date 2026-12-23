package vertexai

import (
	"cmp"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor"
	nativegemini "github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/geminiOpenaiCompatible"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/model"
)

var vertexGoogleModels = []string{"gemini-4-neon", "gemini-4-hydrogen", "gemini-4-carbon", "gemini-4-carbon-cyber-permissive", "gemini-4-argon-cyber-permissive", "gemini-3.8-flash-cyber"}

// argonCyberModel identifies the published Vertex-only Argon cybersecurity variant.
const argonCyberModel = "gemini-4-argon-cyber-permissive"

// vertexReceiptedOutputLimit is the foreground limit until paid usage on longer
// failed requests can be retrieved and reconciled.
const vertexReceiptedOutputLimit = 32_768

// vertexLongOutputLimit is the limit of models that can finish longer answers.
const vertexLongOutputLimit = 65_536

// vertexGoogleSpec is one Google model with a tariff or rules of its own on Vertex AI.
type vertexGoogleSpec struct {
	name string
	// input, output and cached are USD per million tokens.
	input, output, cached float64
	// limit is the most output of one request; longStreams allows a stream 64K.
	limit       int32
	longStreams bool
	// adjustable marks a model that takes sampling controls and several candidates.
	adjustable bool
	efforts    []string
	// effort is the default one.
	effort, note string
}

// vertexGoogleSpecs lists global standard tariffs and metadata.
// Sources verified 2026-11-22: https://cloud.google.com/model-garden/pricing
// and https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/gemini/4-hydrogen.
// Neon: https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/gemini/4-neon.
// Argon Cyber: https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/gemini/4-argon.
// Promotional credits and regional/account-specific tariffs require operator configuration.
var vertexGoogleSpecs = []vertexGoogleSpec{
	{name: "gemini-4-neon", input: 3, output: 15, cached: .15, limit: 32768,
		efforts: []string{"low", "medium", "high", "xhigh"}, effort: "high",
		note: "GA for verified enterprise customers in global, us and eu. Global Standard pricing; regional tariffs require an override. Relay foreground output is capped at 32,768 until billing for retrievable usage on longer failed requests is implemented. Provider segments support 65,536; continuation and background execution are not implemented."},
	{name: geminiOpenaiCompatible.GeminiHeliumModel, input: 1.5, output: 7.5, cached: .075, limit: geminiOpenaiCompatible.GeminiHeliumVertexForegroundOutputLimit,
		efforts: []string{"minimal", "low", "medium", "high", "xhigh"}, effort: "high",
		note: "Global Standard pricing. Foreground output is capped at 32,768 until billing for retrievable usage on longer failed requests is implemented."},
	{name: "gemini-4-hydrogen", input: 1.5, output: 7.5, cached: .075, limit: 65536,
		efforts: []string{"low", "medium", "high", "xhigh"}, effort: "high",
		note: "GA short-term availability. Global, us and eu. Foreground GenerateContent only; continuation and background execution are not implemented."},
	{name: "gemini-4-carbon", input: 4, output: 20, cached: .20, limit: 32768, longStreams: true,
		efforts: []string{"low", "medium", "high"}, effort: "medium",
		note: "Verified enterprise customers in select regions only. Standard gross tariff; promotional credits are not deducted. Foreground only."},
	{name: "gemini-4-carbon-cyber-permissive", input: 4, output: 20, cached: .20, limit: 32768, longStreams: true,
		efforts: []string{"low", "medium", "high"}, effort: "high",
		note: "Fairwind allowlist required; global and us only. Computer use is unavailable. Foreground only."},
	{name: argonCyberModel, input: 4, output: 20, cached: .20, limit: 32768,
		efforts: []string{"low", "medium", "high"}, effort: "high",
		note: "Fairwind allowlist required; global, us and eu. Global Standard pricing without promotional credits; regional tariffs require an override. Computer use is unavailable. Relay foreground output is capped at 32,768 until billing for longer failed requests is implemented."},
	{name: "gemini-3.8-flash-cyber", input: 1.5, output: 7.5, cached: .15, limit: 65536, adjustable: true,
		efforts: []string{"low", "medium", "high"}, effort: "medium",
		note: "Cyber access approval required. Global standard pricing; regional tariffs require an override."},
}

// VertexGoogleModelConfigs returns the tariffs and metadata of vertexGoogleSpecs. It takes
// no parameters. Returns: a fresh map the caller owns.
func VertexGoogleModelConfigs() map[string]adaptor.ModelConfig {
	configs := make(map[string]adaptor.ModelConfig, len(vertexGoogleSpecs))
	for _, spec := range vertexGoogleSpecs {
		sampling := []string{"max_tokens"}
		if spec.adjustable {
			sampling = append(sampling, "temperature", "top_p") // the native transport has no top_k
		}
		configs[spec.name] = adaptor.ModelConfig{
			Ratio: spec.input * ratio.MilliTokensUsd, CompletionRatio: spec.output / spec.input,
			CachedInputRatio: spec.cached * ratio.MilliTokensUsd,
			ContextLength:    1048576, MaxOutputTokens: spec.limit,
			InputModalities: []string{"text", "image", "audio", "video", "file"}, OutputModalities: []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs", "reasoning"},
			SupportedSamplingParameters: sampling, SupportedReasoningEfforts: slices.Clone(spec.efforts),
			DefaultReasoningEffort: spec.effort, Description: spec.note,
		}
	}
	return configs
}

// configureVertexGoogleRequest applies the reasoning and foreground rules of
// vertexGoogleSpecs. Parameters: name is the mapped model, request the caller's request and
// converted the native one, which is changed. Returns: an error for a control that the
// model does not have.
// Gemini 3+ uses levels: https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/thinking.
func configureVertexGoogleRequest(name string, request *model.GeneralOpenAIRequest, converted any) error {
	index := slices.IndexFunc(vertexGoogleSpecs, func(spec vertexGoogleSpec) bool { return spec.name == strings.ToLower(name) })
	native, ok := converted.(*nativegemini.ChatRequest)
	if index < 0 || !ok || request == nil {
		return nil
	}
	spec, generation := vertexGoogleSpecs[index], &native.GenerationConfig
	if spec.name != geminiOpenaiCompatible.GeminiHeliumModel { // whose effort the native converter resolves
		level, err := resolveVertexThinking(spec, request)
		if err != nil {
			return errors.WithStack(err)
		}
		generation.ThinkingConfig = &nativegemini.ThinkingConfig{ThinkingLevel: level}
	}
	limit := int(spec.limit)
	if spec.longStreams && request.Stream {
		limit = vertexLongOutputLimit
	} else if !spec.longStreams && limit == vertexReceiptedOutputLimit && request.ExplicitMaxOutputTokens() == 0 &&
		(generation.MaxOutputTokens == 0 || generation.MaxOutputTokens > limit) {
		// An omitted upstream limit permits 64K and the paid-failure contract
		// above 32K, which this foreground relay cannot settle yet.
		generation.MaxOutputTokens = limit
	}
	if generation.MaxOutputTokens < 0 || generation.MaxOutputTokens > limit {
		return errors.Errorf("validation failed: %s foreground output limit is %d tokens; long decoding is unsupported", spec.name, limit)
	}
	if spec.adjustable {
		return nil
	}
	if request.N != nil && *request.N > 1 {
		return errors.Errorf("validation failed: %s supports one candidate", spec.name)
	}
	generation.Temperature, generation.TopP, generation.TopK = nil, nil, 0
	return nil
}

// resolveVertexThinking returns the thinking level of a request. Parameters: spec is the
// model and request is read only. Returns: the native level, or an error for one that the
// model does not have and for contradicting or provider-specific controls.
func resolveVertexThinking(spec vertexGoogleSpec, request *model.GeneralOpenAIRequest) (string, error) {
	if request.Thinking != nil {
		return "", errors.Errorf("%s requires reasoning_effort levels; thinking budgets and provider-specific thinking controls are unsupported", spec.name)
	}
	effort := request.ReasoningEffort
	if request.Reasoning != nil && request.Reasoning.Effort != nil {
		if effort != nil && !strings.EqualFold(*effort, *request.Reasoning.Effort) {
			return "", errors.New("conflicting reasoning_effort and reasoning.effort")
		}
		effort = cmp.Or(effort, request.Reasoning.Effort)
	}
	level := strings.ToUpper(*cmp.Or(effort, &spec.effort))
	if !slices.ContainsFunc(spec.efforts, func(known string) bool { return strings.ToUpper(known) == level }) {
		return "", errors.Errorf("unsupported reasoning_effort %q for %s", level, spec.name)
	}
	return level, nil
}

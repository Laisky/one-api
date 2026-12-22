package gemini

import (
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/realtime"
)

// liveSetupRules are the facts of the authenticated channel that a setup must agree with.
type liveSetupRules struct {
	// actual is the mapped model, original its public alias and resource the provider's
	// name of it.
	actual, original, resource string
	// gate admits provider-run tools; one without prices for them admits none.
	gate realtime.SpendGate
	// resume opens resumption handles; nil opens none.
	resume *liveResumption
}

// liveSetup is a validated setup.
type liveSetup struct {
	// frame is the model-pinned setup that the provider receives, and priced the same
	// frame without the opaque resumption handle, which costs nothing.
	frame, priced []byte
	// plan holds the provider-run tools that the caller declared.
	plan *realtime.GeminiToolPlan
	// async means that the model only accepts functions that it does not wait for.
	async bool
	// resumed describes the conversation that the setup continues; nil starts a new one.
	resumed *liveHandle
}

// prepareLiveSetup validates setup for the Developer API. Parameters: data is
// JSON, actual is the mapped model and original its public alias. Returns: a
// model-pinned native frame. Vertex uses prepareLiveSetupForResource instead.
func prepareLiveSetup(data []byte, actual, original string) ([]byte, error) {
	return prepareLiveSetupForResource(data, actual, original, "models/"+actual)
}

// prepareLiveSetupForResource validates a setup for which no tool prices and no
// resumption identity exist, so both provider-run tools and handles are refused.
// Parameters: data is JSON; actual, original, and resource come exclusively from
// authenticated channel metadata. Returns: the rewritten frame.
func prepareLiveSetupForResource(data []byte, actual, original, resource string) ([]byte, error) {
	setup, err := parseLiveSetup(data, liveSetupRules{actual: actual, original: original, resource: resource})
	if err != nil {
		return nil, err
	}
	return setup.frame, nil
}

// parseLiveSetup validates setup and pins its provider resource. Parameters: data is the
// caller's first frame and rules describe the channel. Returns: the setup, or a refusal
// that names the field. A client cannot change the billed model, project, or location
// through its setup object.
func parseLiveSetup(data []byte, rules liveSetupRules) (*liveSetup, error) {
	root, err := liveObject(data)
	if err != nil {
		return nil, err
	}
	if len(root) != 1 || root["setup"] == nil {
		return nil, refuseLive("", "the first frame must be setup")
	}
	normalized, err := liveSetupMessage.normalize("setup", root["setup"])
	if err != nil {
		return nil, err
	}
	setup, err := liveObject(normalized)
	if err != nil {
		return nil, err
	}
	resumption := setup["sessionResumption"]
	result := &liveSetup{plan: newLiveToolPlan(rules.actual)}
	// The session's channel decides before anything that depends on this channel.
	if result.resumed, err = rules.resume.open(resumption); err != nil {
		return nil, err
	}
	if err := pinLiveModel(setup, rules); err != nil {
		return nil, err
	}
	avatar := setup["avatarConfig"] != nil && string(setup["avatarConfig"]) != "null"
	if setup["generationConfig"], err = prepareLiveGeneration(setup["generationConfig"], rules.actual, avatar); err != nil {
		return nil, err
	}
	result.async = liveNeedsAsyncFunctions(setup["generationConfig"], rules.actual)
	if raw := setup["tools"]; raw != nil {
		tools, declared, err := prepareLiveTools("setup.tools", raw, result.async)
		if err != nil {
			return nil, err
		}
		if err := admitLiveTools(rules.gate, result.plan, declared); err != nil {
			return nil, err
		}
		setup["tools"] = tools
	}
	if result.resumed != nil {
		if setup["sessionResumption"], err = liveResumptionConfig(resumption, ""); err != nil {
			return nil, err
		}
	}
	if result.priced, err = encodeLiveSetup(setup); err != nil {
		return nil, err
	}
	result.frame = result.priced
	if result.resumed != nil {
		if setup["sessionResumption"], err = liveResumptionConfig(resumption, result.resumed.Provider); err != nil {
			return nil, err
		}
		result.frame, err = encodeLiveSetup(setup)
	}
	return result, err
}

// encodeLiveSetup returns the frame of a setup object. Parameters: setup holds its fields.
func encodeLiveSetup(setup map[string]json.RawMessage) ([]byte, error) {
	result, err := json.Marshal(map[string]any{"setup": setup})
	return result, errors.Wrap(err, "encode Live setup")
}

// pinLiveModel replaces the model of a setup with the channel's resource. Parameters:
// setup holds the fields and rules the channel's model. Returns: a refusal when the
// caller named another model.
func pinLiveModel(setup map[string]json.RawMessage, rules liveSetupRules) error {
	var requested string
	if raw := setup["model"]; raw != nil {
		if err := json.Unmarshal(raw, &requested); err != nil {
			return refuseLive("setup.model", "must be a string")
		}
	}
	if requested != rules.resource {
		requested = strings.TrimPrefix(requested, "models/")
		if requested != "" && requested != rules.actual && requested != rules.original {
			return refuseLive("setup.model", "differs from the model of the request")
		}
	}
	setup["model"], _ = json.Marshal(rules.resource)
	return nil
}

// prepareLiveGeneration validates generationConfig. Parameters: raw is its normalized
// JSON or nil, model the mapped model and avatar whether the setup asks for an avatar.
// Returns: the settings, which always name one response modality.
func prepareLiveGeneration(raw json.RawMessage, model string, avatar bool) (json.RawMessage, error) {
	generation := map[string]json.RawMessage{}
	if raw != nil && string(raw) != "null" {
		var err error
		if generation, err = liveObject(raw); err != nil {
			return nil, err
		}
	}
	var candidates int
	if raw := generation["candidateCount"]; raw != nil && (json.Unmarshal(raw, &candidates) != nil || candidates != 1) {
		// Every further candidate is billed output that a session cannot return.
		return nil, refuseLive("setup.generationConfig.candidateCount", "must be 1")
	}
	if err := prepareLiveModality(generation, model, avatar); err != nil {
		return nil, err
	}
	if raw := generation["thinkingConfig"]; raw != nil {
		thinking, err := prepareLiveThinking(raw, model)
		if err != nil {
			return nil, err
		}
		generation["thinkingConfig"] = thinking
	}
	result, err := json.Marshal(generation)
	return result, errors.Wrap(err, "encode Live generation config")
}

// prepareLiveModality checks the kind of output, which decides its price. Parameters:
// generation receives the default when it is missing, model is the mapped model and
// avatar whether the setup asks for an avatar. Returns: a refusal for a modality that
// the model does not produce.
func prepareLiveModality(generation map[string]json.RawMessage, model string, avatar bool) error {
	const path = "setup.generationConfig.responseModalities"
	raw := generation["responseModalities"]
	if raw == nil {
		generation["responseModalities"] = json.RawMessage(`["AUDIO"]`)
		if avatar {
			generation["responseModalities"] = json.RawMessage(`["VIDEO"]`)
		} else if realtime.TranscribesOnly(model) {
			generation["responseModalities"] = json.RawMessage(`["TEXT"]`)
		}
		return nil
	}
	var modalities []string
	if err := json.Unmarshal(raw, &modalities); err != nil || len(modalities) != 1 {
		return refuseLive(path, "must be one of AUDIO, TEXT or VIDEO")
	}
	switch modalities[0] {
	case "AUDIO":
		if realtime.TranscribesOnly(model) {
			return refuseLive(path, "must be TEXT for this model, which only transcribes")
		}
	case "TEXT":
		if realtime.RequiresAudioResponse(model) {
			return refuseLive(path, "must be AUDIO; enable outputAudioTranscription for text")
		}
	case "VIDEO":
		if !avatar {
			return refuseLive(path, "can be VIDEO only with setup.avatarConfig")
		}
	default:
		return refuseLive(path, "must be one of AUDIO, TEXT or VIDEO")
	}
	return nil
}

package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/relaymode"
)

const (
	// invalidModelChoiceCode is the client error code of a refused choice of models.
	invalidModelChoiceCode = "invalid_model_choice"
	// maxChosenModels bounds the models of one request, each of which is priced.
	maxChosenModels = 32
	// providerDefaultFallbacks lets Anthropic choose the fallback models. It names none.
	providerDefaultFallbacks = "default"
)

// errNotModelList refuses a choice of models in a form that names none.
var errNotModelList = errors.New("must be a list of model names or of objects with a model")

// modelChoiceField is a request field that lets the provider answer with another model
// than the requested one.
type modelChoiceField struct {
	// path leads to the list of models. Its first element is the root field.
	path []string
	// opaque marks a field that does not name the models in a form read here, so its
	// cost is only known from a provider that reports it.
	opaque bool
	// harmless marks a field that only says how the listed models are used.
	harmless bool
}

// name returns the field as an error message shows it.
func (f modelChoiceField) name() string { return strings.Join(f.path, ".") }

// modelChoiceFields are the fields of OpenRouter, LiteLLM, Anthropic, Vercel's gateway
// and Azure's model router.
var modelChoiceFields = []modelChoiceField{
	{path: []string{"models"}},
	{path: []string{"fallbacks"}},
	{path: []string{"providerOptions", "gateway", "models"}},
	{path: []string{"routing_config", "models"}},
	{path: []string{"route"}, harmless: true},
	{path: []string{"preset"}, opaque: true},
	{path: []string{"context_window_fallbacks"}, opaque: true},
	{path: []string{"content_policy_fallbacks"}, opaque: true},
}

// planModelChoice admits the models that the request lets the provider choose from, and
// records them on the attempt. The token must be allowed to use each named model, and
// each needs a price on the channel unless the provider reports what an answer cost.
// Parameters: c holds the caller's body, and meta identifies the attempt after model
// mapping. Returns: a client error that names the refused model or field.
func planModelChoice(c *gin.Context, meta *metalib.Meta) *relaymodel.ErrorWithStatusCode {
	meta.ModelChoice = nil
	if !forwardsModelChoice(c, meta) {
		return nil
	}
	body, err := common.GetRequestBody(c)
	if err != nil {
		return openai.ErrorWrapper(errors.Wrap(err, "read the request body"), invalidModelChoiceCode, http.StatusBadRequest)
	}
	root, err := unmarshalJSONMap(body)
	if err != nil {
		return nil // a form names no other model; the typed request stands for it
	}
	choice, err := admitModelChoice(c, meta, root)
	if err != nil {
		return openai.ErrorWrapper(err, invalidModelChoiceCode, http.StatusBadRequest)
	}
	meta.ModelChoice = choice
	return nil
}

// forwardsModelChoice reports whether the attempt sends the caller's choice of models to
// the provider: its request has the Chat, Responses or Messages format. OpenAI and Azure
// receive it only from a Chat caller in their Chat format, whose unknown fields they
// judge themselves; every conversion for those two leaves out what they do not define.
// Parameters: c is the request and meta identifies the attempt.
func forwardsModelChoice(c *gin.Context, meta *metalib.Meta) bool {
	switch meta.APIType {
	case apitype.Anthropic:
		return c.GetBool(ctxkey.ClaudeDirectPassthrough)
	case apitype.OpenAI, apitype.Azure:
		if meta.AzureTargetsAnthropic() {
			return false
		}
		if meta.ChannelType != channeltype.OpenAI && meta.APIType != apitype.Azure {
			return true
		}
		if openai.ShouldForceResponseAPI(meta) {
			return false
		}
		mode := relaymode.Unknown
		if c.Request != nil && c.Request.URL != nil {
			mode = relaymode.GetByPath(c.Request.URL.Path)
		}
		return mode != relaymode.ResponseAPI && mode != relaymode.ClaudeMessages && !meta.ResponseAPIFallback
	case apitype.OpenRouter, apitype.Groq, apitype.XAI, apitype.DeepSeek, apitype.Mistral:
		return true
	default:
		return false
	}
}

// modelChooser admits the models that one request lets the provider choose from.
type modelChooser struct {
	c      *gin.Context
	meta   *metalib.Meta
	prices quotautil.ComputeInput
	// reported reports that the provider states what each answer cost.
	reported bool
	named    int
	choice   *metalib.ModelChoice
}

// admitModelChoice reads and checks every field that lets the provider choose. Parameters:
// c and meta identify the attempt and root is the caller's request. Returns: the choice,
// nil when the request states none, or the refusal.
func admitModelChoice(c *gin.Context, meta *metalib.Meta, root map[string]json.RawMessage) (*metalib.ModelChoice, error) {
	prices := channelModelPrices(c, meta)
	chooser := modelChooser{c: c, meta: meta, prices: prices, reported: adaptor.BillsAtLeastReportedCost(prices.PricingAdaptor),
		choice: &metalib.ModelChoice{Fields: map[string]json.RawMessage{}}}
	for _, field := range modelChoiceFields {
		key := field.path[0]
		for spelling := range root {
			if spelling != key && common.JSONKeyMatches(spelling, key) {
				return nil, errors.Errorf("unknown field %q; the field is named %q", spelling, key)
			}
		}
		sent, stated := root[key]
		if !stated || bytes.Equal(bytes.TrimSpace(sent), []byte("null")) {
			continue
		}
		admitted, err := chooser.field(field, sent)
		if err != nil {
			return nil, err
		}
		if admitted != nil {
			chooser.choice.Fields[key] = admitted
		}
	}
	if len(chooser.choice.Fields) == 0 {
		return nil, nil
	}
	return chooser.choice, nil
}

// field admits one stated field. Parameters: field describes it and sent is its value.
// Returns: the value for the provider, nil when it states no models, or the refusal.
func (m *modelChooser) field(field modelChoiceField, sent json.RawMessage) (json.RawMessage, error) {
	switch {
	case field.harmless:
		return sent, nil
	case field.opaque && !m.reported:
		return nil, errors.Errorf("%s is not supported on this channel: it does not state which models can answer, and the provider does not report what an answer costs", field.name())
	case field.opaque && m.meta.ForcedSystemPrompt != "":
		return nil, errors.Errorf("%s is not supported on this channel: it could replace the system prompt that the operator set", field.name())
	case field.opaque:
		return sent, nil
	case field.path[0] == "fallbacks" && m.meta.APIType == apitype.Anthropic && bytes.Equal(bytes.TrimSpace(sent), []byte(`"`+providerDefaultFallbacks+`"`)):
		return sent, nil
	}
	mapped, err := mapChosenModels(sent, field.path[1:], func(model string) (string, error) { return m.admit(field.name(), model) })
	if errors.Is(err, errNotModelList) {
		return nil, errors.Wrap(err, field.name())
	}
	return mapped, err
}

// admit checks one named model. Parameters: field is the name of its field and model the
// client's model name. Returns: the provider's name of the model, or the refusal.
func (m *modelChooser) admit(field, model string) (string, error) {
	if m.named++; m.named > maxChosenModels {
		return "", errors.Errorf("%s: a request can name at most %d other models", field, maxChosenModels)
	}
	if allowed := m.c.GetString(ctxkey.AvailableModels); allowed != "" && !slices.Contains(strings.Split(allowed, ","), model) {
		return "", errors.Errorf("%s: this token has no access to model %q", field, model)
	}
	mapped := metalib.GetMappedModelName(model, m.meta.ModelMapping)
	switch {
	case mapped == m.meta.ActualModelName || slices.Contains(m.choice.Priced, mapped):
	case m.prices.HasModelPrice(mapped):
		m.choice.Priced = append(m.choice.Priced, mapped)
	case !m.reported:
		return "", errors.Errorf("%s: model %q has no price on this channel, so its answers cannot be billed; remove it or set its price in the channel's model_configs", field, model)
	}
	return mapped, nil
}

// refuseWSModelChoice refuses a WebSocket turn that lets the provider choose the model:
// the socket is admitted and funded for the model it was opened with. Parameters: root is
// the frame. Returns: a client error that names the field, or nil.
func refuseWSModelChoice(root map[string]json.RawMessage) error {
	for _, field := range modelChoiceFields {
		for name, value := range root {
			if field.harmless || len(field.path) > 1 || !common.JSONKeyMatches(name, field.path[0]) || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				continue
			}
			return adaptor.UnbillableRequestControl(errors.Errorf("%s is not supported on a WebSocket: the connection is billed as one model", name))
		}
	}
	return nil
}

// mapChosenModels admits the models of one list and applies the model mapping to them.
// Parameters: raw is the value of the field, path leads from it to the list, and admit
// checks one name and returns the provider's. Returns: the value to send, nil when it has
// no list, or the refusal.
func mapChosenModels(raw json.RawMessage, path []string, admit func(model string) (string, error)) (json.RawMessage, error) {
	if len(path) > 0 {
		var object map[string]json.RawMessage
		if json.Unmarshal(raw, &object) != nil || len(object[path[0]]) == 0 {
			return nil, nil // another use of the field, which states no models
		}
		inner, err := mapChosenModels(object[path[0]], path[1:], admit)
		if err != nil || inner == nil {
			return nil, err
		}
		object[path[0]] = inner
		encoded, err := json.Marshal(object)
		return encoded, errors.Wrapf(err, "encode %s", path[0])
	}
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return nil, errNotModelList
	}
	for index, entry := range entries {
		var name string
		var object map[string]json.RawMessage
		if json.Unmarshal(entry, &name) != nil {
			if json.Unmarshal(entry, &object) == nil {
				_ = json.Unmarshal(object["model"], &name)
			}
		}
		if name = strings.TrimSpace(name); name == "" {
			return nil, errNotModelList
		}
		mapped, err := admit(name)
		if err != nil {
			return nil, err
		}
		encoded, err := json.Marshal(mapped)
		if err != nil {
			return nil, errors.Wrap(err, "encode a model name")
		}
		if object != nil {
			object["model"] = encoded
			if encoded, err = json.Marshal(object); err != nil {
				return nil, errors.Wrap(err, "encode a fallback model")
			}
		}
		entries[index] = encoded
	}
	encoded, err := json.Marshal(entries)
	return encoded, errors.Wrap(err, "encode the models of a request")
}

// applyModelChoice makes a provider request state exactly the admitted choice of models.
// Parameters: meta holds the choice and body is the serialized request. Returns: the
// request to send, unchanged when the attempt has no choice.
func applyModelChoice(meta *metalib.Meta, body []byte) ([]byte, error) {
	if meta == nil || meta.ModelChoice == nil || len(body) == 0 {
		return body, nil
	}
	root, err := unmarshalJSONMap(body)
	if err != nil {
		return nil, errors.Wrap(err, "read the provider request")
	}
	for name, value := range meta.ModelChoice.Fields {
		root[name] = value
	}
	encoded, err := json.Marshal(root)
	return encoded, errors.Wrap(err, "encode the provider request")
}

// dearestChoiceQuote returns the reservation that covers whichever model answers.
// Parameters: c and meta identify the attempt, quote is the reservation at the requested
// model's price, negative when the request cannot be priced, and at computes it at the
// price of another entry of the channel from its name, input ratio and completion ratio.
func dearestChoiceQuote(c *gin.Context, meta *metalib.Meta, quote int64, at func(model string, modelRatio, completionRatio float64) (int64, error)) (int64, error) {
	if meta.ModelChoice == nil || quote < 0 {
		return quote, nil
	}
	prices := channelModelPrices(c, meta)
	for _, model := range meta.ModelChoice.Priced {
		for name, ratio := range prices.ModelPrices(model) {
			completion := pricing.ResolveCompletionRatioAt(name, prices.ChannelModelConfigs, prices.ChannelCompletionRatio, prices.PricingAdaptor, meta.StartTime)
			other, err := at(name, ratio, completion)
			if err != nil {
				return 0, errors.Wrapf(err, "quote model %q", model)
			}
			if other < 0 {
				return other, nil
			}
			quote = max(quote, other)
		}
	}
	return quote, nil
}

// recordedRequote returns how the last quote of an attempt can be lowered to a given
// output. Parameters: c is the request. Returns: nil when that quote cannot be lowered.
func recordedRequote(c *gin.Context) func(output int) int64 {
	if admission := outputAdmissionFrom(c); admission != nil {
		return admission.requote
	}
	return nil
}

// dearestRequote joins the lowered reservations of all models that may answer, so that a
// charge without a reported usage covers the dearest of them. Parameters: requotes holds
// one function for each model and tools is the allowance for tools, which is added once.
// Returns: a function with a negative result when a model cannot be priced, or nil when the
// reservation of a model cannot be lowered.
func dearestRequote(requotes []func(output int) int64, tools int64) func(output int) int64 {
	if len(requotes) == 0 || slices.ContainsFunc(requotes, func(requote func(int) int64) bool { return requote == nil }) {
		return nil
	}
	return func(output int) int64 {
		dearest := int64(0)
		for _, requote := range requotes {
			quote := requote(output)
			if quote < 0 {
				return quote
			}
			dearest = max(dearest, quote)
		}
		return helper.SaturatingAdd(dearest, tools)
	}
}

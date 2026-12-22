package controller

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// chatModelChoiceFields let the provider answer with another model than the one the
// request is priced for. A rebuilt body has them only where the provider reports what
// the answer cost.
var chatModelChoiceFields = []string{"models", "route", "fallbacks", "preset"}

// rebuiltChatKeepsUnknownFields reports whether a Chat body that the gateway rebuilt,
// for example for a mapped model, still gets the caller's fields that have no type
// here. The providers are those whose unchanged requests are forwarded as they came.
// Parameters: meta identifies the attempt, request is the canonical request and
// systemPromptReset reports that the operator's prompt replaced the caller's, which a
// field of unknown meaning must not undo.
func rebuiltChatKeepsUnknownFields(meta *metalib.Meta, request *relaymodel.GeneralOpenAIRequest, systemPromptReset bool) bool {
	switch {
	case systemPromptReset:
		return false
	case meta.ChannelType == channeltype.OpenAI:
		return !config.EnforceIncludeUsage
	case meta.ChannelType == channeltype.Baichuan || requiresGeminiCompatibleChatConversion(meta, request):
		return false
	default:
		return meta.APIType == apitype.OpenAI || (meta.APIType == apitype.Azure && !meta.AzureTargetsAnthropic())
	}
}

// keepCallerChatFields prepares a rebuilt Chat body for the caller's unknown fields. It
// puts the caller's own version of an object, such as provider or web_search_options,
// back when the conversion changed nothing in it, because the typed version lacks the
// members that have no type here. Parameters: meta identifies the attempt, original is
// the caller's body and rebuilt the converted one. Returns: the body, the root fields of
// the caller that it must not get because their cost would not be known, and a wrapped
// error when rebuilt is no JSON object.
func keepCallerChatFields(meta *metalib.Meta, original, rebuilt []byte) ([]byte, []string, error) {
	if meta.ChannelType == channeltype.OpenAI {
		return rebuilt, nil, nil // it refuses members it does not know, and its own fields have their rules
	}
	caller, err := unmarshalJSONMap(original)
	if err != nil {
		return rebuilt, nil, nil // a form has no JSON to keep; the typed request stands for it
	}
	unpriced := []string{promptCacheOptionsRootKey} // finalizeChatProviderBody sets it where it has a price
	if !adaptor.BillsAtLeastReportedCost(resolvePricingAdaptor(meta)) {
		unpriced = append(unpriced, chatModelChoiceFields...)
	}
	var omit []string
	var root map[string]json.RawMessage
	for name, sent := range caller {
		if slices.ContainsFunc(unpriced, func(field string) bool { return common.JSONKeyMatches(name, field) }) {
			omit = append(omit, name)
			continue
		}
		field, known := chatProtocolFields[name]
		if !known || field.typ.Kind() != reflect.Pointer || field.typ.Elem().Kind() != reflect.Struct {
			continue
		}
		if root == nil {
			if root, err = unmarshalJSONMap(rebuilt); err != nil {
				return nil, nil, errors.Wrap(err, "read the rebuilt chat body")
			}
		}
		value := reflect.New(field.typ)
		if root[name] == nil || json.Unmarshal(sent, value.Interface()) != nil {
			continue
		}
		typed, err := json.Marshal(value.Interface())
		if err != nil {
			return nil, nil, errors.Wrapf(err, "encode %s", name)
		}
		if bytes.Equal(typed, root[name]) {
			root[name] = sent
		}
	}
	if root == nil {
		return rebuilt, omit, nil
	}
	kept, err := json.Marshal(root)
	return kept, omit, errors.Wrap(err, "encode the rebuilt chat body")
}

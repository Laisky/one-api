package vertexai

import (
	"net/http"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

type Adaptor struct {
}

// ConvertRequest converts an OpenAI-compatible request into the Vertex AI Gemini payload expected by the selected relay mode.
// Parameters: c is the request context, relayMode selects the endpoint family, and request is the validated OpenAI-compatible request.
// Returns: the converted Vertex AI Gemini payload or an error when conversion fails.
func (a *Adaptor) ConvertRequest(c *gin.Context, relayMode int, request *model.GeneralOpenAIRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	chat := &gemini.ChatRequest{}
	var converted any
	if relayMode == relaymode.Embeddings {
		embedding, err := gemini.ConvertEmbeddingRequest(*request)
		if err != nil {
			return nil, errors.Wrap(err, "convert vertex AI gemini embedding request")
		}
		for i := range embedding.Requests {
			embedding.Requests[i].Model = "" // the URL names it; Vertex refuses "models/..."
		}
		converted = embedding
	} else {
		var err error
		if chat, err = convertChatRequest(c, request); err != nil {
			return nil, err
		}
		converted = chat
	}

	lg := gmw.GetLogger(c)
	lastRole := ""
	if len(chat.Contents) > 0 {
		lastRole = chat.Contents[len(chat.Contents)-1].Role
	}
	lg.Debug("gemini vertex convert summary",
		zap.String("model", request.Model),
		zap.Int("content_count", len(chat.Contents)),
		zap.String("last_role", lastRole),
		zap.Bool("has_system_instruction", chat.SystemInstruction != nil),
	)
	var names, types []string
	for _, tool := range chat.Tools {
		functions, _ := tool.FunctionDeclarations.([]functionDeclaration)
		for _, function := range functions {
			schema, _ := function.ParametersJSONSchema.(map[string]any)
			kind, _ := schema["type"].(string)
			names, types = append(names, function.Name), append(types, kind)
		}
	}
	if len(names) > 0 {
		lg.Debug("gemini vertex tools normalized",
			zap.Int("function_count", len(names)),
			zap.Strings("function_names", names),
			zap.Strings("function_param_types", types),
		)
	}
	c.Set(ctxkey.RequestModel, request.Model)
	c.Set(ctxkey.ConvertedRequest, converted)
	return converted, nil
}

// convertChatRequest builds the native request of a Chat request. Parameters: c is the
// request context and request the caller's request. Returns: the native request, or an
// error for a request that Vertex cannot serve as asked.
func convertChatRequest(c *gin.Context, request *model.GeneralOpenAIRequest) (*gemini.ChatRequest, error) {
	if err := gemini.ValidateNativeToolSupport(c, request); err != nil {
		return nil, errors.Wrap(err, "validate native Vertex Gemini tools")
	}
	converted, err := gemini.ConvertNativeRequestChecked(c, *request)
	if err != nil {
		return nil, errors.Wrap(err, "convert native Vertex Gemini request")
	}
	configureJSONSchemas(converted, request)
	modelName := gemini.EffectiveModel(c, request.Model)
	if err := configureToolChoice(converted, gemini.WithoutGoogleToolChoice(request), modelName); err != nil {
		return nil, errors.Wrap(err, "configure Vertex function selection")
	}
	if err := gemini.ConfigureVertexToolHistory(converted, request, modelName); err != nil {
		return nil, errors.Wrap(err, "configure Vertex function history")
	}
	if err := gemini.ConfigureGoogleTools(converted, request, modelName, true); err != nil {
		return nil, errors.Wrap(err, "configure Google tools")
	}
	gemini.EnableVertexPartPositions(c)
	return converted, nil
}

// ConvertImageRequest refuses image requests; Imagen has an adaptor of its own.
func (a *Adaptor) ConvertImageRequest(c *gin.Context, request *model.ImageRequest) (any, error) {
	return nil, errors.New("not support image request")
}

// DoResponse renders the answer as the Developer API adaptor does. Parameters: c is the
// request context, resp the provider's response and meta the request metadata. Returns: the
// usage or a relay error.
func (a *Adaptor) DoResponse(c *gin.Context, resp *http.Response, meta *meta.Meta) (usage *model.Usage, err *model.ErrorWithStatusCode) {
	return gemini.Respond(c, resp, meta, "")
}

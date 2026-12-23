package controller

import (
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// chatRoundOnce prepares and sends one Chat round as the gateway loop does. It returns the
// values of sendChatRound, or the preparation error.
func chatRoundOnce(c *gin.Context, meta *metalib.Meta, provider adaptor.Adaptor, request *relaymodel.GeneralOpenAIRequest) (*openai.TextResponse, *relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	body, failure := prepareMCPChatRound(c, meta, provider, request)
	if failure != nil {
		return nil, nil, failure
	}
	return sendChatRound(c, meta, provider, body)
}

// quotePreparedRound quotes the round that sends body with quoteMCPRound and returns its
// allowance, the allowance of the whole request and the error.
func quotePreparedRound(c *gin.Context, meta *metalib.Meta, modelName string, promptTokens, maxOutput, count int, body []byte, accumulated *relaymodel.Usage) (int64, int64, error) {
	round := mcpRound{body: body, model: modelName, promptTokens: promptTokens, maxOutput: maxOutput, count: count}
	quote, total, _, err := quoteMCPRound(c, meta, modelName, round, accumulated)
	return quote, total, err
}

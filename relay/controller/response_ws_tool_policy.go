package controller

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/common/deepseekcompat"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/tooling"
)

// responseWebSocketToolAdmission returns the admission of a socket's client frames, which
// runs only on the client-reader goroutine. It refuses a frame whose hosted tools the
// channel does not permit or cannot price, and reserves a turn's allowance together with
// the tools of a DeepSeek turn in one debit. Parameters: c and meta are the handshake's,
// funded receives the quota reserved for frames and turns accounts for them.
func responseWebSocketToolAdmission(c *gin.Context, meta *metalib.Meta, funded *atomic.Int64, turns *responseWSTurns) openai.ResponseAPIWebSocketAdmission {
	hosted := responseWSToolPolicy(c, meta)
	// The upstream URL alone decides the tool contract, so an endpoint override is left out.
	policyMeta := metalib.Meta{ChannelType: meta.ChannelType, OriginModelName: meta.OriginModelName, ActualModelName: meta.ActualModelName,
		StartTime: meta.StartTime, Mode: meta.Mode, UserId: meta.UserId, TokenId: meta.TokenId}
	return func(ctx context.Context, frame []byte, upstreamURL string) error {
		// Nothing is reserved before every check has passed.
		current := policyMeta
		current.BaseURL = upstreamURL
		deepSeek := deepseekcompat.UsesDeepSeekToolReceiptContract(&current)
		turnAdded, err := turns.quote(ctx, frame, deepSeek)
		if err != nil {
			return responseWSTurnRefusal(err)
		}
		var toolAdded int64
		if deepSeek {
			if toolAdded, err = deepSeekWSToolQuota(ctx, &current, hosted, frame); err != nil {
				return err
			}
		} else if code, err := admitResponseWSTools(ctx, hosted, current.ActualModelName, frame); err != nil {
			return &openai.ResponseAPIWSAdmissionFundingError{Code: code, StatusCode: http.StatusBadRequest, Cause: err}
		}

		if turnAdded > math.MaxInt64-toolAdded {
			return errors.New("WebSocket combined reservation overflows")
		}
		added := turnAdded + toolAdded
		if added > math.MaxInt64-funded.Load() {
			return errors.New("cumulative WebSocket reservation overflows")
		}
		if added > 0 {
			if err := reserveResponseWSFrame(ctx, &current, added, turnAdded > 0); err != nil {
				return err
			}
			funded.Add(added)
		}
		turns.accept(turnAdded)
		return nil
	}
}

// reserveResponseWSFrame reserves the quota of one frame. Parameters: ctx carries the
// request, meta names the owner and the token, added is the quota and turn reports that
// some of it belongs to the turn itself rather than to its tools. Returns: the refusal.
func reserveResponseWSFrame(ctx context.Context, meta *metalib.Meta, added int64, turn bool) error {
	if meta.UserId <= 0 || meta.TokenId <= 0 {
		return errors.New("WebSocket reservation requires an authenticated owner and token")
	}
	refuse := func(code string, status int, cause error) error {
		return &openai.ResponseAPIWSAdmissionFundingError{Code: code, StatusCode: status, Cause: cause}
	}
	if turn {
		// This gives an exhausted owner the 403 of an HTTP request. The debit below stays
		// atomic against other sessions.
		available, err := model.GetUserQuota(meta.UserId)
		if err != nil {
			return refuse("get_user_quota_failed", http.StatusInternalServerError, err)
		}
		if available < added {
			return refuse("insufficient_user_quota", http.StatusForbidden, errors.New("user quota is not enough"))
		}
	}
	if err := model.PreConsumeTokenQuota(ctx, meta.TokenId, added); err != nil {
		if turn {
			return refuse("pre_consume_token_quota_failed", http.StatusForbidden, err)
		}
		return errors.Wrap(err, "atomically reserve conservative WebSocket tool quota")
	}
	syncUserQuotaCacheAfterPreConsume(ctx, meta.UserId, added, "response_websocket_frame_reservation")
	return nil
}

// deepSeekWSToolQuota prices the most that the server tools of one frame can cost on a
// DeepSeek upstream. Parameters: ctx carries the request, meta is the socket's attempt,
// hosted its tool policy and frame the client's frame. Returns: the quota, or a refusal.
func deepSeekWSToolQuota(ctx context.Context, meta *metalib.Meta, hosted tooling.HostedToolPolicy, frame []byte) (int64, error) {
	declared, create, err := readResponseWSTools(frame)
	if err != nil || !create {
		return 0, err
	}
	var tools []openai.ResponseAPITool
	if len(declared) > 0 {
		if err := json.Unmarshal(declared, &tools); err != nil {
			return 0, errors.Wrap(err, "decode response websocket tool declarations")
		}
	}
	requested := make(map[string]struct{})
	for _, tool := range tools {
		kind := strings.ToLower(strings.TrimSpace(tool.Type))
		if kind == "namespace" || kind == "tool_search" {
			if err := validateNativeResponseToolBilling([]openai.ResponseAPITool{tool}); err != nil {
				return 0, err
			}
			continue
		}
		if _, canonical := tooling.ClassifyClaudeTool(kind); canonical == tooling.BuiltinWebSearch || canonical == tooling.BuiltinWebFetch {
			requested[canonical] = struct{}{}
		}
	}
	quotes, err := tooling.BuiltinToolQuotes(ctx, meta.ActualModelName, meta, hosted.Channel, hosted.Provider, requested)
	if err != nil {
		return 0, err
	}
	total := int64(0)
	for _, price := range quotes {
		cost := tooling.SaturatingToolAllowance(price, tooling.ConservativeDeepSeekDefaultCalls)
		if cost > math.MaxInt64-total {
			return 0, errors.New("conservative WebSocket tool quote overflows")
		}
		total += cost
	}
	return total, nil
}

package gemini

import (
	"encoding/json"
	"strings"
	"time"

	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/relay/meta"
)

// Close reasons of sessions that cannot be resumed. The caller can start a new one.
const (
	// LiveCloseChannelUnavailable tells that the channel of the session cannot be used.
	LiveCloseChannelUnavailable = "gemini_live_resumption_channel_unavailable"
)

// liveResumption exchanges Google's resumption handles for sealed ones of the caller.
// Google closes a connection after about ten minutes and expects the client to continue
// the conversation on a new one with the last handle that it sent.
type liveResumption struct {
	owner       liveHandleOwner
	channel     int
	channelUUID string
	resource    string
	lg          glog.Logger
}

// newLiveResumption binds handles to one authorized session. Parameters: m identifies
// the caller and the channel, resource is the provider's name of the model and lg is the
// request logger. Returns: the exchange.
func newLiveResumption(m *meta.Meta, resource string, lg glog.Logger) *liveResumption {
	return &liveResumption{owner: liveHandleOwner{user: m.UserId, token: m.TokenId, model: m.OriginModelName},
		channel: m.ChannelId, channelUUID: m.ChannelUUID, resource: resource, lg: lg}
}

// liveOtherChannel reports a valid handle whose session lives at another channel of the
// gateway, where the caller must be connected instead.
type liveOtherChannel struct{ handle *liveHandle }

// Error describes the refusal. Parameters: none.
func (*liveOtherChannel) Error() string { return "the resumed Live session belongs to another channel" }

// open checks the handle of a setup. Parameters: raw is the normalized sessionResumption
// object. Returns: the session that it continues, nil for a new one; a refusal; or
// liveOtherChannel.
func (r *liveResumption) open(raw json.RawMessage) (*liveHandle, error) {
	const path = "setup.sessionResumption"
	var config struct {
		Handle      string `json:"handle"`
		Transparent bool   `json:"transparent"`
	}
	if raw == nil {
		return nil, nil
	}
	if json.Unmarshal(raw, &config) != nil {
		return nil, refuseLive(path, "must hold a handle string and a transparent flag")
	}
	if config.Handle == "" {
		return nil, nil
	}
	refused := refuseLive(path+".handle", "is not valid for this key and model, or has expired")
	if r == nil {
		return nil, refused
	}
	aead, err := liveHandleCipher()
	if err != nil {
		r.lg.Error("Gemini Live resumption handles cannot be opened", zap.Error(err))
		return nil, refused
	}
	handle, err := openLiveHandle(aead, r.owner, config.Handle, time.Now())
	if err != nil {
		return nil, refused
	}
	if handle.Channel != r.channel || handle.ChannelUUID != r.channelUUID {
		return nil, &liveOtherChannel{handle: handle}
	}
	if handle.Resource != r.resource {
		return nil, refused // The operator moved the channel to another project or model.
	}
	return handle, nil
}

// liveResumptionConfig builds the object that the provider gets. Parameters: raw is the
// caller's object and handle Google's handle, empty to leave it out. Returns: the object
// with all other settings.
func liveResumptionConfig(raw json.RawMessage, handle string) (json.RawMessage, error) {
	config, err := liveObject(raw)
	if err != nil {
		return nil, err
	}
	delete(config, "handle")
	if handle != "" {
		if config["handle"], err = json.Marshal(handle); err != nil {
			return nil, refuseLive("setup.sessionResumption.handle", "cannot be encoded")
		}
	}
	result, err := json.Marshal(config)
	if err != nil {
		return nil, refuseLive("setup.sessionResumption", "cannot be encoded")
	}
	return result, nil
}

// seal returns the caller's text for a handle of Google. Parameters: provider is the
// handle and context bounds the conversation. Returns: an empty text when it cannot be
// sealed: an unprotected handle must never leave the gateway.
func (r *liveResumption) seal(provider string, context int64) string {
	if r == nil || provider == "" {
		return ""
	}
	aead, err := liveHandleCipher()
	if err == nil {
		var text string
		if text, err = sealLiveHandle(aead, r.owner, liveHandle{Channel: r.channel, ChannelUUID: r.channelUUID, Resource: r.resource,
			Context: context, Issued: time.Now().Unix(), Provider: provider}); err == nil {
			return text
		}
	}
	r.lg.Error("Gemini Live resumption handle withheld because it cannot be sealed", zap.Error(err))
	return ""
}

// rewrite replaces the handle of a server frame. Parameters: data is a validated frame
// and context bounds the conversation so far. Returns: the frame for the caller. A
// handle that cannot be protected is removed and reported as not resumable.
func (r *liveResumption) rewrite(data []byte, context int64) []byte {
	var root map[string]json.RawMessage
	if json.Unmarshal(data, &root) != nil {
		return data
	}
	for name, raw := range root {
		if !liveSameField(name, "sessionResumptionUpdate") {
			continue
		}
		var update map[string]json.RawMessage
		if json.Unmarshal(raw, &update) != nil || update == nil {
			delete(root, name)
			continue
		}
		for field, value := range update {
			if !liveSameField(field, "newHandle") {
				continue
			}
			var provider string
			_ = json.Unmarshal(value, &provider) // Anything but a string is no handle and is removed.
			text := r.seal(provider, context)
			update[field], _ = json.Marshal(text)
			if text == "" && provider != "" {
				update["resumable"] = json.RawMessage("false")
			}
		}
		root[name], _ = json.Marshal(update)
	}
	result, err := json.Marshal(root)
	if err != nil {
		return []byte(`{}`)
	}
	return result
}

// liveSameField reports whether a key spells a protocol field in any way that a client
// library accepts. Parameters: key is the key and name the JSON name of the field.
func liveSameField(key, name string) bool {
	return strings.EqualFold(strings.ReplaceAll(key, "_", ""), name)
}

// liveHandoffKey stores the caller of an attempt that must continue on another channel,
// and liveClaimedKey the caller that the next attempt takes over.
const (
	liveHandoffKey = "gemini_live_handoff"
	liveClaimedKey = "gemini_live_claimed"
)

// LiveHandoff is a caller whose resumption handle belongs to another channel. The
// caller's socket is already upgraded and its setup has been read, but no provider has
// received anything. Its handle has been authenticated for the caller's account, key and
// model.
type LiveHandoff struct {
	// ChannelID and ChannelUUID identify the channel of the session and Model is the name
	// under which the caller requested it.
	ChannelID   int
	ChannelUUID string
	Model       string

	client *websocket.Conn
	setup  []byte
}

// HasLiveHandoff reports whether the last attempt ended because the session of the caller
// belongs to another channel, which is no failure of the attempt's own channel. Parameters:
// c is the request.
func HasLiveHandoff(c *gin.Context) bool {
	value, _ := c.Get(liveHandoffKey)
	handoff, _ := value.(*LiveHandoff)
	return handoff != nil
}

// TakeLiveHandoff returns the caller that the last attempt could not serve and forgets
// it. Parameters: c is the request. Returns: nil when there is none. The taker owns the
// socket and must call Continue or Close.
func TakeLiveHandoff(c *gin.Context) *LiveHandoff { return takeLiveHandoff(c, liveHandoffKey) }

// takeLiveHandoff returns and removes a stored handoff. Parameters: c is the request and
// key where it is stored.
func takeLiveHandoff(c *gin.Context, key string) *LiveHandoff {
	value, _ := c.Get(key)
	handoff, _ := value.(*LiveHandoff)
	if handoff != nil {
		c.Set(key, (*LiveHandoff)(nil))
	}
	return handoff
}

// Continue lets the next attempt of the request serve the caller. Parameters: c is the
// request, bound to the channel of the session. Returns: none.
func (h *LiveHandoff) Continue(c *gin.Context) { c.Set(liveClaimedKey, h) }

// Close ends the caller's connection. Parameters: reason is an internal non-secret close
// reason. Returns: none; closing twice does nothing.
func (h *LiveHandoff) Close(reason string) {
	liveClose(h.client, websocket.CloseTryAgainLater, reason)
	_ = h.client.Close()
}

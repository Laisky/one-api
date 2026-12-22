package gemini

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/logger"
)

const (
	// liveHandlePrefix marks the handles that this gateway issues, with their version.
	liveHandlePrefix = "oneapi-live-1."
	// liveHandleKeyInfo separates the key of resumption handles from every other key that
	// is derived from the same secret.
	liveHandleKeyInfo = "one-api/gemini-live/resumption-handle/key/v1"
	// liveHandleLifetime is the longest time for which Google keeps a session, 24 hours
	// on Vertex AI and 2 on the Developer API, which refuses older handles itself.
	// Sources, read 2026-12-22:
	// https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/live-api/start-manage-session and
	// https://ai.google.dev/gemini-api/docs/live-api/session-management
	liveHandleLifetime = 24 * time.Hour
	// liveMaxHandle bounds the text that is decoded.
	liveMaxHandle = 16 << 10
)

// errLiveHandle reports a handle that is not the caller's. It does not say why, so that
// nobody can probe the sessions of others.
var errLiveHandle = errors.New("invalid Live resumption handle")

// liveHandle is a session that Google keeps for its owner. Google's own handle is bound
// to the project of the channel's credentials only, which many callers share, so the
// caller gets this value sealed instead.
type liveHandle struct {
	Channel     int    `json:"c"`
	ChannelUUID string `json:"cu"`
	// Resource is the provider's name of the model, including the project.
	Resource string `json:"r"`
	// Context bounds the tokens of the conversation, which the next turn reads again.
	Context int64 `json:"x"`
	Issued  int64 `json:"i"`
	// Provider is Google's handle.
	Provider string `json:"h"`
}

// liveHandleOwner is who may use a handle: the caller's account and key and the model
// name that the caller requests. It is authenticated with the sealed value.
type liveHandleOwner struct {
	user, token int
	model       string
}

// associated returns the owner as associated data. Parameters: none. Returns: an
// unambiguous encoding, because the model is last.
func (o liveHandleOwner) associated() []byte {
	return []byte(liveHandlePrefix + strconv.Itoa(o.user) + "." + strconv.Itoa(o.token) + "." + o.model)
}

// newLiveHandleCipher derives the cipher that seals handles. Parameters: secret is the
// operator's SESSION_SECRET, which all instances share; an empty one gets a random key,
// whose handles work only on this instance until it restarts. Returns: the cipher.
func newLiveHandleCipher(secret string) (cipher.AEAD, error) {
	material := []byte(secret)
	if len(material) == 0 {
		material = make([]byte, 32)
		if _, err := rand.Read(material); err != nil {
			return nil, errors.Wrap(err, "generate a Live handle key")
		}
	}
	key, err := hkdf.Key(sha256.New, material, nil, liveHandleKeyInfo, 32)
	if err != nil {
		return nil, errors.Wrap(err, "derive the Live handle key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errors.Wrap(err, "build the Live handle cipher")
	}
	aead, err := cipher.NewGCM(block)
	return aead, errors.Wrap(err, "build the Live handle seal")
}

// liveHandleCipher returns the cipher of this process, derived once from the raw
// environment value: config.SessionSecret is random when the operator sets none.
var liveHandleCipher = sync.OnceValues(func() (cipher.AEAD, error) {
	secret := strings.TrimSpace(config.SessionSecretEnvValue)
	if secret == "" {
		logger.Logger.Warn("Gemini Live resumption handles work only on this instance until it restarts, because SESSION_SECRET is not set",
			zap.String("fix", "set SESSION_SECRET to a stable value that all instances share"))
	}
	return newLiveHandleCipher(secret)
})

// sealLiveHandle returns the text that the caller gets for a handle. Parameters: aead is
// the process cipher, owner who may use it and handle the session. Returns: the text.
func sealLiveHandle(aead cipher.AEAD, owner liveHandleOwner, handle liveHandle) (string, error) {
	plain, err := json.Marshal(handle)
	if err != nil {
		return "", errors.Wrap(err, "encode Live handle")
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", errors.Wrap(err, "generate Live handle nonce")
	}
	return liveHandlePrefix + base64.RawURLEncoding.EncodeToString(aead.Seal(nonce, nonce, plain, owner.associated())), nil
}

// openLiveHandle returns the session of a handle. The authentication compares in constant
// time and covers the owner, so a handle of another account, key or model is as invalid
// as a forged one. Parameters: aead is the process cipher, owner is the present caller,
// text is what the caller sent and now is the current time. Returns: the session, or
// errLiveHandle.
func openLiveHandle(aead cipher.AEAD, owner liveHandleOwner, text string, now time.Time) (*liveHandle, error) {
	encoded, issued := strings.CutPrefix(text, liveHandlePrefix)
	if !issued || len(text) > liveMaxHandle {
		return nil, errors.WithStack(errLiveHandle)
	}
	sealed, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(sealed) < aead.NonceSize() {
		return nil, errors.WithStack(errLiveHandle)
	}
	plain, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], owner.associated())
	if err != nil {
		return nil, errors.WithStack(errLiveHandle)
	}
	var handle liveHandle
	if json.Unmarshal(plain, &handle) != nil || handle.Provider == "" || handle.Context < 0 {
		return nil, errors.WithStack(errLiveHandle)
	}
	if now.Sub(time.Unix(handle.Issued, 0)) > liveHandleLifetime {
		return nil, errors.WithStack(errLiveHandle)
	}
	return &handle, nil
}

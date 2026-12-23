// Package stdwebhook verifies webhook deliveries signed with the Standard Webhooks
// scheme (https://github.com/standard-webhooks/standard-webhooks), which OpenAI uses.
package stdwebhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
)

const (
	// Tolerance is the largest accepted distance between a delivery's timestamp and
	// now, in both directions.
	Tolerance = 5 * time.Minute
	// MinKeyBytes and MaxSecretBytes bound a signing secret.
	MinKeyBytes    = 24
	MaxSecretBytes = 512
	// secretPrefix marks a base64-encoded secret.
	secretPrefix = "whsec_"
	// maxHeaderBytes bounds each delivery header and maxSignatures the signatures
	// compared for one delivery.
	maxHeaderBytes = 4 << 10
	maxSignatures  = 16
)

// ErrVerification is returned for every delivery that is not authentic. Callers must
// answer all of them alike.
var ErrVerification = errors.New("webhook verification failed")

// ParseSecret decodes a signing secret. Parameters: secret is the text the provider
// showed: "whsec_" followed by base64, or a raw key. Returns: the key, or an error that
// never quotes the secret.
func ParseSecret(secret string) ([]byte, error) {
	if len(secret) > MaxSecretBytes {
		return nil, errors.Errorf("the webhook signing secret exceeds %d bytes", MaxSecretBytes)
	}
	key := []byte(secret)
	if encoded, ok := strings.CutPrefix(secret, secretPrefix); ok {
		decoded, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(encoded, "="))
		if err != nil {
			return nil, errors.New("the webhook signing secret is not valid base64 after whsec_")
		}
		key = decoded
	}
	if len(key) < MinKeyBytes {
		return nil, errors.Errorf("the webhook signing secret must hold at least %d bytes", MinKeyBytes)
	}
	return key, nil
}

// Sign returns the webhook-signature entry of a delivery. Parameters: key is the
// decoded secret, id and timestamp the webhook-id and webhook-timestamp headers and body
// the raw payload. Returns: "v1,<base64>".
func Sign(key []byte, id, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + timestamp + "."))
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// Verify checks a delivery. Parameters: key is the decoded secret, header the request
// headers, body the payload exactly as received and now the current time. Returns: the
// webhook-id, which stays the same when a delivery is repeated, or ErrVerification.
func Verify(key []byte, header http.Header, body []byte, now time.Time) (string, error) {
	id, timestamp, signatures := header.Get("webhook-id"), header.Get("webhook-timestamp"), header.Get("webhook-signature")
	if len(key) < MinKeyBytes || id == "" || max(len(id), len(timestamp), len(signatures)) > maxHeaderBytes {
		return "", errors.WithStack(ErrVerification)
	}
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return "", errors.WithStack(ErrVerification)
	}
	if tolerance := int64(Tolerance / time.Second); seconds < now.Unix()-tolerance || seconds > now.Unix()+tolerance {
		return "", errors.WithStack(ErrVerification)
	}
	expected, matched := []byte(Sign(key, id, timestamp, body)), false
	for i, signature := range strings.Fields(signatures) {
		if i == maxSignatures {
			break
		}
		matched = hmac.Equal(expected, []byte(signature)) || matched
	}
	if !matched {
		return "", errors.WithStack(ErrVerification)
	}
	return id, nil
}

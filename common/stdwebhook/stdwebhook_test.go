package stdwebhook

import (
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The published Standard Webhooks test vector.
// https://github.com/standard-webhooks/standard-webhooks/tree/main/libraries
const (
	vectorSecret    = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"
	vectorID        = "msg_p5jXN8AQM9LWM0D4loKWxJek"
	vectorTimestamp = "1614265330"
	vectorBody      = `{"test": 2432232314}`
	vectorSignature = "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE="
)

// delivery returns the headers of a delivery.
func delivery(id, timestamp, signature string) http.Header {
	header := http.Header{}
	header.Set("webhook-id", id)
	header.Set("webhook-timestamp", timestamp)
	header.Set("webhook-signature", signature)
	return header
}

// TestVerifyPublishedVector checks interoperability with the published test vector.
func TestVerifyPublishedVector(t *testing.T) {
	key, err := ParseSecret(vectorSecret)
	require.NoError(t, err)
	require.Equal(t, vectorSignature, Sign(key, vectorID, vectorTimestamp, []byte(vectorBody)))
	id, err := Verify(key, delivery(vectorID, vectorTimestamp, vectorSignature), []byte(vectorBody), time.Unix(1614265330, 0))
	require.NoError(t, err)
	require.Equal(t, vectorID, id)
}

// TestVerifyRefusals checks that every altered part of a delivery is refused with the
// same error, and that any one of several signatures is enough.
func TestVerifyRefusals(t *testing.T) {
	key, err := ParseSecret(vectorSecret)
	require.NoError(t, err)
	now := time.Unix(1614265330, 0)
	stale := func(offset time.Duration) http.Header {
		timestamp := strconv.FormatInt(now.Add(offset).Unix(), 10)
		return delivery(vectorID, timestamp, Sign(key, vectorID, timestamp, []byte(vectorBody)))
	}
	for name, header := range map[string]http.Header{
		"no headers":        {},
		"no id":             delivery("", vectorTimestamp, Sign(key, "", vectorTimestamp, []byte(vectorBody))),
		"other id":          delivery("msg_other", vectorTimestamp, vectorSignature),
		"other timestamp":   delivery(vectorID, "1614265331", vectorSignature),
		"bad timestamp":     delivery(vectorID, "now", Sign(key, vectorID, "now", []byte(vectorBody))),
		"no signature":      delivery(vectorID, vectorTimestamp, ""),
		"unversioned":       delivery(vectorID, vectorTimestamp, strings.TrimPrefix(vectorSignature, "v1,")),
		"other version":     delivery(vectorID, vectorTimestamp, strings.Replace(vectorSignature, "v1,", "v1a,", 1)),
		"too old":           stale(-Tolerance - time.Second),
		"too far ahead":     stale(Tolerance + time.Second),
		"overflowing stamp": delivery(vectorID, "-9223372036854775808", Sign(key, vectorID, "-9223372036854775808", []byte(vectorBody))),
	} {
		_, err := Verify(key, header, []byte(vectorBody), now)
		require.ErrorIs(t, err, ErrVerification, name)
	}
	_, err = Verify(key, delivery(vectorID, vectorTimestamp, vectorSignature), []byte(vectorBody+" "), now)
	require.ErrorIs(t, err, ErrVerification, "tampered body")
	_, err = Verify(append([]byte("x"), key...), delivery(vectorID, vectorTimestamp, vectorSignature), []byte(vectorBody), now)
	require.ErrorIs(t, err, ErrVerification, "other key")
	_, err = Verify(nil, delivery(vectorID, vectorTimestamp, Sign(nil, vectorID, vectorTimestamp, []byte(vectorBody))), []byte(vectorBody), now)
	require.ErrorIs(t, err, ErrVerification, "an empty key never verifies")

	for _, offset := range []time.Duration{-Tolerance, Tolerance} {
		_, err = Verify(key, stale(offset), []byte(vectorBody), now)
		require.NoError(t, err, offset)
	}
	_, err = Verify(key, delivery(vectorID, vectorTimestamp, "v1,AAAA v1a,BBBB "+vectorSignature), []byte(vectorBody), now)
	require.NoError(t, err, "a rotated secret signs twice")
}

// TestParseSecret checks both secret forms and their bounds, and that no error quotes
// the secret.
func TestParseSecret(t *testing.T) {
	raw := strings.Repeat("k", MinKeyBytes)
	key, err := ParseSecret(raw)
	require.NoError(t, err)
	require.Equal(t, raw, string(key))
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding} {
		key, err = ParseSecret("whsec_" + encoding.EncodeToString([]byte(raw+"1")))
		require.NoError(t, err)
		require.Equal(t, raw+"1", string(key))
	}
	for _, bad := range []string{"", raw[1:], "whsec_" + base64.StdEncoding.EncodeToString([]byte(raw[1:])), "whsec_not*base64*not*base64*not*base64", strings.Repeat("k", MaxSecretBytes+1)} {
		_, err := ParseSecret(bad)
		require.Error(t, err)
		if bad != "" {
			require.NotContains(t, err.Error(), bad)
		}
	}
}

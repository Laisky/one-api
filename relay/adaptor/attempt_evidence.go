package adaptor

import (
	"net"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"
)

// requestNotSentKey marks an attempt whose request provably never reached the
// provider in full. Only the transport code writes it.
const requestNotSentKey = "adaptor.request_not_sent"

// RecordRequestDelivery stores whether the failed request of this attempt provably
// did not reach the provider. Parameters: c is the attempt's context and notSent the
// verdict, which replaces the one of an earlier request. It returns nothing.
func RecordRequestDelivery(c *gin.Context, notSent bool) {
	c.Set(requestNotSentKey, notSent)
}

// RequestNotSent reports whether the attempt's request provably never reached the
// provider in full, so no paid work can exist. Parameters: c is the attempt's
// context. It returns false when nothing is known.
func RequestNotSent(c *gin.Context) bool { return c != nil && c.GetBool(requestNotSentKey) }

// providerAnsweredKey marks an attempt that received an HTTP success status.
const providerAnsweredKey = "adaptor.provider_answered"

// ProviderAnswered reports whether the provider began a success answer to this attempt.
// Parameters: c is the attempt's context.
func ProviderAnswered(c *gin.Context) bool { return c != nil && c.GetBool(providerAnsweredKey) }

// ClearAttemptEvidence forgets everything recorded about the current attempt. Parameters:
// c is the request context. It returns nothing.
func ClearAttemptEvidence(c *gin.Context) {
	for _, key := range []string{requestNotSentKey, providerAnsweredKey, providerFailedKey} {
		c.Set(key, false)
	}
}

// providerFailedKey marks an attempt whose provider reported the failure itself through
// a client library that hides the HTTP answer.
const providerFailedKey = "adaptor.provider_reported_failure"

// RecordProviderFailure stores whether the provider itself reported that this attempt
// failed without billable work. Parameters: c is the attempt's context and reported
// the verdict. It returns nothing.
func RecordProviderFailure(c *gin.Context, reported bool) { c.Set(providerFailedKey, reported) }

// ProviderReportedFailure returns the verdict of RecordProviderFailure. Parameters: c
// is the attempt's context.
func ProviderReportedFailure(c *gin.Context) bool { return c != nil && c.GetBool(providerFailedKey) }

// ConnectionNeverEstablished reports whether err proves that no connection to the
// provider was opened, so the request was never sent. Parameters: err is a
// DoRequest error. It returns true for a failed dial, including name resolution.
func ConnectionNeverEstablished(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// notSent reports whether a failed Client.Do provably did not deliver the request:
// no connection was usable (dial or TLS handshake), or the body could not be written
// completely. A connection without either write callback proves nothing, because the
// callbacks can arrive after Client.Do has returned. Neither does a failed dial after a
// redirect, whose first request was answered, nor one that a custom transport reports.
// Parameters: err is the failure.
func (o *transportObservation) notSent(err error) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.native || o.writeCompleted > 0 || o.firstResponseByte > 0 {
		return false
	}
	return ConnectionNeverEstablished(err) || o.gotConn == 0 || o.writeFailed > 0
}

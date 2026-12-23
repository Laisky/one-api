package errkind

import (
	"net/http"
	"slices"
)

// refusedStatuses are the client errors with which a server refuses a request before it
// works on it. Missing on purpose, because paid work can precede them: 408 and 499 (the
// processing was cut off), 409 (the same work may already run), 424 (the model itself
// failed) and every status without a documented meaning.
var refusedStatuses = []int{
	http.StatusBadRequest, http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden,
	http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotAcceptable, http.StatusGone,
	http.StatusLengthRequired, http.StatusRequestEntityTooLarge, http.StatusRequestURITooLong,
	http.StatusUnsupportedMediaType, http.StatusMisdirectedRequest, http.StatusUnprocessableEntity,
	http.StatusUpgradeRequired, http.StatusTooManyRequests, http.StatusRequestHeaderFieldsTooLarge,
	http.StatusUnavailableForLegalReasons,
}

// StatusRefusesWork reports whether an HTTP status proves that the server did none of the
// requested work. Parameter status is the status of the answer.
func StatusRefusesWork(status int) bool {
	return slices.Contains(refusedStatuses, status)
}

package billing

import (
	"errors"
	"fmt"
	"time"
)

// ErrClosed is returned by Track after Shutdown, and reported through OnError for
// events still queued when a Shutdown deadline expires.
var ErrClosed = errors.New("billing: SDK is shut down")

// ErrQueueOverflow is reported through OnError for the oldest queued event when the
// in-memory queue is full and a newer event displaces it.
var ErrQueueOverflow = errors.New("billing: queue full; oldest event dropped")

// ValidationError is returned synchronously by Track when an event violates an API
// constraint. Nothing is enqueued.
type ValidationError struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("billing: invalid %s: %s", e.Field, e.Message)
}

// APIError is a non-2xx response from the Fluxrate API.
type APIError struct {
	StatusCode int
	// Code is the API's machine-readable error code, when it sent one.
	Code    string
	Message string
	// RetryAfter is the server's Retry-After hint on a 429, zero otherwise.
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("billing: API returned %d %s: %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("billing: API returned %d: %s", e.StatusCode, e.Message)
}

// CodeLockTimeout is the APIError.Code of a 409 sent when the request waited on a lock past
// its limit, for example while a maintenance job attaches a month of usage storage. Nothing
// was saved, and the same request goes through once the lock is released, so it is retried.
const CodeLockTimeout = "LOCK_TIMEOUT"

// Retryable reports whether the same request may succeed later (408, 409 LOCK_TIMEOUT, 429
// and 5xx).
func (e *APIError) Retryable() bool {
	return e.StatusCode == 408 ||
		(e.StatusCode == 409 && e.Code == CodeLockTimeout) ||
		e.StatusCode == 429 ||
		e.StatusCode >= 500
}

// Codes the API gives a refused event, in EventRejectedError.Code. Match on the code,
// never on the message. The API may add codes, so handle an unknown one as well.
const (
	// CodeEventTooOld means the event's Timestamp is older than the late window (12
	// hours). Nothing can deliver it now.
	CodeEventTooOld = "EVENT_TOO_OLD"
	// CodeEventTimestampInFuture means the Timestamp is more than 5 minutes ahead of the
	// API's clock. Usually the sending machine's clock is wrong.
	CodeEventTimestampInFuture = "EVENT_TIMESTAMP_IN_FUTURE"
	// CodeNotFound means there is no meter with that MeterName, or no customer with that
	// CustomerExternalID, or the customer was deleted.
	CodeNotFound = "NOT_FOUND"
	// CodeValidationError means any other invalid event, for example a property the meter
	// cannot read.
	CodeValidationError = "VALIDATION_ERROR"
)

// EventRejectedError is reported through OnError for one event that was refused while
// the rest of its batch was accepted (for example an unknown meter). It is never
// retried: sending the same event again gets the same answer.
//
//	var rejected *billing.EventRejectedError
//	if errors.As(err, &rejected) && rejected.Code == billing.CodeEventTooOld {
//		// usage older than the late window: it will not be billed
//	}
type EventRejectedError struct {
	// Index is the event's position in the batch that was sent, or -1 when the SDK
	// refused the event without sending it (see Config.LateWindow).
	Index int
	// Code says why, one of the Code constants (or a code added later). It is empty
	// when the API sent none.
	Code    string
	Message string
}

func (e *EventRejectedError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("billing: event rejected (%s): %s", e.Code, e.Message)
	}
	return fmt.Sprintf("billing: event rejected: %s", e.Message)
}

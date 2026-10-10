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

// Retryable reports whether the same request may succeed later (408, 429 and 5xx).
func (e *APIError) Retryable() bool {
	return e.StatusCode == 408 || e.StatusCode == 429 || e.StatusCode >= 500
}

// EventRejectedError is reported through OnError for one event the API refused inside
// an otherwise successful batch (for example an unknown meter). It is never retried.
type EventRejectedError struct {
	// Index is the event's position in the batch that was sent.
	Index   int
	Message string
}

func (e *EventRejectedError) Error() string {
	return fmt.Sprintf("billing: event rejected: %s", e.Message)
}

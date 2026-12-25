package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"runtime"
	"strconv"
	"time"
)

const (
	trackBulkPath    = "/api/v1/sdk/track/bulk"
	maxBackoff       = 30 * time.Second
	maxResponseBytes = 1 << 20
)

var userAgent = fmt.Sprintf("fluxrate-go/%s (%s; %s/%s)", Version, runtime.Version(), runtime.GOOS, runtime.GOARCH)

type bulkResult struct {
	Accepted int
	Rejected int
	Errors   []bulkEventError
}

type bulkEventError struct {
	Index int    `json:"index"`
	Code  string `json:"code"`
	Error string `json:"error"`
}

type transport struct {
	url              string
	apiKey           string
	client           *http.Client
	maxRetries       int
	maxRetryDuration time.Duration
	onRetry          func()
	// sleep waits d or until ctx is done; replaced in tests.
	sleep func(ctx context.Context, d time.Duration) error
}

// send delivers one batch, retrying 408, 409 LOCK_TIMEOUT, 429, 5xx and network failures
// with jittered exponential backoff (or the server's Retry-After) until it succeeds, a
// non-retryable error occurs, or the retry budget is spent. exhausted is true only in the
// last case.
func (t *transport) send(ctx context.Context, events []TrackEventParams) (res bulkResult, exhausted bool, err error) {
	body, err := json.Marshal(struct {
		Events []wireEvent `json:"events"`
	}{Events: wireEvents(events)})
	if err != nil {
		return res, false, fmt.Errorf("billing: encode batch: %w", err)
	}

	start := time.Now()
	for attempt := 0; ; attempt++ {
		res, retryAfter, err := t.attempt(ctx, body)
		if err == nil {
			return res, false, nil
		}
		if ctx.Err() != nil || !retryable(err) {
			return res, false, err
		}
		if attempt >= t.maxRetries {
			return res, true, err
		}
		delay := retryAfter
		if delay <= 0 {
			delay = backoff(attempt + 1)
		}
		if time.Since(start)+delay > t.maxRetryDuration {
			return res, true, err
		}
		if t.onRetry != nil {
			t.onRetry()
		}
		if serr := t.sleep(ctx, delay); serr != nil {
			return res, false, err
		}
	}
}

func (t *transport) attempt(ctx context.Context, body []byte) (bulkResult, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(body))
	if err != nil {
		return bulkResult{}, 0, fmt.Errorf("billing: build request: %w", err)
	}
	req.Header.Set("X-API-Key", t.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)

	resp, err := t.client.Do(req)
	if err != nil {
		return bulkResult{}, 0, &connectionError{err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return bulkResult{}, 0, &connectionError{err}
	}

	if resp.StatusCode == http.StatusOK {
		var envelope struct {
			Data struct {
				Accepted int              `json:"accepted"`
				Rejected int              `json:"rejected"`
				Errors   []bulkEventError `json:"errors"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &envelope); err != nil {
			return bulkResult{}, 0, fmt.Errorf("billing: decode response: %w", err)
		}
		d := envelope.Data
		return bulkResult{Accepted: d.Accepted, Rejected: d.Rejected, Errors: d.Errors}, 0, nil
	}

	apiErr := &APIError{StatusCode: resp.StatusCode}
	apiErr.Code, apiErr.Message = parseErrorBody(raw, resp.StatusCode)
	if resp.StatusCode == http.StatusTooManyRequests {
		apiErr.RetryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
	}
	return bulkResult{}, apiErr.RetryAfter, apiErr
}

// connectionError marks a transport-level failure (DNS, refused, reset, timeout).
type connectionError struct{ err error }

func (e *connectionError) Error() string { return "billing: request failed: " + e.err.Error() }
func (e *connectionError) Unwrap() error { return e.err }

func retryable(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Retryable()
	}
	var connErr *connectionError
	return errors.As(err, &connErr)
}

// backoff is 2^(n-1) seconds capped at 30s, plus up to 50% jitter so many clients
// recovering from the same outage do not retry in lockstep.
func backoff(n int) time.Duration {
	base := time.Second << min(n-1, 5)
	if base > maxBackoff {
		base = maxBackoff
	}
	return base + time.Duration(rand.Int64N(int64(base/2)+1))
}

func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	if at, err := http.ParseTime(v); err == nil {
		if d := time.Until(at); d > 0 {
			return d
		}
	}
	return 0
}

// parseErrorBody reads the API's {"error": {"code", "message"}} envelope, falling back
// to FastAPI's {"detail": ...} and {"message": ...}.
func parseErrorBody(raw []byte, status int) (code, message string) {
	var body struct {
		Error   json.RawMessage `json:"error"`
		Detail  json.RawMessage `json:"detail"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(raw, &body) == nil {
		var nested struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(body.Error, &nested) == nil && nested.Message != "" {
			return nested.Code, nested.Message
		}
		var text string
		if json.Unmarshal(body.Error, &text) == nil && text != "" {
			return "", text
		}
		if json.Unmarshal(body.Detail, &text) == nil && text != "" {
			return "", text
		}
		if body.Message != "" {
			return "", body.Message
		}
	}
	return "", http.StatusText(status)
}

func wireEvents(events []TrackEventParams) []wireEvent {
	out := make([]wireEvent, len(events))
	for i, e := range events {
		out[i] = e.wire()
	}
	return out
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

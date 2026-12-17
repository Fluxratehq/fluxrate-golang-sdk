package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeAPI is a recording stand-in for the ingest endpoint. Its handler decides each
// response; by default every event is accepted.
type fakeAPI struct {
	t       *testing.T
	server  *httptest.Server
	mu      sync.Mutex
	batches [][]wireEvent
	headers []http.Header
	paths   []string
	respond func(call int, events []wireEvent) (int, string, http.Header)
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{t: t}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeAPI) handle(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body struct {
		Events []wireEvent `json:"events"`
	}
	_ = json.Unmarshal(raw, &body)
	f.mu.Lock()
	call := len(f.batches)
	f.batches = append(f.batches, body.Events)
	f.headers = append(f.headers, r.Header.Clone())
	f.paths = append(f.paths, r.URL.Path)
	respond := f.respond
	f.mu.Unlock()

	status, payload, extra := http.StatusOK, accepted(len(body.Events)), http.Header(nil)
	if respond != nil {
		status, payload, extra = respond(call, body.Events)
	}
	for k, v := range extra {
		w.Header()[k] = v
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, payload)
}

func (f *fakeAPI) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.batches)
}

func (f *fakeAPI) allEvents() []wireEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []wireEvent
	for _, b := range f.batches {
		out = append(out, b...)
	}
	return out
}

func accepted(n int) string {
	return fmt.Sprintf(`{"data":{"accepted":%d,"rejected":0,"errors":[]}}`, n)
}

type failure struct {
	err       error
	events    []TrackEventParams
	exhausted bool
}

type recorder struct {
	mu       sync.Mutex
	failures []failure
}

func (r *recorder) onError(err error, events []TrackEventParams, exhausted bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failures = append(r.failures, failure{err, append([]TrackEventParams(nil), events...), exhausted})
}

func (r *recorder) all() []failure {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]failure(nil), r.failures...)
}

// noSleep records requested backoff delays instead of waiting them out.
type noSleep struct {
	mu     sync.Mutex
	delays []time.Duration
}

func (n *noSleep) sleep(ctx context.Context, d time.Duration) error {
	n.mu.Lock()
	n.delays = append(n.delays, d)
	n.mu.Unlock()
	return ctx.Err()
}

func newTestSDK(t *testing.T, api *fakeAPI, rec *recorder, mutate func(*Config)) (*SDK, *noSleep) {
	t.Helper()
	return newTestSDKAt(t, api, rec, mutate, time.Now)
}

// newTestSDKAt is newTestSDK with the SDK's clock replaced by now.
func newTestSDKAt(t *testing.T, api *fakeAPI, rec *recorder, mutate func(*Config), now func() time.Time) (*SDK, *noSleep) {
	t.Helper()
	cfg := Config{
		APIKey:            "sk_live_test_secret",
		BaseURL:           api.server.URL,
		AllowInsecureHTTP: true,
		FlushInterval:     time.Hour, // tests flush explicitly
	}
	if rec != nil {
		cfg.OnError = rec.onError
	}
	if mutate != nil {
		mutate(&cfg)
	}
	ns := &noSleep{}
	sdk, err := newSDK(cfg, ns.sleep, now)
	if err != nil {
		t.Fatalf("newSDK: %v", err)
	}
	t.Cleanup(func() { _ = sdk.Shutdown(context.Background()) })
	return sdk, ns
}

func event(i int) TrackEventParams {
	return TrackEventParams{
		MeterName:          "mtr_api_calls",
		CustomerExternalID: "cust_1",
		IdempotencyKey:     fmt.Sprintf("key-%d", i),
		Properties:         map[string]string{"quantity": fmt.Sprint(i)},
	}
}

func mustTrack(t *testing.T, sdk *SDK, e TrackEventParams) {
	t.Helper()
	if err := sdk.Track(context.Background(), e); err != nil {
		t.Fatalf("Track: %v", err)
	}
}

func mustFlush(t *testing.T, sdk *SDK) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sdk.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
}

func TestDeliversToBulkEndpointWithAuthAndUserAgent(t *testing.T) {
	api := newFakeAPI(t)
	sdk, _ := newTestSDK(t, api, nil, nil)

	mustTrack(t, sdk, event(1))
	mustFlush(t, sdk)

	if api.calls() != 1 {
		t.Fatalf("calls = %d, want 1", api.calls())
	}
	if got := api.paths[0]; got != "/api/v1/sdk/track/bulk" {
		t.Errorf("path = %q", got)
	}
	h := api.headers[0]
	if h.Get("X-API-Key") != "sk_live_test_secret" {
		t.Error("X-API-Key header missing or wrong")
	}
	if ua := h.Get("User-Agent"); !strings.HasPrefix(ua, "fluxrate-go/"+Version+" (go") {
		t.Errorf("User-Agent = %q", ua)
	}
	got := api.allEvents()[0]
	if got.MeterName != "mtr_api_calls" || got.CustomerExternalID != "cust_1" ||
		got.IdempotencyKey != "key-1" || got.Properties["quantity"] != "1" {
		t.Errorf("wire event = %+v", got)
	}
}

func TestTimestampIsSentAsUTCWithMicroseconds(t *testing.T) {
	api := newFakeAPI(t)
	sdk, _ := newTestSDK(t, api, nil, nil)
	ist := time.FixedZone("IST", 5*3600+1800)
	e := event(1)
	e.Timestamp = time.Date(2026, 3, 1, 5, 30, 0, 123456789, ist)

	mustTrack(t, sdk, e)
	mustFlush(t, sdk)

	if got := api.allEvents()[0].Timestamp; got != "2026-03-01T00:00:00.123456Z" {
		t.Errorf("timestamp = %q", got)
	}
}

func TestZeroTimestampIsStampedAtTrackTime(t *testing.T) {
	api := newFakeAPI(t)
	sdk, _ := newTestSDK(t, api, nil, nil)
	before := time.Now().UTC().Truncate(time.Microsecond)

	mustTrack(t, sdk, event(1))
	mustFlush(t, sdk)

	sent, err := time.Parse(time.RFC3339Nano, api.allEvents()[0].Timestamp)
	if err != nil {
		t.Fatal(err)
	}
	if sent.Before(before) || sent.After(time.Now()) || !strings.HasSuffix(api.allEvents()[0].Timestamp, "Z") {
		t.Errorf("timestamp %v not stamped at Track time in UTC", sent)
	}
}

func TestPropertiesAreCopiedAtTrack(t *testing.T) {
	api := newFakeAPI(t)
	sdk, _ := newTestSDK(t, api, nil, nil)
	props := map[string]string{"quantity": "1"}
	e := event(1)
	e.Properties = props

	mustTrack(t, sdk, e)
	props["quantity"] = "999"
	mustFlush(t, sdk)

	if got := api.allEvents()[0].Properties["quantity"]; got != "1" {
		t.Errorf("caller's later mutation leaked into the sent event: %q", got)
	}
}

func TestBatchesNeverExceedBatchSize(t *testing.T) {
	for _, tc := range []struct{ batchSize, events, wantCalls int }{
		{50, 1, 1}, {50, 50, 1}, {50, 51, 2}, {50, 120, 3}, {10, 25, 3},
	} {
		t.Run(fmt.Sprintf("size%d-events%d", tc.batchSize, tc.events), func(t *testing.T) {
			api := newFakeAPI(t)
			sdk, _ := newTestSDK(t, api, nil, func(c *Config) { c.BatchSize = tc.batchSize })
			for i := 1; i <= tc.events; i++ {
				mustTrack(t, sdk, event(i))
			}
			mustFlush(t, sdk)

			if api.calls() != tc.wantCalls {
				t.Errorf("calls = %d, want %d", api.calls(), tc.wantCalls)
			}
			for i, b := range api.batches {
				if len(b) > tc.batchSize {
					t.Errorf("batch %d has %d events", i, len(b))
				}
			}
			if n := len(api.allEvents()); n != tc.events {
				t.Errorf("sent %d events, want %d", n, tc.events)
			}
			if s := sdk.Stats(); s.Delivered != int64(tc.events) || s.Queued != 0 {
				t.Errorf("stats = %+v", s)
			}
		})
	}
}

func TestFullBatchIsSentWithoutWaitingForTheInterval(t *testing.T) {
	api := newFakeAPI(t)
	sdk, _ := newTestSDK(t, api, nil, func(c *Config) { c.BatchSize = 5 })
	for i := 1; i <= 5; i++ {
		mustTrack(t, sdk, event(i))
	}
	deadline := time.Now().Add(5 * time.Second)
	for api.calls() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if api.calls() != 1 {
		t.Fatalf("a full batch was not sent promptly (calls=%d)", api.calls())
	}
}

func TestIntervalSendsAPartialBatch(t *testing.T) {
	api := newFakeAPI(t)
	sdk, _ := newTestSDK(t, api, nil, func(c *Config) { c.FlushInterval = 20 * time.Millisecond })
	mustTrack(t, sdk, event(1))
	deadline := time.Now().Add(5 * time.Second)
	for api.calls() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if api.calls() != 1 {
		t.Fatal("partial batch not sent on the interval")
	}
}

func TestTransientFailuresAreRetriedThenSucceed(t *testing.T) {
	for _, status := range []int{500, 502, 503, 504, 408} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			api := newFakeAPI(t)
			api.respond = func(call int, ev []wireEvent) (int, string, http.Header) {
				if call == 0 {
					return status, `{"error":{"code":"X","message":"down"}}`, nil
				}
				return 200, accepted(len(ev)), nil
			}
			rec := &recorder{}
			sdk, ns := newTestSDK(t, api, rec, nil)
			mustTrack(t, sdk, event(1))
			mustFlush(t, sdk)

			if api.calls() != 2 || len(rec.all()) != 0 {
				t.Fatalf("calls=%d failures=%v", api.calls(), rec.all())
			}
			if len(ns.delays) != 1 || ns.delays[0] < time.Second || ns.delays[0] > 1500*time.Millisecond {
				t.Errorf("first backoff = %v, want 1s plus up to 50%% jitter", ns.delays)
			}
			if sdk.Stats().Retries != 1 {
				t.Errorf("Retries = %d", sdk.Stats().Retries)
			}
		})
	}
}

// The API answers 409 LOCK_TIMEOUT when the request waited on a lock past its limit, for
// example while a maintenance job attaches a month of usage storage. Nothing was saved, and
// the same events go through a moment later.
func TestLockTimeoutIsRetriedWithTheSameEvents(t *testing.T) {
	api := newFakeAPI(t)
	var sent [][]wireEvent
	api.respond = func(call int, ev []wireEvent) (int, string, http.Header) {
		sent = append(sent, ev)
		if call == 0 {
			return 409, `{"error":{"code":"LOCK_TIMEOUT","message":"Try again.","details":null}}`, nil
		}
		return 200, accepted(len(ev)), nil
	}
	rec := &recorder{}
	sdk, ns := newTestSDK(t, api, rec, nil)
	mustTrack(t, sdk, event(1))
	mustFlush(t, sdk)

	if api.calls() != 2 || len(rec.all()) != 0 || len(ns.delays) != 1 {
		t.Fatalf("calls=%d failures=%v delays=%v", api.calls(), rec.all(), ns.delays)
	}
	if !reflect.DeepEqual(sent[0], sent[1]) {
		t.Errorf("the retry sent %+v, want the same events %+v", sent[1], sent[0])
	}
}

func TestPersistentLockTimeoutIsReportedAsExhausted(t *testing.T) {
	api := newFakeAPI(t)
	api.respond = func(int, []wireEvent) (int, string, http.Header) {
		return 409, `{"error":{"code":"LOCK_TIMEOUT","message":"Try again."}}`, nil
	}
	rec := &recorder{}
	sdk, _ := newTestSDK(t, api, rec, func(c *Config) { c.MaxRetries = 2 })
	mustTrack(t, sdk, event(1))
	mustFlush(t, sdk)

	f := rec.all()
	var apiErr *APIError
	if api.calls() != 3 || len(f) != 1 || !f[0].exhausted || !errors.As(f[0].err, &apiErr) {
		t.Fatalf("calls=%d failures=%+v", api.calls(), f)
	}
	if apiErr.StatusCode != 409 || apiErr.Code != CodeLockTimeout || !apiErr.Retryable() {
		t.Errorf("APIError = %+v, want a retryable 409 LOCK_TIMEOUT", apiErr)
	}
}

func TestRateLimitHonorsRetryAfter(t *testing.T) {
	api := newFakeAPI(t)
	api.respond = func(call int, ev []wireEvent) (int, string, http.Header) {
		if call == 0 {
			return 429, `{"error":{"message":"slow down"}}`, http.Header{"Retry-After": {"7"}}
		}
		return 200, accepted(len(ev)), nil
	}
	sdk, ns := newTestSDK(t, api, &recorder{}, nil)
	mustTrack(t, sdk, event(1))
	mustFlush(t, sdk)

	if len(ns.delays) != 1 || ns.delays[0] != 7*time.Second {
		t.Errorf("delays = %v, want [7s]", ns.delays)
	}
}

func TestClientErrorsAreReportedAndNeverRetried(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 409, 422} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			api := newFakeAPI(t)
			api.respond = func(int, []wireEvent) (int, string, http.Header) {
				return status, `{"error":{"code":"BAD","message":"nope"}}`, nil
			}
			rec := &recorder{}
			sdk, _ := newTestSDK(t, api, rec, nil)
			mustTrack(t, sdk, event(1))
			mustFlush(t, sdk)

			if api.calls() != 1 {
				t.Errorf("calls = %d, want exactly 1 (no retry)", api.calls())
			}
			f := rec.all()
			var apiErr *APIError
			if len(f) != 1 || !errors.As(f[0].err, &apiErr) || f[0].exhausted || len(f[0].events) != 1 {
				t.Fatalf("failures = %+v", f)
			}
			if apiErr.StatusCode != status || apiErr.Code != "BAD" || apiErr.Message != "nope" {
				t.Errorf("APIError = %+v (the server's message must reach the caller)", apiErr)
			}
		})
	}
}

func TestExhaustedRetriesAreReportedAsExhausted(t *testing.T) {
	api := newFakeAPI(t)
	api.respond = func(int, []wireEvent) (int, string, http.Header) {
		return 503, `{"error":{"message":"down"}}`, nil
	}
	rec := &recorder{}
	sdk, _ := newTestSDK(t, api, rec, func(c *Config) { c.MaxRetries = 2 })
	mustTrack(t, sdk, event(1))
	mustFlush(t, sdk)

	if api.calls() != 3 {
		t.Errorf("calls = %d, want 1 + 2 retries", api.calls())
	}
	f := rec.all()
	if len(f) != 1 || !f[0].exhausted || f[0].events[0].IdempotencyKey != "key-1" {
		t.Fatalf("failures = %+v", f)
	}
	if s := sdk.Stats(); s.Failed != 1 || s.Delivered != 0 {
		t.Errorf("stats = %+v", s)
	}
}

func TestNegativeMaxRetriesDisablesRetry(t *testing.T) {
	api := newFakeAPI(t)
	api.respond = func(int, []wireEvent) (int, string, http.Header) { return 503, `{}`, nil }
	rec := &recorder{}
	sdk, _ := newTestSDK(t, api, rec, func(c *Config) { c.MaxRetries = -1 })
	mustTrack(t, sdk, event(1))
	mustFlush(t, sdk)
	if api.calls() != 1 || len(rec.all()) != 1 || !rec.all()[0].exhausted {
		t.Fatalf("calls=%d failures=%+v", api.calls(), rec.all())
	}
}

func TestConnectionFailureIsRetriedAndReported(t *testing.T) {
	api := newFakeAPI(t)
	api.server.Close() // nothing listening any more
	rec := &recorder{}
	sdk, ns := newTestSDK(t, api, rec, func(c *Config) { c.MaxRetries = 1 })
	mustTrack(t, sdk, event(1))
	mustFlush(t, sdk)
	if len(ns.delays) != 1 || len(rec.all()) != 1 || !rec.all()[0].exhausted {
		t.Fatalf("delays=%v failures=%+v", ns.delays, rec.all())
	}
}

func TestPerEventRejectionReportsOnlyThatEvent(t *testing.T) {
	api := newFakeAPI(t)
	api.respond = func(_ int, ev []wireEvent) (int, string, http.Header) {
		return 200, fmt.Sprintf(`{"data":{"accepted":%d,"rejected":1,"errors":[{"index":1,"error":"meter not found"}]}}`, len(ev)-1), nil
	}
	rec := &recorder{}
	sdk, _ := newTestSDK(t, api, rec, nil)
	for i := 1; i <= 3; i++ {
		mustTrack(t, sdk, event(i))
	}
	mustFlush(t, sdk)

	f := rec.all()
	var rej *EventRejectedError
	if len(f) != 1 || !errors.As(f[0].err, &rej) || rej.Message != "meter not found" ||
		len(f[0].events) != 1 || f[0].events[0].IdempotencyKey != "key-2" || f[0].exhausted {
		t.Fatalf("failures = %+v", f)
	}
	if api.calls() != 1 {
		t.Errorf("a rejected event must never be retried (calls=%d)", api.calls())
	}
	if s := sdk.Stats(); s.Delivered != 2 || s.Rejected != 1 {
		t.Errorf("stats = %+v", s)
	}
}

func TestQueueOverflowDropsOldestAndReportsIt(t *testing.T) {
	api := newFakeAPI(t)
	rec := &recorder{}
	sdk, _ := newTestSDK(t, api, rec, func(c *Config) { c.MaxQueueSize = 3; c.BatchSize = 50 })
	for i := 1; i <= 5; i++ {
		mustTrack(t, sdk, event(i))
	}
	f := rec.all()
	if len(f) != 2 || !errors.Is(f[0].err, ErrQueueOverflow) ||
		f[0].events[0].IdempotencyKey != "key-1" || f[1].events[0].IdempotencyKey != "key-2" {
		t.Fatalf("failures = %+v", f)
	}
	mustFlush(t, sdk)
	var keys []string
	for _, e := range api.allEvents() {
		keys = append(keys, e.IdempotencyKey)
	}
	if strings.Join(keys, ",") != "key-3,key-4,key-5" {
		t.Errorf("sent %v, want the newest 3", keys)
	}
	if sdk.Stats().Dropped != 2 {
		t.Errorf("Dropped = %d", sdk.Stats().Dropped)
	}
}

func TestShutdownFlushesIsIdempotentAndRejectsLaterTracks(t *testing.T) {
	api := newFakeAPI(t)
	sdk, _ := newTestSDK(t, api, nil, nil)
	mustTrack(t, sdk, event(1))

	if err := sdk.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := sdk.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if len(api.allEvents()) != 1 {
		t.Error("Shutdown did not deliver the queued event")
	}
	if err := sdk.Track(context.Background(), event(2)); !errors.Is(err, ErrClosed) {
		t.Errorf("Track after Shutdown = %v, want ErrClosed", err)
	}
	if err := sdk.Flush(context.Background()); !errors.Is(err, ErrClosed) {
		t.Errorf("Flush after Shutdown = %v, want ErrClosed", err)
	}
}

func TestShutdownDeadlineAbandonsRetriesAndReportsTheRest(t *testing.T) {
	api := newFakeAPI(t)
	api.respond = func(int, []wireEvent) (int, string, http.Header) { return 503, `{}`, nil }
	rec := &recorder{}
	cfg := Config{
		APIKey: "sk_live_x", BaseURL: api.server.URL, AllowInsecureHTTP: true,
		FlushInterval: time.Hour, BatchSize: 1, OnError: rec.onError,
	}
	sdk, err := NewSDK(cfg) // real backoff: Shutdown's deadline must cut it short
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		mustTrack(t, sdk, event(i))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = sdk.Shutdown(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown = %v, want DeadlineExceeded", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("Shutdown took %v; the deadline was not honored", time.Since(start))
	}
	reported := 0
	for _, f := range rec.all() {
		if !errors.Is(f.err, ErrClosed) {
			t.Errorf("unexpected failure %v", f.err)
		}
		reported += len(f.events)
	}
	if reported != 3 {
		t.Errorf("%d events reported, want all 3 (nothing silently lost)", reported)
	}
}

func TestFlushHonorsContext(t *testing.T) {
	api := newFakeAPI(t)
	release := make(chan struct{})
	api.respond = func(_ int, ev []wireEvent) (int, string, http.Header) {
		<-release
		return 200, accepted(len(ev)), nil
	}
	sdk, _ := newTestSDK(t, api, nil, nil)
	mustTrack(t, sdk, event(1))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := sdk.Flush(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Flush = %v, want DeadlineExceeded", err)
	}
	close(release)
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	var leaked atomic.Bool
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "" {
			leaked.Store(true)
		}
		w.WriteHeader(200)
	}))
	defer elsewhere.Close()
	api := newFakeAPI(t)
	api.respond = func(int, []wireEvent) (int, string, http.Header) {
		return 307, `{}`, http.Header{"Location": {elsewhere.URL + "/steal"}}
	}
	rec := &recorder{}
	sdk, _ := newTestSDK(t, api, rec, nil)
	mustTrack(t, sdk, event(1))
	mustFlush(t, sdk)

	if leaked.Load() {
		t.Fatal("the API key was forwarded to the redirect target")
	}
	if len(rec.all()) != 1 {
		t.Errorf("a redirect must be reported as a failure: %+v", rec.all())
	}
}

func TestOnErrorPanicDoesNotKillDelivery(t *testing.T) {
	api := newFakeAPI(t)
	api.respond = func(call int, ev []wireEvent) (int, string, http.Header) {
		if call == 0 {
			return 400, `{}`, nil
		}
		return 200, accepted(len(ev)), nil
	}
	sdk, _ := newTestSDK(t, api, nil, func(c *Config) {
		c.OnError = func(error, []TrackEventParams, bool) { panic("customer bug") }
	})
	mustTrack(t, sdk, event(1))
	mustFlush(t, sdk)
	mustTrack(t, sdk, event(2))
	mustFlush(t, sdk)
	if api.calls() != 2 {
		t.Fatalf("delivery stopped after OnError panicked (calls=%d)", api.calls())
	}
}

func TestConcurrentTrackDeliversEveryEventExactlyOnce(t *testing.T) {
	api := newFakeAPI(t)
	sdk, _ := newTestSDK(t, api, nil, func(c *Config) { c.FlushInterval = 5 * time.Millisecond })
	const goroutines, perG = 16, 250
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perG {
				mustTrack(t, sdk, event(g*perG+i))
			}
		}()
	}
	wg.Wait()
	mustFlush(t, sdk)

	seen := map[string]int{}
	for _, e := range api.allEvents() {
		seen[e.IdempotencyKey]++
	}
	if len(seen) != goroutines*perG {
		t.Fatalf("delivered %d distinct events, want %d", len(seen), goroutines*perG)
	}
	for k, n := range seen {
		if n != 1 {
			t.Fatalf("event %s sent %d times", k, n)
		}
	}
}

func TestShutdownLeavesNoGoroutinesBehind(t *testing.T) {
	api := newFakeAPI(t)
	settle := func() int {
		for range 50 {
			runtime.GC()
			time.Sleep(10 * time.Millisecond)
		}
		return runtime.NumGoroutine()
	}
	baseline := settle()
	for range 20 {
		sdk, err := NewSDK(Config{APIKey: "sk_live_x", BaseURL: api.server.URL, AllowInsecureHTTP: true})
		if err != nil {
			t.Fatal(err)
		}
		mustTrack(t, sdk, event(1))
		if err := sdk.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	// No server-side connection reset here: that would mask a client that never closes
	// its own idle keep-alive connections (two goroutines each).
	if after := settle(); after > baseline+2 {
		t.Errorf("goroutines: %d before, %d after 20 SDK lifecycles", baseline, after)
	}
}

func TestValidation(t *testing.T) {
	api := newFakeAPI(t)
	sdk, _ := newTestSDK(t, api, nil, nil)
	long := strings.Repeat("é", 1025) // multi-byte: limits count characters, as the API does
	tooMany := map[string]string{}
	for i := range 11 {
		tooMany[fmt.Sprint(i)] = "x"
	}
	for name, tc := range map[string]struct {
		mutate func(*TrackEventParams)
		field  string
	}{
		"no meter":        {func(e *TrackEventParams) { e.MeterName = "" }, "MeterName"},
		"long meter":      {func(e *TrackEventParams) { e.MeterName = long[:0] + strings.Repeat("m", 513) }, "MeterName"},
		"no customer":     {func(e *TrackEventParams) { e.CustomerExternalID = "" }, "CustomerExternalID"},
		"no key":          {func(e *TrackEventParams) { e.IdempotencyKey = "" }, "IdempotencyKey"},
		"long key":        {func(e *TrackEventParams) { e.IdempotencyKey = strings.Repeat("k", 256) }, "IdempotencyKey"},
		"long source":     {func(e *TrackEventParams) { e.Source = strings.Repeat("s", 513) }, "Source"},
		"11 properties":   {func(e *TrackEventParams) { e.Properties = tooMany }, "Properties"},
		"long prop value": {func(e *TrackEventParams) { e.Properties = map[string]string{"q": long} }, "Properties[q]"},
	} {
		t.Run(name, func(t *testing.T) {
			e := event(1)
			tc.mutate(&e)
			var verr *ValidationError
			if err := sdk.Track(context.Background(), e); !errors.As(err, &verr) || verr.Field != tc.field {
				t.Errorf("Track = %v, want ValidationError on %s", err, tc.field)
			}
		})
	}
	if sdk.Stats().Enqueued != 0 {
		t.Error("an invalid event was enqueued")
	}
	ok := event(1)
	ok.Properties = map[string]string{"q": strings.Repeat("é", 1024)}
	if err := sdk.Track(context.Background(), ok); err != nil {
		t.Errorf("1024 multi-byte characters must be accepted: %v", err)
	}
}

func TestConfigValidation(t *testing.T) {
	t.Setenv("FLUXRATE_API_KEY", "")
	t.Setenv("FLUXRATE_API_BASE_URL", "")
	for name, cfg := range map[string]Config{
		"no key":               {BaseURL: "https://api.example"},
		"no base url":          {APIKey: "k"},
		"plain http":           {APIKey: "k", BaseURL: "http://api.example"},
		"bad scheme":           {APIKey: "k", BaseURL: "ftp://api.example"},
		"relative":             {APIKey: "k", BaseURL: "api.example"},
		"credentials":          {APIKey: "k", BaseURL: "https://u:p@api.example"},
		"query":                {APIKey: "k", BaseURL: "https://api.example?x=1"},
		"batch too big":        {APIKey: "k", BaseURL: "https://api.example", BatchSize: 51},
		"batch negative":       {APIKey: "k", BaseURL: "https://api.example", BatchSize: -1},
		"late window negative": {APIKey: "k", BaseURL: "https://api.example", LateWindow: -time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			if sdk, err := NewSDK(cfg); err == nil {
				_ = sdk.Shutdown(context.Background())
				t.Error("NewSDK accepted an invalid config")
			}
		})
	}
}

func TestConfigFromEnvironment(t *testing.T) {
	api := newFakeAPI(t)
	t.Setenv("FLUXRATE_API_KEY", "sk_live_env")
	t.Setenv("FLUXRATE_API_BASE_URL", api.server.URL+"/")
	sdk, err := NewSDK(Config{AllowInsecureHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	mustTrack(t, sdk, event(1))
	if err := sdk.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if api.headers[0].Get("X-API-Key") != "sk_live_env" || api.paths[0] != "/api/v1/sdk/track/bulk" {
		t.Errorf("env config not applied: key=%q path=%q", api.headers[0].Get("X-API-Key"), api.paths[0])
	}
}

func TestErrorsNeverContainTheAPIKey(t *testing.T) {
	api := newFakeAPI(t)
	api.respond = func(int, []wireEvent) (int, string, http.Header) {
		return 403, `{"error":{"code":"FORBIDDEN","message":"key lacks usage.write"}}`, nil
	}
	rec := &recorder{}
	sdk, _ := newTestSDK(t, api, rec, nil)
	mustTrack(t, sdk, event(1))
	mustFlush(t, sdk)
	for _, f := range rec.all() {
		if strings.Contains(f.err.Error(), "sk_live_test_secret") || strings.Contains(fmt.Sprintf("%+v", f.err), "sk_live_test_secret") {
			t.Fatal("an error message contains the API key")
		}
	}
}

func BenchmarkTrack(b *testing.B) {
	api := newFakeAPI(&testing.T{})
	defer api.server.Close()
	sdk, err := NewSDK(Config{APIKey: "sk_live_x", BaseURL: api.server.URL, AllowInsecureHTTP: true, MaxQueueSize: 1 << 20})
	if err != nil {
		b.Fatal(err)
	}
	defer sdk.Shutdown(context.Background())
	e := event(1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = sdk.Track(context.Background(), e)
	}
}

func TestRejectedEventCarriesTheAPIsCode(t *testing.T) {
	api := newFakeAPI(t)
	api.respond = func(int, []wireEvent) (int, string, http.Header) {
		return 200, `{"data":{"accepted":0,"rejected":1,"errors":[{"index":0,"code":"EVENT_TOO_OLD",` +
			`"error":"timestamp is 13 hour(s) in the past","details":{"max_past_seconds":43200,` +
			`"oldest_accepted_timestamp":"2026-12-16T00:00:00Z"},"record":{}}]}}`, nil
	}
	rec := &recorder{}
	sdk, _ := newTestSDK(t, api, rec, nil)
	mustTrack(t, sdk, event(1))
	mustFlush(t, sdk)

	f := rec.all()
	var rej *EventRejectedError
	if len(f) != 1 || !errors.As(f[0].err, &rej) {
		t.Fatalf("failures = %+v", f)
	}
	if rej.Code != "EVENT_TOO_OLD" || rej.Index != 0 {
		t.Errorf("EventRejectedError = %+v, want Code EVENT_TOO_OLD at index 0", rej)
	}
}

func TestRejectedEventsAreNeverRetriedWhateverTheirCode(t *testing.T) {
	codes := []string{CodeEventTooOld, CodeEventTimestampInFuture, CodeNotFound, CodeValidationError,
		"A_CODE_ADDED_LATER", ""}
	for _, code := range codes {
		t.Run("code="+code, func(t *testing.T) {
			api := newFakeAPI(t)
			api.respond = func(int, []wireEvent) (int, string, http.Header) {
				codeField := ""
				if code != "" { // an older API sends no code at all
					codeField = fmt.Sprintf(`"code":%q,`, code)
				}
				return 200, `{"data":{"accepted":1,"rejected":1,"errors":[{"index":1,` + codeField +
					`"error":"refused"}]}}`, nil
			}
			rec := &recorder{}
			sdk, _ := newTestSDK(t, api, rec, nil)
			mustTrack(t, sdk, event(1))
			mustTrack(t, sdk, event(2))
			mustFlush(t, sdk)
			mustFlush(t, sdk) // a second flush must not resend it either

			if api.calls() != 1 {
				t.Errorf("calls = %d, want 1: a refused event is never sent again", api.calls())
			}
			f := rec.all()
			var rej *EventRejectedError
			if len(f) != 1 || !errors.As(f[0].err, &rej) || f[0].exhausted ||
				len(f[0].events) != 1 || f[0].events[0].IdempotencyKey != "key-2" {
				t.Fatalf("failures = %+v", f)
			}
			if rej.Code != code || rej.Index != 1 || rej.Message != "refused" {
				t.Errorf("EventRejectedError = %+v, want Code %q", rej, code)
			}
			if s := sdk.Stats(); s.Delivered != 1 || s.Rejected != 1 || s.Queued != 0 {
				t.Errorf("stats = %+v", s)
			}
		})
	}
}

func TestEventRejectedErrorMessageNamesTheCode(t *testing.T) {
	withCode := (&EventRejectedError{Code: CodeNotFound, Message: "meter not found"}).Error()
	if withCode != "billing: event rejected (NOT_FOUND): meter not found" {
		t.Errorf("Error() = %q", withCode)
	}
	if got := (&EventRejectedError{Message: "meter not found"}).Error(); got != "billing: event rejected: meter not found" {
		t.Errorf("Error() without a code = %q", got)
	}
}

// clock is a settable time source for the late-window tests.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func newClock() *clock {
	return &clock{now: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)}
}

// assertOnlyTooOldLocally checks that nothing was sent and the one event was reported as
// EVENT_TOO_OLD by the SDK itself.
func assertOnlyTooOldLocally(t *testing.T, api *fakeAPI, rec *recorder) {
	t.Helper()
	var rej *EventRejectedError
	if api.calls() != 0 || len(rec.all()) != 1 || !errors.As(rec.all()[0].err, &rej) ||
		rej.Code != CodeEventTooOld || rej.Index != -1 {
		t.Fatalf("calls=%d failures=%+v", api.calls(), rec.all())
	}
}

const lateWindow = 12 * time.Hour // the API's window (backend ticket 18)

func eventAt(i int, ts time.Time) TrackEventParams {
	e := event(i)
	e.Timestamp = ts
	return e
}

func sentKeys(api *fakeAPI) string {
	var keys []string
	for _, e := range api.allEvents() {
		keys = append(keys, e.IdempotencyKey)
	}
	return strings.Join(keys, ",")
}

func TestEventThatAgesPastTheLateWindowWhileQueuedIsReportedAndNotSent(t *testing.T) {
	api := newFakeAPI(t)
	rec := &recorder{}
	clk := newClock()
	start := clk.Now()
	sdk, _ := newTestSDKAt(t, api, rec, nil, clk.Now)
	mustTrack(t, sdk, eventAt(1, start))                  // 12h0m1s old when sent: refused locally
	mustTrack(t, sdk, eventAt(2, start.Add(time.Second))) // exactly 12h old when sent: the API accepts it
	mustTrack(t, sdk, eventAt(3, start.Add(time.Hour)))   // 11h old when sent

	clk.advance(lateWindow + time.Second) // an outage held the queue this long
	mustFlush(t, sdk)

	if got := sentKeys(api); got != "key-2,key-3" {
		t.Errorf("sent %q, want key-2,key-3: an event past the window is never sent", got)
	}
	f := rec.all()
	var rej *EventRejectedError
	if len(f) != 1 || !errors.As(f[0].err, &rej) || f[0].exhausted ||
		len(f[0].events) != 1 || f[0].events[0].IdempotencyKey != "key-1" {
		t.Fatalf("failures = %+v", f)
	}
	if rej.Code != CodeEventTooOld || rej.Index != -1 {
		t.Errorf("EventRejectedError = %+v, want Code EVENT_TOO_OLD, Index -1", rej)
	}
	if s := sdk.Stats(); s.Rejected != 1 || s.Delivered != 2 || s.Failed != 0 {
		t.Errorf("stats = %+v", s)
	}
}

func TestEventAlreadyTooOldWhenTrackedIsLeftToTheAPI(t *testing.T) {
	// Track does not judge the window: the API does, by its own clock, and says so with
	// a code. Only the SDK's own holding makes it refuse an event itself.
	api := newFakeAPI(t)
	rec := &recorder{}
	clk := newClock()
	sdk, _ := newTestSDKAt(t, api, rec, nil, clk.Now)
	mustTrack(t, sdk, eventAt(1, clk.Now().Add(-13*time.Hour)))
	mustFlush(t, sdk)

	if got := sentKeys(api); got != "key-1" {
		t.Errorf("sent %q, want key-1", got)
	}
	if len(rec.all()) != 0 {
		t.Errorf("failures = %+v; the API decides", rec.all())
	}
}

func TestLateWindowIsConfigurable(t *testing.T) {
	api := newFakeAPI(t)
	rec := &recorder{}
	clk := newClock()
	sdk, _ := newTestSDKAt(t, api, rec, func(c *Config) { c.LateWindow = time.Hour }, clk.Now)
	mustTrack(t, sdk, eventAt(1, clk.Now()))
	clk.advance(time.Hour + time.Second)
	mustFlush(t, sdk)

	assertOnlyTooOldLocally(t, api, rec)
}

func TestEventPastTheLateWindowAtShutdownIsReportedAsTooOld(t *testing.T) {
	api := newFakeAPI(t)
	rec := &recorder{}
	clk := newClock()
	sdk, _ := newTestSDKAt(t, api, rec, nil, clk.Now)
	mustTrack(t, sdk, eventAt(1, clk.Now()))
	clk.advance(lateWindow + time.Second)
	if err := sdk.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	assertOnlyTooOldLocally(t, api, rec)
}

func TestRejectionsAreLoggedByCodeWithoutEventContents(t *testing.T) {
	api := newFakeAPI(t)
	api.respond = func(int, []wireEvent) (int, string, http.Header) {
		return 200, `{"data":{"accepted":0,"rejected":2,"errors":[` +
			`{"index":0,"code":"NOT_FOUND","error":"customer cust_1 not found"},` +
			`{"index":1,"code":"NOT_FOUND","error":"customer cust_1 not found"}]}}`, nil
	}
	var logs strings.Builder
	var logMu sync.Mutex
	sdk, _ := newTestSDK(t, api, nil, func(c *Config) {
		c.Logger = slog.New(slog.NewTextHandler(lockedWriter{&logMu, &logs}, nil))
	})
	mustTrack(t, sdk, event(1))
	mustTrack(t, sdk, event(2))
	mustFlush(t, sdk)

	logMu.Lock()
	out := logs.String()
	logMu.Unlock()
	if !strings.Contains(out, "events=2") || !strings.Contains(out, `codes="NOT_FOUND=2"`) {
		t.Errorf("log = %q, want the count and the code", out)
	}
	if strings.Contains(out, "cust_1") || strings.Contains(out, "key-1") {
		t.Errorf("log = %q leaks event contents", out)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// Package billing is the official Go SDK for Fluxrate usage-based billing.
//
// Track validates an event and queues it; it never blocks on the network. A single
// background goroutine delivers queued events to the bulk ingest endpoint in batches of
// up to 50, retrying transient failures. Anything that cannot be delivered is reported
// to Config.OnError — usage is never dropped silently.
//
//	sdk, err := billing.NewSDK(billing.Config{
//		APIKey:  os.Getenv("FLUXRATE_API_KEY"),
//		BaseURL: "https://api.fluxrate.co",
//	})
//	if err != nil { ... }
//	defer sdk.Shutdown(context.Background())
//
//	err = sdk.Track(ctx, billing.TrackEventParams{
//		MeterName:          "mtr_api_calls",
//		CustomerExternalID: "cust_42",
//		IdempotencyKey:     requestID,
//		Properties:         map[string]string{"quantity": "1"},
//	})
//
// Create one SDK per process and share it; it is safe for concurrent use.
package billing

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Version is the SDK release, sent in the User-Agent header.
const Version = "0.2.0"

const (
	defaultFlushInterval    = 5 * time.Second
	defaultMaxQueueSize     = 10_000
	defaultMaxRetries       = 5
	defaultMaxRetryDuration = 60 * time.Second
	defaultRequestTimeout   = 10 * time.Second
)

// OnErrorFunc receives every event the SDK could not deliver: err says why, and
// retriesExhausted is true when a transient failure outlasted the retry budget (the
// events may succeed if you send them again later). It runs on the SDK's goroutine, or
// on the caller's for ErrQueueOverflow; keep it fast and never call Flush or Shutdown
// from it.
type OnErrorFunc func(err error, events []TrackEventParams, retriesExhausted bool)

// Config configures an SDK. Zero values select the documented defaults.
type Config struct {
	// APIKey authenticates with the API (needs the usage.write scope). Falls back to
	// the FLUXRATE_API_KEY environment variable.
	APIKey string
	// BaseURL is the API origin, e.g. "https://api.fluxrate.co". Falls back to
	// FLUXRATE_API_BASE_URL. There is deliberately no built-in default.
	BaseURL string
	// AllowInsecureHTTP permits an http:// BaseURL. Local development only.
	AllowInsecureHTTP bool

	// BatchSize is the most events per request, 1-50. Default 50.
	BatchSize int
	// FlushInterval is the longest an event waits before being sent. Default 5s.
	FlushInterval time.Duration
	// MaxQueueSize bounds memory: beyond it the oldest queued event is dropped and
	// reported with ErrQueueOverflow. Default 10000.
	MaxQueueSize int

	// MaxRetries is the retry limit for one batch. Default 5; negative disables retries.
	MaxRetries int
	// MaxRetryDuration caps the total time spent retrying one batch. Default 60s.
	MaxRetryDuration time.Duration
	// RequestTimeout bounds each HTTP attempt. Default 10s. Ignored with HTTPClient.
	RequestTimeout time.Duration
	// HTTPClient replaces the default client. The default never follows redirects, so
	// the API key is never forwarded to another host; a custom client should do the same.
	HTTPClient *http.Client

	// OnError is told about every event that was not delivered. Optional but strongly
	// recommended: without it, failures are only logged.
	OnError OnErrorFunc
	// Logger receives diagnostic logs. Default: discarded. Never logs the API key or
	// event contents.
	Logger *slog.Logger
}

// Stats is a snapshot of delivery counters since NewSDK.
type Stats struct {
	Enqueued  int64 // accepted by Track
	Delivered int64 // accepted by the API
	Rejected  int64 // refused by the API per event (EventRejectedError)
	Failed    int64 // whole-batch failures reported to OnError
	Dropped   int64 // displaced by ErrQueueOverflow
	Retries   int64 // HTTP retry attempts
	Queued    int   // waiting to be sent right now
}

// SDK delivers usage events. Create it with NewSDK.
type SDK struct {
	cfg          Config
	transport    *transport
	ownTransport *http.Transport // nil when the caller supplied HTTPClient
	logger       *slog.Logger

	mu     sync.Mutex
	queue  []TrackEventParams
	closed bool

	wake     chan struct{}
	flushReq chan chan struct{}
	stop     chan struct{}
	done     chan struct{}

	sendCtx    context.Context
	cancelSend context.CancelFunc
	stopOnce   sync.Once

	enqueued, delivered, rejected, failed, dropped, retries atomic.Int64
}

// NewSDK validates cfg and starts the delivery goroutine. Call Shutdown before exit.
func NewSDK(cfg Config) (*SDK, error) {
	return newSDK(cfg, sleepCtx)
}

func newSDK(cfg Config, sleep func(context.Context, time.Duration) error) (*SDK, error) {
	if cfg.APIKey == "" {
		cfg.APIKey = os.Getenv("FLUXRATE_API_KEY")
	}
	if cfg.APIKey == "" {
		return nil, errors.New("billing: APIKey is required (or set FLUXRATE_API_KEY)")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = os.Getenv("FLUXRATE_API_BASE_URL")
	}
	endpoint, err := endpointURL(cfg.BaseURL, cfg.AllowInsecureHTTP)
	if err != nil {
		return nil, err
	}

	switch {
	case cfg.BatchSize == 0:
		cfg.BatchSize = MaxBatchSize
	case cfg.BatchSize < 1 || cfg.BatchSize > MaxBatchSize:
		return nil, fmt.Errorf("billing: BatchSize must be between 1 and %d", MaxBatchSize)
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = defaultFlushInterval
	}
	if cfg.MaxQueueSize <= 0 {
		cfg.MaxQueueSize = defaultMaxQueueSize
	}
	switch {
	case cfg.MaxRetries == 0:
		cfg.MaxRetries = defaultMaxRetries
	case cfg.MaxRetries < 0:
		cfg.MaxRetries = 0
	}
	if cfg.MaxRetryDuration <= 0 {
		cfg.MaxRetryDuration = defaultMaxRetryDuration
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = defaultRequestTimeout
	}
	client := cfg.HTTPClient
	var ownTransport *http.Transport
	if client == nil {
		// A private transport, so Shutdown can close its idle connections without
		// touching the host application's http.DefaultTransport.
		ownTransport = http.DefaultTransport.(*http.Transport).Clone()
		client = &http.Client{
			Transport: ownTransport,
			Timeout:   cfg.RequestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	s := &SDK{
		cfg:          cfg,
		logger:       logger,
		ownTransport: ownTransport,
		wake:         make(chan struct{}, 1),
		flushReq:     make(chan chan struct{}),
		stop:         make(chan struct{}),
		done:         make(chan struct{}),
	}
	s.sendCtx, s.cancelSend = context.WithCancel(context.Background())
	s.transport = &transport{
		url:              endpoint,
		apiKey:           cfg.APIKey,
		client:           client,
		maxRetries:       cfg.MaxRetries,
		maxRetryDuration: cfg.MaxRetryDuration,
		onRetry:          func() { s.retries.Add(1) },
		sleep:            sleep,
	}
	if strings.HasPrefix(endpoint, "http://") {
		logger.Warn("billing: plain-HTTP BaseURL; use only against a local test server")
	}
	go s.run()
	return s, nil
}

func endpointURL(base string, allowHTTP bool) (string, error) {
	if base == "" {
		return "", errors.New("billing: BaseURL is required (or set FLUXRATE_API_BASE_URL)")
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("billing: BaseURL %q is not an absolute URL", base)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !allowHTTP {
			return "", errors.New("billing: BaseURL must use https (set AllowInsecureHTTP only for local development)")
		}
	default:
		return "", fmt.Errorf("billing: BaseURL scheme must be https, got %q", u.Scheme)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("billing: BaseURL must not contain credentials, a query or a fragment")
	}
	return strings.TrimRight(u.String(), "/") + trackBulkPath, nil
}

// Track validates event and queues it for delivery. It returns a *ValidationError for
// an invalid event and ErrClosed after Shutdown; otherwise nil, without waiting for the
// network. ctx is accepted for symmetry and future use; Track never blocks on it.
func (s *SDK) Track(_ context.Context, event TrackEventParams) error {
	prepared, err := prepare(event, time.Now())
	if err != nil {
		return err
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	var displaced *TrackEventParams
	if len(s.queue) >= s.cfg.MaxQueueSize {
		oldest := s.queue[0]
		displaced = &oldest
		s.queue[0] = TrackEventParams{}
		s.queue = s.queue[1:]
	}
	s.queue = append(s.queue, prepared)
	full := len(s.queue) >= s.cfg.BatchSize
	s.mu.Unlock()

	s.enqueued.Add(1)
	if displaced != nil {
		s.dropped.Add(1)
		s.logger.Warn("billing: queue full; dropped oldest event")
		s.report(ErrQueueOverflow, []TrackEventParams{*displaced}, false)
	}
	if full {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

// Flush blocks until every event tracked before the call has been delivered or
// reported to OnError, or ctx is done.
func (s *SDK) Flush(ctx context.Context) error {
	reply := make(chan struct{})
	select {
	case s.flushReq <- reply:
	case <-s.done:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-reply:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Shutdown stops accepting events, delivers what is queued, and stops the goroutine.
// If ctx ends first, in-flight retries are abandoned and the remaining events are
// reported to OnError with ErrClosed. Safe to call more than once.
func (s *SDK) Shutdown(ctx context.Context) error {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		close(s.stop)
	})
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		s.cancelSend()
		<-s.done
		return ctx.Err()
	}
}

// Stats returns delivery counters, for metrics and health checks.
func (s *SDK) Stats() Stats {
	s.mu.Lock()
	queued := len(s.queue)
	s.mu.Unlock()
	return Stats{
		Enqueued:  s.enqueued.Load(),
		Delivered: s.delivered.Load(),
		Rejected:  s.rejected.Load(),
		Failed:    s.failed.Load(),
		Dropped:   s.dropped.Load(),
		Retries:   s.retries.Load(),
		Queued:    queued,
	}
}

func (s *SDK) run() {
	defer close(s.done)
	defer s.cancelSend()
	defer func() {
		if s.ownTransport != nil {
			s.ownTransport.CloseIdleConnections()
		}
	}()
	ticker := time.NewTicker(s.cfg.FlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.wake:
			s.sendBatches(true)
		case <-ticker.C:
			s.sendBatches(false)
		case reply := <-s.flushReq:
			s.sendBatches(false)
			close(reply)
		case <-s.stop:
			s.sendBatches(false)
			return
		}
	}
}

// sendBatches sends queued events in batches: only full batches if fullOnly, else
// everything queued.
func (s *SDK) sendBatches(fullOnly bool) {
	for {
		s.mu.Lock()
		n := min(len(s.queue), s.cfg.BatchSize)
		if n == 0 || (fullOnly && n < s.cfg.BatchSize) {
			s.mu.Unlock()
			return
		}
		batch := make([]TrackEventParams, n)
		copy(batch, s.queue)
		clear(s.queue[:n])
		s.queue = s.queue[n:]
		s.mu.Unlock()
		s.deliver(batch)
	}
}

func (s *SDK) deliver(batch []TrackEventParams) {
	if s.sendCtx.Err() != nil {
		s.failed.Add(int64(len(batch)))
		s.report(ErrClosed, batch, false)
		return
	}
	res, exhausted, err := s.transport.send(s.sendCtx, batch)
	if err != nil {
		if s.sendCtx.Err() != nil {
			err = fmt.Errorf("%w: %w", ErrClosed, err)
		}
		s.failed.Add(int64(len(batch)))
		s.logger.Warn("billing: batch not delivered", "events", len(batch), "retries_exhausted", exhausted, "error", err)
		s.report(err, batch, exhausted)
		return
	}
	s.delivered.Add(int64(res.Accepted))
	for _, e := range res.Errors {
		s.rejected.Add(1)
		var events []TrackEventParams
		if e.Index >= 0 && e.Index < len(batch) {
			events = batch[e.Index : e.Index+1]
		}
		s.report(&EventRejectedError{Index: e.Index, Message: e.Error}, events, false)
	}
}

func (s *SDK) report(err error, events []TrackEventParams, exhausted bool) {
	if s.cfg.OnError == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("billing: OnError panicked; ignoring", "panic", fmt.Sprint(r))
		}
	}()
	s.cfg.OnError(err, events, exhausted)
}

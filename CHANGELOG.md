# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.2.0] - Unreleased

A rewrite against the current ingest API. v0.1.x could not deliver events (every event
was rejected with 422) and are retracted.

### Changed (breaking)
- Events use `MeterName` and `Properties map[string]string` (was `MeterToken`,
  `Quantity`, `Metadata`). `IdempotencyKey` is now required.
- `Track` returns only `error`; delivery outcomes go to `Config.OnError`.
  `TrackImmediate` is removed: use `Track` + `Flush`.
- `Config.APIUrl` is replaced by `BaseURL` (the API origin, `https://` required; also
  read from `FLUXRATE_API_BASE_URL`). There is no built-in default URL.
- `EnableBatching`, `EnableRetry`, `AllowedCustomers` and `Debug` are removed: batching
  and retries are always on, and `Logger` replaces `Debug`.
- Requires Go 1.22.

### Fixed
- Events are sent to `/api/v1/sdk/track/bulk` in batches of up to 50, instead of one
  concurrent request per event.
- The queue is bounded (`MaxQueueSize`, drop-oldest, reported) instead of growing
  without limit during an outage.
- Only network errors, 408, 429 and 5xx are retried, with jitter and `Retry-After`;
  4xx errors are reported immediately instead of retried ten times. The one 4xx that is
  retried is a 409 with code `LOCK_TIMEOUT` (`CodeLockTimeout`): the API sends it when
  the request waited on a lock past its limit, nothing was saved, and the same events go
  through a moment later.
- Failures are reported through `OnError` instead of being swallowed.
- `Shutdown` is idempotent (a second call panicked), honors its context, and `Track`
  after `Shutdown` returns `ErrClosed`.
- Timestamps are sent in UTC with microseconds; a non-UTC `time.Time` was rejected.
- The API's error message reaches the caller (it showed "Unknown error").
- Redirects are not followed, so the API key cannot leak to another host.
- Debug logging no longer prints event bodies.

### Added
- `Flush(ctx)`, `Stats()`, `User-Agent: fluxrate-go/<version>`, `FLUXRATE_API_KEY`.
- `EventRejectedError.Code`: why the API refused an event, as a stable code. The codes are
  exported as `CodeEventTooOld`, `CodeEventTimestampInFuture`, `CodeNotFound` and
  `CodeValidationError`. `Code` is empty when the API sends none, so older APIs still work.
- `Config.LateWindow` (default 12h, must match the API's window): an event that waited in
  the queue until its `Timestamp` was older than this is reported to `OnError` as
  `CodeEventTooOld`, with `Index` -1, and is not sent, since the API would refuse it.
- Refused events are logged (when a `Logger` is set) as one warning per response, with the
  count and the codes, never the events' contents.
- README: the codes and what to do about each, late events, and how to retry an event
  yourself (original `Timestamp`, same key, 48-hour keys, 12-hour window, deleted
  customers).

## [0.1.1] - 2024-12-30 (Experimental Release)

### Fixed
- **Critical batching bug**: `Track()` was sending events immediately even when `EnableBatching: true`
  - Events are now properly queued and sent in batches
  - Reduces API calls by up to 100x (e.g., 1 call per 100 events instead of 100 calls)
  - Dramatically improves throughput for high-volume scenarios
  - **Breaking change**: `Track()` now returns `nil` when batching is enabled (events are queued)
  - Use `TrackImmediate()` if you need synchronous response for individual events

### Changed
- Updated default `BatchSize` from 10 to 100 for better performance
- Updated default `MaxRetries` from 3 to 10 for better reliability

### Added
- `AllowedCustomers` configuration option for filtering events by customer ID
- Comprehensive test suite (`tests/functional_test.go`)
- Real-world benchmark suite (`tests/benchmark_test.go`)
- Test documentation (`tests/README.md`)
- Examples documentation (`examples/README.md`)

## [0.1.0] - 2024-12-16 (Experimental Release)

### Added
- Initial release
- `Track()` - Track usage events with automatic batching
- `TrackImmediate()` - Track events immediately without batching
- `Flush()` - Manually flush pending events
- `Shutdown()` - Graceful shutdown with event flushing
- Automatic retry with exponential backoff
- Idempotency support to prevent duplicate events
- Metadata support for custom event data
- Context support for cancellation and timeouts
- Debug mode for troubleshooting
- Zero external dependencies (only standard library)

### Configuration Options
- `EnableBatching` - Toggle automatic batching
- `BatchSize` - Events per batch (default: 10)
- `BatchInterval` - Flush interval (default: 5s)
- `EnableRetry` - Toggle automatic retry
- `MaxRetries` - Max retry attempts (default: 3)
- `Debug` - Enable debug logging
- `HTTPClient` - Custom HTTP client

### Examples
- Basic usage example
- HTTP middleware example
- Gin framework integration
- gRPC interceptor example

### Known Issues
- Batching does not work as expected - events are sent immediately even when batching is enabled (fixed in v0.1.1)

# Fluxrate Go SDK

Track usage for [Fluxrate](https://fluxrate.co) usage-based billing from Go services.

- `Track` validates and queues; it never blocks on the network.
- One background goroutine sends batches of up to 50 events to the bulk ingest API.
- Transient failures (network, 408, 429, 5xx) are retried with jittered exponential
  backoff, honoring `Retry-After`. Client errors are never retried.
- Memory is bounded (`MaxQueueSize`), and nothing is dropped silently: every event that
  is not delivered is passed to your `OnError` callback.
- Idempotent by design: every event carries your idempotency key, so a retry, by the SDK
  or by your own code, is never billed twice.
- Standard library only: no third-party dependencies.

## Requirements

| | Version |
|---|---|
| **Minimum Go** | **1.22** (the `go` line in `go.mod`). Go 1.21 switches to a 1.22+ toolchain automatically; Go 1.20 and older cannot build it |
| Recommended | A [supported Go release](https://go.dev/doc/devel/release#policy) (currently 1.26 or 1.27), patched to its latest point release |
| Tested in CI | 1.22 on Linux; the current stable release on Linux, macOS and Windows |

The minimum is what compiles. The recommendation is about security: the SDK makes its HTTP
calls with the standard library's `net/http`, so its fixes ship in Go point releases, and only
supported Go versions receive them. `govulncheck ./...` in your own project reports any that
apply to your toolchain.

## Install

```bash
go get github.com/Fluxratehq/fluxrate-golang-sdk@latest
```

## Quick start

```go
import "github.com/Fluxratehq/fluxrate-golang-sdk/billing"

sdk, err := billing.NewSDK(billing.Config{
    APIKey:  os.Getenv("FLUXRATE_API_KEY"),   // scope: usage.write
    BaseURL: "https://api.fluxrate.co",
    OnError: func(err error, events []billing.TrackEventParams, retriesExhausted bool) {
        log.Printf("fluxrate: %d event(s) not delivered: %v", len(events), err)
    },
})
if err != nil {
    log.Fatal(err)
}
defer sdk.Shutdown(context.Background()) // delivers anything still queued

err = sdk.Track(ctx, billing.TrackEventParams{
    MeterName:          "mtr_api_calls",   // the meter's SDK identifier
    CustomerExternalID: "cust_42",         // your ID for the customer
    IdempotencyKey:     requestID,         // derive from your own event/request ID
    Properties:         map[string]string{"quantity": "1"},
})
```

`Track` returns an error only for an invalid event (`*billing.ValidationError`) or after
`Shutdown` (`billing.ErrClosed`). Delivery outcomes arrive through `OnError`.

Create **one** SDK per process and share it; it is safe for concurrent use.

## Events

| Field | Required | Notes |
|---|---|---|
| `MeterName` | yes | The meter's SDK identifier from the dashboard (max 512 characters). |
| `CustomerExternalID` | yes | Your customer ID, as registered in Fluxrate. |
| `IdempotencyKey` | yes | Max 255 characters. Never generated for you: use your own event or request ID, so retrying your code reuses it. Fluxrate remembers a key for 48 hours after first use: an event sent again with the same key within that time is counted once. After that, the same key counts as a new event. |
| `Properties` | for value meters | `map[string]string`, max 10 fields, values max 1024 characters. The meter's value property (e.g. `"quantity": "3.5"`) and any filter properties. |
| `Timestamp` | no | When the usage happened. Zero means "now". Any zone; sent as UTC. **When you retry an event, send its original `Timestamp` and the same `IdempotencyKey`.** Left zero, each retry is stamped with the time of that call. Within 48 hours the key still stops it being counted twice, but a retry with its original time is refused once that time is more than 12 hours old, so it can never be billed twice. |
| `Source` | no | Free-form label (max 512 characters). |

## Configuration

| Field | Default | |
|---|---|---|
| `APIKey` | `$FLUXRATE_API_KEY` | Required. |
| `BaseURL` | `$FLUXRATE_API_BASE_URL` | Required, `https://` only. There is deliberately no built-in default. |
| `AllowInsecureHTTP` | `false` | Allow `http://` for a local test server. |
| `BatchSize` | 50 | Events per request, 1-50. |
| `FlushInterval` | 5s | Longest an event waits before sending. |
| `MaxQueueSize` | 10000 | Beyond this the oldest event is dropped and reported (`ErrQueueOverflow`). |
| `MaxRetries` | 5 | Per batch; negative disables retries. |
| `MaxRetryDuration` | 60s | Total retry time per batch. |
| `RequestTimeout` | 10s | Per HTTP attempt. |
| `HTTPClient` | private client | The default never follows redirects, so the API key cannot be forwarded elsewhere. A custom client should do the same. |
| `OnError` | none | Strongly recommended. |
| `Logger` | discard | A `*slog.Logger`. Never logs the API key or event contents. |

## Errors reported to `OnError`

| Error | Meaning | `retriesExhausted` |
|---|---|---|
| `*billing.APIError` (4xx) | The request is wrong (bad key, missing scope). Not retried. | `false` |
| `*billing.APIError` (408/429/5xx) or a network error | Still failing after the retry budget. Safe to resend later with the same keys. | `true` |
| `*billing.EventRejectedError` | The API refused this one event (e.g. unknown meter or customer); the rest of the batch was accepted. | `false` |
| `billing.ErrQueueOverflow` | The queue was full; this oldest event was displaced. | `false` |
| `billing.ErrClosed` | `Shutdown`'s deadline passed before this event was sent. | `false` |

## Lifecycle

- `Flush(ctx)` blocks until everything tracked so far is delivered or reported, or `ctx`
  ends. Use it at the end of a batch job or serverless invocation.
- `Shutdown(ctx)` stops intake, delivers what is queued, and releases the goroutine and
  connections. Safe to call more than once. If `ctx` ends first, remaining events are
  reported with `ErrClosed`.
- `Stats()` returns delivery counters for your metrics.

## Example

[`examples/`](examples/) is a complete HTTP service with graceful shutdown.

## Versioning

Semantic versioning. Releases before 1.0 may change the API in a minor version; see
[CHANGELOG.md](CHANGELOG.md). v0.1.x are retracted: they predate the current API.

## License

See [LICENSE](LICENSE).

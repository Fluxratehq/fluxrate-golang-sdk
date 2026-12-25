# Fluxrate Go SDK

Track usage for [Fluxrate](https://fluxrate.co) usage-based billing from Go services.

- `Track` validates and queues; it never blocks on the network.
- One background goroutine sends batches of up to 50 events to the bulk ingest API.
- Transient failures (network, 408, 409 `LOCK_TIMEOUT`, 429, 5xx) are retried with
  jittered exponential backoff, honoring `Retry-After`. Client errors are never retried.
- Memory is bounded (`MaxQueueSize`), and nothing is dropped silently: every event that
  is not delivered is passed to your `OnError` callback, with a code saying why when the
  API refused it.
- Idempotent by design: every event carries your idempotency key, so a retry, by the SDK
  or by your own code, is never billed twice.
- Standard library only: no third-party dependencies.

## Requirements

| | Version |
|---|---|
| **Minimum Go** | **1.22** (the `go` line in `go.mod`). Go 1.21 switches to a 1.22+ toolchain automatically; Go 1.20 and older cannot build it |
| Recommended | A [supported Go release](https://go.dev/doc/devel/release#policy) (currently 1.26 or 1.27), patched to its latest point release |
| Tested in CI | 1.22 and the two supported releases on Linux; the newest also on Windows |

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
| `Timestamp` | no | When the usage happened. Zero means "now". Any zone; sent as UTC. Must be at most 12 hours in the past and 5 minutes in the future when the API receives it. **When you retry an event yourself, send its original `Timestamp` and the same `IdempotencyKey`** (see [Retrying an event yourself](#retrying-an-event-yourself)). |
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
| `LateWindow` | 12h | An event that waited in the queue until its `Timestamp` was older than this is reported as `CodeEventTooOld` and not sent (see [Late events](#late-events)). **Must match the API's window**: change it only if Fluxrate tells you yours differs. Must be positive. |
| `HTTPClient` | private client | The default never follows redirects, so the API key cannot be forwarded elsewhere. A custom client should do the same. |
| `OnError` | none | Strongly recommended. |
| `Logger` | discard | A `*slog.Logger`. Never logs the API key or event contents. |

## Errors reported to `OnError`

| Error | Meaning | `retriesExhausted` |
|---|---|---|
| `*billing.APIError` (any other 4xx) | The request is wrong (bad key, missing scope). Not retried. | `false` |
| `*billing.APIError` (408, 429, 5xx, or 409 with `Code` `billing.CodeLockTimeout`: another write held the data for a moment and nothing was saved) or a network error | Still failing after the retry budget. Safe to resend later with the same keys. | `true` |
| `*billing.EventRejectedError` | This one event was refused, and `Code` says why (see below); the rest of the batch was accepted. Never retried. | `false` |
| `billing.ErrQueueOverflow` | The queue was full; this oldest event was displaced. | `false` |
| `billing.ErrClosed` | `Shutdown`'s deadline passed before this event was sent. | `false` |

### Why an event was refused

An `*billing.EventRejectedError` carries the API's stable `Code`. Match on the code, never
on `Message`, and handle a code you don't know: the API may add codes. `Code` is empty only
from an older API that sends none.

```go
OnError: func(err error, events []billing.TrackEventParams, retriesExhausted bool) {
    var rejected *billing.EventRejectedError
    switch {
    case errors.As(err, &rejected):
        // This one event was refused. The SDK never sends it again.
        switch rejected.Code {
        case billing.CodeEventTooOld:
            log.Printf("usage older than the late window, not billed: %+v", events)
        case billing.CodeEventTimestampInFuture:
            log.Printf("this machine's clock is ahead: %v", rejected)
        case billing.CodeNotFound:
            log.Printf("unknown meter, or unknown or deleted customer: %+v", events)
        default: // CodeValidationError, or a code added later
            log.Printf("event refused: %v", rejected)
        }
    case retriesExhausted:
        // 408/409 LOCK_TIMEOUT/429/5xx/network outlasted the retry budget: safe to send again later,
        // with the same Timestamp and IdempotencyKey.
    default:
        log.Printf("%d event(s) not delivered: %v", len(events), err)
    }
},
```

| `Code` | Meaning | What to do |
|---|---|---|
| `CodeEventTooOld` (`EVENT_TOO_OLD`) | The event's `Timestamp` is more than 12 hours in the past. | Nothing can deliver it now: the period it belongs to may already be billed. Find out why it was late (an outage held it, or a job sent old events) and send events promptly. |
| `CodeEventTimestampInFuture` (`EVENT_TIMESTAMP_IN_FUTURE`) | The `Timestamp` is more than 5 minutes ahead of the API's clock. | Fix the sending machine's clock (NTP). Usually every event from that machine is refused until then. |
| `CodeNotFound` (`NOT_FOUND`) | No meter with that `MeterName`, or no customer with that `CustomerExternalID`, or the customer was deleted. A deletion is seen within 60 seconds. | Create the meter or customer, or stop sending for a deleted customer. Then send the event again with the same `Timestamp` and key, within 12 hours of that time. |
| `CodeValidationError` (`VALIDATION_ERROR`) | Any other invalid event, for example a property the meter cannot read (not a number). | Fix the event. |

`Index` is the event's position in the request it was sent in, or `-1` when the SDK
refused it without sending it (see [Late events](#late-events)).

### Late events

Fluxrate refuses an event whose `Timestamp` is more than **12 hours** old when it arrives,
because the billing period it belongs to may already be invoiced, and accepting it later
would change a bill already sent.

The SDK sends each event within `FlushInterval`. During an outage, though, queued events
wait while the batch ahead of them is retried (up to `MaxRetryDuration` per batch). With
the defaults that is a few hours at most; a larger `MaxQueueSize` or `MaxRetryDuration` can
hold an event longer. Before sending a batch, the SDK compares each event's `Timestamp`
with `LateWindow`: an event that was inside the window when you tracked it but fell outside
while it waited is reported to `OnError` as an `*EventRejectedError` with
`CodeEventTooOld` and `Index` `-1`, and is not sent. So an outage that lasts longer than
12 hours loses the usage it held. If that usage matters to you, keep your own durable
record of it.

`Track` does not judge the window itself: an event already outside it when you track it
is sent, and the API refuses it with the same code, by its own clock.

### Retrying an event yourself

When `OnError` reports `retriesExhausted` (or your own code failed before `Track`), you may
send the events again later. Send each with **its original `Timestamp` and the same
`IdempotencyKey`**:

- Fluxrate remembers an idempotency key for **48 hours** after first use. An event sent
  again with the same key within that time is counted once. After that, the same key
  counts as a new event.
- Fluxrate refuses an event whose `Timestamp` is more than **12 hours** in the past
  (`CodeEventTooOld`). So a retry that carries the original `Timestamp` is either counted
  once (within 12 hours) or refused (after), and can never be billed twice.
- A retry that leaves `Timestamp` zero is stamped with the time of that call. It passes
  the 12-hour check, and only the 48-hour key stops it being counted twice.
- Events for a deleted customer are refused (`CodeNotFound`), so retrying them never
  bills a deleted customer.

Never resend an event reported as an `*billing.EventRejectedError` unchanged: it gets the
same answer.

## Lifecycle

- `Flush(ctx)` blocks until everything tracked so far is delivered or reported, or `ctx`
  ends. Use it at the end of a batch job or serverless invocation.
- `Shutdown(ctx)` stops intake, delivers what is queued, and releases the goroutine and
  connections. Safe to call more than once. If `ctx` ends first, remaining events are
  reported with `ErrClosed`.
- `Stats()` returns delivery counters for your metrics.

## Example

[`examples/`](examples/) is a complete HTTP service with graceful shutdown.

## Development

```bash
go test -race ./...                  # as CI does
git config core.hooksPath .githooks  # once: refuse a commit that holds a secret
```

## Versioning

Semantic versioning. Releases before 1.0 may change the API in a minor version; see
[CHANGELOG.md](CHANGELOG.md). v0.1.x are retracted: they predate the current API.

## Security

To report a vulnerability, see [SECURITY.md](SECURITY.md).

## License

See [LICENSE](LICENSE).

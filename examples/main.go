// Command example is an HTTP service that bills one "api_calls" unit per request.
//
//	export FLUXRATE_API_KEY=sk_live_...
//	export FLUXRATE_API_BASE_URL=https://api.fluxrate.co
//	export FLUXRATE_METER_NAME=mtr_api_calls   # the meter's SDK identifier in the dashboard
//	go run .
//	curl -H 'X-Customer-ID: cust_42' localhost:8080/hello
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Fluxratehq/fluxrate-golang-sdk/billing"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	meter := os.Getenv("FLUXRATE_METER_NAME")
	if meter == "" {
		logger.Error("FLUXRATE_METER_NAME is required")
		os.Exit(1)
	}

	// One SDK for the whole process. APIKey and BaseURL come from the environment.
	sdk, err := billing.NewSDK(billing.Config{
		Logger: logger,
		// Anything not delivered lands here: persist it, alert on it, or replay it.
		OnError: func(err error, events []billing.TrackEventParams, retriesExhausted bool) {
			logger.Error("usage not delivered", "events", len(events), "retryable", retriesExhausted, "error", err)
		},
	})
	if err != nil {
		logger.Error("billing SDK", "error", err)
		os.Exit(1)
	}

	mux := http.NewServeMux()
	mux.Handle("/hello", meterRequests(sdk, meter, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("hello\n"))
	})))
	server := &http.Server{Addr: ":8080", Handler: mux, ReadHeaderTimeout: 5 * time.Second}

	go func() {
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server", "error", err)
		}
	}()
	logger.Info("listening on :8080")

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
	// Deliver whatever is still queued before the process exits.
	if err := sdk.Shutdown(ctx); err != nil {
		logger.Error("billing shutdown", "error", err)
	}
}

// meterRequests tracks one unit for every successfully authenticated request.
func meterRequests(sdk *billing.SDK, meter string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		customer := r.Header.Get("X-Customer-ID")
		if customer == "" {
			http.Error(w, "missing X-Customer-ID", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)

		// Derive the key from your own request ID so a retried request is not billed twice.
		requestID := r.Header.Get("X-Request-ID")
		if requestID == "" {
			requestID = customer + "-" + time.Now().UTC().Format(time.RFC3339Nano)
		}
		err := sdk.Track(r.Context(), billing.TrackEventParams{
			MeterName:          meter,
			CustomerExternalID: customer,
			IdempotencyKey:     requestID,
			Properties:         map[string]string{"quantity": "1"},
		})
		if err != nil { // only a validation error or a shut-down SDK; never the network
			slog.Error("track", "error", err)
		}
	})
}

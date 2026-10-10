# Example: metering an HTTP service

`main.go` is a small HTTP server that tracks one unit of a meter per request and shuts
down cleanly, delivering anything still queued.

1. In the dashboard, create an API key (scope `usage.write`) and a meter whose value
   property is `quantity` (aggregation `SUM`). Copy the meter's **SDK identifier**.
2. Run it:

   ```bash
   export FLUXRATE_API_KEY="sk_live_..."
   export FLUXRATE_API_BASE_URL="https://api.fluxrate.co"
   export FLUXRATE_METER_NAME="mtr_api_calls"
   go run .
   ```

3. Call it: `curl -H 'X-Customer-ID: cust_42' localhost:8080/hello`. The customer must
   exist in Fluxrate with that external ID.

The usage appears on the customer's page within `FlushInterval` (5 seconds by default).

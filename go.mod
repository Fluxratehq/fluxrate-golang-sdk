module github.com/Fluxratehq/fluxrate-golang-sdk

go 1.22

// v0.1.x predate the current ingest API: every event they send is rejected (422).
// They are cached by the Go module proxy, so they cannot be re-tagged; retracting them
// hides them from `go get @latest` and warns anyone who still depends on them.
retract [v0.1.0, v0.1.1]

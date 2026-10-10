package billing

import (
	"fmt"
	"time"
	"unicode/utf8"
)

// API constraints, mirrored from the server so a bad event fails in Track, at the call
// site, instead of later on a background goroutine.
const (
	MaxBatchSize           = 50
	maxMeterNameLen        = 512
	maxIdempotencyKeyLen   = 255
	maxSourceLen           = 512
	maxPropertiesFields    = 10
	maxPropertyValueLength = 1024
)

// timestampLayout is RFC 3339 with microseconds, always rendered in UTC ("Z").
const timestampLayout = "2006-01-02T15:04:05.000000Z07:00"

// TrackEventParams is one usage event.
type TrackEventParams struct {
	// MeterName is the meter's SDK identifier, as shown in the dashboard. Required.
	MeterName string
	// CustomerExternalID is your own ID for the customer. Required.
	CustomerExternalID string
	// IdempotencyKey identifies this event; sending the same key again never counts
	// twice. Required, and never generated for you: derive it from your own event ID so
	// a retry of your own code reuses it.
	IdempotencyKey string
	// Timestamp is when the usage happened. Zero means the time Track is called. Any
	// time zone is accepted; it is sent as UTC.
	Timestamp time.Time
	// Properties carries the meter's value property (for example {"quantity": "3"}) and
	// any filter properties. At most 10 fields, values at most 1024 characters.
	Properties map[string]string
	// Source optionally labels where the event came from.
	Source string
}

type wireEvent struct {
	MeterName          string            `json:"meter_name"`
	CustomerExternalID string            `json:"customer_external_id"`
	IdempotencyKey     string            `json:"idempotency_key"`
	Timestamp          string            `json:"timestamp"`
	Properties         map[string]string `json:"properties,omitempty"`
	Source             string            `json:"source,omitempty"`
}

// prepare validates p and returns a private copy, stamped and normalized to UTC, so a
// caller mutating its map after Track cannot change what is sent.
func prepare(p TrackEventParams, now time.Time) (TrackEventParams, error) {
	if err := requireText("MeterName", p.MeterName, maxMeterNameLen); err != nil {
		return p, err
	}
	if err := requireText("CustomerExternalID", p.CustomerExternalID, 0); err != nil {
		return p, err
	}
	if err := requireText("IdempotencyKey", p.IdempotencyKey, maxIdempotencyKeyLen); err != nil {
		return p, err
	}
	if n := utf8.RuneCountInString(p.Source); n > maxSourceLen {
		return p, &ValidationError{"Source", fmt.Sprintf("must be at most %d characters (got %d)", maxSourceLen, n)}
	}
	if len(p.Properties) > maxPropertiesFields {
		return p, &ValidationError{"Properties", fmt.Sprintf("must have at most %d fields (got %d)", maxPropertiesFields, len(p.Properties))}
	}

	out := p
	if p.Properties != nil {
		out.Properties = make(map[string]string, len(p.Properties))
		for k, v := range p.Properties {
			if n := utf8.RuneCountInString(v); n > maxPropertyValueLength {
				return p, &ValidationError{"Properties[" + k + "]", fmt.Sprintf("must be at most %d characters (got %d)", maxPropertyValueLength, n)}
			}
			out.Properties[k] = v
		}
	}
	if out.Timestamp.IsZero() {
		out.Timestamp = now
	}
	out.Timestamp = out.Timestamp.UTC()
	return out, nil
}

func requireText(field, value string, max int) error {
	if value == "" {
		return &ValidationError{field, "is required"}
	}
	if max > 0 {
		if n := utf8.RuneCountInString(value); n > max {
			return &ValidationError{field, fmt.Sprintf("must be at most %d characters (got %d)", max, n)}
		}
	}
	return nil
}

func (p TrackEventParams) wire() wireEvent {
	return wireEvent{
		MeterName:          p.MeterName,
		CustomerExternalID: p.CustomerExternalID,
		IdempotencyKey:     p.IdempotencyKey,
		Timestamp:          p.Timestamp.UTC().Format(timestampLayout),
		Properties:         p.Properties,
		Source:             p.Source,
	}
}

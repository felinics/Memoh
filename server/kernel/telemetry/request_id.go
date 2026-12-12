package telemetry

import (
	"context"
	"errors"
	"strings"

	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

// RequestIDPrefix is the canonical TypeID prefix for request correlation identifiers.
const RequestIDPrefix = "req"

// ErrZeroRequestID indicates a parsed req_ TypeID carried an all-zero UUID payload.
var ErrZeroRequestID = errors.New("telemetry: request id must not be zero")

// RequestID uniquely identifies a single edge or internal request using a UUIDv7-backed req_ TypeID.
type RequestID = typeid.ID[requestPrefix]

type (
	requestPrefix struct{}
	requestIDKey  struct{}
)

// Prefix returns the canonical TypeID prefix for RequestID values.
func (requestPrefix) Prefix() string { return RequestIDPrefix }

// NewRequestID generates a new time-ordered UUIDv7-backed RequestID with the req_ prefix.
func NewRequestID() RequestID {
	return typeid.NewV7[requestPrefix]()
}

// ParseRequestID parses a strict req_ TypeID string and rejects empty, whitespace-padded, or all-zero identifiers.
func ParseRequestID(raw string) (RequestID, error) {
	if raw == "" {
		return RequestID{}, ErrZeroRequestID
	}
	id, err := typeid.Parse[requestPrefix](raw)
	if err != nil {
		return RequestID{}, err
	}
	if id.IsZero() {
		return RequestID{}, ErrZeroRequestID
	}
	return id, nil
}

// WithRequestID attaches a non-empty request correlation identifier to ctx.
func WithRequestID(ctx context.Context, id string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, requestIDKey{}, trimmed)
}

// RequestIDFromContext retrieves the active request correlation identifier from ctx, or "".
func RequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

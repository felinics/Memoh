package telemetrytest

import (
	"context"
	"io"
	"maps"
	"slices"
	"sync"
	"testing"

	"go.opentelemetry.io/otel"

	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

var _ telemetry.ErrorSink = (*ErrorSink)(nil)

// ErrorSink is a concurrency-safe in-memory implementation of telemetry.ErrorSink for capturing
// scrubbed error-tracking events in tests without performing network I/O.
type ErrorSink struct {
	mu     sync.Mutex
	events []telemetry.ErrorEventSummary
}

// NewErrorSink constructs an empty in-memory ErrorSink.
func NewErrorSink() *ErrorSink {
	return &ErrorSink{}
}

// SetupErrorSink installs a fresh ErrorSink as the active process error-tracking sink via
// telemetry.SetupWithWriter, preserves any existing global OpenTelemetry providers and propagator,
// and shuts down the temporary telemetry runtime in tb.Cleanup.
func SetupErrorSink(tb testing.TB, opts ...telemetry.SetupOption) *ErrorSink {
	tb.Helper()

	sink := NewErrorSink()
	setupOpts := make([]telemetry.SetupOption, 0, len(opts)+1)
	setupOpts = append(setupOpts, opts...)
	setupOpts = append(setupOpts, telemetry.WithErrorSink(sink))

	prevTP := otel.GetTracerProvider()
	prevMP := otel.GetMeterProvider()
	prevProp := otel.GetTextMapPropagator()

	rt, err := telemetry.SetupWithWriter(tb.Context(), io.Discard, telemetry.DefaultConfig("test"), setupOpts...)

	otel.SetTracerProvider(prevTP)
	otel.SetMeterProvider(prevMP)
	otel.SetTextMapPropagator(prevProp)

	if err != nil {
		tb.Fatalf("telemetrytest: setup error sink: %v", err)
	}

	tb.Cleanup(func() {
		_ = rt.Shutdown(context.WithoutCancel(tb.Context()))
	})
	return sink
}

// SendErrorEvent records a defensive copy of summary into the sink.
func (s *ErrorSink) SendErrorEvent(summary telemetry.ErrorEventSummary) {
	if s == nil {
		return
	}
	cloned := cloneErrorEvent(summary)
	s.mu.Lock()
	s.events = append(s.events, cloned)
	s.mu.Unlock()
}

// Events returns a defensive snapshot of all captured error events in capture order.
func (s *ErrorSink) Events() []telemetry.ErrorEventSummary {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]telemetry.ErrorEventSummary, len(s.events))
	for i, ev := range s.events {
		out[i] = cloneErrorEvent(ev)
	}
	return out
}

// Len returns the number of error events currently stored in the sink.
func (s *ErrorSink) Len() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events)
}

// Reset discards all captured error events from the sink.
func (s *ErrorSink) Reset() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.events = nil
	s.mu.Unlock()
}

func cloneErrorEvent(ev telemetry.ErrorEventSummary) telemetry.ErrorEventSummary {
	ev.Tags = maps.Clone(ev.Tags)
	ev.Fingerprint = slices.Clone(ev.Fingerprint)
	ev.Frames = slices.Clone(ev.Frames)
	return ev
}

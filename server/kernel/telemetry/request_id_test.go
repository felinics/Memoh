package telemetry_test

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

func TestRequestIDGenerationAndParsing(t *testing.T) {
	t.Parallel()

	id := telemetry.NewRequestID()
	raw := id.String()
	if id.IsZero() {
		t.Fatal("expected non-zero generated RequestID")
	}
	if !strings.HasPrefix(raw, "req_") || len(raw) != 30 {
		t.Fatalf("NewRequestID().String() = %q (len=%d), want 30-char req_ TypeID", raw, len(raw))
	}
	if gotVer := id.UUID()[6] >> 4; gotVer != 7 {
		t.Fatalf("NewRequestID UUID version = %d, want 7", gotVer)
	}

	parsed, err := telemetry.ParseRequestID(raw)
	if err != nil {
		t.Fatalf("ParseRequestID(%q) failed: %v", raw, err)
	}
	if parsed != id {
		t.Fatalf("ParseRequestID(%q) = %s, want %s", raw, parsed, id)
	}

	for _, invalid := range []string{
		"",
		"   ",
		"req_00000000000000000000000000",
		"usr_01h455vb4pex5vsknk084sn02q",
		"req-123456",
		"550e8400-e29b-41d4-a716-446655440000",
		"REQ_" + strings.TrimPrefix(raw, "req_"),
		raw + "\r\n",
	} {
		if _, parseErr := telemetry.ParseRequestID(invalid); parseErr == nil {
			t.Errorf("ParseRequestID(%q) succeeded, want error", invalid)
		}
	}

	if _, zeroErr := telemetry.ParseRequestID("req_00000000000000000000000000"); !errors.Is(zeroErr, telemetry.ErrZeroRequestID) {
		t.Fatalf("ParseRequestID(zero) err = %v, want ErrZeroRequestID", zeroErr)
	}
}

func TestRequestIDContextAndLoggerInjection(t *testing.T) {
	t.Parallel()

	if got := telemetry.RequestIDFromContext(t.Context()); got != "" {
		t.Fatalf("RequestIDFromContext(empty) = %q, want empty", got)
	}
	if got := telemetry.RequestIDFromContext(telemetry.WithRequestID(t.Context(), "   ")); got != "" {
		t.Fatalf("RequestIDFromContext(whitespace) = %q, want empty", got)
	}

	reqID := telemetry.NewRequestID().String()
	ctx := telemetry.WithRequestID(t.Context(), reqID)
	if got := telemetry.RequestIDFromContext(ctx); got != reqID {
		t.Fatalf("RequestIDFromContext = %q, want %q", got, reqID)
	}

	// Verify trace-aware logger automatically attaches request_id even without an active WideEvent (e.g. River workers).
	var buf bytes.Buffer
	logger := telemetry.NewLogger(&buf, slog.LevelInfo)
	logger.InfoContext(ctx, "worker_step", slog.String("step", "send"))

	var record map[string]any
	if err := json.Unmarshal(buf.Bytes(), &record); err != nil {
		t.Fatalf("unmarshal log line: %v (raw=%s)", err, buf.String())
	}
	if record["request_id"] != reqID {
		t.Fatalf("request_id = %v, want %q (raw=%s)", record["request_id"], reqID, buf.String())
	}

	// Verify WideEvent + context request_id never duplicates the request_id key.
	buf.Reset()
	weCtx, we := telemetry.NewWideEvent(ctx)
	we.Set("request_id", reqID)
	logger.InfoContext(weCtx, "request_step")
	if count := strings.Count(buf.String(), `"request_id"`); count != 1 {
		t.Fatalf("expected exactly 1 request_id key, got %d in: %s", count, buf.String())
	}
}

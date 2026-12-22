package httpkit

import (
	"encoding/base64"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

type stubFlushableWriter struct {
	*httptest.ResponseRecorder
	flushed bool
	we      *telemetry.WideEvent
}

func (w *stubFlushableWriter) Flush() {
	w.flushed = true
	w.ResponseRecorder.Flush()
}

func (w *stubFlushableWriter) wideEvent() *telemetry.WideEvent {
	return w.we
}

func TestWriteConnectErrorDelegationAndStatusOverride(t *testing.T) {
	t.Parallel()

	decodeErrorDetail := func(t *testing.T, body []byte) (string, string, *commonv1.ErrorDetail) {
		t.Helper()
		var payload struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Details []struct {
				Type  string `json:"type"`
				Value string `json:"value"`
			} `json:"details"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("unmarshal Connect error JSON %q: %v", body, err)
		}
		if len(payload.Details) == 0 {
			t.Fatalf("expected non-empty error details, body=%s", body)
		}
		raw, err := base64.RawStdEncoding.DecodeString(payload.Details[0].Value)
		if err != nil {
			t.Fatalf("decode detail base64: %v", err)
		}
		detail := &commonv1.ErrorDetail{}
		if err := proto.Unmarshal(raw, detail); err != nil {
			t.Fatalf("unmarshal ErrorDetail: %v", err)
		}
		return payload.Code, payload.Message, detail
	}

	t.Run("nil_request_falls_back_to_synthetic_unary_json", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		err := apperr.New(apperr.KindRateLimited, "iam.rate_limited", "slow down").
			WithRetryAfter(2500 * time.Millisecond)

		WriteConnectError(t.Context(), rec, nil, err, 0)

		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429", rec.Code)
		}
		if gotCT := rec.Header().Get(HeaderContentType); gotCT != MediaTypeJSON {
			t.Fatalf("Content-Type = %q, want %q", gotCT, MediaTypeJSON)
		}
		if gotRetry := rec.Header().Get(HeaderRetryAfter); gotRetry != "3" {
			t.Fatalf("Retry-After = %q, want 3", gotRetry)
		}
		if gotCC := rec.Header().Get(HeaderCacheControl); gotCC != CacheControlNoStore {
			t.Fatalf("Cache-Control = %q, want %q", gotCC, CacheControlNoStore)
		}
		code, msg, detail := decodeErrorDetail(t, rec.Body.Bytes())
		if code != connect.CodeResourceExhausted.String() || msg != "slow down" || detail.GetCode() != "iam.rate_limited" {
			t.Fatalf("unexpected Connect error: code=%q msg=%q detail=%+v", code, msg, detail)
		}
	})

	t.Run("unsupported_request_uses_synthetic_unary_with_status_override", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/demo.v1.DemoService/Ping", strings.NewReader("hi"))
		req.Header.Set(HeaderContentType, "text/plain")
		rec := httptest.NewRecorder()
		err := apperr.FieldError("http.unsupported_media_type", "unsupported media type", "http.content_type", apperr.ViolationNotAllowed, "media type is not supported")

		WriteConnectError(t.Context(), rec, req, err, http.StatusUnsupportedMediaType)

		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("status = %d, want 415", rec.Code)
		}
		if gotCT := rec.Header().Get(HeaderContentType); gotCT != MediaTypeJSON {
			t.Fatalf("Content-Type = %q, want %q", gotCT, MediaTypeJSON)
		}
		code, _, detail := decodeErrorDetail(t, rec.Body.Bytes())
		if code != connect.CodeInvalidArgument.String() || detail.GetCode() != "http.unsupported_media_type" || detail.GetHttpStatus() != http.StatusUnsupportedMediaType {
			t.Fatalf("unexpected 415 Connect error: code=%q detail=%+v", code, detail)
		}
	})

	t.Run("connect_unary_override_status_and_retry_after", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/demo.v1.DemoService/Upload", strings.NewReader("{}"))
		req.Header.Set(HeaderContentType, MediaTypeJSON)
		req.Header.Set(HeaderConnectProtocolVersion, "1")
		rec := httptest.NewRecorder()
		err := apperr.New(apperr.KindResourceExhausted, apperr.CodePayloadTooLarge, "request body exceeds size limit").
			WithRetryAfter(2 * time.Second)

		WriteConnectError(t.Context(), rec, req, err, http.StatusRequestEntityTooLarge)

		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413", rec.Code)
		}
		if gotCT := rec.Header().Get(HeaderContentType); gotCT != MediaTypeJSON {
			t.Fatalf("Content-Type = %q, want %q", gotCT, MediaTypeJSON)
		}
		if gotRetry := rec.Header().Get(HeaderRetryAfter); gotRetry != "2" {
			t.Fatalf("Retry-After = %q, want 2", gotRetry)
		}
		code, _, detail := decodeErrorDetail(t, rec.Body.Bytes())
		if code != connect.CodeResourceExhausted.String() || detail.GetHttpStatus() != http.StatusRequestEntityTooLarge {
			t.Fatalf("unexpected 413 Connect error: code=%q detail=%+v", code, detail)
		}
	})

	t.Run("connect_streaming_preserves_http_200_envelope_even_with_override", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/demo.v1.DemoService/Stream", nil)
		req.Header.Set(HeaderContentType, "application/connect+json")
		req.Header.Set(HeaderConnectProtocolVersion, "1")
		rec := httptest.NewRecorder()

		WriteConnectError(t.Context(), rec, req, apperr.New(apperr.KindInternal, apperr.CodeInternalError, "internal server error"), http.StatusInternalServerError)

		if rec.Code != http.StatusOK {
			t.Fatalf("streaming Connect status = %d, want 200", rec.Code)
		}
		if gotCT := rec.Header().Get(HeaderContentType); gotCT != "application/connect+json" {
			t.Fatalf("streaming Content-Type = %q, want application/connect+json", gotCT)
		}
		if rec.Body.Len() <= 5 {
			t.Fatalf("expected non-empty Connect EndStream envelope, got %d bytes", rec.Body.Len())
		}
	})

	t.Run("grpc_web_preserves_http_200_headers_even_with_override", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/demo.v1.DemoService/Ping", nil)
		req.Header.Set(HeaderContentType, "application/grpc-web+proto")
		rec := httptest.NewRecorder()

		WriteConnectError(t.Context(), rec, req, apperr.New(apperr.KindPermissionDenied, CodeCSRFRejected, "forbidden"), http.StatusForbidden)

		if rec.Code != http.StatusOK {
			t.Fatalf("gRPC-Web status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("Grpc-Status"); got != "7" {
			t.Fatalf("Grpc-Status = %q, want 7 (PermissionDenied)", got)
		}
		if gotCC := rec.Header().Get(HeaderCacheControl); gotCC != CacheControlNoStore {
			t.Fatalf("Cache-Control = %q, want %q", gotCC, CacheControlNoStore)
		}
	})

	t.Run("preserves_explicit_cache_control_header", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		rec.Header().Set(HeaderCacheControl, "private, no-cache")

		WriteConnectError(t.Context(), rec, nil, apperr.New(apperr.KindNotFound, "test.not_found", "missing"), 0)

		if gotCC := rec.Header().Get(HeaderCacheControl); gotCC != "private, no-cache" {
			t.Fatalf("Cache-Control = %q, want private, no-cache", gotCC)
		}
	})
}

func TestWriteProblemSetsNoStoreOnEncodeFallback(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	writeProblem(t.Context(), rec, ProblemDetail{
		Status: http.StatusBadRequest,
		Detail: string([]byte{0xff}),
	})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if gotCC := rec.Header().Get(HeaderCacheControl); gotCC != CacheControlNoStore {
		t.Fatalf("Cache-Control = %q, want %q", gotCC, CacheControlNoStore)
	}
}

func TestStatusOverrideResponseWriterUnwrap(t *testing.T) {
	t.Parallel()

	_, we := telemetry.NewWideEvent(t.Context())
	inner := &stubFlushableWriter{
		ResponseRecorder: httptest.NewRecorder(),
		we:               we,
	}
	wrapped := &statusOverrideResponseWriter{
		ResponseWriter: inner,
		status:         http.StatusRequestEntityTooLarge,
	}

	if gotWE := wideEventFromResponseWriter(wrapped); gotWE != we {
		t.Fatalf("wideEventFromResponseWriter(wrapped) = %p, want %p", gotWE, we)
	}
	wrapped.WriteHeader(http.StatusTooManyRequests)
	wrapped.WriteHeader(http.StatusInternalServerError) // second call must be ignored
	if inner.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("overridden status = %d, want 413", inner.Code)
	}

	rc := http.NewResponseController(wrapped)
	if err := rc.Flush(); err != nil {
		t.Fatalf("ResponseController.Flush() via Unwrap() failed: %v", err)
	}
	if !inner.flushed {
		t.Fatal("expected ResponseController.Flush() to unwrap and flush underlying ResponseWriter")
	}
}

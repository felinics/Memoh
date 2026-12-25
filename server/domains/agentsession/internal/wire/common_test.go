package wire_test

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/wire"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestResponsesHTTP429(t *testing.T) {
	t.Parallel()
	target := newResponsesTestTarget(llm.ResponsesConfig{}, "https://provider.invalid")
	for _, tc := range []struct {
		body                 string
		retryable, uncertain bool
	}{
		{`{"error":{"message":"slow down"},"output":[{"type":"message"}]}`, true, true},
		{`{"error":{"code":"rate_limit_exceeded"},"output":[{"type":"message"}]}`, true, true},
		{`{"output":[{"type":"message"}]}`, true, true},
		{`[{"error":{"message":"slow down"}},{"response":{"output":[{"type":"message"}]}}]`, true, true},
		{`{"error":{"message":"slow down"}}`, true, false},
		{`{"error":{"message":"slow down"},"output":[]}`, true, false},
		{`[]`, true, false},
		{`slow down`, true, false},
		{`[gateway] slow down`, true, false},
		{"", true, false},
		{`{"error":{"code":"rate_limit_exceeded","message":"credit_balance_exhausted"}}`, true, false},
		{`{"error":{"code":"rate_limit_reached","type":"rate_limit_error"}}`, true, false},
		{`{"error":{"code":"rate_limit_exceeded","type":"upstream_error"}}`, true, false},
		{`{"error":{"code":"rate_limit_exceeded","type":"invalid_request_error"}}`, true, false},
		{`{"error":{"code":"upstream_error","type":"rate_limit_error"}}`, true, false},
		{`{"error":{"code":"upstream_error"}}`, true, false},
		{`{"error":{"type":"throttling_error"}}`, true, false},
		{`{"error":{"type":"too_many_requests_error"}}`, true, false},
		{`{"error":{"code":"server_error"}}`, true, false},
		{`{"error":{"code":"billing_hard_limit_reached"}}`, false, false},
		{`{"error":{"code":"billing_not_active"}}`, false, false},
		{`{"error":{"type":"billing_limit_reached"}}`, false, false},
		{`{"error":{"code":"billing_error"}}`, false, false},
		{`{"error":{"code":"billing_error","type":"rate_limit_error"}}`, false, false},
		{`{"error":{"code":"rate_limit_exceeded","type":"billing_error"}}`, false, false},
		{`{"error":{"code":"usage_limit_reached"}}`, false, false},
		{`{"error":{"code":"budget_reached"}}`, false, false},
		{`{"error":{"code":"spend_limit_exceeded"}}`, true, false},
		{`{"error":{"code":"project_spend_limit_exceeded_warning"}}`, true, false},
		{`{"error":{"code":"insufficient_quota"}}`, false, false},
		{`{"error":{"code":"credit_balance_exhausted"}}`, false, false},
		{`{"error":{"code":"spend_limit_reached"}}`, false, false},
		{`{"error":{"code":"api_key_spend_limit_exceeded"}}`, false, false},
		{`{"error":{"code":"project_spend_limit_exceeded"}}`, false, false},
		{`{"error":{"code":"organization_spend_limit_exceeded"}}`, false, false},
		{`{"error":{"code":"organization_usage_limit_exceeded"}}`, false, false},
		{`{"error":{"code":"usage_not_included"}}`, false, false},
		{`{"error":{"code":"rate_limit_error","type":"CREDIT_BALANCE_EXHAUSTED"}}`, false, false},
	} {
		exec := catalogExecutor(t, catalogReply{status: http.StatusTooManyRequests, body: tc.body})
		_, err := exec.Stream(t.Context(), target, llm.StreamRequest{}, nil)
		pe, ok := errors.AsType[*llm.ProtocolError](err)
		if !ok || pe.StatusCode != http.StatusTooManyRequests || pe.Retryable != tc.retryable || pe.OutcomeUncertain != tc.uncertain ||
			pe.ContinuationExpired || pe.ContinuationUnsupported || pe.EncryptedContentRejected {
			t.Errorf("%s: got %#v, want retryable=%t uncertain=%t", tc.body, err, tc.retryable, tc.uncertain)
		}
	}
}

func TestServiceUnavailableWithExplicitRejection(t *testing.T) {
	t.Parallel()
	target := newResponsesTestTarget(llm.ResponsesConfig{}, "https://provider.invalid")
	for _, body := range []string{
		`{"error":{"code":"billing_error"}}`,
		`{"error":{"code":"server_error","type":"billing_not_active"}}`,
		`{"error":{"type":"billing_hard_limit_reached"}}`,
		`{"error":{"code":"billing_limit_reached"}}`,
	} {
		exec := catalogExecutor(t, catalogReply{status: http.StatusServiceUnavailable, body: body})
		_, err := exec.Stream(t.Context(), target, llm.StreamRequest{}, nil)
		pe, ok := errors.AsType[*llm.ProtocolError](err)
		if !ok || pe.StatusCode != http.StatusServiceUnavailable || pe.Retryable || pe.OutcomeUncertain {
			t.Errorf("expected a terminal 503 refusal for %s, got %v", body, err)
		}
	}
}

func TestResponsesHTTPErrorBodyCompleteness(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		target := newResponsesTestTarget(llm.ResponsesConfig{}, "https://provider.invalid")
		check := func(status int, body io.ReadCloser, code string, uncertain bool) {
			t.Helper()
			client := &http.Client{Transport: catalogTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: status, Body: body}, nil
			})}
			exec := wire.NewExecutor(wire.Options{HTTPClient: client})
			_, err := exec.Stream(t.Context(), target, llm.StreamRequest{}, nil)
			pe, ok := errors.AsType[*llm.ProtocolError](err)
			if !ok || pe.StatusCode != status || pe.Code != code || !pe.Retryable || pe.OutcomeUncertain != uncertain {
				t.Errorf("got %#v, want HTTP %d code=%q retryable=true uncertain=%t", err, status, code, uncertain)
			}
		}

		limit := strings.Repeat(" ", 64<<10)
		check(http.StatusTooManyRequests, io.NopCloser(strings.NewReader(limit)), "", false)
		check(http.StatusTooManyRequests, io.NopCloser(strings.NewReader(limit+"x")), "", true)
		check(http.StatusTooManyRequests, io.NopCloser(strings.NewReader(limit+`{"output":[{"type":"message"}]}`)), "", true)

		// Even a valid JSON prefix does not establish that the response ended.
		interrupted := func() io.ReadCloser {
			return io.NopCloser(io.MultiReader(strings.NewReader(`{"error":{"code":"rate_limit"}}`), iotest.ErrReader(io.ErrUnexpectedEOF)))
		}
		check(http.StatusTooManyRequests, interrupted(), "rate_limit", true)
		check(http.StatusInternalServerError, interrupted(), "rate_limit", false)
		check(http.StatusServiceUnavailable, io.NopCloser(strings.NewReader(`{"error":{"code":"upstream_error"}}`)), "upstream_error", false)

		// A non-429 must not wait for another byte once it reaches the limit.
		oversized := strings.NewReader(limit + "x")
		check(http.StatusInternalServerError, io.NopCloser(oversized), "", false)
		if oversized.Len() != 1 {
			t.Errorf("500 left %d bytes unread, want 1", oversized.Len())
		}

		stalled, writer := io.Pipe()
		defer func() { _ = writer.Close() }()
		check(http.StatusTooManyRequests, stalled, "stream_idle_timeout", true)
	})
}

package llmprovider_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestNilProtocolError(t *testing.T) {
	t.Parallel()
	var err *llm.ProtocolError
	for name, matches := range map[string]func(error) bool{
		"expired":   llm.IsContinuationExpired,
		"context":   llm.IsContextWindowExceeded,
		"uncertain": llm.IsOutcomeUncertain,
		"retryable": llm.IsRetryableProtocolError,
	} {
		t.Run(name, func(t *testing.T) {
			if matches(err) || matches(fmt.Errorf("stream: %w", err)) {
				t.Fatal("a nil protocol error has no flags")
			}
		})
	}
}

func TestFormatUpstreamFailureSummaryAndRedaction(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		err        error
		wantSubstr []string
		forbid     []string
	}{
		{
			name: "model_not_found",
			err: &llm.ProtocolError{
				StatusCode: http.StatusNotFound,
				Protocol:   llm.ProtocolResponses,
				Code:       "model_not_found",
				Message:    "The model `gpt-99` does not exist",
				RequestID:  "req_abc123",
			},
			wantSubstr: []string{"Model not found (HTTP 404)", "code=model_not_found", "gpt-99", "request_id=req_abc123"},
		},
		{
			name: "insufficient_quota",
			err: &llm.ProtocolError{
				StatusCode: http.StatusTooManyRequests,
				Protocol:   llm.ProtocolResponses,
				Code:       "insufficient_quota",
				ErrorType:  "insufficient_quota",
				Message:    "You exceeded your current quota",
			},
			wantSubstr: []string{"Insufficient provider quota (HTTP 429)", "code=insufficient_quota", "exceeded your current quota"},
		},
		{
			name: "context_window_exceeded",
			err: &llm.ProtocolError{
				StatusCode:            http.StatusBadRequest,
				Protocol:              llm.ProtocolResponses,
				Code:                  "context_length_exceeded",
				ContextWindowExceeded: true,
				Message:               "maximum context length is 128000 tokens",
			},
			wantSubstr: []string{"Context window exceeded (HTTP 400)", "128000 tokens"},
		},
		{
			name: "upstream_503_with_redacted_secrets",
			err: &llm.ProtocolError{
				StatusCode: http.StatusServiceUnavailable,
				Protocol:   llm.ProtocolResponses,
				Code:       "server_error",
				Message:    "gateway failed for Bearer sk-proj-secret1234567890abcd and https://user:topsecret@proxy.local/v1 x-api-key: mysecretval",
				RequestID:  "req_503",
			},
			wantSubstr: []string{"Provider server error (HTTP 503)", "code=server_error", "[redacted]", "request_id=req_503"},
			forbid:     []string{"sk-proj-secret1234567890abcd", "topsecret", "mysecretval"},
		},
		{
			name:       "timeout",
			err:        context.DeadlineExceeded,
			wantSubstr: []string{"Provider request timed out"},
		},
		{
			name:       "generic_non_protocol",
			err:        errors.New("internal raw socket fd 42"),
			wantSubstr: []string{"The provider could not complete the request."},
			forbid:     []string{"socket fd 42"},
		},
	}
	for _, tc := range cases {
		got := llm.FormatUpstreamFailureSummary(tc.err)
		for _, want := range tc.wantSubstr {
			if !strings.Contains(got, want) {
				t.Errorf("%s: FormatUpstreamFailureSummary = %q, missing %q", tc.name, got, want)
			}
		}
		for _, bad := range tc.forbid {
			if strings.Contains(got, bad) {
				t.Errorf("%s: FormatUpstreamFailureSummary leaked %q in %q", tc.name, bad, got)
			}
		}
	}
}

func TestProtocolErrorRetryAfterDelay(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	at := now.Add(7 * time.Second)
	if got := (&llm.ProtocolError{RetryAfter: 3 * time.Second}).RetryAfterDelay(now); got != 3*time.Second {
		t.Fatalf("relative RetryAfterDelay = %v, want 3s", got)
	}
	if got := (&llm.ProtocolError{RetryAfter: 3 * time.Second, RetryAfterAt: &at}).RetryAfterDelay(now); got != 7*time.Second {
		t.Fatalf("absolute RetryAfterDelay = %v, want 7s", got)
	}
	past := now.Add(-2 * time.Second)
	if got := (&llm.ProtocolError{RetryAfterAt: &past}).RetryAfterDelay(now); got != 0 {
		t.Fatalf("past RetryAfterDelay = %v, want 0", got)
	}
}

package llmprovider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/textkit"
)

// Stable provider management and inference error codes.
const (
	// CodeProviderInvalidInput indicates malformed or out-of-range provider or inference request input.
	CodeProviderInvalidInput = "llmrequests.invalid_input"
	// CodeProviderNotFound indicates the requested tenant-scoped LLM provider does not exist.
	CodeProviderNotFound = "llmrequests.provider_not_found"
	// CodeProviderDisabled indicates an inference request targeted a disabled LLM provider.
	CodeProviderDisabled = "llmrequests.provider_disabled"
	// CodeProviderNameConflict indicates another provider in the same tenant already uses the normalized display_name.
	CodeProviderNameConflict = "llmrequests.provider_name_conflict"
	// CodeProviderInUse indicates a provider cannot be deleted or narrowed while an active session turn uses it.
	CodeProviderInUse = "llmrequests.provider_in_use"
	// CodeMissingSecret indicates the provider has no stored API key required for upstream authentication.
	CodeMissingSecret = "llmrequests.missing_secret"
	// CodeEncryptionUnavailable indicates the domain secret encryption keyring is not configured.
	CodeEncryptionUnavailable = "llmrequests.encryption_unavailable"
	// CodeUpstreamFailed indicates an upstream LLM HTTP or stream error.
	CodeUpstreamFailed = "llmrequests.upstream_failed"
	// CodeContinuationExpired indicates the upstream server rejected a continuation token as expired or unknown.
	CodeContinuationExpired = "llmrequests.continuation_expired"
	// CodeContextWindowExceeded indicates the upstream provider rejected the request because the prompt exceeded the model context window.
	CodeContextWindowExceeded = "llmrequests.context_window_exceeded"
	// CodeAuthUnsupported indicates a reserved or unimplemented authentication mode such as OAuth.
	CodeAuthUnsupported = "llmrequests.auth_unsupported"
	// CodeTransportUnsupported indicates an HTTP client operation targeted a non-HTTP provider such as ACP.
	CodeTransportUnsupported = "llmrequests.transport_unsupported"
	// CodeContinuationUnsupported indicates a continuation token was supplied for a stateless provider.
	CodeContinuationUnsupported = "llmrequests.continuation_unsupported"
	// CodeStoreUnsupported indicates an explicit Store option was supplied for a provider that does not support server storage control.
	CodeStoreUnsupported = "llmrequests.store_unsupported"
	// CodeConsumerAborted indicates a streaming caller aborted consumption by returning a non-nil callback error.
	CodeConsumerAborted = "llmrequests.consumer_aborted"
	// CodeProviderStoreFailed indicates an unexpected provider persistence or cryptographic operation error.
	CodeProviderStoreFailed = "llmrequests.store_failed"

	maxDiagnosticSummaryLen = 512
)

var (
	diagAuthSchemeRe = regexp.MustCompile(`(?i)(\b(?:bearer|basic)[ \t]+)[^\s<>"',;\[\]]+`)
	diagCredTokenRe  = regexp.MustCompile(`\b(?:sk-(?:proj-)?[A-Za-z0-9_-]{16,}|eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+)`)
	diagAuthValueRe  = regexp.MustCompile(
		`(?im)(\b(?:proxy-authorization|authorization|set-cookie|cookie|x-api-key|openai_api_key|api[_-]key|access[_-]token|refresh[_-]token|id[_-]token|client[_-]secret|code[_-]verifier|authorization[_-]code|password)["']?\s*[:=][ \t]*)(?:"(?:\\.|[^"\\])*"?|'(?:\\.|[^'\\])*'?|[^\r\n<>,}&]+)`,
	)
	diagURLCredsRe = regexp.MustCompile(`(?i)(https?://)[^\s/?#<>]+@`)
)

// ProtocolError captures structured upstream HTTP/SSE error metadata.
type ProtocolError struct {
	// StatusCode is the HTTP response status code when received from upstream (0 for transport/stream decode errors).
	StatusCode int
	// Protocol identifies the failing request format.
	Protocol Protocol
	// Code is the upstream machine error code when present.
	Code string
	// ErrorType is the upstream error type when distinct from Code.
	ErrorType string
	// ErrorParam is the offending request parameter reported by upstream, if any.
	ErrorParam string
	// RequestID is the sanitized upstream request or trace identifier when available.
	RequestID string
	// Message is a concise sanitized description of the upstream error.
	Message string
	// Retryable reports whether the upstream failure is transient (e.g. 408, 409, 429, or 5xx).
	Retryable bool
	// RetryAfter carries a parsed relative retry delay from an upstream Retry-After directive.
	RetryAfter time.Duration
	// RetryAfterAt carries a parsed absolute retry timestamp from an HTTP-date Retry-After header.
	RetryAfterAt *time.Time
	// ContinuationExpired reports a missing or expired remote history.
	ContinuationExpired bool
	// ContinuationUnsupported reports an explicit rejection of the continuation feature, not the ID.
	ContinuationUnsupported bool
	// EncryptedContentRejected reports an explicit rejection of encrypted content on Responses.
	EncryptedContentRejected bool
	// ContextWindowExceeded reports whether the upstream rejected the request for exceeding context length.
	ContextWindowExceeded bool
	// OutcomeUncertain rules out replay when upstream acceptance is known or cannot be excluded.
	OutcomeUncertain bool
	// Err optionally wraps the underlying transport or decoding error cause.
	Err error
}

// Unwrap returns the underlying error cause when present.
func (e *ProtocolError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Error formats a concise diagnostic summary without exposing credential material.
func (e *ProtocolError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code != "" {
		return fmt.Sprintf("llmrequests: %s upstream error (status=%d code=%s): %s", e.Protocol, e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("llmrequests: %s upstream error (status=%d): %s", e.Protocol, e.StatusCode, e.Message)
}

// IsContinuationExpired reports whether err wraps a ProtocolError whose continuation token expired.
func IsContinuationExpired(err error) bool {
	pe, _ := errors.AsType[*ProtocolError](err)
	return pe != nil && pe.ContinuationExpired
}

// IsContextWindowExceeded reports whether err wraps a ProtocolError caused by exceeding the context window.
func IsContextWindowExceeded(err error) bool {
	pe, _ := errors.AsType[*ProtocolError](err)
	return pe != nil && pe.ContextWindowExceeded
}

// IsOutcomeUncertain reports whether err wraps a ProtocolError where upstream acceptance or side effects are uncertain.
func IsOutcomeUncertain(err error) bool {
	pe, _ := errors.AsType[*ProtocolError](err)
	return pe != nil && pe.OutcomeUncertain
}

// IsRetryableProtocolError reports whether err wraps a retryable upstream ProtocolError.
func IsRetryableProtocolError(err error) bool {
	pe, _ := errors.AsType[*ProtocolError](err)
	return pe != nil && pe.Retryable
}

// RetryAfterDelay returns the effective non-negative delay requested by upstream
// relative to now, preferring an absolute HTTP-date timestamp when present.
func (e *ProtocolError) RetryAfterDelay(now time.Time) time.Duration {
	if e == nil {
		return 0
	}
	if e.RetryAfterAt != nil {
		if d := e.RetryAfterAt.Sub(now); d > 0 {
			return d
		}
		return 0
	}
	if e.RetryAfter > 0 {
		return e.RetryAfter
	}
	return 0
}

// SanitizeDiagnosticText strips credentials, bearer tokens, API keys, and control whitespace
// from provider diagnostic text and bounds its length.
func SanitizeDiagnosticText(raw string) string {
	if raw == "" {
		return ""
	}
	cleaned := diagURLCredsRe.ReplaceAllString(raw, "${1}[redacted]@")
	cleaned = diagAuthValueRe.ReplaceAllString(cleaned, "${1}[redacted]")
	cleaned = diagAuthSchemeRe.ReplaceAllString(cleaned, "${1}[redacted]")
	cleaned = diagCredTokenRe.ReplaceAllString(cleaned, "[redacted]")
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	return textkit.TruncateRunes(cleaned, maxDiagnosticSummaryLen)
}

// FormatUpstreamFailureSummary builds a concise, credential-safe troubleshooting summary
// for an upstream model failure without exposing API keys, headers, or internal stack traces.
func FormatUpstreamFailureSummary(err error) string {
	const fallback = "The provider could not complete the request."
	if err == nil {
		return fallback
	}
	pe, ok := errors.AsType[*ProtocolError](err)
	if !ok || pe == nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "Provider request timed out."
		}
		return fallback
	}
	headline := classifyProtocolFailureHeadline(pe)
	var b strings.Builder
	b.WriteString(headline)
	if pe.StatusCode > 0 {
		fmt.Fprintf(&b, " (HTTP %d)", pe.StatusCode)
	}
	var details []string
	if code := SanitizeDiagnosticText(pe.Code); code != "" {
		details = append(details, "code="+code)
	}
	if typ := SanitizeDiagnosticText(pe.ErrorType); typ != "" && !strings.EqualFold(typ, pe.Code) {
		details = append(details, "type="+typ)
	}
	if param := SanitizeDiagnosticText(pe.ErrorParam); param != "" {
		details = append(details, "param="+param)
	}
	if msg := SanitizeDiagnosticText(pe.Message); msg != "" && !isRedundantStatusMessage(pe.StatusCode, msg) {
		details = append(details, msg)
	}
	if reqID := SanitizeDiagnosticText(pe.RequestID); reqID != "" {
		details = append(details, "request_id="+reqID)
	}
	if len(details) > 0 {
		b.WriteString(": ")
		b.WriteString(strings.Join(details, "; "))
	} else {
		b.WriteByte('.')
	}
	return textkit.TruncateRunes(b.String(), maxDiagnosticSummaryLen)
}

func isRedundantStatusMessage(status int, msg string) bool {
	if status <= 0 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(msg), http.StatusText(status))
}

func classifyProtocolFailureHeadline(pe *ProtocolError) string {
	lowerCode := strings.ToLower(strings.TrimSpace(pe.Code))
	lowerType := strings.ToLower(strings.TrimSpace(pe.ErrorType))
	lowerMsg := strings.ToLower(strings.TrimSpace(pe.Message))
	switch {
	case pe.ContextWindowExceeded:
		return "Context window exceeded"
	case isQuotaFailure(lowerCode, lowerType, lowerMsg):
		return "Insufficient provider quota"
	case isModelNotFoundFailure(pe.StatusCode, lowerCode, lowerType, lowerMsg):
		return "Model not found"
	}
	if h := classifyStatusHeadline(pe.StatusCode); h != "" {
		return h
	}
	if h := classifyCodeHeadline(lowerCode, lowerType); h != "" {
		return h
	}
	if pe.StatusCode >= http.StatusBadRequest && pe.StatusCode < http.StatusInternalServerError {
		return "Provider rejected request"
	}
	return "Provider request failed"
}

func classifyStatusHeadline(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "Provider authentication failed"
	case http.StatusForbidden:
		return "Provider access denied"
	case http.StatusTooManyRequests:
		return "Provider rate limit exceeded"
	case http.StatusRequestTimeout:
		return "Provider request timed out"
	}
	if status >= http.StatusInternalServerError {
		return "Provider server error"
	}
	return ""
}

func classifyCodeHeadline(lowerCode, lowerType string) string {
	switch lowerCode {
	case "stream_idle_timeout":
		return "Provider stream timed out"
	case "stream_truncated":
		return "Provider stream interrupted"
	}
	if strings.Contains(lowerCode, "auth") || strings.Contains(lowerType, "auth") {
		return "Provider authentication failed"
	}
	if strings.Contains(lowerCode, "rate_limit") || strings.Contains(lowerType, "rate_limit") {
		return "Provider rate limit exceeded"
	}
	return ""
}

func isQuotaFailure(code, errType, msg string) bool {
	for _, value := range []string{code, errType} {
		for _, marker := range []string{
			"insufficient_quota", "quota_exceeded", "credit_balance",
			"insufficient_credits", "insufficient_balance", "budget_reached",
			"spend_limit", "usage_limit_reached", "usage_not_included",
		} {
			if strings.Contains(value, marker) {
				return true
			}
		}
	}
	return strings.Contains(msg, "insufficient quota") || strings.Contains(msg, "exceeded your current quota")
}

func isModelNotFoundFailure(status int, code, errType, msg string) bool {
	for _, value := range []string{code, errType} {
		if value == "model_not_found" || strings.Contains(value, "model_not_found") {
			return true
		}
	}
	if status == http.StatusNotFound && (strings.Contains(msg, "model") || code == "not_found") {
		return true
	}
	return strings.Contains(msg, "does not exist") && strings.Contains(msg, "model")
}

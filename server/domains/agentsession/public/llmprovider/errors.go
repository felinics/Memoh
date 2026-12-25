package llmprovider

import (
	"errors"
	"fmt"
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
)

// ProtocolError captures structured upstream HTTP/SSE error metadata.
type ProtocolError struct {
	// StatusCode is the HTTP response status code when received from upstream (0 for transport/stream decode errors).
	StatusCode int
	// Protocol identifies the failing request format.
	Protocol Protocol
	// Code is the upstream machine error code when present.
	Code string
	// Message is a concise sanitized description of the upstream error.
	Message string
	// Retryable reports whether the upstream failure is transient (e.g. 408, 409, 429, or 5xx).
	Retryable bool
	// ContinuationExpired reports a missing or expired remote history.
	ContinuationExpired bool
	// ContinuationUnsupported reports an explicit rejection of the continuation feature, not the ID.
	ContinuationUnsupported bool
	// EncryptedContentRejected reports an explicit rejection of encrypted content on Responses.
	EncryptedContentRejected bool
	// ContextWindowExceeded reports whether the upstream rejected the request for exceeding context length.
	ContextWindowExceeded bool
	// OutcomeUncertain reports whether the failure occurred after the upstream already accepted/started streaming the response.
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

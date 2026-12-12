// Package apperr defines the transport-agnostic domain error contract and unified wire envelope resolver.
package apperr

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// StatusClientClosedRequest is the canonical HTTP status used for client-canceled requests.
	StatusClientClosedRequest = 499
	maxOriginFrames           = 16
	callerSkipDepth           = 3
)

// Canonical transport-neutral error codes produced by apperr.Resolve.
const (
	CodeInternalError       = "internal_error"
	CodePayloadTooLarge     = "http.payload_too_large"
	CodeRPCCanceled         = "rpc.canceled"
	CodeRPCDeadlineExceeded = "rpc.deadline_exceeded"

	codeInvalidInput       = "invalid_input"
	codeUnauthenticated    = "unauthenticated"
	codePermissionDenied   = "permission_denied"
	codeNotFound           = "not_found"
	codeConflict           = "conflict"
	codePrecondition       = "failed_precondition"
	codeRateLimited        = "rate_limited"
	codeResourceExhausted  = "resource_exhausted"
	codeSoftLocked         = "soft_locked"
	codeDependencyUnavail  = "dependency_unavailable"
	defaultInternalMessage = "internal server error"
	defaultFallbackMessage = "request failed"
)

// Canonical machine-readable FieldViolation codes shared across OSS and commercial domains.
const (
	// ViolationRequired indicates a required input field was missing or blank.
	ViolationRequired = "required"
	// ViolationInvalidFormat indicates a field value did not match its expected syntax or format.
	ViolationInvalidFormat = "invalid_format"
	// ViolationInvalidType indicates a field value had an incompatible wire or JSON type.
	ViolationInvalidType = "invalid_type"
	// ViolationInvalidSyntax indicates a structured payload or expression could not be parsed.
	ViolationInvalidSyntax = "invalid_syntax"
	// ViolationInvalidEnum indicates a field value is not a recognized enum member.
	ViolationInvalidEnum = "invalid_enum"
	// ViolationInvalidCharacters indicates a string contains disallowed NUL, control, or invalid UTF-8 characters.
	ViolationInvalidCharacters = "invalid_characters"
	// ViolationMinLength indicates a string is shorter than the allowed minimum length.
	ViolationMinLength = "min_length"
	// ViolationMaxLength indicates a string exceeds the allowed maximum length.
	ViolationMaxLength = "max_length"
	// ViolationOutOfRange indicates a numeric or temporal value falls outside allowed bounds.
	ViolationOutOfRange = "out_of_range"
	// ViolationMinValue indicates a numeric value is below the allowed minimum.
	ViolationMinValue = "min_value"
	// ViolationMaxValue indicates a numeric value exceeds the allowed maximum.
	ViolationMaxValue = "max_value"
	// ViolationMinItems indicates a collection contains fewer items than required.
	ViolationMinItems = "min_items"
	// ViolationMaxItems indicates a collection exceeds the allowed item limit.
	ViolationMaxItems = "max_items"
	// ViolationMaxDepth indicates nested message or structure depth exceeds the safety limit.
	ViolationMaxDepth = "max_depth"
	// ViolationDuplicate indicates a duplicate entry or repeated key in a request.
	ViolationDuplicate = "duplicate"
	// ViolationConflict indicates mutually exclusive or contradictory input fields.
	ViolationConflict = "conflict"
	// ViolationMustBeAfter indicates a timestamp or bound must be strictly after a target field.
	ViolationMustBeAfter = "must_be_after"
	// ViolationMustBeBefore indicates a timestamp or bound must be strictly before a target field.
	ViolationMustBeBefore = "must_be_before"
	// ViolationInvalidReference indicates a field references a missing, unknown, or ineligible resource.
	ViolationInvalidReference = "invalid_reference"
	// ViolationNotAllowed indicates a value or operation target is forbidden by policy or configuration.
	ViolationNotAllowed = "not_allowed"
	// ViolationUnknownField indicates an unrecognized field was supplied in a request payload.
	ViolationUnknownField = "unknown_field"
	// ViolationMismatch indicates two related fields or values do not agree.
	ViolationMismatch = "mismatch"
	// ViolationImmutable indicates an immutable field cannot be modified.
	ViolationImmutable = "immutable"
)

// Supported domain error classification kinds.
const (
	// KindInternal represents an unexpected internal failure.
	KindInternal Kind = iota
	// KindInvalidInput represents malformed or out-of-range client input.
	KindInvalidInput
	// KindUnauthenticated represents missing or invalid authentication credentials.
	KindUnauthenticated
	// KindPermissionDenied represents an authenticated principal lacking required permissions.
	KindPermissionDenied
	// KindNotFound represents a missing or tenant-isolated resource.
	KindNotFound
	// KindConflict represents a state conflict or uniqueness violation.
	KindConflict
	// KindPrecondition represents a failed state precondition or invariant violation.
	KindPrecondition
	// KindRateLimited represents temporary request throttling with optional Retry-After.
	KindRateLimited
	// KindResourceExhausted represents an exhausted quota or capacity limit.
	KindResourceExhausted
	// KindSoftLocked represents a temporary write-restricted or read-only tenant state.
	KindSoftLocked
	// KindDependency represents an upstream dependency outage or transient failure.
	KindDependency
	// KindCanceled represents a caller-canceled operation.
	KindCanceled
	// KindTimeout represents an exceeded operation deadline.
	KindTimeout
)

// Kind classifies domain errors without coupling services to HTTP or RPC status codes.
type Kind uint8

// FieldViolation identifies a single invalid input field on a rejected request.
type FieldViolation struct {
	// Field is the dot-separated snake_case request field path.
	Field string `json:"field"`
	// Code is a stable machine-readable validation failure token.
	Code string `json:"code"`
	// Description is a safe human-readable validation message.
	Description string `json:"description"`
	// Params carries optional safe machine-readable constraint parameters (such as min, max, or target)
	// for localized client rendering; it must never contain raw user input or PII.
	Params map[string]string `json:"params,omitempty"`
}

// Validator accumulates structured field violations across a request validation pass.
type Validator struct {
	code        string
	safeMessage string
	violations  []FieldViolation
}

// Error is a structured domain error with a safe client-facing message and an unexported cause.
type Error struct {
	// Kind classifies the error for HTTP/RPC status mapping.
	Kind Kind
	// Code is the stable machine-readable domain error identifier.
	Code string
	// Message is the safe client-facing error summary.
	Message string
	// Retryable indicates whether the caller may safely retry the operation.
	Retryable bool
	// RetryAfter advises the minimum wait duration before retrying.
	RetryAfter time.Duration
	// Fields holds structured diagnostic key-value metadata.
	Fields map[string]any
	// Violations lists per-field validation errors.
	Violations []FieldViolation
	cause      error
	pcs        [maxOriginFrames]uintptr
	pcLen      uint8
}

// Envelope is the transport-independent canonical representation shared by HTTP ProblemDetail and ConnectRPC ErrorDetail.
type Envelope struct {
	// Code is the machine-readable error code.
	Code string
	// Kind is the semantic error classification.
	Kind Kind
	// HTTPStatus is the mapped HTTP status code.
	HTTPStatus int
	// Message is the safe client-facing message.
	Message string
	// Retryable indicates whether the operation is retryable.
	Retryable bool
	// RetryAfterMs is the retry delay in milliseconds.
	RetryAfterMs int64
	// RetryAfterSecondsHeader is the formatted HTTP Retry-After header value in whole seconds.
	RetryAfterSecondsHeader string
	// RequestID correlates the error with the inbound request identifier.
	RequestID string
	// TraceID correlates the error with the distributed trace identifier.
	TraceID string
	// FieldViolations lists per-field validation details.
	FieldViolations []FieldViolation
	// Metadata carries stringified diagnostic fields.
	Metadata map[string]string
	// InternalError holds the redacted internal cause text for server-side logging only.
	InternalError string
}

// String returns the canonical snake_case wire name for the error Kind.
func (k Kind) String() string {
	switch k {
	case KindInvalidInput:
		return codeInvalidInput
	case KindUnauthenticated:
		return codeUnauthenticated
	case KindPermissionDenied:
		return codePermissionDenied
	case KindNotFound:
		return codeNotFound
	case KindConflict:
		return codeConflict
	case KindPrecondition:
		return codePrecondition
	case KindRateLimited:
		return codeRateLimited
	case KindResourceExhausted:
		return codeResourceExhausted
	case KindSoftLocked:
		return codeSoftLocked
	case KindDependency:
		return "dependency"
	case KindCanceled:
		return "canceled"
	case KindTimeout:
		return "timeout"
	default:
		return "internal"
	}
}

// HTTPStatus maps a domain Kind to its canonical HTTP status code.
func (k Kind) HTTPStatus() int {
	switch k {
	case KindInvalidInput:
		return http.StatusBadRequest
	case KindUnauthenticated:
		return http.StatusUnauthorized
	case KindPermissionDenied:
		return http.StatusForbidden
	case KindNotFound:
		return http.StatusNotFound
	case KindConflict, KindPrecondition:
		return http.StatusConflict
	case KindRateLimited, KindResourceExhausted:
		return http.StatusTooManyRequests
	case KindSoftLocked:
		return http.StatusPaymentRequired
	case KindDependency:
		return http.StatusServiceUnavailable
	case KindCanceled:
		return StatusClientClosedRequest
	case KindTimeout:
		return http.StatusGatewayTimeout
	default:
		return http.StatusInternalServerError
	}
}

// New constructs a new client-safe domain Error.
func New(kind Kind, code, safeMessage string) *Error {
	err := &Error{
		Kind:    kind,
		Code:    code,
		Message: safeMessage,
	}
	if shouldCaptureOriginPCs(kind) {
		err.captureOriginPCs()
	}
	return err
}

// Wrap attaches an internal cause to a client-safe domain Error without exposing cause text in Message.
func Wrap(cause error, kind Kind, code, safeMessage string) *Error {
	err := &Error{
		Kind:    kind,
		Code:    code,
		Message: safeMessage,
		cause:   cause,
	}
	if existing, ok := errors.AsType[*Error](cause); ok && existing.pcLen > 0 {
		err.pcs = existing.pcs
		err.pcLen = existing.pcLen
		return err
	}
	if shouldCaptureOriginPCs(kind) {
		err.captureOriginPCs()
	}
	return err
}

// FieldError constructs a KindInvalidInput Error carrying a single structured FieldViolation.
func FieldError(code, safeMessage, field, violationCode, description string) *Error {
	return InvalidInput(code, safeMessage, FieldViolation{
		Field:       field,
		Code:        violationCode,
		Description: description,
	})
}

// FieldErrorWithParams constructs a KindInvalidInput Error carrying a single FieldViolation with constraint params.
func FieldErrorWithParams(code, safeMessage, field, violationCode, description string, params map[string]string) *Error {
	return InvalidInput(code, safeMessage, FieldViolation{
		Field:       field,
		Code:        violationCode,
		Description: description,
		Params:      cloneParams(params),
	})
}

// InvalidInput constructs a KindInvalidInput Error guaranteed to carry at least one structured FieldViolation.
func InvalidInput(code, safeMessage string, first FieldViolation, rest ...FieldViolation) *Error {
	violations := make([]FieldViolation, 0, 1+len(rest))
	violations = append(violations, cloneViolation(first))
	for _, v := range rest {
		violations = append(violations, cloneViolation(v))
	}
	return &Error{
		Kind:       KindInvalidInput,
		Code:       code,
		Message:    safeMessage,
		Violations: violations,
	}
}

// WrapFieldError attaches an internal cause to a KindInvalidInput Error carrying one structured FieldViolation.
func WrapFieldError(cause error, code, safeMessage, field, violationCode, description string) *Error {
	return WrapInvalidInput(cause, code, safeMessage, FieldViolation{
		Field:       field,
		Code:        violationCode,
		Description: description,
	})
}

// WrapInvalidInput attaches an internal cause to a KindInvalidInput Error carrying at least one FieldViolation.
func WrapInvalidInput(cause error, code, safeMessage string, first FieldViolation, rest ...FieldViolation) *Error {
	err := Wrap(cause, KindInvalidInput, code, safeMessage)
	violations := make([]FieldViolation, 0, 1+len(rest))
	violations = append(violations, cloneViolation(first))
	for _, v := range rest {
		violations = append(violations, cloneViolation(v))
	}
	err.Violations = violations
	return err
}

// OriginPCs returns a copy of the captured program counters where an internal or dependency error originated.
func (e *Error) OriginPCs() []uintptr {
	if e == nil || e.pcLen == 0 {
		return nil
	}
	n := min(int(e.pcLen), len(e.pcs))
	return slices.Clone(e.pcs[:n])
}

// Error implements the standard error interface.
func (e *Error) Error() string {
	if e.cause != nil {
		return e.Code + ": " + e.Message + " (" + e.cause.Error() + ")"
	}
	return e.Code + ": " + e.Message
}

// Unwrap returns the underlying internal error for logging and errors.Is/AsType checks.
func (e *Error) Unwrap() error {
	return e.cause
}

// WithRetryable returns a copy marked retryable or non-retryable.
func (e *Error) WithRetryable(retryable bool) *Error {
	cp := *e
	cp.Fields = maps.Clone(e.Fields)
	cp.Violations = cloneViolations(e.Violations)
	cp.Retryable = retryable
	return &cp
}

// WithRetryAfter returns a copy carrying a backoff duration; positive durations mark the error retryable.
func (e *Error) WithRetryAfter(d time.Duration) *Error {
	cp := *e
	cp.Fields = maps.Clone(e.Fields)
	cp.Violations = cloneViolations(e.Violations)
	if d > 0 {
		cp.RetryAfter = d
		cp.Retryable = true
	} else {
		cp.RetryAfter = 0
	}
	return &cp
}

// WithField returns a copy with an additional structured diagnostic field.
func (e *Error) WithField(key string, val any) *Error {
	cp := *e
	cp.Fields = maps.Clone(e.Fields)
	cp.Violations = cloneViolations(e.Violations)
	if cp.Fields == nil {
		cp.Fields = make(map[string]any, 1)
	}
	cp.Fields[key] = val
	return &cp
}

// WithViolation returns a copy with one structured field violation appended.
func (e *Error) WithViolation(field, code, description string) *Error {
	return e.WithViolations(FieldViolation{
		Field:       field,
		Code:        code,
		Description: description,
	})
}

// WithViolationParams returns a copy with one structured field violation and constraint parameters appended.
func (e *Error) WithViolationParams(field, code, description string, params map[string]string) *Error {
	return e.WithViolations(FieldViolation{
		Field:       field,
		Code:        code,
		Description: description,
		Params:      cloneParams(params),
	})
}

// WithViolations returns a copy with structured field violations appended.
func (e *Error) WithViolations(violations ...FieldViolation) *Error {
	cp := *e
	cp.Fields = maps.Clone(e.Fields)
	cp.Violations = cloneViolations(e.Violations)
	for _, v := range violations {
		cp.Violations = append(cp.Violations, cloneViolation(v))
	}
	return &cp
}

// NewValidator creates a multi-field Validator that produces a KindInvalidInput Error with code and safeMessage.
func NewValidator(code, safeMessage string) *Validator {
	return &Validator{
		code:        code,
		safeMessage: safeMessage,
	}
}

// Add appends a structured field violation to v and returns v for chaining.
func (v *Validator) Add(field, violationCode, description string) *Validator {
	return v.AddViolation(FieldViolation{
		Field:       field,
		Code:        violationCode,
		Description: description,
	})
}

// AddWithParams appends a structured field violation with constraint parameters to v and returns v for chaining.
func (v *Validator) AddWithParams(field, violationCode, description string, params map[string]string) *Validator {
	return v.AddViolation(FieldViolation{
		Field:       field,
		Code:        violationCode,
		Description: description,
		Params:      cloneParams(params),
	})
}

// AddViolation appends a cloned FieldViolation to v and returns v for chaining.
func (v *Validator) AddViolation(fv FieldViolation) *Validator {
	if v == nil {
		return nil
	}
	v.violations = append(v.violations, cloneViolation(fv))
	return v
}

// HasErrors reports whether v has accumulated any field violations.
func (v *Validator) HasErrors() bool {
	return v != nil && len(v.violations) > 0
}

// Violations returns a deep-cloned slice of all accumulated field violations.
func (v *Validator) Violations() []FieldViolation {
	if v == nil || len(v.violations) == 0 {
		return nil
	}
	return cloneViolations(v.violations)
}

// Err returns nil when no violations were recorded, or a KindInvalidInput *Error containing all violations.
func (v *Validator) Err() error {
	if !v.HasErrors() {
		return nil
	}
	return &Error{
		Kind:       KindInvalidInput,
		Code:       v.code,
		Message:    v.safeMessage,
		Violations: cloneViolations(v.violations),
	}
}

// Resolve converts any error into a sanitized canonical Envelope populated with request and trace identifiers.
func Resolve(err error, requestID, traceID string) Envelope {
	reqID := strings.TrimSpace(requestID)
	trID := strings.TrimSpace(traceID)
	if err == nil {
		return Envelope{
			Code:       CodeInternalError,
			Kind:       KindInternal,
			HTTPStatus: http.StatusInternalServerError,
			Message:    defaultInternalMessage,
			RequestID:  reqID,
			TraceID:    trID,
		}
	}

	if ae, ok := errors.AsType[*Error](err); ok {
		return resolveAppError(ae, reqID, trID)
	}

	if _, isMaxBytes := errors.AsType[*http.MaxBytesError](err); isMaxBytes {
		return Envelope{
			Code:       CodePayloadTooLarge,
			Kind:       KindResourceExhausted,
			HTTPStatus: http.StatusRequestEntityTooLarge,
			Message:    "request body exceeds maximum allowed size",
			RequestID:  reqID,
			TraceID:    trID,
		}
	}

	if errors.Is(err, context.Canceled) {
		return Envelope{
			Code:       CodeRPCCanceled,
			Kind:       KindCanceled,
			HTTPStatus: StatusClientClosedRequest,
			Message:    "request canceled",
			RequestID:  reqID,
			TraceID:    trID,
		}
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return Envelope{
			Code:       CodeRPCDeadlineExceeded,
			Kind:       KindTimeout,
			HTTPStatus: http.StatusGatewayTimeout,
			Message:    "deadline exceeded",
			RequestID:  reqID,
			TraceID:    trID,
		}
	}

	return Envelope{
		Code:          CodeInternalError,
		Kind:          KindInternal,
		HTTPStatus:    http.StatusInternalServerError,
		Message:       defaultInternalMessage,
		RequestID:     reqID,
		TraceID:       trID,
		InternalError: err.Error(),
	}
}

// FormatStackFrames formats captured program counters into a newline-delimited stack trace string.
func FormatStackFrames(pcs []uintptr) string {
	if len(pcs) == 0 {
		return ""
	}
	frames := runtime.CallersFrames(pcs)
	var sb strings.Builder
	for {
		frame, more := frames.Next()
		if frame.Function != "" {
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString(frame.Function)
			sb.WriteString("\n\t")
			sb.WriteString(frame.File)
			sb.WriteByte(':')
			sb.WriteString(strconv.Itoa(frame.Line))
		}
		if !more {
			break
		}
	}
	return sb.String()
}

func shouldCaptureOriginPCs(kind Kind) bool {
	return kind == KindInternal || kind == KindDependency
}

func (e *Error) captureOriginPCs() {
	n := min(runtime.Callers(callerSkipDepth, e.pcs[:]), maxOriginFrames)
	e.pcLen = uint8(n) //nolint:gosec // G115: n is bounded by maxOriginFrames (16)
}

func resolveAppError(ae *Error, reqID, trID string) Envelope {
	status := ae.Kind.HTTPStatus()
	code := strings.TrimSpace(ae.Code)
	if code == "" {
		code = defaultCodeForKind(ae.Kind)
	}
	if code == CodePayloadTooLarge {
		status = http.StatusRequestEntityTooLarge
	}
	msg := strings.TrimSpace(ae.Message)
	if msg == "" {
		msg = defaultMessageForKind(ae.Kind)
	}
	retryAfterMs, retryAfterHdr := formatRetryAfter(ae.RetryAfter)
	var meta map[string]string
	if len(ae.Fields) > 0 {
		meta = make(map[string]string, len(ae.Fields))
		for k, v := range ae.Fields {
			meta[k] = fmt.Sprint(v)
		}
	}
	var internalErr string
	if cause := ae.Unwrap(); cause != nil {
		internalErr = cause.Error()
	}
	return Envelope{
		Code:                    code,
		Kind:                    ae.Kind,
		HTTPStatus:              status,
		Message:                 msg,
		Retryable:               ae.Retryable || retryAfterMs > 0,
		RetryAfterMs:            retryAfterMs,
		RetryAfterSecondsHeader: retryAfterHdr,
		RequestID:               reqID,
		TraceID:                 trID,
		FieldViolations:         cloneViolations(ae.Violations),
		Metadata:                meta,
		InternalError:           internalErr,
	}
}

func formatRetryAfter(d time.Duration) (int64, string) {
	if d <= 0 {
		return 0, ""
	}
	ms := max(int64((d+time.Millisecond-1)/time.Millisecond), 1)
	secs := max(int64((d+time.Second-1)/time.Second), 1)
	return ms, strconv.FormatInt(secs, 10)
}

func defaultCodeForKind(k Kind) string {
	switch k {
	case KindInvalidInput:
		return codeInvalidInput
	case KindUnauthenticated:
		return codeUnauthenticated
	case KindPermissionDenied:
		return codePermissionDenied
	case KindNotFound:
		return codeNotFound
	case KindConflict:
		return codeConflict
	case KindPrecondition:
		return codePrecondition
	case KindRateLimited:
		return codeRateLimited
	case KindResourceExhausted:
		return codeResourceExhausted
	case KindSoftLocked:
		return codeSoftLocked
	case KindDependency:
		return codeDependencyUnavail
	case KindCanceled:
		return CodeRPCCanceled
	case KindTimeout:
		return CodeRPCDeadlineExceeded
	default:
		return CodeInternalError
	}
}

func defaultMessageForKind(k Kind) string {
	if k == KindInternal {
		return defaultInternalMessage
	}
	if text := http.StatusText(k.HTTPStatus()); text != "" {
		return strings.ToLower(text)
	}
	return defaultFallbackMessage
}

func cloneParams(params map[string]string) map[string]string {
	if len(params) == 0 {
		return nil
	}
	return maps.Clone(params)
}

func cloneViolation(v FieldViolation) FieldViolation {
	v.Params = cloneParams(v.Params)
	return v
}

func cloneViolations(in []FieldViolation) []FieldViolation {
	if len(in) == 0 {
		return nil
	}
	out := make([]FieldViolation, len(in))
	for i, v := range in {
		out[i] = cloneViolation(v)
	}
	return out
}

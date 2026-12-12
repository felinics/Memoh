package simlib

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"

	"connectrpc.com/connect/v2"
	"go.opentelemetry.io/otel/trace"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	// SpoofedRequestID is a non-canonical untrusted X-Request-ID value sent by devsim probes
	// to verify that HTTP edges always replace untrusted client request IDs.
	SpoofedRequestID = "spoofed-client-id"
	// ProblemTypePrefix is the canonical RFC 9457 / RFC 4151 problem type tag URI prefix.
	ProblemTypePrefix = "tag:memoh.ai,2026:error/"
	// ProblemInstancePrefix is the canonical RFC 9457 / RFC 4151 problem instance tag URI prefix.
	ProblemInstancePrefix = "tag:memoh.ai,2026:request/"

	traceIDHexLen = 32
)

// HeaderGetter abstracts single-value HTTP and ConnectRPC header lookups.
type HeaderGetter interface {
	Get(key string) string
}

// ConnectViolationCheck specifies expected ConnectRPC error, field violation, and correlation assertions.
type ConnectViolationCheck struct {
	// Label identifies the probe in assertion errors.
	Label string
	// Code is the required ConnectRPC error code (defaults to connect.CodeInvalidArgument when zero).
	Code connect.Code
	// DetailCode is the required ErrorDetail.code value.
	DetailCode string
	// Field is the optional required FieldViolation.field path.
	Field string
	// ViolationCode is the optional required FieldViolation.code identifier.
	ViolationCode string
	// SpoofedRequestID is an optional client-sent untrusted X-Request-ID that must be replaced by the server.
	SpoofedRequestID string
}

// ProblemDetailCheck specifies expected RFC 9457 HTTP error status, code, and request correlation assertions.
type ProblemDetailCheck struct {
	// Label identifies the probe in assertion errors.
	Label string
	// Status is the required HTTP status code.
	Status int
	// Code is the optional required domain error code matched against both code and tag:memoh.ai,2026:error/<code>.
	Code string
	// SpoofedRequestID is an optional client-sent untrusted X-Request-ID that must be replaced by the server.
	SpoofedRequestID string
}

// RequireCanonicalRequestID asserts that got is a valid UUIDv7-backed req_ TypeID and does not echo spoofed.
func RequireCanonicalRequestID(got, spoofed, label string) error {
	parsed, err := telemetry.ParseRequestID(got)
	if err != nil {
		return fmt.Errorf("security %s: X-Request-ID = %q, want canonical req_ TypeID: %w", label, got, err)
	}
	if spoofed != "" && parsed.String() == spoofed {
		return fmt.Errorf("security %s: server echoed untrusted X-Request-ID %q", label, got)
	}
	return nil
}

// RequireValidTraceID asserts that got is a valid non-zero 32-lowercase-hex W3C TraceID.
func RequireValidTraceID(got, label string) error {
	if len(got) != traceIDHexLen || got != strings.ToLower(got) {
		return fmt.Errorf("security %s: X-Trace-Id = %q, want 32 lowercase hex chars", label, got)
	}
	tid, err := trace.TraceIDFromHex(got)
	if err != nil || !tid.IsValid() {
		return fmt.Errorf("security %s: X-Trace-Id = %q, want non-zero W3C trace id", label, got)
	}
	return nil
}

// RequireResponseCorrelation asserts canonical X-Request-ID and X-Trace-Id response headers on hdr.
func RequireResponseCorrelation(hdr HeaderGetter, spoofedReqID, label string) (string, string, error) {
	if hdr == nil {
		return "", "", fmt.Errorf("security %s: response headers are nil", label)
	}
	reqID := hdr.Get(httpkit.HeaderRequestID)
	if err := RequireCanonicalRequestID(reqID, spoofedReqID, label); err != nil {
		return "", "", err
	}
	traceID := hdr.Get(httpkit.HeaderTraceID)
	if err := RequireValidTraceID(traceID, label); err != nil {
		return "", "", err
	}
	return reqID, traceID, nil
}

// RequireConnectViolation asserts that err carries a Connect error matching check with structured FieldViolations
// and consistent canonical X-Request-ID / X-Trace-Id correlation when hdr is non-nil.
func RequireConnectViolation(err error, hdr HeaderGetter, check ConnectViolationCheck) (*commonv1.ErrorDetail, error) {
	wantCode := check.Code
	if wantCode == 0 {
		wantCode = connect.CodeInvalidArgument
	}
	if codeErr := RequireConnectCode(err, wantCode, check.DetailCode, check.Label); codeErr != nil {
		return nil, codeErr
	}
	detail, ok := rpckit.ExtractErrorDetail(err)
	if !ok || detail == nil {
		return nil, fmt.Errorf("security %s: missing memoh.common.v1.ErrorDetail (%w)", check.Label, err)
	}
	if corrErr := verifyConnectDetailCorrelation(detail, hdr, check.SpoofedRequestID, check.Label); corrErr != nil {
		return nil, corrErr
	}
	if violErr := verifyConnectFieldViolations(detail.GetFieldViolations(), check); violErr != nil {
		return nil, violErr
	}
	return detail, nil
}

// RequireProblemDetail validates an RFC 9457 application/problem+json HTTP error response,
// asserting status, exact Content-Type, tag:memoh.ai,2026:error/ type URI, tag:memoh.ai,2026:request/ instance URI,
// stable non-empty title, canonical req_ X-Request-ID replacement, non-zero 32-hex X-Trace-Id,
// and JSON/header correlation consistency.
func RequireProblemDetail(resp *http.Response, body []byte, check ProblemDetailCheck) (httpkit.ProblemDetail, error) {
	if resp == nil {
		return httpkit.ProblemDetail{}, fmt.Errorf("security %s: HTTP response is nil", check.Label)
	}
	if resp.StatusCode != check.Status {
		return httpkit.ProblemDetail{}, fmt.Errorf("security %s: HTTP status = %d, want %d (body=%s)",
			check.Label, resp.StatusCode, check.Status, strings.TrimSpace(string(body)))
	}
	ct := strings.TrimSpace(resp.Header.Get(httpkit.HeaderContentType))
	if !strings.EqualFold(ct, httpkit.MediaTypeProblemJSON) {
		return httpkit.ProblemDetail{}, fmt.Errorf("security %s: Content-Type = %q, want %q",
			check.Label, ct, httpkit.MediaTypeProblemJSON)
	}
	reqID, traceID, err := RequireResponseCorrelation(resp.Header, check.SpoofedRequestID, check.Label)
	if err != nil {
		return httpkit.ProblemDetail{}, err
	}
	var problem httpkit.ProblemDetail
	if uErr := json.Unmarshal(body, &problem); uErr != nil {
		return httpkit.ProblemDetail{}, fmt.Errorf("security %s: unmarshal RFC 9457 ProblemDetail: %w (body=%s)",
			check.Label, uErr, strings.TrimSpace(string(body)))
	}
	if validateErr := validateProblemBody(problem, check, reqID, traceID); validateErr != nil {
		return httpkit.ProblemDetail{}, validateErr
	}
	return problem, nil
}

func verifyConnectDetailCorrelation(detail *commonv1.ErrorDetail, hdr HeaderGetter, spoofedReqID, label string) error {
	if err := RequireCanonicalRequestID(detail.GetRequestId(), spoofedReqID, label+" ErrorDetail"); err != nil {
		return err
	}
	if err := RequireValidTraceID(detail.GetTraceId(), label+" ErrorDetail"); err != nil {
		return err
	}
	if hdr == nil {
		return nil
	}
	reqID, traceID, err := RequireResponseCorrelation(hdr, spoofedReqID, label)
	if err != nil {
		return err
	}
	if detail.GetRequestId() != reqID {
		return fmt.Errorf("security %s: ErrorDetail.request_id %q != header %q", label, detail.GetRequestId(), reqID)
	}
	if detail.GetTraceId() != traceID {
		return fmt.Errorf("security %s: ErrorDetail.trace_id %q != header %q", label, detail.GetTraceId(), traceID)
	}
	return nil
}

func verifyConnectFieldViolations(violations []*commonv1.FieldViolation, check ConnectViolationCheck) error {
	if len(violations) == 0 {
		return fmt.Errorf("security %s: ErrorDetail.field_violations is empty", check.Label)
	}
	matched := check.Field == "" && check.ViolationCode == ""
	for _, v := range violations {
		if strings.TrimSpace(v.GetField()) == "" || strings.TrimSpace(v.GetCode()) == "" {
			return fmt.Errorf("security %s: ErrorDetail contains malformed FieldViolation %+v", check.Label, v)
		}
		fieldOK := check.Field == "" || v.GetField() == check.Field
		codeOK := check.ViolationCode == "" || v.GetCode() == check.ViolationCode
		if fieldOK && codeOK {
			matched = true
		}
	}
	if !matched {
		return fmt.Errorf("security %s: field_violations missing (%q, %q): %+v",
			check.Label, check.Field, check.ViolationCode, violations)
	}
	return nil
}

func validateProblemBody(problem httpkit.ProblemDetail, check ProblemDetailCheck, reqID, traceID string) error {
	if problem.Status != check.Status {
		return fmt.Errorf("security %s: ProblemDetail.status = %d, want %d", check.Label, problem.Status, check.Status)
	}
	if strings.TrimSpace(problem.Title) == "" {
		return fmt.Errorf("security %s: ProblemDetail.title is empty", check.Label)
	}
	if !strings.HasPrefix(problem.Type, ProblemTypePrefix) {
		return fmt.Errorf("security %s: ProblemDetail.type = %q, want prefix %q", check.Label, problem.Type, ProblemTypePrefix)
	}
	if check.Code != "" {
		wantType := ProblemTypePrefix + check.Code
		if problem.Code != check.Code || problem.Type != wantType {
			return fmt.Errorf("security %s: ProblemDetail (type=%q, code=%q), want (%q, %q)",
				check.Label, problem.Type, problem.Code, wantType, check.Code)
		}
	}
	wantInstance := ProblemInstancePrefix + reqID
	if problem.Instance != wantInstance {
		return fmt.Errorf("security %s: ProblemDetail.instance = %q, want %q", check.Label, problem.Instance, wantInstance)
	}
	if problem.RequestID != reqID {
		return fmt.Errorf("security %s: ProblemDetail.request_id %q != header %q", check.Label, problem.RequestID, reqID)
	}
	if problem.TraceID != traceID {
		return fmt.Errorf("security %s: ProblemDetail.trace_id %q != header %q", check.Label, problem.TraceID, traceID)
	}
	return nil
}

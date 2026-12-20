package apperr_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func TestAppErrWrapAndAsType(t *testing.T) {
	t.Parallel()

	rootCause := errors.New("pq: duplicate key value violates unique constraint")
	err := apperr.Wrap(rootCause, apperr.KindConflict, "iam.email_taken", "email already registered").
		WithField("field", "email").
		WithRetryable(false).
		WithViolation("email", "unique", "email is already in use")

	if !errors.Is(err, rootCause) {
		t.Fatalf("expected errors.Is to match wrapped cause")
	}

	got, ok := errors.AsType[*apperr.Error](err)
	if !ok {
		t.Fatalf("expected errors.AsType[*apperr.Error] to succeed")
	}
	if got.Kind.HTTPStatus() != http.StatusConflict {
		t.Fatalf("got status %d, want 409", got.Kind.HTTPStatus())
	}
	if got.Code != "iam.email_taken" {
		t.Fatalf("code = %q, want iam.email_taken", got.Code)
	}
	if strings.Contains(got.Message, "duplicate key value") {
		t.Fatalf("client message leaked internal details: %q", got.Message)
	}
	if got.Fields["field"] != "email" {
		t.Fatalf("missing structured field: %#v", got.Fields)
	}
	if len(got.Violations) != 1 || got.Violations[0].Field != "email" {
		t.Fatalf("missing field violation: %#v", got.Violations)
	}
}

func TestKindParityAndResolveEnvelope(t *testing.T) {
	t.Parallel()

	if apperr.KindDependency.HTTPStatus() != http.StatusServiceUnavailable {
		t.Fatalf("KindDependency.HTTPStatus() = %d, want 503", apperr.KindDependency.HTTPStatus())
	}
	if apperr.KindSoftLocked.HTTPStatus() != http.StatusPaymentRequired || apperr.KindSoftLocked.String() != "soft_locked" {
		t.Fatalf("unexpected KindSoftLocked: status=%d str=%q", apperr.KindSoftLocked.HTTPStatus(), apperr.KindSoftLocked.String())
	}
	if apperr.KindPrecondition.HTTPStatus() != http.StatusConflict || apperr.KindPrecondition.String() != "failed_precondition" {
		t.Fatalf("unexpected KindPrecondition: status=%d str=%q", apperr.KindPrecondition.HTTPStatus(), apperr.KindPrecondition.String())
	}
	preEnv := apperr.Resolve(apperr.New(apperr.KindPrecondition, "", ""), "req-pre", "trace-pre")
	if preEnv.HTTPStatus != http.StatusConflict || preEnv.Kind != apperr.KindPrecondition || preEnv.Code != "failed_precondition" {
		t.Fatalf("unexpected default KindPrecondition envelope: %+v", preEnv)
	}

	rateErr := apperr.New(apperr.KindRateLimited, "iam.rate_limited", "too many requests").
		WithRetryAfter(1200 * time.Millisecond).
		WithViolations(apperr.FieldViolation{Field: "email", Code: "throttled", Description: "wait before retrying"})
	env := apperr.Resolve(rateErr, "req-1", "trace-1")
	if env.HTTPStatus != http.StatusTooManyRequests || !env.Retryable || env.RetryAfterMs != 1200 || env.RetryAfterSecondsHeader != "2" {
		t.Fatalf("unexpected rate limited envelope: %+v", env)
	}
	if env.RequestID != "req-1" || env.TraceID != "trace-1" || len(env.FieldViolations) != 1 {
		t.Fatalf("unexpected metadata on envelope: %+v", env)
	}

	maxErr := &http.MaxBytesError{Limit: 1024}
	maxEnv := apperr.Resolve(maxErr, "req-2", "trace-2")
	if maxEnv.HTTPStatus != http.StatusRequestEntityTooLarge || maxEnv.Kind != apperr.KindResourceExhausted || maxEnv.Code != "http.payload_too_large" {
		t.Fatalf("unexpected MaxBytesError envelope: %+v", maxEnv)
	}

	cancelEnv := apperr.Resolve(context.Canceled, "req-3", "")
	if cancelEnv.Kind != apperr.KindCanceled || cancelEnv.Code != "rpc.canceled" {
		t.Fatalf("unexpected Canceled envelope: %+v", cancelEnv)
	}

	timeoutEnv := apperr.Resolve(context.DeadlineExceeded, "req-4", "")
	if timeoutEnv.Kind != apperr.KindTimeout || timeoutEnv.Code != "rpc.deadline_exceeded" || timeoutEnv.HTTPStatus != http.StatusGatewayTimeout {
		t.Fatalf("unexpected DeadlineExceeded envelope: %+v", timeoutEnv)
	}

	unkEnv := apperr.Resolve(errors.New("secret postgres host 10.0.0.5 down"), "req-5", "trace-5")
	if unkEnv.HTTPStatus != http.StatusInternalServerError || unkEnv.Code != "internal_error" || unkEnv.Message != "internal server error" {
		t.Fatalf("unexpected unknown envelope: %+v", unkEnv)
	}
	if strings.Contains(unkEnv.Message, "10.0.0.5") || !strings.Contains(unkEnv.InternalError, "10.0.0.5") {
		t.Fatalf("expected sanitized message and captured InternalError, got %+v", unkEnv)
	}
}

func TestOriginPCsCaptureAndPreservation(t *testing.T) {
	t.Parallel()

	nonCaptureKinds := []apperr.Kind{
		apperr.KindInvalidInput,
		apperr.KindUnauthenticated,
		apperr.KindPermissionDenied,
		apperr.KindNotFound,
		apperr.KindConflict,
		apperr.KindPrecondition,
		apperr.KindRateLimited,
		apperr.KindResourceExhausted,
		apperr.KindSoftLocked,
		apperr.KindCanceled,
		apperr.KindTimeout,
	}
	for _, k := range nonCaptureKinds {
		if pcs := apperr.New(k, "test.code", "msg").OriginPCs(); len(pcs) != 0 {
			t.Fatalf("expected 0 origin PCs for kind %s New, got %d", k, len(pcs))
		}
		if pcs := apperr.Wrap(errors.New("cause"), k, "test.code", "msg").OriginPCs(); len(pcs) != 0 {
			t.Fatalf("expected 0 origin PCs for kind %s Wrap, got %d", k, len(pcs))
		}
	}

	var nilErr *apperr.Error
	if pcs := nilErr.OriginPCs(); len(pcs) != 0 {
		t.Fatalf("expected nil OriginPCs on nil *Error, got %v", pcs)
	}
	if formatted := apperr.FormatStackFrames(nil); formatted != "" {
		t.Fatalf("expected empty formatted stack for nil PCs, got %q", formatted)
	}

	internalErr, expectedLine := constructInternalOriginError()
	mutated := internalErr.WithField("k", "v").WithRetryable(true).WithRetryAfter(time.Second)
	pcs := mutated.OriginPCs()
	if len(pcs) == 0 {
		t.Fatal("expected captured origin PCs for KindInternal")
	}
	frame0, _ := runtime.CallersFrames(pcs).Next()
	if !strings.HasSuffix(frame0.Function, ".constructInternalOriginError") {
		t.Fatalf("frame0.Function = %q, want suffix .constructInternalOriginError", frame0.Function)
	}
	if frame0.Line != expectedLine {
		t.Fatalf("frame0.Line = %d, want %d", frame0.Line, expectedLine)
	}
	if strings.Contains(frame0.Function, "kernel/apperr.") {
		t.Fatalf("frame0 leaked apperr internal frame: %q", frame0.Function)
	}

	formatted := apperr.FormatStackFrames(pcs)
	if !strings.Contains(formatted, "constructInternalOriginError") {
		t.Fatalf("FormatStackFrames missing origin function: %q", formatted)
	}

	depErr, depLine := constructDependencyOriginError()
	wrappedMiddle := fmt.Errorf("middle context: %w", depErr)
	reWrapped := apperr.Wrap(wrappedMiddle, apperr.KindInternal, "outer.code", "outer safe msg")
	reWrappedFrame0, _ := runtime.CallersFrames(reWrapped.OriginPCs()).Next()
	if !strings.HasSuffix(reWrappedFrame0.Function, ".constructDependencyOriginError") || reWrappedFrame0.Line != depLine {
		t.Fatalf("re-wrapping overwrote inner origin frame: got %s:%d, want constructDependencyOriginError:%d",
			reWrappedFrame0.Function, reWrappedFrame0.Line, depLine)
	}

	inputErr := apperr.New(apperr.KindInvalidInput, "bad.input", "bad input")
	escalated := apperr.Wrap(inputErr, apperr.KindInternal, "escalated", "escalated failure")
	escFrame0, _ := runtime.CallersFrames(escalated.OriginPCs()).Next()
	if !strings.HasSuffix(escFrame0.Function, ".TestOriginPCsCaptureAndPreservation") {
		t.Fatalf("escalated frame0.Function = %q, want TestOriginPCsCaptureAndPreservation", escFrame0.Function)
	}
}

func constructInternalOriginError() (*apperr.Error, int) {
	line := nextCallerLine()
	return apperr.New(apperr.KindInternal, "internal.fail", "internal failure"), line
}

func constructDependencyOriginError() (*apperr.Error, int) {
	line := nextCallerLine()
	return apperr.Wrap(errors.New("upstream down"), apperr.KindDependency, "dep.down", "upstream unavailable"), line
}

func nextCallerLine() int {
	var pcs [1]uintptr
	if runtime.Callers(2, pcs[:]) == 0 {
		return 0
	}
	frame, _ := runtime.CallersFrames(pcs[:]).Next()
	return frame.Line + 1
}

func TestFieldErrorAndParamsDeepCopy(t *testing.T) {
	t.Parallel()

	params := map[string]string{"min": "4"}
	err := apperr.FieldErrorWithParams("auth.invalid_audit_reason", "reason is too short", "reason", apperr.ViolationMinLength, "must be at least 4 characters", params)
	params["min"] = "999"

	if err.Kind != apperr.KindInvalidInput || err.Code != "auth.invalid_audit_reason" {
		t.Fatalf("unexpected FieldErrorWithParams: %+v", err)
	}
	if len(err.Violations) != 1 || err.Violations[0].Field != "reason" || err.Violations[0].Code != apperr.ViolationMinLength || err.Violations[0].Params["min"] != "4" {
		t.Fatalf("unexpected violation after mutating caller params: %+v", err.Violations)
	}

	cloned := err.WithViolationParams("target_id", apperr.ViolationRequired, "target_id is required", map[string]string{"scope": "staff"})
	cloned.Violations[0].Params["min"] = "777"
	if err.Violations[0].Params["min"] != "4" {
		t.Fatalf("WithViolationParams mutated original Params map: %+v", err.Violations)
	}

	env := apperr.Resolve(err, "req-1", "trace-1")
	env.FieldViolations[0].Params["min"] = "888"
	if err.Violations[0].Params["min"] != "4" {
		t.Fatalf("Resolve mutated original Params map: %+v", err.Violations)
	}

	cause := errors.New("bad uuid syntax")
	wrapped := apperr.WrapFieldError(cause, "iam.invalid_input", "valid tenant_id is required", "tenant_id", apperr.ViolationInvalidFormat, "must be a valid tenant ID")
	if !errors.Is(wrapped, cause) || len(wrapped.Violations) != 1 || wrapped.Violations[0].Field != "tenant_id" {
		t.Fatalf("unexpected WrapFieldError: %+v", wrapped)
	}
}

func TestValidatorAccumulatesMultipleViolations(t *testing.T) {
	t.Parallel()

	var nilVal *apperr.Validator
	if nilVal.HasErrors() || nilVal.Violations() != nil || nilVal.Err() != nil {
		t.Fatalf("nil Validator must be a safe no-op")
	}

	empty := apperr.NewValidator("item.invalid_input", "invalid item")
	if empty.HasErrors() || empty.Err() != nil || empty.Violations() != nil {
		t.Fatalf("empty Validator must return nil error")
	}

	params := map[string]string{"max": "120"}
	v := apperr.NewValidator("item.invalid_input", "invalid item").
		Add("tenant_id", apperr.ViolationRequired, "tenant_id is required").
		AddWithParams("name", apperr.ViolationMaxLength, "name exceeds maximum length", params)
	params["max"] = "1"

	if !v.HasErrors() {
		t.Fatal("expected HasErrors() == true")
	}
	snap := v.Violations()
	if len(snap) != 2 || snap[1].Params["max"] != "120" {
		t.Fatalf("unexpected Violations() snapshot: %+v", snap)
	}
	snap[1].Params["max"] = "0"

	gotErr := v.Err()
	ae, ok := errors.AsType[*apperr.Error](gotErr)
	if !ok {
		t.Fatalf("expected *apperr.Error, got %T", gotErr)
	}
	if ae.Kind != apperr.KindInvalidInput || ae.Code != "item.invalid_input" || len(ae.Violations) != 2 {
		t.Fatalf("unexpected Validator.Err(): %+v", ae)
	}
	if ae.Violations[0].Field != "tenant_id" || ae.Violations[1].Field != "name" || ae.Violations[1].Params["max"] != "120" {
		t.Fatalf("unexpected Validator violations: %+v", ae.Violations)
	}
}

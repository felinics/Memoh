// Package apperrtest provides concise assertion helpers for structured apperr.Error checks in tests.
package apperrtest

import (
	"errors"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// RequireError asserts that err unwraps to *apperr.Error matching wantKind and (when non-empty) wantCode,
// returning the matched *apperr.Error for further inspection.
func RequireError(tb testing.TB, err error, wantKind apperr.Kind, wantCode string) *apperr.Error {
	tb.Helper()
	if err == nil {
		tb.Fatalf("apperrtest: expected *apperr.Error (kind=%s code=%q), got nil", wantKind, wantCode)
	}
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok {
		tb.Fatalf("apperrtest: expected *apperr.Error (kind=%s code=%q), got %T (%v)", wantKind, wantCode, err, err)
	}
	if ae.Kind != wantKind {
		tb.Fatalf("apperrtest: error Kind = %s, want %s (code=%q msg=%q)", ae.Kind, wantKind, ae.Code, ae.Message)
	}
	if wantCode != "" && ae.Code != wantCode {
		tb.Fatalf("apperrtest: error Code = %q, want %q (kind=%s msg=%q)", ae.Code, wantCode, ae.Kind, ae.Message)
	}
	return ae
}

// RequireCode asserts that err unwraps to *apperr.Error with Code equal to wantCode,
// returning the matched *apperr.Error for further inspection.
func RequireCode(tb testing.TB, err error, wantCode string) *apperr.Error {
	tb.Helper()
	if err == nil {
		tb.Fatalf("apperrtest: expected *apperr.Error (code=%q), got nil", wantCode)
	}
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok {
		tb.Fatalf("apperrtest: expected *apperr.Error (code=%q), got %T (%v)", wantCode, err, err)
	}
	if ae.Code != wantCode {
		tb.Fatalf("apperrtest: error Code = %q, want %q (kind=%s msg=%q)", ae.Code, wantCode, ae.Kind, ae.Message)
	}
	return ae
}

// RequireKind asserts that err unwraps to *apperr.Error with Kind equal to wantKind,
// returning the matched *apperr.Error for further inspection.
func RequireKind(tb testing.TB, err error, wantKind apperr.Kind) *apperr.Error {
	tb.Helper()
	if err == nil {
		tb.Fatalf("apperrtest: expected *apperr.Error (kind=%s), got nil", wantKind)
	}
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok {
		tb.Fatalf("apperrtest: expected *apperr.Error (kind=%s), got %T (%v)", wantKind, err, err)
	}
	if ae.Kind != wantKind {
		tb.Fatalf("apperrtest: error Kind = %s, want %s (code=%q msg=%q)", ae.Kind, wantKind, ae.Code, ae.Message)
	}
	return ae
}

// RequireViolation asserts that err unwraps to *apperr.Error containing a FieldViolation matching wantField
// and (when non-empty) wantViolationCode, returning the matched FieldViolation for further inspection.
func RequireViolation(tb testing.TB, err error, wantField, wantViolationCode string) apperr.FieldViolation {
	tb.Helper()
	ae := requireAppErr(tb, err)
	for _, v := range ae.Violations {
		if v.Field == wantField && (wantViolationCode == "" || v.Code == wantViolationCode) {
			return v
		}
	}
	tb.Fatalf("apperrtest: expected FieldViolation (field=%q code=%q), got %+v (err=%q)", wantField, wantViolationCode, ae.Violations, ae.Code)
	return apperr.FieldViolation{}
}

// RequireViolationWithParam asserts that err unwraps to *apperr.Error containing a FieldViolation matching
// wantField, wantViolationCode, and Params[paramKey] == wantVal.
func RequireViolationWithParam(tb testing.TB, err error, wantField, wantViolationCode, paramKey, wantVal string) apperr.FieldViolation {
	tb.Helper()
	v := RequireViolation(tb, err, wantField, wantViolationCode)
	if got, ok := v.Params[paramKey]; !ok || got != wantVal {
		tb.Fatalf("apperrtest: FieldViolation(%q, %q) param %q = %q (ok=%v), want %q", wantField, wantViolationCode, paramKey, got, ok, wantVal)
	}
	return v
}

// RequireViolations asserts that err unwraps to *apperr.Error carrying at least wantCount FieldViolations,
// returning the full slice for inspection.
func RequireViolations(tb testing.TB, err error, wantCount int) []apperr.FieldViolation {
	tb.Helper()
	ae := requireAppErr(tb, err)
	if len(ae.Violations) < wantCount {
		tb.Fatalf("apperrtest: expected at least %d FieldViolation(s), got %d (%+v)", wantCount, len(ae.Violations), ae.Violations)
	}
	return ae.Violations
}

func requireAppErr(tb testing.TB, err error) *apperr.Error {
	tb.Helper()
	if err == nil {
		tb.Fatalf("apperrtest: expected *apperr.Error, got nil")
	}
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok {
		tb.Fatalf("apperrtest: expected *apperr.Error, got %T (%v)", err, err)
	}
	return ae
}

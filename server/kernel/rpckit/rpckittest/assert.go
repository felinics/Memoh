package rpckittest

import (
	"errors"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

// RequireCode asserts that err unwraps to a *connect.Error matching wantCode and, when
// wantDetailCode is non-empty, carrying a memoh.common.v1.ErrorDetail with code wantDetailCode.
func RequireCode(tb testing.TB, err error, wantCode connect.Code, wantDetailCode string) {
	tb.Helper()
	if err == nil {
		tb.Fatalf("rpckittest: expected *connect.Error (code=%v detail=%q), got nil", wantCode, wantDetailCode)
	}
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok {
		tb.Fatalf("rpckittest: expected *connect.Error (code=%v detail=%q), got %T (%v)", wantCode, wantDetailCode, err, err)
	}
	if ce.Code() != wantCode {
		tb.Fatalf("rpckittest: connect code = %v, want %v: %v", ce.Code(), wantCode, ce)
	}
	if wantDetailCode == "" {
		return
	}
	detail, ok := rpckit.ExtractErrorDetail(ce)
	if !ok || detail.GetCode() != wantDetailCode {
		tb.Fatalf("rpckittest: error detail code = %q (present=%v), want %q: %v", detail.GetCode(), ok, wantDetailCode, ce)
	}
}

// Must fails the test when err is non-nil or resp is nil, and otherwise returns resp.
func Must[T any](tb testing.TB, resp *T, err error) *T {
	tb.Helper()
	if err != nil {
		tb.Fatalf("rpckittest: unexpected RPC error (%T): %v", resp, err)
	}
	if resp == nil {
		tb.Fatalf("rpckittest: unexpected nil Connect response (%T)", resp)
	}
	return resp
}

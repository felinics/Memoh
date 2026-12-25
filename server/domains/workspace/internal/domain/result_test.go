package domain_test

import (
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestValidateResultRejectsWhatCannotBeStored(t *testing.T) {
	t.Parallel()
	negative := int64(-1)
	for name, result := range map[string]domain.TerminalResult{
		"timeout with exit code": {Result: domain.ResultTimeout, ExitCode: new(int32)},
		"unknown result":         {Result: "unknown"},
		"start_failed, blank":    {Result: domain.ResultStartFailed, FailureReason: " "},
		"NUL in signal":          {Result: domain.ResultExit, Signal: "a\x00b"},
		"NUL in reason":          {Result: domain.ResultStartFailed, FailureReason: "a\x00b"},
		"negative offset":        {Result: domain.ResultExit, StderrOffset: &negative},
		"start_failed, offsets":  {Result: domain.ResultStartFailed, FailureReason: "other", StdoutOffset: new(int64)},
		"revoked, offsets":       {Result: domain.Result("revoked"), StdoutOffset: new(int64)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_ = apperrtest.RequireCode(t, domain.ValidateResult(result), public.CodeInvalidInput)
		})
	}
	if err := domain.ValidateResult(domain.TerminalResult{Result: domain.ResultExit, ExitCode: new(int32), StdoutOffset: new(int64), StderrOffset: new(int64)}); err != nil {
		t.Fatalf("a complete exit was rejected: %v", err)
	}
}

func TestStoresEventRequiresTheEventIDAndTheSameContent(t *testing.T) {
	t.Parallel()
	result := domain.TerminalResult{Result: domain.ResultExit, ExitCode: new(int32)}
	stored := domain.Terminal{Result: &result, FinalEventID: "event"}
	if !domain.StoresEvent(stored, "event", domain.TerminalResult{Result: domain.ResultExit, ExitCode: new(int32)}) {
		t.Fatal("the stored event was not recognized")
	}
	if domain.StoresEvent(stored, "other", result) || domain.StoresEvent(stored, "event", domain.TerminalResult{Result: domain.ResultExit}) {
		t.Fatal("another event was taken for the stored one")
	}
	if domain.StoresEvent(domain.Terminal{Result: &result}, "", result) || domain.StoresEvent(domain.Terminal{}, "event", result) {
		t.Fatal("a result without an event was taken for a stored event")
	}
}

func TestTerminalResultKinds(t *testing.T) {
	for _, result := range []domain.Result{domain.ResultExit, domain.ResultStartFailed, domain.ResultKill, domain.ResultTimeout, domain.ResultDied, domain.ResultLost, domain.ResultCanceled} {
		if !domain.ValidResult(result) {
			t.Errorf("result %q rejected", result)
		}
	}
	if domain.ValidResult(domain.Result("revoked")) {
		t.Fatal("access revocation accepted as an exit")
	}
	if domain.ValidResult(domain.Result("unknown")) {
		t.Fatal("unknown result accepted")
	}
}

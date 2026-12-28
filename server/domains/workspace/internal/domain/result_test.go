package domain_test

import (
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestValidateResultRejectsWhatCannotBeStored(t *testing.T) {
	t.Parallel()
	negative := int64(-1)
	for name, result := range map[string]domain.ExecutionResult{
		"timeout with exit code": {Result: domain.ResultTimeout, ExitCode: new(int32)},
		"unknown result":         {Result: "unknown"},
		"start_failed, blank":    {Result: domain.ResultStartFailed, FailureReason: " "},
		"NUL in signal":          {Result: domain.ResultExit, Signal: "a\x00b"},
		"NUL in reason":          {Result: domain.ResultStartFailed, FailureReason: "a\x00b"},
		"negative offset":        {Result: domain.ResultExit, StdoutOffset: &negative},
		"start_failed, offsets":  {Result: domain.ResultStartFailed, FailureReason: "other", StdoutOffset: new(int64)},
		"revoked, offsets":       {Result: domain.Result("revoked"), StdoutOffset: new(int64)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_ = apperrtest.RequireCode(t, domain.ValidateResult(result), public.CodeInvalidInput)
		})
	}
	if err := domain.ValidateResult(domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32), StdoutOffset: new(int64)}); err != nil {
		t.Fatalf("a complete exit was rejected: %v", err)
	}
}

func TestLateResultMustMatchTheLostExecution(t *testing.T) {
	t.Parallel()
	lost := domain.Execution{
		ID: domain.NewExecutionID(), TenantID: uuid.NewV7(), WorkspaceID: public.NewWorkspaceID(),
		CredentialID: domain.NewCredentialID(), BootSequence: 1, SpawnMayHaveBeenSent: true,
		Result: &domain.ExecutionResult{Result: domain.ResultLost},
	}
	report := domain.RecordExitInput{
		TenantID: lost.TenantID, CredentialID: lost.CredentialID, BootSequence: lost.BootSequence,
		ExecutionID: domain.NewExecutionID(), EventID: "exit", Result: domain.ExecutionResult{Result: domain.ResultExit},
	}
	if lost.CanConfirmLoss(report) {
		t.Fatal("another execution on the same boot corrected the loss")
	}
	report.ExecutionID = lost.ID
	if !lost.CanConfirmLoss(report) {
		t.Fatal("the original execution could not correct the loss")
	}
}

func TestStoresEventRequiresTheEventIDAndTheSameContent(t *testing.T) {
	t.Parallel()
	result := domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32)}
	stored := domain.Execution{Result: &result, FinalEventID: "event"}
	if !domain.StoresEvent(stored, "event", domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32)}) {
		t.Fatal("the stored event was not recognized")
	}
	if domain.StoresEvent(stored, "other", result) || domain.StoresEvent(stored, "event", domain.ExecutionResult{Result: domain.ResultExit}) {
		t.Fatal("another event was taken for the stored one")
	}
	if domain.StoresEvent(domain.Execution{Result: &result}, "", result) || domain.StoresEvent(domain.Execution{}, "event", result) {
		t.Fatal("a result without an event was taken for a stored event")
	}
}

func TestExecutionResultKinds(t *testing.T) {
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

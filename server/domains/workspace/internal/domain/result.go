package domain

import (
	"strings"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func ValidResult(r Result) bool {
	switch r {
	case ResultExit, ResultStartFailed, ResultKill, ResultTimeout, ResultDied, ResultLost, ResultCanceled:
		return true
	}
	return false
}

// ValidateResult rejects results that can never be stored, so that a caller
// can tell them from results that could not be stored this time.
func ValidateResult(r ExecutionResult) error {
	if !ValidResult(r.Result) {
		return apperr.FieldError(public.CodeInvalidInput, "invalid execution result", "result", apperr.ViolationInvalidEnum, "must be a supported execution result")
	}
	if r.Result == ResultStartFailed && strings.TrimSpace(r.FailureReason) == "" {
		return apperr.FieldError(public.CodeInvalidInput, "start_failed requires a reason", "failure_reason", apperr.ViolationRequired, "failure_reason is required")
	}
	hasExitOrFailure := r.ExitCode != nil || r.Signal != "" || r.FailureReason != ""
	if r.Result == ResultTimeout && hasExitOrFailure {
		return apperr.FieldError(public.CodeInvalidInput, "timeout cannot include an exit status or start failure", "result", apperr.ViolationInvalidFormat, "unexpected fields for timeout")
	}
	if r.Result == ResultLost && hasExitOrFailure {
		return apperr.FieldError(public.CodeInvalidInput, "missing evidence cannot establish an exit or start failure", "result", apperr.ViolationInvalidFormat, "unexpected fields for lost")
	}
	if strings.ContainsRune(r.Signal, 0) || strings.ContainsRune(r.FailureReason, 0) {
		return apperr.FieldError(public.CodeInvalidInput, "result text contains NUL", "result", apperr.ViolationInvalidCharacters, "signal and failure_reason must not contain NUL")
	}
	return validateResultOffsets(r)
}

func validateResultOffsets(r ExecutionResult) error {
	if r.StdoutOffset == nil {
		return nil
	}
	if *r.StdoutOffset < 0 {
		return apperr.FieldError(public.CodeInvalidInput, "output offset must not be negative", "result", apperr.ViolationMinValue, "output offset must not be negative")
	}
	if r.Result == ResultStartFailed || r.Result == ResultLost {
		return apperr.FieldError(public.CodeInvalidInput, "result has no output offset", "result", apperr.ViolationInvalidFormat, "output offset is not allowed for this result")
	}
	return nil
}

// CanConfirmLoss checks that a final event matches the original dispatch
// and boot, not the replacement that prompted reconciliation.
func (t Execution) CanConfirmLoss(in RecordExitInput) bool {
	return t.Result != nil && t.Result.Result == ResultLost && t.FinalEventID == "" &&
		t.SpawnMayHaveBeenSent && t.AccessRevokedAt == nil &&
		t.TenantID == in.TenantID && t.ID == in.ExecutionID && t.CredentialID == in.CredentialID &&
		in.BootSequence != 0 && t.BootSequence == in.BootSequence &&
		in.EventID != "" && in.Result.Result != ResultLost
}

// StoresEvent matches the saved event ID and outcome for this execution.
// The server's recording time is not part of the daemon event.
func StoresEvent(execution Execution, eventID string, result ExecutionResult) bool {
	stored := execution.Result
	return stored != nil && eventID != "" && execution.FinalEventID == eventID &&
		stored.Result == result.Result && stored.Signal == result.Signal && stored.FailureReason == result.FailureReason &&
		equalValue(stored.ExitCode, result.ExitCode) &&
		equalValue(stored.StdoutOffset, result.StdoutOffset) &&
		stored.OutputMayBeIncomplete == result.OutputMayBeIncomplete
}

func equalValue[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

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
func ValidateResult(r TerminalResult) error {
	if !ValidResult(r.Result) {
		return apperr.FieldError(public.CodeInvalidInput, "invalid terminal result", "result", apperr.ViolationInvalidEnum, "must be a supported terminal result")
	}
	if r.Result == ResultStartFailed && strings.TrimSpace(r.FailureReason) == "" {
		return apperr.FieldError(public.CodeInvalidInput, "start_failed requires a reason", "failure_reason", apperr.ViolationRequired, "failure_reason is required")
	}
	if r.Result == ResultTimeout && (r.ExitCode != nil || r.Signal != "" || r.FailureReason != "") {
		return apperr.FieldError(public.CodeInvalidInput, "timeout cannot include an exit status or start failure", "result", apperr.ViolationInvalidFormat, "unexpected fields for timeout")
	}
	// PostgreSQL text cannot hold NUL.
	if strings.ContainsRune(r.Signal, 0) || strings.ContainsRune(r.FailureReason, 0) {
		return apperr.FieldError(public.CodeInvalidInput, "result text contains NUL", "result", apperr.ViolationInvalidCharacters, "signal and failure_reason must not contain NUL")
	}
	for _, offset := range []*int64{r.StdoutOffset, r.StderrOffset} {
		if offset == nil {
			continue
		}
		if *offset < 0 {
			return apperr.FieldError(public.CodeInvalidInput, "output offsets must not be negative", "result", apperr.ViolationMinValue, "output offsets must not be negative")
		}
		switch r.Result {
		case ResultStartFailed, ResultLost:
			return apperr.FieldError(public.CodeInvalidInput, "result has no output offsets", "result", apperr.ViolationInvalidFormat, "output offsets are not allowed for this result")
		case ResultExit, ResultKill, ResultTimeout, ResultDied, ResultCanceled:
		}
	}
	return nil
}

// StoresEvent reports whether the result of terminal came from the daemon
// event eventID and has the content of result. The time the server stored it
// is not part of the event.
func StoresEvent(terminal Terminal, eventID string, result TerminalResult) bool {
	stored := terminal.Result
	return stored != nil && eventID != "" && terminal.FinalEventID == eventID &&
		stored.Result == result.Result && stored.Signal == result.Signal && stored.FailureReason == result.FailureReason &&
		equalValue(stored.ExitCode, result.ExitCode) &&
		equalValue(stored.StdoutOffset, result.StdoutOffset) && equalValue(stored.StderrOffset, result.StderrOffset) &&
		stored.OutputMayBeIncomplete == result.OutputMayBeIncomplete
}

func equalValue[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

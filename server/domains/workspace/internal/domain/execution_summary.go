package domain

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	exitKindUnknown     = "unknown"
	maxExecutionNameLen = 120
)

// ExecutionSummary contains retained evidence only. Running means the daemon
// confirmed startup, not that the process is still alive.
type ExecutionSummary struct {
	ID                string
	WorkspaceID       public.WorkspaceID
	DisplayName       string
	InitiatorID       string
	CreatedAt         time.Time
	Phase             public.ExecutionPhase
	AccessRevoked     bool
	FinishedAt        *time.Time
	ExitCode          *int32
	Signal            string
	ExitKind          string
	TerminationReason string
}

// ExecutionEvidence projects an attempt without its command, output or failure message.
type ExecutionEvidence struct {
	ID             ExecutionID
	WorkspaceID    public.WorkspaceID
	CreatedAt      time.Time
	DisplayName    string
	Initiator      uuid.UUID
	InitiatorType  string
	MayHaveSent    bool
	StartConfirmed bool
	AccessRevoked  bool
	Result         Result
	FinishedAt     *time.Time
	LostAt         *time.Time
	ExitCode       *int32
	Signal         string
}

// ExecutionDisplayName accepts only the caller's public label. Check the raw
// input first so trimming cannot hide controls or an overlong value.
func ExecutionDisplayName(raw string) (string, error) {
	if utf8.RuneCountInString(raw) > maxExecutionNameLen {
		return "", apperr.FieldError(public.CodeInvalidInput, "display name is too long", "display_name", apperr.ViolationMaxLength, "use at most 120 Unicode code points")
	}
	if !utf8.ValidString(raw) || strings.IndexFunc(raw, func(r rune) bool {
		return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
	}) >= 0 {
		return "", apperr.FieldError(public.CodeInvalidInput, "invalid display name", "display_name", apperr.ViolationInvalidCharacters, "use UTF-8 without control characters or line separators")
	}
	return strings.TrimSpace(raw), nil
}

func (e ExecutionEvidence) Summary() ExecutionSummary {
	s := ExecutionSummary{
		ID: e.ID.String(), WorkspaceID: e.WorkspaceID, CreatedAt: e.CreatedAt,
		DisplayName: e.DisplayName, AccessRevoked: e.AccessRevoked,
	}
	// A machine principal identifies the credential, not its owner or issuer.
	if e.InitiatorType == "customer" {
		s.InitiatorID = iampub.FormatUserID(e.Initiator)
	}
	switch {
	case e.Result == ResultLost, e.AccessRevoked:
		// The loss timestamp starts retention; it is not an exit time.
		s.Phase, s.ExitKind = public.ExecutionPhaseOutcomeUnknown, exitKindUnknown
	case e.FinishedAt != nil:
		s.Phase, s.FinishedAt = public.ExecutionPhaseFinished, e.FinishedAt
		s.setOutcome(e)
	case e.StartConfirmed:
		s.Phase = public.ExecutionPhaseRunning
	case e.MayHaveSent:
		s.Phase = public.ExecutionPhaseStartUnconfirmed
	default:
		s.Phase = public.ExecutionPhaseRegistered
	}
	return s
}

func (s *ExecutionSummary) setOutcome(e ExecutionEvidence) {
	switch e.Result {
	case ResultStartFailed, ResultCanceled:
		s.ExitKind, s.TerminationReason = "not_started", string(e.Result)
	case ResultDied:
		s.ExitKind = "died"
	case ResultExit, ResultKill, ResultTimeout:
		if e.Result != ResultExit {
			s.TerminationReason = string(e.Result)
		}
		s.Signal, s.ExitCode = executionSignal(e.Signal), e.ExitCode
		switch {
		case e.Signal != "":
			s.ExitKind = "signal"
		case e.Result == ResultExit, e.ExitCode != nil:
			s.ExitKind = "exit"
		default:
			s.ExitKind = exitKindUnknown
		}
	default:
		s.ExitKind = exitKindUnknown
	}
}

// The daemon signal field is free text. Only disclose signal names.
func executionSignal(name string) string {
	switch name {
	case "SIGHUP", "SIGINT", "SIGQUIT", "SIGILL", "SIGTRAP", "SIGABRT", "SIGBUS", "SIGFPE",
		"SIGKILL", "SIGUSR1", "SIGSEGV", "SIGUSR2", "SIGPIPE", "SIGALRM", "SIGTERM", "SIGSTKFLT",
		"SIGCHLD", "SIGCONT", "SIGSTOP", "SIGTSTP", "SIGTTIN", "SIGTTOU", "SIGURG", "SIGXCPU",
		"SIGXFSZ", "SIGVTALRM", "SIGPROF", "SIGWINCH", "SIGIO", "SIGPWR", "SIGSYS", "SIGEMT", "SIGINFO":
		return name
	default:
		return ""
	}
}

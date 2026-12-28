package domain_test

import (
	"strings"
	"testing"
	"time"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestExecutionDisplayNameIsOptionalAndSingleLine(t *testing.T) {
	t.Parallel()
	limit := strings.Repeat("\U0001f680", 120)
	for input, want := range map[string]string{
		"": "", " \u2003": "", "  Test  build\u00a0": "Test  build", limit: limit,
	} {
		if got, err := domain.ExecutionDisplayName(input); err != nil || got != want {
			t.Fatalf("unexpected public label %q: %v", got, err)
		}
	}
	for _, input := range []string{limit + "a", " " + limit} {
		_, err := domain.ExecutionDisplayName(input)
		_ = apperrtest.RequireViolation(t, err, "display_name", apperr.ViolationMaxLength)
	}
	for _, input := range []string{"\x00", "\tbuild", "build\n", "test\rbuild", "\x1b[0m", "\x7f", "\u0085", "\u009f", "\u2028", "\u2029", "\xff"} {
		_, err := domain.ExecutionDisplayName(input)
		_ = apperrtest.RequireViolation(t, err, "display_name", apperr.ViolationInvalidCharacters)
	}
}

func TestReservedExecutionIDSurvivesStorage(t *testing.T) {
	t.Parallel()
	reserved := public.NewExecutionID()
	registered, err := domain.ParseExecutionID(reserved.String())
	if err != nil || registered != reserved {
		t.Fatalf("registration changed the reserved ID: %v, %v", registered, err)
	}
	stored := registered.UUID()
	restored := domain.ExecutionIDFromUUID(stored)
	parsed, err := public.ParseExecutionID(restored.String())
	if err != nil || parsed != reserved || public.ExecutionIDFromUUID(stored) != reserved {
		t.Fatalf("restoring the execution changed its ID: %v, %v", parsed, err)
	}
}

func TestExecutionIdentityAndProcessControlAreDistinct(t *testing.T) {
	t.Parallel()
	id, user := domain.NewExecutionID(), iampub.NewUserID()
	e := domain.ExecutionEvidence{
		ID: id, WorkspaceID: public.NewWorkspaceID(),
		DisplayName: "Build", Initiator: user.UUID(), InitiatorType: "customer", CreatedAt: time.Unix(100, 0),
	}
	s := e.Summary()
	parsed, err := domain.ParseExecutionID(s.ID)
	if err != nil || parsed != id || !strings.HasPrefix(s.ID, "exec_") || s.ID != id.String() ||
		s.WorkspaceID != e.WorkspaceID || s.DisplayName != e.DisplayName ||
		s.InitiatorID != user.String() || !s.CreatedAt.Equal(e.CreatedAt) {
		t.Fatalf("attempt lost its identity or label: %+v, %v", s, err)
	}
	for _, kind := range []string{"machine", ""} {
		e.InitiatorType = kind
		if got := e.Summary(); got.InitiatorID != "" || got.DisplayName != s.DisplayName || got.ID != s.ID {
			t.Fatalf("guessed a user or changed the attempt for initiator type %q", kind)
		}
	}
	for _, raw := range []string{
		"", "exec_00000000000000000000000000", "original", s.DisplayName, "exec_" + id.UUID().String(),
		id.UUID().String(), strings.Replace(s.ID, "exec", "trm", 1), s.WorkspaceID.String(),
	} {
		if _, parseErr := domain.ParseExecutionID(raw); parseErr == nil {
			t.Errorf("accepted %q as an execution ID", raw)
		}
	}
}

func TestExecutionWithoutConfirmedCompletion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		evidence domain.ExecutionEvidence
		phase    public.ExecutionPhase
		kind     string
	}{
		{"reserved", domain.ExecutionEvidence{}, public.ExecutionPhaseRegistered, ""},
		{"sent", domain.ExecutionEvidence{MayHaveSent: true}, public.ExecutionPhaseStartUnconfirmed, ""},
		{"confirmed", domain.ExecutionEvidence{MayHaveSent: true, StartConfirmed: true}, public.ExecutionPhaseRunning, ""},
		{"revoked", domain.ExecutionEvidence{StartConfirmed: true, AccessRevoked: true}, public.ExecutionPhaseOutcomeUnknown, "unknown"},
		{"lost", domain.ExecutionEvidence{StartConfirmed: true, Result: domain.ResultLost, FinishedAt: new(time.Unix(100, 0))}, public.ExecutionPhaseOutcomeUnknown, "unknown"},
		{"loss recorded", domain.ExecutionEvidence{Result: domain.ResultLost, LostAt: new(time.Unix(100, 0))}, public.ExecutionPhaseOutcomeUnknown, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.evidence
			e.ID = domain.NewExecutionID()
			got := e.Summary()
			if got.Phase != tc.phase || got.ExitKind != tc.kind || got.AccessRevoked != e.AccessRevoked ||
				got.FinishedAt != nil || got.TerminationReason != "" || got.Signal != "" || got.ExitCode != nil {
				t.Fatalf("summary overstated or lost execution evidence: %+v", got)
			}
		})
	}
}

func TestExecutionCompletionDoesNotInferCauseFromStopRequest(t *testing.T) {
	t.Parallel()
	finished := time.Unix(100, 0)
	for _, tc := range []struct {
		result domain.Result
		code   *int32
		signal string
		kind   string
		reason string
	}{
		{domain.ResultExit, new(int32), "", "exit", ""},
		{domain.ResultExit, new(int32(17)), "", "exit", ""},
		{domain.ResultExit, nil, "", "exit", ""},
		{domain.ResultExit, new(int32(143)), "SIGTERM", "signal", ""},
		{domain.ResultExit, nil, "SIGSEGV", "signal", ""},
		{domain.ResultKill, nil, "", "unknown", "kill"},
		{domain.ResultKill, nil, "SIGKILL", "signal", "kill"},
		{domain.ResultKill, new(int32(137)), "", "exit", "kill"},
		{domain.ResultCanceled, nil, "", "not_started", "canceled"},
		{domain.ResultDied, nil, "", "died", ""},
		{domain.ResultStartFailed, nil, "", "not_started", "start_failed"},
		{domain.ResultTimeout, nil, "", "unknown", "timeout"},
		{"unrecognized reason", nil, "", "unknown", ""},
	} {
		e := domain.ExecutionEvidence{
			ID:     domain.NewExecutionID(),
			Result: tc.result, FinishedAt: &finished, ExitCode: tc.code, Signal: tc.signal,
		}
		got := e.Summary()
		if got.Phase != public.ExecutionPhaseFinished || got.FinishedAt == nil || !got.FinishedAt.Equal(finished) || got.ExitKind != tc.kind ||
			got.TerminationReason != tc.reason || got.Signal != tc.signal ||
			(got.ExitCode == nil) != (tc.code == nil) || (tc.code != nil && *got.ExitCode != *tc.code) {
			t.Errorf("%s: incorrect final evidence: %+v", tc.result, got)
		}
	}
}

func TestExecutionSummaryDoesNotEchoFreeText(t *testing.T) {
	t.Parallel()
	e := domain.ExecutionEvidence{
		Result: domain.ResultExit, Signal: "SIGTERM: command arguments", FinishedAt: new(time.Unix(100, 0)),
	}
	got := e.Summary()
	if got.Signal != "" || got.TerminationReason != "" {
		t.Fatal("summary disclosed daemon text")
	}
	if got.ExitKind != "signal" {
		t.Fatalf("redacting the signal name changed the exit kind to %q", got.ExitKind)
	}
}

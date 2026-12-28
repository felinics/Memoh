package process

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestUnconfirmedMachineStartKeepsExecutionIDAfterExit(t *testing.T) {
	t.Parallel()
	original := TerminalRecord{
		State:    TerminalRegistered,
		TenantID: uuid.NewV7(), ID: domain.NewExecutionID(), WorkspaceID: public.NewWorkspaceID(),
		CredentialID: domain.NewCredentialID(), BootSequence: 2,
	}
	service := New(Dependencies{})
	route := shared.Route{Credential: original.CredentialID, Start: original.BootSequence, Epoch: 3, Holder: uuid.NewV4()}
	sends := 0
	record, err := service.forward(t.Context(), original, route, shared.SpawnCommand{Script: "echo hi"}, nil,
		func(_ context.Context, workspace public.WorkspaceID, job shared.ForwardedSpawn) (bool, error) {
			sends++
			if workspace != original.WorkspaceID || job.ExecutionID != original.ID || job.TenantID != original.TenantID || job.Command.Script != "echo hi" {
				t.Fatal("forwarding changed the registered attempt")
			}
			// Once claimed, a transport failure cannot prove non-delivery.
			return true, ErrNotSent
		})
	if !errors.Is(err, public.ErrOutcomeUnknown) || !record.SpawnMayHaveBeenSent || !record.SameAttempt(original.Execution) || sends != 1 {
		t.Fatal("lost or replayed an unconfirmed start", err)
	}
	start := processInfo(record, uuid.Nil(), "")
	id, err := public.ParseExecutionID(start.ExecutionID.String())
	if err != nil || id != original.ID || start.ExecutionID != original.ID || start.WorkspaceID != original.WorkspaceID || start.Outcome != nil {
		t.Fatal("unconfirmed dispatch lost its execution ID")
	}
	w := workspaceHandle{service: service, tenant: original.TenantID, id: original.WorkspaceID}
	handle, err := w.bind(record.Execution, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Detach()
	record.Result = &domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32)}
	end := processInfo(record, uuid.Nil(), "")
	if end.ProcessKey != start.ProcessKey || end.ExecutionID != handle.ExecutionID() || end.Outcome == nil || end.Outcome.ExitCode == nil || *end.Outcome.ExitCode != 0 {
		t.Fatal("late exit did not identify the same attempt")
	}
}

func TestMissingInputTargetIsNotAnUnknownWrite(t *testing.T) {
	t.Parallel()
	if outcome := mapClientInputOutcome("", public.ErrNotFound()); outcome != "failed" {
		t.Fatalf("definite refusal was classified as %q", outcome)
	}
	if outcome := mapClientInputOutcome(domain.WriteUnknown, public.ErrOutcomeUnknown); outcome != "unknown" {
		t.Fatalf("lost reply was classified as %q", outcome)
	}
}

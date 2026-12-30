package process

import (
	"context"
	"errors"
	"io"
	"testing"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

type stdinRecorder struct {
	Daemon
	writes []WriteRequest
}

func (d *stdinRecorder) WriteStdin(_ context.Context, req WriteRequest) (domain.WriteOutcome, error) {
	d.writes = append(d.writes, req)
	return domain.WriteUnknown, nil
}

func TestTerminalInputRequiresActiveStateAndOriginalBinding(t *testing.T) {
	t.Parallel()
	d := &stdinRecorder{}
	w := workspaceHandle{service: New(Dependencies{Daemon: d}), tenant: uuid.NewV7(), id: public.NewWorkspaceID(), revision: 3}
	initiator := uuid.NewV7()
	ctx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession, ActorID: initiator, TenantID: w.tenant,
	})
	base := TerminalRecord{
		State:    TerminalRunning,
		TenantID: w.tenant, WorkspaceID: w.id, ID: domain.NewExecutionID(),
		Initiator: initiator, InitiatorType: string(authctx.PlaneCustomer),
		CredentialID: domain.NewCredentialID(), BootSequence: 4,
	}
	for name, state := range map[string]TerminalState{
		"registered": TerminalRegistered,
		"finished":   TerminalFinished,
		"lost":       TerminalLost,
		"canceled":   TerminalCanceled,
	} {
		rec := base
		rec.State = state
		if err := w.sendInput(ctx, rec, []byte("x"), false, uuid.NewV7()); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("%s input = %v, want io.ErrClosedPipe", name, err)
		}
	}
	if len(d.writes) != 0 {
		t.Fatal("inactive terminal sent stdin")
	}
	writeID := uuid.NewV7()
	if err := w.sendInput(ctx, base, []byte("x"), false, writeID); !errors.Is(err, public.ErrOutcomeUnknown) {
		t.Fatalf("unconfirmed write = %v, want ErrOutcomeUnknown", err)
	}
	if len(d.writes) != 1 || string(d.writes[0].Data) != "x" || d.writes[0].WriteID != writeID {
		t.Fatalf("unexpected writes: %+v", d.writes)
	}
	if err := w.sendInput(ctx, base, nil, true, uuid.NewV7()); !errors.Is(err, public.ErrOutcomeUnknown) {
		t.Fatalf("unconfirmed end of input = %v, want ErrOutcomeUnknown", err)
	}
	if len(d.writes) != 2 || len(d.writes[1].Data) != 0 || !d.writes[1].CloseStdin || d.writes[0].CloseStdin {
		t.Fatalf("end of input was dropped or sent again: %+v", d.writes)
	}
	req := d.writes[0]
	if req.TenantID != w.tenant || req.WorkspaceID != w.id || req.AccessRevision != w.revision ||
		req.ExecutionID != base.ID || req.CredentialID != base.CredentialID || req.BootSequence != base.BootSequence {
		t.Fatalf("input changed execution binding: %+v", req)
	}
}

func TestTerminalInputBelongsToInitiatingCredential(t *testing.T) {
	t.Parallel()
	d := &stdinRecorder{}
	w := workspaceHandle{service: New(Dependencies{Daemon: d}), tenant: uuid.NewV7(), id: public.NewWorkspaceID()}
	pat := iampub.NewPersonalAccessTokenID()
	rec := TerminalRecord{
		State:    TerminalRunning,
		TenantID: w.tenant, WorkspaceID: w.id, ID: domain.NewExecutionID(),
		Initiator: pat.UUID(), InitiatorType: string(authctx.PlaneMachine),
	}
	owner := uuid.NewV7()
	for _, ac := range []authctx.AuthContext{
		{Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession, ActorID: owner},
		{Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession, ActorID: pat.UUID()},
		{Plane: authctx.PlaneMachine, CredentialKind: authctx.CredentialPAT, ActorID: owner, CredentialID: iampub.NewPersonalAccessTokenID().String()},
	} {
		ac.TenantID = w.tenant
		ctx := authctx.WithContext(t.Context(), ac)
		if !hasCode(w.sendInput(ctx, rec, []byte("x"), false, uuid.NewV7()), authctx.CodeForbidden) ||
			!hasCode(w.sendInput(ctx, rec, nil, false, uuid.NewV7()), authctx.CodeForbidden) {
			t.Fatal("another principal could write terminal stdin")
		}
	}
	if len(d.writes) != 0 {
		t.Fatal("unauthorized input reached the daemon")
	}
	ctx := authctx.WithContext(t.Context(), authctx.AuthContext{
		TenantID: w.tenant, Plane: authctx.PlaneMachine, CredentialKind: authctx.CredentialPAT, ActorID: owner, CredentialID: pat.String(),
	})
	if !errors.Is(w.sendInput(ctx, rec, []byte("x"), false, uuid.NewV7()), public.ErrOutcomeUnknown) || len(d.writes) != 1 {
		t.Fatal("initiating credential lost stdin control")
	}
}

func TestInputResultMapping(t *testing.T) {
	t.Parallel()
	if err := inputResult(t.Context(), domain.WriteOK, nil); err != nil {
		t.Fatalf("inputResult(WriteOK) = %v, want nil", err)
	}
	if err := inputResult(t.Context(), domain.WriteFailed, nil); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("inputResult(WriteFailed) = %v, want io.ErrClosedPipe", err)
	}
	if err := inputResult(t.Context(), domain.WriteUnknown, nil); !errors.Is(err, public.ErrOutcomeUnknown) {
		t.Fatalf("inputResult(WriteUnknown) = %v, want ErrOutcomeUnknown", err)
	}
}

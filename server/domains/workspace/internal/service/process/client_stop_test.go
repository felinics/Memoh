package process

import (
	"context"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type clientStopDaemon struct {
	Daemon
	kill func(context.Context, KillRequest)
}

type stopAccessTx struct {
	db.TenantTransactor
	revoked bool
}

type stopTerminals struct {
	staticTerminals
	stops int
}

func (d clientStopDaemon) Kill(ctx context.Context, req KillRequest) error {
	d.kill(ctx, req)
	return nil
}

func (tx *stopAccessTx) WithinTenantTx(context.Context, uuid.UUID, *db.TxOptions, func(context.Context, db.Tx) error) error {
	if tx.revoked {
		return shared.Forbidden()
	}
	return nil
}

func (s *stopTerminals) Stop(context.Context, uuid.UUID, public.WorkspaceID, domain.ExecutionID, string) (TerminalRecord, TerminalStopOutcome, bool, *TerminalNotification, error) {
	s.stops++
	s.rec.ToolRevoked = true
	return s.rec, StopDispatched, true, nil, nil
}

func TestStopCommittedBeforeRevocationWithholdsReceipt(t *testing.T) {
	t.Parallel()
	attempt := domain.Execution{
		TenantID: uuid.NewV7(), WorkspaceID: public.NewWorkspaceID(), ID: domain.NewExecutionID(),
		CredentialID: domain.NewCredentialID(), BootSequence: 3, SpawnMayHaveBeenSent: true,
		Initiator: uuid.NewV7(), InitiatorType: string(authctx.PlaneCustomer),
	}
	terminals := &stopTerminals{}
	terminals.rec = TerminalRecord{Execution: attempt, State: TerminalRunning}
	tx := &stopAccessTx{}
	s := processWithoutStore(true)
	s.Tx, s.Store, s.terminals = tx, &store.Store{}, terminals
	var sends int
	s.daemon = clientStopDaemon{kill: func(_ context.Context, req KillRequest) {
		if terminals.stops != 1 || !terminals.rec.ToolRevoked || req.ExecutionID != attempt.ID {
			t.Fatal("stop was not committed for the original attempt before dispatch")
		}
		sends++
		tx.revoked = true
	}}
	observer := uuid.NewV7()
	ctx := authctxtest.WithCustomer(t.Context(), observer, attempt.TenantID, public.PermUse)
	w := workspaceHandle{
		service: s, run: &domain.Run{}, id: attempt.WorkspaceID, tenant: attempt.TenantID,
		principal: observer, principalType: string(authctx.PlaneCustomer),
	}
	rec, err := w.kill(ctx, attempt, uuid.NewV7().String())
	if !hasCode(err, authctx.CodeForbidden) || !rec.ID.IsZero() {
		t.Fatal("revoked observer received a stop receipt", err)
	}
	if sends != 1 || terminals.stops != 1 || !terminals.rec.ToolRevoked {
		t.Fatal("receipt denial rolled back or replayed the committed stop")
	}
}

func TestClientStopNotifiesOnlyTheCommittedRunAfterDisconnect(t *testing.T) {
	t.Parallel()
	attempt := domain.Execution{
		TenantID: uuid.NewV7(), WorkspaceID: public.NewWorkspaceID(), ID: domain.NewExecutionID(), Initiator: uuid.NewV7(),
		CredentialID: domain.NewCredentialID(), BootSequence: 4, SpawnMayHaveBeenSent: true,
	}
	access := shared.ForwardAccess{Tenant: attempt.TenantID, Principal: attempt.Initiator, Revision: 5}
	access.Scope = domain.Caller{MemberID: attempt.Initiator, Session: true}
	want := KillRequest{
		TenantID: attempt.TenantID, WorkspaceID: attempt.WorkspaceID, ExecutionID: attempt.ID,
		CredentialID: attempt.CredentialID, BootSequence: attempt.BootSequence,
	}
	var grantActive func() bool
	d := clientStopDaemon{kill: func(ctx context.Context, req KillRequest) {
		original := req
		original.client = nil
		if grantActive != nil || original != want || ctx.Err() != nil {
			t.Fatal("expected one live notice on the original run")
		}
		grantActive = func() bool {
			_, ok := req.ClientAccess()
			return ok
		}
		if _, login := authctx.FromContext(ctx); login {
			t.Fatal("a stop grant became a login")
		}
		if got, ok := req.ClientAccess(); !ok || got != access {
			t.Fatal("lost the original access ceiling")
		}
		for _, change := range []func(*KillRequest){
			func(r *KillRequest) { r.TenantID = uuid.NewV7() },
			func(r *KillRequest) { r.WorkspaceID = public.NewWorkspaceID() },
			func(r *KillRequest) { r.ExecutionID = domain.NewExecutionID() },
			func(r *KillRequest) { r.CredentialID = domain.NewCredentialID() },
			func(r *KillRequest) { r.BootSequence++ },
		} {
			other := req
			change(&other)
			if _, ok := other.ClientAccess(); !other.HasClientAccess() || ok {
				t.Fatal("stop grant authorized a different request")
			}
		}
	}}
	s := New(Dependencies{Daemon: d})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, change := range []func(*domain.Execution){
		func(e *domain.Execution) { e.SpawnMayHaveBeenSent = false },
		func(e *domain.Execution) { e.Result = &domain.ExecutionResult{Result: domain.ResultExit} },
	} {
		other := attempt
		change(&other)
		s.notifyKill(ctx, other, &access)
	}
	if grantActive != nil {
		t.Fatal("notified without a possibly sent active execution")
	}
	s.notifyKill(ctx, attempt, &access)
	if grantActive == nil {
		t.Fatal("caller disconnect suppressed a committed notice")
	}
	if grantActive() {
		t.Fatal("grant survived the notification")
	}
}

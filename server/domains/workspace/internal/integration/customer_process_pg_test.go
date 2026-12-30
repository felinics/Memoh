package integration_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

func TestCustomerProcessRecoversAnEarlyExitAfterALostReply(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	svc := p.svc.processService
	ctx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), p.tenantID, public.PermUse)
	spec := public.CommandSpec{Script: "once"}
	p.daemon.bootErr = context.DeadlineExceeded
	info, err := svc.SpawnProcess(ctx, p.ID, spec)
	if _, ok := errors.AsType[*public.StartUncertainError](err); ok || !errors.Is(err, public.ErrOutcomeUnknown) || info != (spi.ProcessInfo{}) || len(p.daemon.spawns) != 0 {
		t.Fatalf("unresolved route produced an execution or a dispatch: %v", err)
	}
	p.daemon.bootErr = nil
	p.daemon.spawnErr = process.ErrNotConnected
	p.daemon.onSpawn = func(req process.SpawnRequest) {
		_, recordErr := svc.RecordExit(t.Context(), process.RecordExitInput{
			TenantID: p.tenantID, WorkspaceID: p.ID, CredentialID: p.credentialID, ExecutionID: req.ExecutionID, BootSequence: req.BootSequence, EventID: "early",
			Result: domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32(23)), StdoutOffset: new(int64(2))},
		})
		if recordErr != nil {
			t.Fatal(recordErr)
		}
	}
	info, err = svc.SpawnProcess(ctx, p.ID, spec)
	uncertain, ok := errors.AsType[*public.StartUncertainError](err)
	if !ok || !errors.Is(err, public.ErrOutcomeUnknown) || uncertain.ExecutionID.IsZero() || info.ExecutionID != uncertain.ExecutionID || len(p.daemon.spawns) != 1 || p.daemon.spawns[0].ExecutionID != info.ExecutionID || info.WorkspaceID != p.ID || info.CreatedAt.IsZero() {
		t.Fatalf("missing original attempt after disconnect: %v", err)
	}
	stored := p.storedExecution(t, p.tenantID, uncertain.ExecutionID)
	if stored.Initiator != info.Initiator || stored.FinalEventID != "early" || p.resultNotices()[stored.ID.String()] != 1 {
		t.Fatal("lost reply changed the execution or its result notification")
	}
	got, err := svc.GetProcess(ctx, info.ProcessKey)
	r := got.Outcome
	if err != nil || got.ProcessKey != info.ProcessKey || got.Initiator != info.Initiator || !got.CreatedAt.Equal(info.CreatedAt) || r == nil || r.Kind != spi.Exited || r.ExitCode == nil || *r.ExitCode != 23 || r.StdoutOffset == nil || *r.StdoutOffset != 2 {
		t.Fatalf("early result: %+v, %v", r, err)
	}
	p.daemon.output = domain.OutputChunk{Data: []byte("ok"), Segments: []public.OutputSegment{{Stream: public.StreamStdout, Length: 2}}, Offset: 0, NextOffset: 2, EOF: true}
	out, err := svc.ReadOutput(ctx, info.ProcessKey, 0, 2)
	if err != nil || !out.EOF || string(out.Data) != "ok" || len(p.daemon.spawns) != 1 || len(p.daemon.reads) != 1 {
		t.Fatalf("independent history: %+v, %v", out, err)
	}
}

func TestCustomerProcessKeyCannotSelectAnotherExecution(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	svc := p.svc.processService
	actor := uuid.NewV7()
	ctx := authctxtest.WithCustomer(t.Context(), actor, p.tenantID, public.PermUse)
	info, err := svc.SpawnProcess(ctx, p.ID, public.CommandSpec{Script: "cat"})
	if err != nil || info.ExecutionID.IsZero() || info.Initiator != actor || info.Outcome != nil || !info.CanInput || len(p.daemon.spawns) != 1 {
		t.Fatalf("initial observation: %+v, %v", info, err)
	}
	id := p.daemon.spawns[0].ExecutionID
	foreign := authctxtest.WithCustomer(t.Context(), actor, uuid.NewV7(), public.PermUse)
	unscoped := authctxtest.WithCustomer(t.Context(), actor, p.tenantID)
	_, err = svc.GetProcess(foreign, info.ProcessKey)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	_, err = svc.GetProcess(unscoped, info.ProcessKey)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	manager := tenantMember(t.Context(), p.tenantID)
	w, err := svc.Open(manager, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []public.ExecutionID{{}, public.NewExecutionID()} {
		if handle, attachErr := w.Attach(manager, invalid, 0); !errors.Is(attachErr, public.ErrProcessNotFound) || handle != nil {
			t.Fatal("unknown execution opened a Go handle", attachErr)
		}
		if state, readErr := resultReader(t, w).ProcessResult(manager, invalid); !errors.Is(readErr, public.ErrProcessNotFound) || state != nil {
			t.Fatal("unknown execution returned a result", readErr)
		}
	}
	second, err := svc.SpawnProcess(ctx, p.ID, public.CommandSpec{Script: "cat"})
	if err != nil || len(p.daemon.spawns) != 2 || info.ExecutionID != id || second.ExecutionID == id || second.ExecutionID != p.daemon.spawns[1].ExecutionID {
		t.Fatal("expected two independent executions", err)
	}
	first := p.storedExecution(t, p.tenantID, id)
	other := p.storedExecution(t, p.tenantID, second.ExecutionID)
	if first.Initiator != actor || other.Initiator != actor || first.CredentialID != other.CredentialID || first.BootSequence != other.BootSequence {
		t.Fatal("stored executions do not match the original starts")
	}
	foreignWorkspace := p.createWorkspace(t, p.tenantID).ID
	for _, key := range []spi.ProcessKey{
		{WorkspaceID: foreignWorkspace, ExecutionID: id},
		{WorkspaceID: p.ID, ExecutionID: public.NewExecutionID()},
		{WorkspaceID: foreignWorkspace, ExecutionID: other.ID},
		{WorkspaceID: p.ID},
	} {
		got, getErr := svc.GetProcess(ctx, key)
		killed, killErr := svc.RequestKill(ctx, key)
		out, readErr := svc.ReadOutput(ctx, key, 0, 1)
		if got != (spi.ProcessInfo{}) || killed != (spi.ProcessInfo{}) || len(out.Data) != 0 {
			t.Fatal("invalid process key returned evidence")
		}
		for _, denied := range []error{getErr, killErr, readErr, svc.SendInput(ctx, key, []byte("x"), false)} {
			if !errors.Is(denied, public.ErrProcessNotFound) {
				t.Fatalf("foreign or invalid process key: %v", denied)
			}
		}
	}
	if len(p.daemon.reads)+len(p.daemon.kills)+len(p.daemon.writes) != 0 {
		t.Fatal("rejected request reached the execution")
	}
	p.daemon.writeReplies = []writeReply{{outcome: domain.WriteFailed}, {outcome: domain.WriteUnknown}}
	if err = svc.SendInput(ctx, info.ProcessKey, []byte("a"), false); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
	if err = svc.SendInput(ctx, info.ProcessKey, []byte("b"), false); !errors.Is(err, public.ErrOutcomeUnknown) {
		t.Fatal(err)
	}
	for _, req := range p.daemon.writes {
		if req.ExecutionID != id || req.CredentialID != p.credentialID || req.BootSequence != p.daemon.spawns[0].BootSequence {
			t.Fatal("input did not target the original execution")
		}
	}
	got, err := svc.RequestKill(ctx, info.ProcessKey)
	if err != nil || got.ProcessKey != info.ProcessKey || got.Initiator != info.Initiator || !got.CreatedAt.Equal(info.CreatedAt) || got.Outcome != nil || len(p.daemon.kills) != 1 || p.daemon.kills[0].ExecutionID != id {
		t.Fatalf("termination request: %v", err)
	}
	if p.storedExecution(t, p.tenantID, other.ID) != other || len(p.daemon.spawns) != 2 {
		t.Fatal("input or termination changed the other execution")
	}
}

func TestTerminalInputDistinguishesActorsWithTheSameID(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, true)
	key := spi.ProcessKey{WorkspaceID: p.ID, ExecutionID: p.execution.ID}
	machine := authctxtest.Machine(uuid.NewV7(), p.tenantID, authctx.CredentialTenantAPIKey, public.PermUse)
	machine.CredentialIssuerID = p.principal
	machine.ActorID = p.principal
	ctx := authctx.WithContext(t.Context(), machine)
	info, err := p.svc.GetProcess(ctx, key)
	if err != nil || info.CanInput {
		t.Fatalf("machine principal inherited initiator CanInput: %+v, %v", info, err)
	}
	_ = apperrtest.RequireCode(t, p.svc.SendInput(ctx, key, []byte("x"), false), authctx.CodeForbidden)
	handle := attachProcess(ctx, t, p.svc, p.execution, 0)
	defer handle.Detach()
	_ = apperrtest.RequireCode(t, handle.SendInput(ctx, []byte("x")), authctx.CodeForbidden)
	if len(p.link.writes) != 0 {
		t.Fatal("different actor kind reached the original terminal")
	}
}

func TestCustomerProcessRechecksMembershipAndRevocationBeforeDelivery(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, true)
	key := spi.ProcessKey{WorkspaceID: p.ID, ExecutionID: p.execution.ID}
	ctx := authctxtest.WithCustomer(t.Context(), p.principal, p.tenantID, public.PermUse)
	p.tenants.removeMember(p.tenantID, p.principal)
	_, err := p.svc.GetProcess(ctx, key)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	p.tenants.restoreMember(p.tenantID, p.principal)
	p.link.onRead = func() { p.tenants.removeMember(p.tenantID, p.principal) }
	out, err := p.svc.ReadOutput(ctx, key, 0, 2)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	if len(out.Data) != 0 || out.EOF {
		t.Fatal("output delivered after member removal")
	}
	_, err = p.svc.RequestKill(ctx, key)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	p.tenants.restoreMember(p.tenantID, p.principal)
	p.link.onRead = func() { p.revoke(t, p.tenantID, p.workspaceFixture) }
	out, err = p.svc.ReadOutput(ctx, key, 0, 2)
	if !errors.Is(err, public.ErrAccessRevoked) || len(out.Data) != 0 || out.EOF {
		t.Fatalf("output after revocation: %+v, %v", out, err)
	}
	info, err := p.svc.GetProcess(ctx, key)
	if err != nil || info.Outcome != nil {
		t.Fatalf("revocation was confused with termination: %+v, %v", info, err)
	}
	if len(p.daemon.writes) != 0 || len(p.daemon.spawns) != 1 {
		t.Fatal("unauthorized control reached the daemon")
	}
}

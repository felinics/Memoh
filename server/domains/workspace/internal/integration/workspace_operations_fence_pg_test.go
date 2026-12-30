package integration_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/clientops"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

func TestWorkspaceOperationLosesStartDuringProbe(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	id := public.NewExecutionID()
	r := reserveClientAttempt(p.tenantID, p.ID, id)
	authority := newStartAuthority(r)
	entered, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), linkWaitTimeout)
	defer cancel()
	machine := &operationMachine{fakeDaemon: p.daemon, os: "linux"}
	machine.onBoot = func() {
		close(entered)
		select {
		case <-ctx.Done():
		case <-release:
		}
	}
	svc := process.New(process.Dependencies{Base: p.svc.processService.Base, Daemon: machine, Events: p.events, Terminals: p.termAdapter, ToolIndex: p.toolIndex, Routes: machine.routeLookup})
	done := runClientCall(ctx, clientops.New(svc, nil, authority).StartExecution, r.request)
	select {
	case <-entered:
	case reply := <-done:
		t.Fatal("start missed the capability probe", reply.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	r.request.WorkerFence = strings.Repeat("b", 64)
	authority.publish(r)
	close(release)
	reply := <-done
	_ = apperrtest.RequireCode(t, reply.err, authctx.CodeForbidden)
	if reply.result != (sessionpub.ExecutionResult{}) || len(machine.spawns) != 0 || authority.rejected.Load() != 1 {
		t.Fatal("the old worker dispatched or observed the successor's attempt")
	}
	_, err := svc.GetExecutionRecord(ctx, process.GetExecutionRecordInput{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: id})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
}

func TestQueuedWorkspaceOperationLosesWorkerFence(t *testing.T) {
	for _, path := range []string{"local", "forwarded"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			srv, remote, peer := startClientLink(t)
			ctx, cancel := context.WithTimeout(t.Context(), linkWaitTimeout)
			defer cancel()
			id := public.NewExecutionID()
			r := reserveClientAttempt(srv.TenantID, srv.WorkspaceID, id)
			authority := newStartAuthority(r)
			requester := newStartAuthority(r)
			operations := holderOperations(srv.links, srv.executions, authority)
			if path == "forwarded" {
				// Both nodes can query the current lease. Neither gets a cancellation signal.
				operations = clientops.New(remote, nil, requester)
			}
			resume := blockClientLink(ctx, t, srv, peer)
			done := runClientCall(ctx, operations.StartExecution, r.request)
			linkRequireEventually(t, "committed claim behind the send lock", func() bool {
				attempt, err := srv.executions.GetExecutionRecord(ctx, process.GetExecutionRecordInput{TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, ExecutionID: id})
				return err == nil && attempt.SpawnMayHaveBeenSent
			})
			r.request.WorkerFence = strings.Repeat("b", 64)
			authority.publish(r)
			requester.publish(r)
			resume()
			reply := <-done
			if reply.err == nil || reply.result != (sessionpub.ExecutionResult{}) {
				t.Fatalf("the old worker received evidence: %+v", reply)
			}
			if path == "forwarded" {
				_ = apperrtest.RequireCode(t, reply.err, authctx.CodeForbidden)
				if requester.rejected.Load() != 1 {
					t.Fatal("caller skipped the delivery fence")
				}
				got, err := operations.InspectExecution(ctx, r.request)
				if err != nil || got != (sessionpub.ExecutionResult{ExecutionID: r.request.ExecutionID, Phase: public.ExecutionPhaseStartUnconfirmed}) {
					t.Fatalf("successor lost the uncertain claim: %+v, %v", got, err)
				}
			}
			if authority.rejected.Load() != 1 || len(peer.received) != 0 || !linkGetExecutionRecord(t, srv, srv.WorkspaceID, id).SpawnMayHaveBeenSent {
				t.Fatal("holder skipped the original fence, sent the command or cleared its claim")
			}
		})
	}
}

func TestWorkspaceOperationRechecksDelivery(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	id := public.NewExecutionID()
	r := reserveClientAttempt(p.tenantID, p.ID, id)
	authority := newStartAuthority(r)
	machine := &operationMachine{fakeDaemon: p.daemon, os: "linux"}
	svc := process.New(process.Dependencies{Base: p.svc.processService.Base, Daemon: machine, Events: p.events, Terminals: p.termAdapter, ToolIndex: p.toolIndex, Routes: machine.routeLookup})
	operations := clientops.New(svc, nil, authority)
	deny := func(call func(context.Context, sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error)) {
		t.Helper()
		got, err := call(t.Context(), r.request)
		_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
		if got != (sessionpub.ExecutionResult{}) || len(machine.spawns) != 1 {
			t.Fatal("stale worker received a summary or changed the number of starts")
		}
	}

	// Hand off while the daemon has the command but has not answered yet.
	successor := r
	successor.request.WorkerFence = strings.Repeat("b", 64)
	machine.onSpawn = func(process.SpawnRequest) { authority.publish(successor) }
	deny(operations.StartExecution)
	stored := p.storedExecution(t, p.tenantID, id)
	r = successor
	got, err := operations.InspectExecution(t.Context(), r.request)
	if !stored.SpawnMayHaveBeenSent || err != nil || got != (sessionpub.ExecutionResult{ExecutionID: r.request.ExecutionID, Phase: public.ExecutionPhaseRunning}) {
		t.Fatalf("withholding the reply discarded the confirmed start: %+v, %v", got, err)
	}
	_, err = svc.RecordExit(t.Context(), process.RecordExitInput{
		TenantID: p.tenantID, CredentialID: stored.CredentialID, ExecutionID: id, BootSequence: stored.BootSequence,
		EventID: "exit", Result: domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32(23))},
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, change := range []string{"worker", "pending instance", "actor"} {
		authority.publish(r)
		next := r
		switch change {
		case "worker":
			next.request.WorkerFence = strings.Repeat("c", 64)
		case "pending instance":
			next.request.InstanceID = uuid.NewV7().String()
		case "actor":
			next.intent.ActorID = uuid.NewV7()
		}
		// The execution and its exit code have already been read.
		tx := svc.Tx
		svc.Tx = afterCommit{TenantTransactor: tx, check: func() { authority.publish(next) }}
		deny(operations.InspectExecution)
		svc.Tx = tx
	}
	authority.publish(r)
	got, err = operations.InspectExecution(t.Context(), r.request)
	if err != nil || got.ExecutionID != r.request.ExecutionID || got.Phase != public.ExecutionPhaseFinished || got.ExitCode == nil || *got.ExitCode != 23 || len(machine.spawns) != 1 {
		t.Fatalf("authorized inspection lost the retained result or repeated the start: %+v, %v", got, err)
	}
}

func TestWorkspaceOperationStartLosesWorkerDuringFinalAccessCheck(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	id := public.NewExecutionID()
	r := reserveClientAttempt(p.tenantID, p.ID, id)
	machine := &operationMachine{fakeDaemon: p.daemon, os: "linux"}
	svc := process.New(process.Dependencies{Base: p.svc.processService.Base, Daemon: machine, Events: p.events, Terminals: p.termAdapter, ToolIndex: p.toolIndex, Routes: machine.routeLookup})
	authority := newStartAuthority(r)
	// Pause on delivery, after resolution, the probe and the one-shot claim.
	authority.gate = pauseCheck(4)
	operations := clientops.New(svc, nil, authority)
	done := pauseClientCall(t, authority.gate, operations.StartExecution, r.request)
	got := handOffClientSummary(t, svc, authority, operations, done)
	if got != (sessionpub.ExecutionResult{ExecutionID: r.request.ExecutionID, Phase: public.ExecutionPhaseRunning}) ||
		len(machine.spawns) != 1 || !p.storedExecution(t, p.tenantID, id).SpawnMayHaveBeenSent {
		t.Fatal("withholding the start reply lost the confirmed attempt or repeated the command")
	}
}

func TestWorkspaceOperationInspectLosesWorkerDuringFinalAccessCheck(t *testing.T) {
	t.Parallel()
	p := newProcessCase(t, false)
	p.complete(t, domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32(23))})
	r := reserveClientAttempt(p.tenantID, p.ID, p.execution.ID)
	r.intent.ActorID = p.execution.Initiator
	authority := newStartAuthority(r)
	authority.gate = pauseCheck(2)
	operations := clientops.New(p.svc, nil, authority)
	done := pauseClientCall(t, authority.gate, operations.InspectExecution, r.request)
	got := handOffClientSummary(t, p.svc, authority, operations, done)
	if got.ExecutionID != r.request.ExecutionID || got.Phase != public.ExecutionPhaseFinished || got.ExitCode == nil || *got.ExitCode != 23 || len(p.daemon.spawns) != 1 {
		t.Fatal("successor did not receive only the original exit summary")
	}
}

func handOffClientSummary(t *testing.T, svc *process.Service, authority *startAuthority, operations sessionpub.WorkspaceOperations, done <-chan clientReply[sessionpub.ExecutionResult]) sessionpub.ExecutionResult {
	t.Helper()
	gate := authority.gate
	access := pauseFinalClientAccess(t, svc, gate, done)
	r := *authority.current.Load()
	r.request.WorkerFence = strings.Repeat("b", 64)
	authority.publish(r)
	close(access.resume)
	reply := checkedReply(t, gate, done)
	svc.Tx = access.TenantTransactor
	_ = apperrtest.RequireCode(t, reply.err, authctx.CodeForbidden)
	if reply.result != (sessionpub.ExecutionResult{}) || authority.rejected.Load() != 1 {
		t.Fatal("delivery skipped the original worker fence or exposed a summary to the old worker")
	}
	got, err := operations.InspectExecution(t.Context(), r.request)
	if err != nil {
		t.Fatal("successor could not inspect the original attempt", err)
	}
	return got
}

func TestWorkspaceOperationRevokedDuringDeliveryCheck(t *testing.T) {
	for _, change := range []string{"membership", "disable and enable", "credential"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			p := newProcessCase(t, false)
			r := reserveClientAttempt(p.tenantID, p.ID, p.execution.ID)
			r.intent.ActorID = p.execution.Initiator
			if change != "credential" {
				p.complete(t, domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32(23))})
			}
			// Pause the session verifier after the evidence transaction commits.
			authority := newStartAuthority(r)
			gate := pauseCheck(2)
			authority.gate = gate
			operations := clientops.New(p.svc, nil, authority)
			done := pauseClientCall(t, gate, operations.InspectExecution, r.request)
			manager := tenantMember(t.Context(), p.tenantID)
			switch change {
			case "membership":
				p.tenants.removeMember(p.tenantID, r.intent.ActorID)
			case "disable and enable":
				for _, step := range []domain.Change{domain.Disable, domain.Enable} {
					if _, err := p.workspaceCase.svc.ChangeWorkspace(manager, p.ID, step, ""); err != nil {
						t.Fatal(err)
					}
				}
			case "credential":
				if _, err := p.workspaceCase.svc.RevokeCredential(manager, credential.RevokeCredentialInput{TenantID: p.tenantID, CredentialID: p.credentialID}); err != nil {
					t.Fatal(err)
				}
			}
			close(gate.resume)
			reply := checkedReply(t, gate, done)
			_ = apperrtest.RequireCode(t, reply.err, authctx.CodeForbidden)
			if authority.rejected.Load() != 0 || reply.result != (sessionpub.ExecutionResult{}) || len(p.daemon.spawns) != 1 {
				t.Fatal("revocation exposed the execution or repeated the command despite an unchanged worker")
			}
		})
	}
}

// An unrelated pipe write holds the real send lock without holding a row lock.
func blockClientLink(ctx context.Context, t *testing.T, srv *linkServer, peer *linkPeer) func() {
	t.Helper()
	user := srv.Member(ctx)
	info, err := srv.executions.SpawnProcess(user, srv.WorkspaceID, public.CommandSpec{Script: "cat"})
	if err != nil || peer.next(t).GetCommand().GetSpawn() == nil {
		t.Fatal("ordinary pipe start failed", err)
	}
	gate := &queuedMembers{MemberReader: srv.executions.Members, occupied: make(chan struct{}), release: make(chan struct{}), preflight: func() {}}
	srv.executions.Members = gate
	resume := sync.OnceFunc(func() { close(gate.release) })
	t.Cleanup(resume)
	first := make(chan error, 1)
	go func() { first <- srv.executions.SendInput(user, info.ProcessKey, []byte("first"), false) }()
	select {
	case <-gate.occupied:
	case err = <-first:
		t.Fatal("ordinary input did not hold the send lock", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return func() {
		t.Helper()
		resume()
		if e := <-first; e != nil || string(peer.next(t).GetCommand().GetWriteStdin().GetData()) != "first" {
			t.Fatal("session fencing blocked ordinary input", e)
		}
	}
}

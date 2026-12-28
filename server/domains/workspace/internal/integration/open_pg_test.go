package integration_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

func TestWorkspaceOpenScopesExecutionAndResumeToCurrentPermissions(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	actor := uuid.NewV7()
	auth := func(a, tenant uuid.UUID, perms ...authctx.Permission) context.Context {
		return authctx.WithContext(t.Context(), authctxtest.Customer(a, tenant, perms...))
	}
	ctx := auth(actor, p.tenantID, public.PermUse)
	unscoped := auth(actor, p.tenantID)
	wrongScope := auth(actor, p.tenantID, public.PermConnect)
	foreign := auth(actor, uuid.NewV7(), public.PermUse)
	other := auth(uuid.NewV7(), p.tenantID, public.PermUse)
	for _, bad := range []context.Context{t.Context(), foreign, auth(actor, p.tenantID)} {
		if _, err := p.svc.Open(bad, p.ID); err == nil {
			t.Fatal("opened a workspace without permission")
		}
	}
	ws, err := p.svc.Open(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []context.Context{unscoped, wrongScope, foreign, other} {
		if _, err = ws.Command("false").Spawn(bad); err == nil {
			t.Fatal("reused a handle across identities or permissions")
		}
	}
	if _, err = ws.Files().ReadFile(ctx, "AGENTS.md"); !errors.Is(err, public.ErrUnsupported) {
		t.Fatalf("unexpected server filesystem access: %v", err)
	}
	unsupported := ws.Command("false")
	unsupported.Timeout = -time.Second
	if _, err = unsupported.Spawn(ctx); !errors.Is(err, public.ErrStartFailed) || len(p.daemon.spawns) != 0 {
		t.Fatal("unsupported launch had effects")
	}
	cmd := ws.Command("echo once")
	cmd.Timeout = time.Second + time.Nanosecond
	proc, err := cmd.Spawn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.daemon.spawns) != 1 || p.daemon.spawns[0].TimeoutNanos != int64(cmd.Timeout) {
		t.Fatal("execution time limit not preserved")
	}
	id := proc.ExecutionID()
	if id.IsZero() || id != p.daemon.spawns[0].ExecutionID {
		t.Fatal("handle lost the dispatched execution ID")
	}
	proc.Detach()
	copyWS, err := p.svc.Open(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = copyWS.Attach(unscoped, id, 0); err == nil {
		t.Fatal("unscoped caller attached to process")
	}
	if _, err = copyWS.Attach(wrongScope, id, 0); err == nil {
		t.Fatal("caller with machine scope attached to process")
	}
	handle, err := copyWS.Attach(ctx, id, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Detach()
	if _, err = handle.Wait(unscoped); err == nil {
		t.Fatal("unscoped caller observed process result")
	}
	if _, err = resultReader(t, copyWS).ProcessResult(unscoped, id); err == nil {
		t.Fatal("unscoped caller looked up a process")
	}
	if current, lookupErr := resultReader(t, copyWS).ProcessResult(ctx, id); lookupErr != nil || current != nil {
		t.Fatal(current, lookupErr)
	}
	if err = handle.Kill(unscoped); err == nil {
		t.Fatal("unscoped caller killed a process")
	}
	if err = handle.SendInput(unscoped, []byte("x")); err == nil {
		t.Fatal("unscoped caller wrote input")
	}
	if _, err = handle.Wait(foreign); err == nil {
		t.Fatal("another tenant waited on this handle")
	}
	if _, err = copyWS.Attach(ctx, public.NewExecutionID(), 0); !errors.Is(err, public.ErrProcessNotFound) {
		t.Fatalf("unknown execution: %v", err)
	}
	second := p.createWorkspace(t, p.tenantID)
	otherWS, err := p.svc.Open(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = otherWS.Attach(ctx, id, 0); !errors.Is(err, public.ErrProcessNotFound) {
		t.Fatalf("foreign workspace execution: %v", err)
	}
	if len(p.daemon.spawns) != 1 || len(p.daemon.kills) != 0 || len(p.daemon.writes) != 0 {
		t.Fatal("attachment triggered new effects")
	}
	if state, readErr := resultReader(t, otherWS).ProcessResult(ctx, id); !errors.Is(readErr, public.ErrProcessNotFound) || state != nil {
		t.Fatal("foreign workspace returned a result", readErr)
	}
}

func TestProcessHandlesRejectReplacedAttempts(t *testing.T) {
	for _, change := range []string{"creation time", "initiator", "initiator type", "boot"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			p := newWorkspaceCase(t)
			ctx, cancel := context.WithTimeout(tenantMember(t.Context(), p.tenantID), 5*time.Second)
			defer cancel()
			ws, err := p.svc.Open(ctx, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			original, err := ws.Command("cat").Spawn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer original.Detach()
			id := original.ExecutionID()
			before := p.storedExecution(t, p.tenantID, id)
			if before.CredentialID != p.credentialID || before.InitiatorType != string(authctx.PlaneCustomer) {
				t.Fatal("expected a writable user terminal")
			}
			resumed := attachProcess(ctx, t, p.svc.processService, before, 0)
			defer resumed.Detach()
			next := before
			switch change {
			case "creation time":
				next.CreatedAt = next.CreatedAt.Add(time.Microsecond)
			case "initiator":
				next.Initiator = uuid.NewV7()
			case "initiator type":
				next.InitiatorType = string(authctx.PlaneMachine)
			case "boot":
				next.BootSequence++
			}
			replaceAttempt(ctx, t, p.redis, next, p.daemon.epoch)
			for _, stale := range []public.Process{original, resumed} {
				for _, denied := range []error{stale.Kill(ctx), stale.SendInput(ctx, []byte("old"))} {
					if !errors.Is(denied, public.ErrProcessNotFound) {
						t.Fatal("stale control reached a replacement", denied)
					}
				}
				var outputErr error
				for _, readErr := range stale.Output(ctx) {
					outputErr = readErr
					break
				}
				if !errors.Is(outputErr, public.ErrProcessNotFound) {
					t.Fatal("stale output followed a replacement", outputErr)
				}
			}
			if p.storedExecution(t, p.tenantID, id) != next || len(p.daemon.kills)+len(p.daemon.writes)+len(p.daemon.reads) != 0 {
				t.Fatal("stale handle changed the new execution")
			}
			p.daemon.bootSequence = next.BootSequence
			fresh := attachProcess(ctx, t, p.svc.processService, next, 0)
			defer fresh.Detach()
			p.finish(t, id)
			for _, stale := range []public.Process{original, resumed} {
				if state, waitErr := stale.Wait(ctx); !errors.Is(waitErr, public.ErrProcessNotFound) || state != nil {
					t.Fatal("stale wait returned the new outcome", waitErr)
				}
			}
			state, err := fresh.Wait(ctx)
			if err != nil || state == nil || state.TerminationReason != string(domain.ResultKill) || len(p.daemon.spawns) != 1 || p.resultNotices()[id.String()] != 1 {
				t.Fatal("fresh handle lost the replacement result or repeated the start", err)
			}
		})
	}
}

func TestUncertainStartKeepsExecutionIDAndNeverRelaunches(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	actor := uuid.NewV7()
	ctx := authctxtest.WithCustomer(t.Context(), actor, p.tenantID, public.PermUse)
	ws, err := p.svc.Open(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	p.daemon.spawnErr = context.DeadlineExceeded
	cmd := ws.Command("sh -c 'echo once'")
	started, err := cmd.Spawn(ctx)
	uncertain, ok := errors.AsType[*public.StartUncertainError](err)
	if started != nil || !ok || !errors.Is(err, public.ErrOutcomeUnknown) || uncertain.ExecutionID.IsZero() || len(p.daemon.spawns) != 1 || uncertain.ExecutionID != p.daemon.spawns[0].ExecutionID {
		t.Fatalf("uncertain start: %v", err)
	}
	id := uncertain.ExecutionID
	pending := p.storedExecution(t, p.tenantID, id)
	if pending.Initiator != actor || pending.InitiatorType != string(authctx.PlaneCustomer) || pending.CredentialID != p.credentialID ||
		pending.BootSequence != p.daemon.spawns[0].BootSequence || !pending.SpawnMayHaveBeenSent || p.terminalRecord(t, id).StartConfirmed {
		t.Fatal("lost reply changed the attempt or confirmed startup")
	}
	if _, err = cmd.Spawn(ctx); err == nil {
		t.Fatal("same command started a second process")
	}
	reader := resultReader(t, ws)
	if state, readErr := reader.ProcessResult(ctx, id); readErr != nil || state != nil || p.events.Len() != 0 {
		t.Fatal("lost reply produced an outcome", readErr)
	}
	proc, err := ws.Attach(ctx, id, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Detach()
	if proc.ExecutionID() != id || len(p.daemon.spawns) != 1 {
		t.Fatal("reattachment changed the ID or replayed the command")
	}
	p.finish(t, id)
	if state, waitErr := proc.Wait(ctx); waitErr != nil || state == nil || state.Success() || state.TerminationReason != string(domain.ResultKill) {
		t.Fatalf("unexpected outcome: %+v %v", state, waitErr)
	}
	if state, readErr := reader.ProcessResult(ctx, id); readErr != nil || state == nil || state.TerminationReason != string(domain.ResultKill) ||
		p.events.Len() != 1 || p.resultNotices()[id.String()] != 1 || len(p.daemon.spawns) != 1 || len(p.daemon.reads) != 0 || len(p.daemon.kills) != 0 {
		t.Fatal("recovery did not return exactly one result without replay", readErr)
	}
}

func TestFailedWorkspaceStartNeverRetries(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		bootErr, spawnErr, want error
		attempts                int
	}{
		{"offline", process.ErrNotConnected, nil, public.ErrWorkspaceOffline, 0},
		{"disconnected before send", nil, process.ErrNotSent, public.ErrWorkspaceOffline, 1},
		{"disconnected after send", nil, process.ErrNotConnected, public.ErrOutcomeUnknown, 1},
		{"start failed", nil, public.ErrStartFailed, public.ErrStartFailed, 1},
		{"lost reply", nil, context.DeadlineExceeded, public.ErrOutcomeUnknown, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newWorkspaceCase(t)
			ctx := authctx.WithContext(t.Context(), authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermUse))
			ws, err := p.svc.Open(ctx, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			p.daemon.bootErr, p.daemon.spawnErr = tc.bootErr, tc.spawnErr
			command := ws.Command("once")
			if _, err = command.Spawn(ctx); !errors.Is(err, tc.want) {
				t.Fatalf("startup error = %v, want %v", err, tc.want)
			}
			p.daemon.bootErr, p.daemon.spawnErr = nil, nil
			if _, err = command.Spawn(ctx); err == nil || p.daemon.bootCalls != 1 || len(p.daemon.spawns) != tc.attempts {
				t.Fatalf("repeat after failure: %v, lookups=%d, attempts=%d", err, p.daemon.bootCalls, len(p.daemon.spawns))
			}
			if tc.attempts == 0 {
				return
			}
			got := p.storedExecution(t, p.tenantID, p.daemon.spawns[0].ExecutionID)
			if errors.Is(tc.spawnErr, process.ErrNotSent) || errors.Is(tc.spawnErr, public.ErrStartFailed) {
				requireResult(t, got, domain.ResultStartFailed)
				if !got.SpawnMayHaveBeenSent || got.FinalEventID != "" || p.events.Len() != 1 {
					t.Fatalf("definite non-start: %+v", got)
				}
				return
			}
			if !got.SpawnMayHaveBeenSent || got.Result != nil {
				t.Fatalf("reply was confused with a final event: %+v", got)
			}
		})
	}
}

func TestExecutionIDsSurviveReopeningUntilRetention(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := tenantMember(t.Context(), p.tenantID)
	w, err := p.svc.Open(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	start := func() public.ExecutionID {
		t.Helper()
		proc, startErr := w.Command("echo once").Spawn(ctx)
		if startErr != nil {
			t.Fatal(startErr)
		}
		defer proc.Detach()
		return proc.ExecutionID()
	}
	first, second := start(), start()
	if first == second || len(p.daemon.spawns) != 2 || first != p.daemon.spawns[0].ExecutionID || second != p.daemon.spawns[1].ExecutionID {
		t.Fatal("two starts did not produce two distinct executions")
	}
	reopened, err := p.withFlags(enabledFlags()).Open(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	reader := resultReader(t, reopened)
	for _, id := range []public.ExecutionID{first, second} {
		resumed, attachErr := reopened.Attach(ctx, id, 0)
		if attachErr != nil || resumed.ExecutionID() != id {
			t.Fatal("could not reopen original attempt", attachErr)
		}
		resumed.Detach()
		p.finish(t, id)
		if state, readErr := reader.ProcessResult(ctx, id); readErr != nil || state == nil || state.TerminationReason != string(domain.ResultKill) {
			t.Fatal("missing retained result", readErr)
		}
		forceTerminalReapDue(t, p.redis, p.tenantID, p.ID, id)
	}
	if _, sweepErr := p.terminals.Sweep(ctx, terminals.Bucket(p.tenantID, p.ID), 16); sweepErr != nil {
		t.Fatal(sweepErr)
	}
	rc, err := p.redis.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []public.ExecutionID{first, second} {
		// Simulate Redis key TTL expiry after Sweep removes the recent index entry.
		_ = rc.Do(ctx, rc.B().Del().Key(testRecKey(p.redis, p.tenantID, p.ID, id)).Build()).Error()
	}
	for _, id := range []public.ExecutionID{first, second} {
		if state, readErr := reader.ProcessResult(ctx, id); !errors.Is(readErr, public.ErrProcessNotFound) || state != nil {
			t.Fatal("expired execution returned a result", readErr)
		}
		if proc, attachErr := reopened.Attach(ctx, id, 0); !errors.Is(attachErr, public.ErrProcessNotFound) || proc != nil {
			t.Fatal("expired execution remained attachable", attachErr)
		}
	}
	if len(p.daemon.spawns) != 2 || len(p.daemon.kills) != 0 || len(p.daemon.writes) != 0 || p.events.Len() != 2 || p.resultNotices()[first.String()] != 1 || p.resultNotices()[second.String()] != 1 {
		t.Fatal("reopening changed execution or duplicated a notification")
	}
}

func resultReader(t *testing.T, ws public.Workspace) public.ProcessResultReader {
	t.Helper()
	reader, ok := ws.(public.ProcessResultReader)
	if !ok {
		t.Fatal("missing process result reader")
	}
	return reader
}

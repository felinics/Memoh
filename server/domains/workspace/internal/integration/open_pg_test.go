package integration_test

import (
	"context"
	"crypto/rand"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

func TestWorkspaceOpenScopesExecutionAndResumeToCurrentPermissions(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	actor := uuid.NewV7()
	auth := func(a, tenant uuid.UUID, perms ...authctx.Permission) context.Context {
		return authctx.WithContext(t.Context(), authctxtest.Customer(a, tenant, perms...))
	}
	ctx := auth(actor, p.tenantID, public.PermRead, public.PermExecute, public.PermTeam)
	reader := auth(actor, p.tenantID, public.PermRead, public.PermTeam)
	writer := auth(actor, p.tenantID, public.PermRead, public.PermWrite, public.PermTeam)
	foreign := auth(actor, uuid.NewV7(), public.PermRead, public.PermExecute, public.PermTeam)
	other := auth(uuid.NewV7(), p.tenantID, public.PermRead, public.PermExecute, public.PermTeam)
	for _, bad := range []context.Context{t.Context(), foreign, auth(actor, p.tenantID)} {
		if _, err := p.svc.Open(bad, p.ID); err == nil {
			t.Fatal("opened a workspace without permission")
		}
	}
	ws, err := p.svc.Open(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []context.Context{reader, writer, foreign, other} {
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
	cmd := ws.Command("echo", "once")
	cmd.Timeout = time.Second + time.Nanosecond
	process, err := cmd.Spawn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.daemon.spawns) != 1 || p.daemon.spawns[0].TimeoutNanos != int64(cmd.Timeout) {
		t.Fatal("execution time limit not preserved")
	}
	ref := process.Ref()
	process.Detach()
	copyWS, err := p.svc.Open(reader, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = copyWS.Attach(reader, ref, nil); err == nil {
		t.Fatal("file reader attached to process")
	}
	if _, err = copyWS.Attach(writer, ref, nil); err == nil {
		t.Fatal("file writer attached to process")
	}
	handle, err := copyWS.Attach(ctx, ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Detach()
	if _, err = handle.Wait(reader); err == nil {
		t.Fatal("file reader observed process result")
	}
	if _, err = resultReader(t, copyWS).ProcessResult(reader, ref); err == nil {
		t.Fatal("file reader looked up a process")
	}
	if current, lookupErr := resultReader(t, copyWS).ProcessResult(ctx, ref); lookupErr != nil || current != nil {
		t.Fatal(current, lookupErr)
	}
	if err = handle.Kill(reader); err == nil {
		t.Fatal("read-only attach killed a process")
	}
	if err = handle.SendInput(reader, []byte("x")); err == nil {
		t.Fatal("read-only attach wrote input")
	}
	if _, err = handle.Wait(foreign); err == nil {
		t.Fatal("another tenant waited on this handle")
	}
	if _, err = copyWS.Attach(ctx, ref+"x", nil); !errors.Is(err, public.ErrProcessNotFound) {
		t.Fatalf("mutated reference: %v", err)
	}
	second := p.createWorkspace(t, p.tenantID)
	otherWS, err := p.svc.Open(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = otherWS.Attach(ctx, ref, nil); !errors.Is(err, public.ErrProcessNotFound) {
		t.Fatalf("foreign workspace ref: %v", err)
	}
	if len(p.daemon.spawns) != 1 || len(p.daemon.kills) != 0 || len(p.daemon.writes) != 0 {
		t.Fatal("attachment triggered new effects")
	}
	id := p.daemon.spawns[0].TerminalID
	if _, err = p.db.OpenSuperuser(t).Exec(ctx, `UPDATE public.ws_terminals SET created_at=created_at+interval '1 second' WHERE id=$1`, id.UUID()); err != nil {
		t.Fatal(err)
	}
	if killErr := handle.Kill(ctx); !errors.Is(killErr, public.ErrProcessNotFound) {
		t.Fatalf("stale handle kill: %v", killErr)
	}
	if _, waitErr := handle.Wait(ctx); !errors.Is(waitErr, public.ErrProcessNotFound) {
		t.Fatalf("stale handle wait: %v", waitErr)
	}
	var outputErr error
	for _, readErr := range handle.Output(ctx) {
		outputErr = readErr
		break
	}
	if !errors.Is(outputErr, public.ErrProcessNotFound) || p.storedTerminal(t, p.tenantID, id).KillRequested || len(p.daemon.kills) != 0 {
		t.Fatalf("stale process touched the replacement: %v", outputErr)
	}
	if _, err = resultReader(t, ws).ProcessResult(ctx, ref); !errors.Is(err, public.ErrProcessNotFound) {
		t.Fatalf("old result: %v", err)
	}
	if _, err = ws.Attach(ctx, ref, nil); !errors.Is(err, public.ErrProcessNotFound) {
		t.Fatalf("old reference accepted on a replacement record: %v", err)
	}
}

func TestUncertainStartHasAReferenceAndNeverRelaunches(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := authctx.WithContext(t.Context(), authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermRead, public.PermExecute, public.PermTeam))
	ws, err := p.svc.Open(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	p.daemon.spawnErr = context.DeadlineExceeded
	cmd := ws.Command("sh", "-c", "echo once")
	_, err = cmd.Spawn(ctx)
	uncertain, ok := errors.AsType[*public.StartUncertainError](err)
	if !ok || !errors.Is(err, public.ErrOutcomeUnknown) || uncertain.Ref == "" {
		t.Fatalf("uncertain start: %v", err)
	}
	if _, err = cmd.Spawn(ctx); err == nil {
		t.Fatal("same command started a second process")
	}
	proc, err := ws.Attach(ctx, uncertain.Ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Detach()
	if len(p.daemon.spawns) != 1 {
		t.Fatalf("spawns: %d", len(p.daemon.spawns))
	}
	p.finish(t, p.daemon.spawns[0].TerminalID)
	if state, waitErr := proc.Wait(ctx); waitErr != nil || state.Success() {
		t.Fatalf("unexpected outcome: %+v %v", state, waitErr)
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
			ctx := authctx.WithContext(t.Context(), authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermRead, public.PermExecute, public.PermTeam))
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
			p.requireNoJobs(t)
			if tc.attempts == 0 {
				return
			}
			got := p.storedTerminal(t, p.tenantID, p.daemon.spawns[0].TerminalID)
			if errors.Is(tc.spawnErr, process.ErrNotSent) {
				requireResult(t, got, domain.ResultStartFailed)
				if !got.SpawnMayHaveBeenSent || got.FinalEventID != "" || p.events.Len() != 1 {
					t.Fatalf("definite send rejection: %+v", got)
				}

				return
			}
			if !got.SpawnMayHaveBeenSent || got.Result != nil {
				t.Fatalf("reply was confused with a final event: %+v", got)
			}
		})
	}
}

func TestProcessReferencesAcrossKeyRotationAndRetention(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := authctx.WithContext(t.Context(), authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermRead, public.PermExecute, public.PermTeam))
	open := func(keys pagination.CursorKeyConfig) public.Workspace {
		t.Helper()
		ring, err := keys.BuildKeyring()
		if err != nil {
			t.Fatal(err)
		}
		p.keyring = ring
		p.svc = p.withFlags(enabledFlags())
		ws, err := p.svc.Open(ctx, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		return ws
	}
	start := func(ws public.Workspace) public.ProcessRef {
		t.Helper()
		proc, err := ws.Command("echo", "once").Spawn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer proc.Detach()
		return proc.Ref()
	}
	requireGone := func(ws public.Workspace, ref public.ProcessRef) {
		t.Helper()
		if _, err := resultReader(t, ws).ProcessResult(ctx, ref); !errors.Is(err, public.ErrProcessNotFound) {
			t.Fatalf("invalidated reference returned a result: %v", err)
		}
		if _, err := ws.Attach(ctx, ref, nil); !errors.Is(err, public.ErrProcessNotFound) {
			t.Fatalf("invalidated reference attached: %v", err)
		}
	}
	old := pagination.CursorKeyConfig{KeyID: "first", EncryptionKey: config.NewSecret(rand.Text() + rand.Text())}
	next := pagination.CursorKeyConfig{
		KeyID: "second", EncryptionKey: config.NewSecret(rand.Text() + rand.Text()),
		PreviousKeys: map[string]config.Secret{old.KeyID: old.EncryptionKey},
	}
	ref := start(open(old))
	rotated := open(next)
	resumed, err := rotated.Attach(ctx, ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	resumed.Detach()
	p.finish(t, p.daemon.spawns[0].TerminalID)
	if state, readErr := resultReader(t, rotated).ProcessResult(ctx, ref); readErr != nil || state == nil {
		t.Fatalf("result after rotation: %v, %v", state, readErr)
	}
	fresh := start(rotated)
	p.finish(t, p.daemon.spawns[1].TerminalID)
	next.PreviousKeys = nil
	retired := open(next)
	requireGone(retired, ref)
	if state, readErr := resultReader(t, retired).ProcessResult(ctx, fresh); readErr != nil || state == nil {
		t.Fatalf("retiring a previous key affected a newer process: %v, %v", state, readErr)
	}
	if deleted, deleteErr := p.inWorker().DeleteExpired(ctx, p.now.Add(31*24*time.Hour), 10); deleteErr != nil || deleted != 2 {
		t.Fatalf("expired records: %d, %v", deleted, deleteErr)
	}
	requireGone(rotated, ref)
	requireGone(retired, fresh)
	if len(p.daemon.spawns) != 2 || len(p.daemon.kills) != 0 || len(p.daemon.writes) != 0 || p.events.Len() != 2 {
		t.Fatal("reopening a reference changed execution or duplicated a notification")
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

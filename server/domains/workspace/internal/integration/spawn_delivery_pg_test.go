package integration_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	service "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type afterCommit struct {
	db.TenantTransactor
	check func()
}

type hookTerminalStore struct {
	service.TerminalStore
	afterRegister func()
	afterClaim    func()
}

func (a afterCommit) WithinTenantTx(ctx context.Context, tenantID uuid.UUID, opts *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	err := a.TenantTransactor.WithinTenantTx(ctx, tenantID, opts, fn)
	if err == nil {
		a.check()
	}
	return err
}

// Simulate a server stopping after it registered the record in Redis but before it claimed the command.
func (p *workspaceCase) storeUnsent(t *testing.T, id domain.ExecutionID) {
	t.Helper()
	if _, err := p.terminals.Register(t.Context(), terminals.RegisterRequest{
		Execution: domain.Execution{
			Initiator: uuid.NewV7(), InitiatorType: string(authctx.PlaneCustomer),
			ID: id, TenantID: p.tenantID, WorkspaceID: p.ID, CredentialID: p.credentialID,
			CreatedAt: p.now, BootSequence: p.daemon.bootSequence,
		},
		ConnectionEpoch: p.daemon.epoch,
		ExpiresAt:       time.Now().Add(time.Minute),
	}); err != nil {
		t.Fatalf("Register unsent terminal: %v", err)
	}
}

func TestSpawnIsRecordedAsSentBeforeItIsSent(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	var recorded bool
	f.daemon.onSpawn = func(req service.SpawnRequest) {
		recorded = f.storedExecution(t, tenantID, w.ID, req.ExecutionID).SpawnMayHaveBeenSent
	}
	f.launchExecution(t, tenantID, w.ID, domain.NewExecutionID())
	if !recorded {
		t.Fatal("the spawn was sent before the execution's send marker was recorded")
	}
}

func TestLaunchWhileOfflineStoresNothing(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	p.daemon.bootErr = service.ErrNotConnected
	in := service.LaunchInput{TenantID: p.tenantID, ExecutionID: domain.NewExecutionID(), WorkspaceID: p.ID, Script: "deploy"}
	_, err := p.svc.Launch(tenantMember(t.Context(), p.tenantID), in)
	if ae := apperrtest.RequireCode(t, err, public.CodeWorkspaceOffline); ae.Retryable {
		t.Fatal("offline command was advertised as retryable")
	}
	p.daemon.bootErr = nil
	p.connect(t)
	_, err = p.svc.GetExecutionRecord(t.Context(), service.GetExecutionRecordInput{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: in.ExecutionID})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	if p.daemon.bootCalls != 1 || len(p.daemon.spawns) != 0 {
		t.Fatalf("offline startup attempted %d lookups and %d sends", p.daemon.bootCalls, len(p.daemon.spawns))
	}
}

func TestRevocationDuringDeliveryPreventsTheSend(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	p.daemon.onBoot = func() { p.revoke(t, p.tenantID, p.workspaceFixture) }
	id := domain.NewExecutionID()
	_, err := p.svc.Launch(tenantMember(t.Context(), p.tenantID), service.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: id, Script: "true"})
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRequired)
	_, err = p.svc.GetExecutionRecord(t.Context(), service.GetExecutionRecordInput{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: id})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	if len(p.daemon.spawns) != 0 {
		t.Fatal("a spawn was sent after the credential was revoked")
	}
}

func (h hookTerminalStore) Register(ctx context.Context, execution domain.Execution, connEpoch uint64, accessRev int64, expiresAt time.Time) (service.TerminalRecord, error) {
	rec, err := h.TerminalStore.Register(ctx, execution, connEpoch, accessRev, expiresAt)
	if err == nil && h.afterRegister != nil {
		h.afterRegister()
	}
	return rec, err
}

func (h hookTerminalStore) Claim(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID, cred domain.CredentialID, boot, epoch uint64, accessRev int64) (service.TerminalRecord, error) {
	rec, err := h.TerminalStore.Claim(ctx, tenant, ws, id, cred, boot, epoch, accessRev)
	if err == nil && h.afterClaim != nil {
		h.afterClaim()
	}
	return rec, err
}

// Simulate an internal ID collision between two independent callers.
func TestConcurrentLaunchesOfOneExecutionSendOnlyOnce(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	in := service.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: domain.NewExecutionID(), Script: "once"}
	second := p.fixture
	second.daemon = &fakeDaemon{pty: true, bootSequence: p.daemon.bootSequence, epoch: p.daemon.epoch, credentials: p.daemon.credentials}
	second.svc = second.withFlags(enabledFlags())
	started, release := make(chan struct{}), make(chan struct{})
	p.daemon.onBoot = func() { close(started); <-release }
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := p.svc.Launch(tenantMember(ctx, p.tenantID), in)
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("first create returned before resolving the route: %v", err)
	case <-ctx.Done():
		close(release)
		t.Fatal(ctx.Err())
	}
	got, err := second.svc.Launch(tenantMember(ctx, p.tenantID), in)
	close(release)
	if firstErr := <-done; err != nil || firstErr == nil || got.ID != in.ExecutionID || !got.SpawnMayHaveBeenSent {
		t.Fatalf("concurrent creation = %+v, %v, %v", got, err, firstErr)
	}
	if len(second.daemon.spawns) != 1 || len(p.daemon.spawns) != 0 || p.storedExecution(t, p.tenantID, in.ExecutionID) != got {
		t.Fatal("the losing transaction sent or changed the command")
	}
}

func TestUnansweredSpawnDoesNotBlockOtherCommands(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	other := p.createWorkspace(t, p.tenantID)
	in := service.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: domain.NewExecutionID(), Script: "silent"}
	waiting, answer, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p.daemon.onSpawn = func(req service.SpawnRequest) {
		if req.ExecutionID == in.ExecutionID {
			close(waiting)
			select {
			case <-answer:
			case <-ctx.Done():
			}
		}
	}
	go func() {
		_, err := p.svc.Launch(tenantMember(ctx, p.tenantID), in)
		done <- err
	}()
	select {
	case <-waiting:
	case err := <-done:
		t.Fatalf("first create returned before dispatch: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for _, workspace := range []public.WorkspaceID{p.ID, other.ID} {
		next := service.LaunchInput{TenantID: p.tenantID, WorkspaceID: workspace, ExecutionID: domain.NewExecutionID(), Script: "other"}
		if got, err := p.svc.Launch(tenantMember(ctx, p.tenantID), next); err != nil || got.ID != next.ExecutionID || got.WorkspaceID != workspace || !got.SpawnMayHaveBeenSent {
			t.Errorf("another command was blocked: %+v, %v", got, err)
		}
	}
	if got := p.storedExecution(t, p.tenantID, in.ExecutionID); got.Result != nil || !got.SpawnMayHaveBeenSent {
		t.Errorf("record before the reply = %+v", got)
	}
	close(answer)
	if err := <-done; err != nil || !p.storedExecution(t, p.tenantID, in.ExecutionID).SpawnMayHaveBeenSent || len(p.daemon.spawns) != 3 {
		t.Fatalf("spawns = %d, want three distinct commands, error = %v", len(p.daemon.spawns), err)
	}
}

func requireResult(t *testing.T, execution domain.Execution, want domain.Result) {
	t.Helper()
	var got domain.Result
	if execution.Result != nil {
		got = execution.Result.Result
	}
	if got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
}

func TestSpawnIsNotClaimedForAReplacedRun(t *testing.T) {
	for _, next := range []string{"first", "second"} {
		t.Run(next, func(t *testing.T) {
			t.Parallel()
			p := newWorkspaceCase(t)
			first := p.connectRun(t, "first")
			p.daemon.epoch, p.daemon.bootSequence = first.Epoch, first.StartSequence
			p.daemon.onBoot = func() {
				p.daemon.onBoot = nil
				current := p.connectRun(t, next)
				if current.Epoch <= first.Epoch {
					t.Fatal("connection was not replaced")
				}
			}
			id := domain.NewExecutionID()
			_, err := p.svc.Launch(tenantMember(t.Context(), p.tenantID), service.LaunchInput{TenantID: p.tenantID, ExecutionID: id, WorkspaceID: p.ID, Script: "true"})
			if !errors.Is(err, service.ErrNotSent) {
				t.Fatalf("replaced run launch = %v, want ErrNotSent", err)
			}
			if _, found, getErr := p.terminals.Get(t.Context(), p.tenantID, p.ID, id); getErr != nil || found {
				t.Fatalf("replaced run registered an attempt: found=%t err=%v", found, getErr)
			}
			if len(p.daemon.spawns) != 0 || p.events.Len() != 0 {
				t.Fatalf("replaced connection dispatched or emitted: spawns=%d events=%d", len(p.daemon.spawns), p.events.Len())
			}
		})
	}
}

func TestUnscopedLaunchCannotSelectOrContactMachine(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	for _, ctx := range []context.Context{t.Context(), authctxtest.WithCustomer(t.Context(), uuid.NewV7(), p.tenantID, public.PermConnect)} {
		if _, err := p.svc.Launch(ctx, service.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: domain.NewExecutionID(), Script: "unexpected"}); err == nil || p.daemon.bootCalls != 0 || len(p.daemon.spawns) != 0 {
			t.Fatal("unscoped execution reached machine")
		}
	}
}

func TestMemberRemovalBeforeClaimStopsExecution(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	user := uuid.NewV7()
	ctx := authctxtest.WithCustomer(t.Context(), user, p.tenantID, public.PermUse)
	if _, err := p.svc.Open(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	changed := false
	p.svc.processService = service.New(service.Dependencies{
		Base: p.svc.processService.Base, Daemon: p.daemon, Events: p.events,
		Terminals: hookTerminalStore{
			TerminalStore: p.termAdapter,
			afterRegister: func() {
				changed = true
				p.tenants.removeMember(p.tenantID, user)
			},
		},
		ToolIndex: p.toolIndex, Routes: p.daemon.routeLookup,
	})
	handle, err := p.svc.Open(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = handle.Command("once").Spawn(ctx)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	if !changed || len(p.daemon.spawns) != 0 || p.events.Len() != 1 {
		t.Fatal("a pending launch retained execution permission", err)
	}
}

func TestPauseBetweenRegistrationAndSendCannotReplayAfterEnable(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := tenantMember(t.Context(), p.tenantID)
	id := domain.NewExecutionID()
	paused := false
	p.svc.processService.Tx = afterCommit{TenantTransactor: p.pools.App, check: func() {
		if paused {
			return
		}
		paused = true
		for _, change := range []domain.Change{domain.Disable, domain.Enable} {
			if _, err := p.svc.ChangeWorkspace(ctx, p.ID, change, ""); err != nil {
				t.Fatal(err)
			}
		}
	}}
	_, err := p.svc.Launch(tenantMember(ctx, p.tenantID), service.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: id, Script: "once"})
	if !errors.Is(err, public.ErrWorkspaceRestarted) || errors.Is(err, public.ErrWorkspaceOffline) {
		t.Fatalf("pause before claim returned %v, want ErrWorkspaceRestarted", err)
	}
	got := p.storedExecution(t, p.tenantID, id)
	requireResult(t, got, domain.ResultStartFailed)
	if got.SpawnMayHaveBeenSent || len(p.daemon.spawns) != 0 || p.events.Len() != 1 {
		t.Fatal("stale start escaped a pause")
	}
}

func TestCanceledBeforeTransportDoesNotLeaveAnUnfinishedCommand(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marked bool
	}{{"after registration", false}, {"after claim", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newWorkspaceCase(t)
			id := domain.NewExecutionID()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			hook := hookTerminalStore{TerminalStore: p.termAdapter}
			if tc.marked {
				hook.afterClaim = cancel
			} else {
				hook.afterRegister = cancel
			}
			svc := service.New(service.Dependencies{
				Base: p.svc.processService.Base, Daemon: p.daemon, Events: p.events,
				Terminals: hook, ToolIndex: p.toolIndex, Routes: p.daemon.routeLookup,
			})
			_, err := svc.Launch(tenantMember(ctx, p.tenantID), service.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: id, Script: "once"})
			_ = apperrtest.RequireCode(t, err, public.CodeWorkspaceOffline)
			got := p.storedExecution(t, p.tenantID, id)
			requireResult(t, got, domain.ResultStartFailed)
			if got.SpawnMayHaveBeenSent != tc.marked || got.FinalEventID != "" || len(p.daemon.spawns) != 0 || p.events.Len() != 1 {
				t.Fatalf("canceled before transport: %+v, sends=%d, events=%d", got, len(p.daemon.spawns), p.events.Len())
			}
		})
	}
}

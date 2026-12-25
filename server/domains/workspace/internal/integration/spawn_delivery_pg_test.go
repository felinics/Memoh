package integration_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	service "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// Observe committed records so cancellation never races the database write.
type afterCommit struct {
	db.TenantTransactor
	check func()
}

// Simulate a server stopping after it committed the record but before it claimed the command.
func (p *workspaceCase) storeUnsent(t *testing.T, id domain.TerminalID) {
	t.Helper()
	if !p.inTx(t, func(ctx context.Context, tx db.Tx) (bool, error) {
		if _, err := p.store.LockCredential(ctx, tx, p.tenantID, p.credentialID); err != nil {
			return false, err
		}
		_, err := p.store.InsertTerminal(ctx, tx, domain.Terminal{
			CredentialID: p.credentialID, Ref: public.ProcessRef(id.String()), ID: id, TenantID: p.tenantID, WorkspaceID: p.ID, CreatedAt: p.now, BootSequence: p.daemon.bootSequence,
		})
		if err != nil {
			return false, err
		}
		return true, nil
	}) {
		t.Fatal("expected a new unsent command")
	}
}

func TestTerminalIsNotSentIfRegistrationFails(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := t.Context()
	if _, err := p.db.OpenSuperuser(t).Exec(ctx, `ALTER TABLE public.ws_terminals ADD CONSTRAINT reject_insert CHECK (false)`); err != nil {
		t.Fatal(err)
	}
	id := domain.NewTerminalID()
	_, err := p.svc.Launch(teamManager(ctx, p.tenantID), service.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, TerminalID: id, Argv: []string{"deploy"}})
	_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
	_, err = p.svc.GetTerminal(ctx, service.GetTerminalInput{TenantID: p.tenantID, TerminalID: id})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	if len(p.daemon.spawns) != 0 {
		t.Fatal("a spawn was sent for a terminal that does not exist")
	}
	p.requireNoJobs(t)
}

func TestSpawnIsRecordedAsSentBeforeItIsSent(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	var recorded bool
	f.daemon.onSpawn = func(req service.SpawnRequest) {
		recorded = f.storedTerminal(t, tenantID, req.TerminalID).SpawnMayHaveBeenSent
	}
	f.createTerminal(t, tenantID, w.ID, domain.NewTerminalID())
	if !recorded {
		t.Fatal("the spawn was sent before the terminal recorded it")
	}
}

func TestCreateTerminalWhileOfflineStoresNothing(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	p.daemon.bootErr = service.ErrNotConnected
	in := service.LaunchInput{TenantID: p.tenantID, TerminalID: domain.NewTerminalID(), WorkspaceID: p.ID, Argv: []string{"deploy"}}
	_, err := p.svc.Launch(teamManager(t.Context(), p.tenantID), in)
	if ae := apperrtest.RequireCode(t, err, public.CodeWorkspaceOffline); ae.Retryable {
		t.Fatal("offline command was advertised as retryable")
	}
	p.daemon.bootErr = nil
	p.connect(t)
	_, err = p.svc.GetTerminal(t.Context(), service.GetTerminalInput{TenantID: p.tenantID, TerminalID: in.TerminalID})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	if p.daemon.bootCalls != 1 || len(p.daemon.spawns) != 0 {
		t.Fatalf("offline startup attempted %d lookups and %d sends", p.daemon.bootCalls, len(p.daemon.spawns))
	}

	p.requireNoJobs(t)
}

func TestRevocationStopsSpawnDelivery(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	id := domain.NewTerminalID()
	p.storeUnsent(t, id)
	p.revoke(t, p.tenantID, p.workspaceFixture)
	repeated := p.storedTerminal(t, p.tenantID, id)
	if repeated.AccessRevokedAt == nil || repeated.Result != nil || !repeated.KillRequested {
		t.Fatalf("revoked record: %+v", repeated)
	}
	if repeated.SpawnMayHaveBeenSent || len(p.daemon.spawns) != 0 || p.daemon.bootCalls != 0 {
		t.Fatal("a spawn was attempted after the credential was revoked")
	}
	p.requireNoJobs(t)
}

func TestRevocationDuringDeliveryPreventsTheSend(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	p.daemon.onBoot = func() { p.revoke(t, p.tenantID, p.workspaceFixture) }
	id := domain.NewTerminalID()
	_, err := p.svc.Launch(teamManager(t.Context(), p.tenantID), service.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, TerminalID: id, Argv: []string{"true"}})
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRequired)
	_, err = p.svc.GetTerminal(t.Context(), service.GetTerminalInput{TenantID: p.tenantID, TerminalID: id})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	if len(p.daemon.spawns) != 0 {
		t.Fatal("a spawn was sent after the credential was revoked")
	}
	p.requireNoJobs(t)
}

// Simulate an internal ID collision between two independent callers.
func TestConcurrentCreatesOfOneTerminalSendOnlyOnce(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	in := service.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, TerminalID: domain.NewTerminalID(), Argv: []string{"once"}}
	second := p.fixture
	second.daemon = &fakeDaemon{bootSequence: p.daemon.bootSequence, epoch: p.daemon.epoch, credentials: p.daemon.credentials}
	second.svc = second.withFlags(enabledFlags())
	started, release := make(chan struct{}), make(chan struct{})
	p.daemon.onBoot = func() { close(started); <-release }
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := p.svc.Launch(teamManager(ctx, p.tenantID), in)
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
	got, err := second.svc.Launch(teamManager(ctx, p.tenantID), in)
	close(release)
	if firstErr := <-done; err != nil || firstErr == nil || got.ID != in.TerminalID || !got.SpawnMayHaveBeenSent {
		t.Fatalf("concurrent creation = %+v, %v, %v", got, err, firstErr)
	}
	if len(second.daemon.spawns) != 1 || len(p.daemon.spawns) != 0 || p.storedTerminal(t, p.tenantID, in.TerminalID) != got {
		t.Fatal("the losing transaction sent or changed the command")
	}
	p.requireNoJobs(t)
}

func TestUnansweredSpawnDoesNotBlockOtherCommands(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	other := p.createWorkspace(t, p.tenantID)
	in := service.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, TerminalID: domain.NewTerminalID(), Argv: []string{"silent"}}
	waiting, answer, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p.daemon.onSpawn = func(req service.SpawnRequest) {
		if req.TerminalID == in.TerminalID {
			close(waiting)
			select {
			case <-answer:
			case <-ctx.Done():
			}
		}
	}
	go func() {
		_, err := p.svc.Launch(teamManager(ctx, p.tenantID), in)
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
		next := service.LaunchInput{TenantID: p.tenantID, WorkspaceID: workspace, TerminalID: domain.NewTerminalID(), Argv: []string{"other"}}
		if got, err := p.svc.Launch(teamManager(ctx, p.tenantID), next); err != nil || got.Ref == "" || !got.SpawnMayHaveBeenSent {
			t.Errorf("another command was blocked: %+v, %v", got, err)
		}
	}
	if got := p.storedTerminal(t, p.tenantID, in.TerminalID); got.Result != nil || !got.SpawnMayHaveBeenSent {
		t.Errorf("record before the reply = %+v", got)
	}
	close(answer)
	if err := <-done; err != nil || !p.storedTerminal(t, p.tenantID, in.TerminalID).SpawnMayHaveBeenSent || len(p.daemon.spawns) != 3 {
		t.Fatalf("spawns = %d, want three distinct commands, error = %v", len(p.daemon.spawns), err)
	}
	p.requireNoJobs(t)
}

func requireResult(t *testing.T, terminal domain.Terminal, want domain.Result) {
	t.Helper()
	var got domain.Result
	if terminal.Result != nil {
		got = terminal.Result.Result
	}
	if got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
}

// setSpawnState puts a terminal into the state left by an interrupted server.
func (f fixture) setSpawnState(t *testing.T, id domain.TerminalID, sent, kill bool) {
	t.Helper()
	if _, err := f.db.OpenSuperuser(t).Exec(t.Context(), `UPDATE public.ws_terminals SET spawn_may_have_been_sent = $2, kill_requested = $3 WHERE id = $1`, id.UUID(), sent, kill); err != nil {
		t.Fatalf("set spawn state: %v", err)
	}
}

// The run read as connected may be replaced before the spawn is claimed. Its reconciliation has then passed over the
// terminal, so claiming the spawn for the earlier run would leave the terminal without a result.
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
				if _, err := p.connections.Reconcile(t.Context(), current); err != nil {
					t.Fatal(err)
				}
			}
			id := domain.NewTerminalID()
			_, err := p.svc.Launch(teamManager(t.Context(), p.tenantID), service.LaunchInput{TenantID: p.tenantID, TerminalID: id, WorkspaceID: p.ID, Argv: []string{"true"}})
			_ = apperrtest.RequireCode(t, err, public.CodeWorkspaceOffline)
			stored := p.storedTerminal(t, p.tenantID, id)
			requireResult(t, stored, domain.ResultStartFailed)
			if stored.SpawnMayHaveBeenSent || len(p.daemon.spawns) != 0 || p.events.Len() != 1 || stored.FinalEventID != "" {
				t.Fatalf("replaced connection: %+v, spawns=%d events=%d", stored, len(p.daemon.spawns), p.events.Len())
			}
			p.daemon.bootSequence = p.connectRun(t, next).StartSequence
			if repeated := p.storedTerminal(t, p.tenantID, id); repeated.ID != stored.ID || repeated.BootSequence != stored.BootSequence || repeated.Result == nil || repeated.Result.Result != domain.ResultStartFailed || p.daemon.bootCalls != 1 || len(p.daemon.spawns) != 0 || p.events.Len() != 1 {
				t.Fatal("reconnection dispatched or rebound an unsent command")
			}

			p.requireNoJobs(t)
		})
	}
}

func (a afterCommit) WithinTenantTx(ctx context.Context, tenantID uuid.UUID, opts *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	err := a.TenantTransactor.WithinTenantTx(ctx, tenantID, opts, fn)
	if err == nil {
		a.check()
	}
	return err
}

func TestUnscopedLaunchCannotSelectOrContactMachine(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	for _, ctx := range []context.Context{t.Context(), authctxtest.WithCustomer(t.Context(), uuid.NewV7(), p.tenantID, public.PermWrite, public.PermTeam)} {
		if _, err := p.svc.Launch(ctx, service.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, TerminalID: domain.NewTerminalID(), Argv: []string{"unexpected"}}); err == nil || p.daemon.bootCalls != 0 || len(p.daemon.spawns) != 0 {
			t.Fatal("unscoped execution reached machine")
		}
	}
}

func TestGrantDowngradeBeforeClaimStopsExecution(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	user := uuid.NewV7()
	manager := teamManager(t.Context(), p.tenantID)
	ctx := authctxtest.WithCustomer(t.Context(), user, p.tenantID, public.PermRead, public.PermExecute)
	grant := func(access string) {
		t.Helper()
		if err := p.svc.SetWorkspaceAccess(manager, registry.AccessInput{WorkspaceID: p.ID, User: user, Access: access}); err != nil {
			t.Fatal(err)
		}
	}
	grant(domain.ExecuteAccess)
	handle, err := p.svc.Open(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	changed := false
	probe := p.db.OpenSuperuser(t)
	p.svc.terminalService.Tx = afterCommit{TenantTransactor: p.pools.App, check: func() {
		var registered bool
		if probeErr := probe.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ws_terminals)`).Scan(&registered); probeErr != nil {
			t.Fatal(probeErr)
		}
		if registered && !changed {
			changed = true
			grant(domain.ReadAccess)
		}
	}}
	_, err = handle.Command("once").Spawn(ctx)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	if !changed || len(p.daemon.spawns) != 0 || p.events.Len() != 1 {
		t.Fatal("a pending launch retained execution permission", err)
	}
	p.requireNoJobs(t)
}

func TestPauseBetweenRegistrationAndSendCannotReplayAfterEnable(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := teamManager(t.Context(), p.tenantID)
	id := domain.NewTerminalID()
	paused := false
	p.svc.terminalService.Tx = afterCommit{TenantTransactor: p.pools.App, check: func() {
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
	_, err := p.svc.Launch(teamManager(ctx, p.tenantID), service.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, TerminalID: id, Argv: []string{"once"}})
	_ = apperrtest.RequireCode(t, err, public.CodeWorkspaceOffline)
	got := p.storedTerminal(t, p.tenantID, id)
	requireResult(t, got, domain.ResultStartFailed)
	if got.SpawnMayHaveBeenSent || got.KillRequested || got.AccessRevokedAt != nil || len(p.daemon.spawns) != 0 || p.events.Len() != 1 {
		t.Fatal("stale start escaped a pause")
	}
	p.requireNoJobs(t)
}

func TestCanceledBeforeTransportDoesNotLeaveAnUnfinishedCommand(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marked bool
	}{{"after registration", false}, {"after claim", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newWorkspaceCase(t)
			id := domain.NewTerminalID()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p.svc.terminalService.Tx = afterCommit{TenantTransactor: p.pools.App, check: func() {
				got := p.storedTerminal(t, p.tenantID, id)
				if got.Result == nil && got.SpawnMayHaveBeenSent == tc.marked {
					cancel()
				}
			}}
			_, err := p.svc.Launch(teamManager(ctx, p.tenantID), service.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, TerminalID: id, Argv: []string{"once"}})
			_ = apperrtest.RequireCode(t, err, public.CodeWorkspaceOffline)
			got := p.storedTerminal(t, p.tenantID, id)
			requireResult(t, got, domain.ResultStartFailed)
			if got.SpawnMayHaveBeenSent != tc.marked || got.FinalEventID != "" || len(p.daemon.spawns) != 0 || p.events.Len() != 1 {
				t.Fatalf("canceled before transport: %+v, sends=%d, events=%d", got, len(p.daemon.spawns), p.events.Len())
			}

			p.requireNoJobs(t)
		})
	}
}

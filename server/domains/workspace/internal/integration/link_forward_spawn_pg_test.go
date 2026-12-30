package integration_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"uuid"

	"google.golang.org/protobuf/proto"

	forwardingv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/daemon"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

type capturedForward struct {
	daemon.Forwarder
	target shared.Route
	job    shared.ForwardedSpawn
}

func TestAnotherTenantCannotResolveAWorkspaceRoute(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	connectLinkDaemon(t, srv, srv.linkWorkspace)
	if _, err := srv.Daemon.CurrentBoot(t.Context(), uuid.NewV7(), srv.WorkspaceID); !errors.Is(err, process.ErrNotConnected) {
		t.Fatalf("foreign tenant route lookup = %v, want no route", err)
	}
}

func TestForwardedSpawnRequiresTheExactConnection(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), linkWaitTimeout)
	defer cancel()
	id := domain.NewExecutionID()
	freshID := domain.NewExecutionID()
	var sends atomic.Int32
	answer := func(cmd *linkv1.Command) *linkv1.CommandReply {
		if spawn := cmd.GetSpawn(); spawn != nil {
			sends.Add(1)
			if cmd.GetExecutionId() != freshID.String() || spawn.GetSpec().GetScript() != "echo hello" {
				t.Error("unexpected execution or command")
			}
		}
		return linkDefaultReply(cmd)
	}
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.capabilities = []string{"pty", "exec_v1"}
	p.answer = answer
	p.handshake(t, srv.WorkspaceID, "run")
	welcome := p.next(t).GetWelcome()
	p.hello(t, welcome.GetStartSequence())
	waitForConnectionRoute(t, srv, srv.WorkspaceID)
	target := shared.Route{Holder: srv.Receiver.Holder, Credential: srv.CredentialID, Start: welcome.GetStartSequence(), Epoch: welcome.GetEpoch()}
	job := captureSpawn(t, srv, target, id, "echo hello")
	wire := sealLinkSpawn(t, srv, target, srv.WorkspaceID, job)
	for name, mutate := range map[string]func(*shared.Route, *public.WorkspaceID, *shared.ForwardedSpawn){
		"tenant":    func(_ *shared.Route, _ *public.WorkspaceID, j *shared.ForwardedSpawn) { j.TenantID = uuid.NewV7() },
		"workspace": func(_ *shared.Route, w *public.WorkspaceID, _ *shared.ForwardedSpawn) { *w = public.NewWorkspaceID() },
		"credential": func(r *shared.Route, _ *public.WorkspaceID, _ *shared.ForwardedSpawn) {
			r.Credential = domain.NewCredentialID()
		},
		"holder": func(r *shared.Route, _ *public.WorkspaceID, _ *shared.ForwardedSpawn) { r.Holder = uuid.NewV7() },
		"boot":   func(r *shared.Route, _ *public.WorkspaceID, _ *shared.ForwardedSpawn) { r.Start++ },
		"epoch":  func(r *shared.Route, _ *public.WorkspaceID, _ *shared.ForwardedSpawn) { r.Epoch++ },
		"execution": func(_ *shared.Route, _ *public.WorkspaceID, j *shared.ForwardedSpawn) {
			j.ExecutionID = domain.NewExecutionID()
		},
	} {
		r, w, j := target, srv.WorkspaceID, job
		mutate(&r, &w, &j)
		wrong := sealLinkSpawn(t, srv, r, w, j)
		if err := srv.Receiver.ForwardSpawn(ctx, r, w, wrong); !errors.Is(err, process.ErrNotConnected) {
			t.Fatalf("%s mismatch: %v", name, err)
		}
		wrong.SealedCommand = wire.GetSealedCommand()
		if err := srv.Receiver.ForwardSpawn(ctx, r, w, wrong); !errors.Is(err, process.ErrCommandUnreadable) {
			t.Fatalf("%s mismatch did not break authentication: %v", name, err)
		}
	}
	old := srv.Receiver
	srv.StartAnotherHolder(t)
	srv.InterceptSpawn(func(func() error) error { return context.DeadlineExceeded })
	next := openLinkPeer(t, srv, srv.linkWorkspace)
	next.capabilities = []string{"pty", "exec_v1"}
	next.answer = answer
	next.handshake(t, srv.WorkspaceID, "run")
	newer := next.next(t).GetWelcome()
	if newer.GetStartSequence() != target.Start || newer.GetEpoch() <= target.Epoch {
		t.Fatal("expected another connection of the same run")
	}
	next.hello(t, target.Start)
	waitForConnectionRoute(t, srv, srv.WorkspaceID)
	if _, err := old.Daemon.CurrentBoot(ctx, srv.TenantID, srv.WorkspaceID); err != nil {
		t.Fatalf("old route no longer present locally: %v", err)
	}
	if err := old.ForwardSpawn(ctx, target, srv.WorkspaceID, wire); !errors.Is(err, process.ErrNotConnected) {
		t.Fatalf("superseded in database: %v", err)
	}
	target.Holder, target.Epoch = srv.Receiver.Holder, newer.GetEpoch()
	last := openLinkPeer(t, srv, srv.linkWorkspace)
	last.capabilities = []string{"pty", "exec_v1"}
	last.answer = answer
	last.handshake(t, srv.WorkspaceID, "run")
	latest := last.next(t).GetWelcome()
	last.hello(t, latest.GetStartSequence())
	next.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
	stale := sealLinkSpawn(t, srv, target, srv.WorkspaceID, job)
	if err := srv.Receiver.ForwardSpawn(ctx, target, srv.WorkspaceID, stale); !errors.Is(err, process.ErrNotConnected) {
		t.Fatalf("old route after adoption: %v", err)
	}
	if sends.Load() != 0 {
		t.Fatal("stale route delivered a command")
	}
	target.Epoch = latest.GetEpoch()
	expired := job
	expired.ExpiresAt = 1
	if err := srv.Receiver.ForwardSpawn(ctx, target, srv.WorkspaceID, sealLinkSpawn(t, srv, target, srv.WorkspaceID, expired)); err == nil || sends.Load() != 0 {
		t.Fatal("an expired command reached the daemon")
	}
	retargeted := proto.CloneOf(wire)
	retargeted.Target.HolderId, retargeted.Target.Epoch = target.Holder.String(), target.Epoch
	if err := srv.Receiver.ForwardSpawn(ctx, target, srv.WorkspaceID, retargeted); !errors.Is(err, process.ErrCommandUnreadable) || sends.Load() != 0 {
		t.Fatalf("retargeted request: %d sends, %v", sends.Load(), err)
	}
	fresh := captureSpawn(t, srv, target, freshID, "echo hello")
	if err := srv.Receiver.ForwardSpawn(ctx, target, srv.WorkspaceID, sealLinkSpawn(t, srv, target, srv.WorkspaceID, fresh)); err != nil || sends.Load() != 1 {
		t.Fatalf("new command on current route: %d sends, %v", sends.Load(), err)
	}
}

func TestForwardedSpawnRequiresAnUnusedAttempt(t *testing.T) {
	for _, scenario := range []string{"already confirmed", "already sent", "kill", "result", "revoked elsewhere", "different execution", "different workspace", "later boot", "other holder started a later boot"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			srv := newLinkServer(t)
			ctx, cancel := context.WithTimeout(t.Context(), linkWaitTimeout)
			defer cancel()
			var sends atomic.Int32
			p := openLinkPeer(t, srv, srv.linkWorkspace)
			p.capabilities = []string{"pty", "exec_v1"}
			p.answer = func(cmd *linkv1.Command) *linkv1.CommandReply {
				if cmd.GetSpawn() != nil {
					sends.Add(1)
				}
				return linkDefaultReply(cmd)
			}
			p.handshake(t, srv.WorkspaceID, "run")
			welcome := p.next(t).GetWelcome()
			p.hello(t, welcome.GetStartSequence())
			waitForConnectionRoute(t, srv, srv.WorkspaceID)
			target := shared.Route{Holder: srv.Receiver.Holder, Credential: srv.CredentialID, Start: welcome.GetStartSequence(), Epoch: welcome.GetEpoch()}
			id := domain.NewExecutionID()
			job := captureSpawn(t, srv, target, id, "true")
			wire := sealLinkSpawn(t, srv, target, srv.WorkspaceID, job)
			receiver := srv.Receiver
			claim := func() {
				t.Helper()
				rec, found, err := srv.Terminals.Get(ctx, srv.TenantID, srv.WorkspaceID, id)
				if err != nil || !found {
					t.Fatalf("Get terminal: %v", err)
				}
				if _, err = srv.Terminals.Claim(ctx, terminals.ClaimRequest{
					TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, ExecutionID: id,
					CredentialID: rec.CredentialID, BootSequence: rec.BootSequence,
					ConnectionEpoch: rec.ConnectionEpoch, AccessRevision: rec.AccessRevision,
				}); err != nil {
					t.Fatalf("Claim: %v", err)
				}
			}
			switch scenario {
			case "already confirmed":
				if err := receiver.ForwardSpawn(ctx, target, srv.WorkspaceID, wire); err != nil {
					t.Fatal(err)
				}
			case "already sent":
				claim()
			case "kill":
				if _, err := srv.Terminals.Stop(ctx, terminals.StopRequest{TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, ExecutionID: id, StopID: "stop-" + id.String()}); err != nil {
					t.Fatal(err)
				}
			case "result":
				claim()
				p.finishAndWait(t, srv, srv.WorkspaceID, exitReport(id.String(), 0, 0))
			case "revoked elsewhere":
				srv.RevokeElsewhere(t)
			case "other holder started a later boot":
				srv.StartAnotherHolder(t)
				next := openLinkPeer(t, srv, srv.linkWorkspace)
				next.handshake(t, srv.WorkspaceID, "later-run")
				if next.next(t).GetWelcome().GetStartSequence() <= target.Start {
					t.Fatal("missing newer boot assignment")
				}
			case "later boot":
				next := openLinkPeer(t, srv, srv.linkWorkspace)
				next.capabilities = []string{"pty", "exec_v1"}
				next.answer = p.answer
				next.handshake(t, srv.WorkspaceID, "another-run")
				welcome := next.next(t).GetWelcome()
				target.Start, target.Epoch = welcome.GetStartSequence(), welcome.GetEpoch()
				wire = sealLinkSpawn(t, srv, target, srv.WorkspaceID, job)
				p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_SUPERSEDED)
				next.hello(t, target.Start)
				waitForConnectionRoute(t, srv, srv.WorkspaceID)
			case "different execution":
				other := domain.NewExecutionID()
				_ = captureSpawn(t, srv, target, other, "true")
				wire.ExecutionId = other.String()
			case "different workspace":
				other := srv.NewWorkspace(t)
				connectLinkDaemon(t, srv, other)
				job.ExecutionID = linkLaunchExecution(t, srv, other.WorkspaceID).ID
				wire = sealLinkSpawn(t, srv, target, srv.WorkspaceID, job)
			}
			before := sends.Load()
			want := process.ErrNotConnected
			if scenario == "different execution" {
				want = process.ErrCommandUnreadable
			}
			if err := receiver.ForwardSpawn(ctx, target, srv.WorkspaceID, wire); !errors.Is(err, want) || sends.Load() != before {
				t.Fatalf("unavailable task: %d sends, error = %v, want %v", sends.Load()-before, err, want)
			}
		})
	}
}

func (f *capturedForward) Lookup(context.Context, uuid.UUID, public.WorkspaceID) (shared.Route, bool, error) {
	return f.target, true, nil
}

func (f *capturedForward) HasPeer(id uuid.UUID) bool { return id == f.target.Holder }

func (f *capturedForward) Machine(_ context.Context, target shared.Route, tenant uuid.UUID, workspace public.WorkspaceID) (shared.Machine, error) {
	if target != f.target {
		return shared.Machine{}, process.ErrNotConnected
	}
	return spawnMachine(target, tenant, workspace, true), nil
}

func (f *capturedForward) ForwardSpawn(_ context.Context, target shared.Route, _ public.WorkspaceID, job shared.ForwardedSpawn) (bool, error) {
	if f.target != target || !f.job.ExecutionID.IsZero() {
		return false, process.ErrNotSent
	}
	f.job = job
	return true, context.DeadlineExceeded
}

func captureSpawn(t *testing.T, srv *linkServer, target shared.Route, id domain.ExecutionID, script string) shared.ForwardedSpawn {
	t.Helper()
	forwarder := &capturedForward{target: target}
	_, err := srv.caller(remoteDaemon(forwarder, forwarder)).Launch(srv.Member(t.Context()), process.LaunchInput{TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, ExecutionID: id, Script: script})
	_ = apperrtest.RequireCode(t, err, public.CodeOutcomeUnknown)
	if forwarder.job.ExecutionID != id || forwarder.job.Command.Script != script || linkGetExecutionRecord(t, srv, srv.WorkspaceID, id).SpawnMayHaveBeenSent {
		t.Fatal("attempt was not captured before the claim")
	}
	return forwarder.job
}

func sealLinkSpawn(t *testing.T, srv *linkServer, target shared.Route, workspace public.WorkspaceID, job shared.ForwardedSpawn) *forwardingv1.ForwardSpawnRequest {
	t.Helper()
	wire, err := link.SealSpawn(srv.keyring, target, workspace, job)
	if err != nil || wire.GetSealedCommand().GetCiphertext() == "" {
		t.Fatal("missing sealed command", err)
	}
	return wire
}

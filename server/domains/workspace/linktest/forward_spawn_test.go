package linktest_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

// Hold the actual outbound envelope before the receiving server sees it.
type capturedForward struct {
	target link.Route
	job    shared.ForwardedSpawn
}

func TestAnotherTenantCannotResolveAWorkspaceRoute(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	connectDaemon(t, srv, srv.Workspace)
	if _, err := srv.Daemon.CurrentBoot(t.Context(), uuid.NewV7(), srv.WorkspaceID); !errors.Is(err, process.ErrNotConnected) {
		t.Fatalf("foreign tenant route lookup = %v, want no route", err)
	}
}

func TestForwardedSpawnRequiresTheExactConnection(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), waitTimeout)
	defer cancel()
	id := domain.NewTerminalID()
	freshID := domain.NewTerminalID()
	var sends atomic.Int32
	answer := func(cmd *linkv1.Command) (linkv1.ReplyStatus, bool) {
		if cmd.GetKind() == linkv1.CommandKind_COMMAND_KIND_SPAWN {
			sends.Add(1)
			if cmd.GetTerminalId() != freshID.String() || !slices.Equal(cmd.GetArgv(), []string{"echo", "hello"}) {
				t.Error("unexpected terminal or command")
			}
		}
		return linkv1.ReplyStatus_REPLY_STATUS_OK, true
	}
	p := open(t, srv, srv.Workspace)
	p.answer = answer
	p.handshake(t, srv.WorkspaceID, "run")
	welcome := p.next(t).GetWelcome()
	p.hello(t, welcome.GetStartSequence())
	waitForRoute(t, srv, srv.WorkspaceID)
	target := link.Route{Holder: srv.Receiver.Holder, Credential: srv.CredentialID, Start: welcome.GetStartSequence(), Epoch: welcome.GetEpoch()}
	job := captureSpawn(t, srv, target, id, []string{"echo", "hello"})
	for name, mutate := range map[string]func(*link.Route, *public.WorkspaceID, *shared.ForwardedSpawn){
		"tenant":    func(_ *link.Route, _ *public.WorkspaceID, j *shared.ForwardedSpawn) { j.TenantID = uuid.NewV7() },
		"workspace": func(_ *link.Route, w *public.WorkspaceID, _ *shared.ForwardedSpawn) { *w = public.NewWorkspaceID() },
		"credential": func(r *link.Route, _ *public.WorkspaceID, _ *shared.ForwardedSpawn) {
			r.Credential = domain.NewCredentialID()
		},
		"holder":   func(r *link.Route, _ *public.WorkspaceID, _ *shared.ForwardedSpawn) { r.Holder = uuid.NewV7() },
		"boot":     func(r *link.Route, _ *public.WorkspaceID, _ *shared.ForwardedSpawn) { r.Start++ },
		"epoch":    func(r *link.Route, _ *public.WorkspaceID, _ *shared.ForwardedSpawn) { r.Epoch++ },
		"terminal": func(_ *link.Route, _ *public.WorkspaceID, j *shared.ForwardedSpawn) { j.TerminalID = uuid.NewV7() },
	} {
		r, w, j := target, srv.WorkspaceID, job
		mutate(&r, &w, &j)
		if err := srv.Receiver.ForwardSpawn(ctx, r, w, j); !errors.Is(err, process.ErrNotConnected) {
			t.Fatalf("%s mismatch: %v", name, err)
		}
	}
	// A second holder accepts a new connection while the old one stays open.
	old := srv.Receiver
	srv.StartAnotherHolder(t)
	// Only explicit forwards can reach the socket in this test.
	srv.InterceptSpawn(func(func() error) error { return context.DeadlineExceeded })
	next := open(t, srv, srv.Workspace)
	next.answer = answer
	next.handshake(t, srv.WorkspaceID, "run")
	newer := next.next(t).GetWelcome()
	if newer.GetStartSequence() != target.Start || newer.GetEpoch() <= target.Epoch {
		t.Fatal("expected another connection of the same run")
	}
	next.hello(t, target.Start)
	waitForRoute(t, srv, srv.WorkspaceID)
	if _, err := old.Daemon.CurrentBoot(ctx, srv.TenantID, srv.WorkspaceID); err != nil {
		t.Fatalf("old route no longer present locally: %v", err)
	}
	if err := old.ForwardSpawn(ctx, target, srv.WorkspaceID, job); !errors.Is(err, process.ErrNotConnected) {
		t.Fatalf("superseded in database: %v", err)
	}
	// Reconnect on the second holder. A late request cannot switch to the new socket.
	target.Holder, target.Epoch = srv.Receiver.Holder, newer.GetEpoch()
	last := open(t, srv, srv.Workspace)
	last.answer = answer
	last.handshake(t, srv.WorkspaceID, "run")
	latest := last.next(t).GetWelcome()
	last.hello(t, latest.GetStartSequence())
	next.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
	if err := srv.Receiver.ForwardSpawn(ctx, target, srv.WorkspaceID, job); !errors.Is(err, process.ErrNotConnected) {
		t.Fatalf("old route after adoption: %v", err)
	}
	if sends.Load() != 0 {
		t.Fatal("stale route delivered a command")
	}
	target.Epoch = latest.GetEpoch()
	expired := job
	expired.ExpiresAt = 1
	if err := srv.Receiver.ForwardSpawn(ctx, target, srv.WorkspaceID, expired); err == nil || sends.Load() != 0 {
		t.Fatal("an expired command reached the daemon")
	}
	if err := srv.Receiver.ForwardSpawn(ctx, target, srv.WorkspaceID, job); !errors.Is(err, process.ErrCommandUnreadable) || sends.Load() != 0 {
		t.Fatalf("retargeted request: %d sends, %v", sends.Load(), err)
	}
	fresh := captureSpawn(t, srv, target, freshID, []string{"echo", "hello"})
	if err := srv.Receiver.ForwardSpawn(ctx, target, srv.WorkspaceID, fresh); err != nil || sends.Load() != 1 {
		t.Fatalf("new command on current route: %d sends, %v", sends.Load(), err)
	}
}

func TestForwardedSpawnRequiresAnUnusedAttempt(t *testing.T) {
	for _, scenario := range []string{"already confirmed", "already sent", "kill", "result", "revoked elsewhere", "different terminal", "different workspace", "unresolved before claim", "unresolved", "later boot", "other holder started a later boot"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			srv := linktest.New(t)
			ctx, cancel := context.WithTimeout(t.Context(), waitTimeout)
			defer cancel()
			var sends atomic.Int32
			p := open(t, srv, srv.Workspace)
			p.answer = func(cmd *linkv1.Command) (linkv1.ReplyStatus, bool) {
				if cmd.GetKind() == linkv1.CommandKind_COMMAND_KIND_SPAWN {
					sends.Add(1)
				}
				return linkv1.ReplyStatus_REPLY_STATUS_OK, true
			}
			p.handshake(t, srv.WorkspaceID, "run")
			welcome := p.next(t).GetWelcome()
			p.hello(t, welcome.GetStartSequence())
			waitForRoute(t, srv, srv.WorkspaceID)
			target := link.Route{Holder: srv.Receiver.Holder, Credential: srv.CredentialID, Start: welcome.GetStartSequence(), Epoch: welcome.GetEpoch()}
			id := domain.NewTerminalID()
			job := captureSpawn(t, srv, target, id, []string{"true"})
			receiver := srv.Receiver
			switch scenario {
			case "already confirmed":
				if err := receiver.ForwardSpawn(ctx, target, srv.WorkspaceID, job); err != nil {
					t.Fatal(err)
				}
			case "already sent":
				srv.SetSpawnSent(t, id, true)
			case "kill":
				kill(t, srv, id)
			case "result":
				srv.SetSpawnSent(t, id, true)
				p.sendExit(t, id)
				p.requireEventAck(t, id)
			case "revoked elsewhere":
				srv.RevokeElsewhere(t)
			case "unresolved before claim":
				invalid := exitEvent(id)
				invalid.StdoutOffset = new(int64(-1))
				p.sendEvent(t, invalid)
				p.requireEventReject(t, id, linkv1.EventRejectReason_EVENT_REJECT_REASON_INVALID_EVENT)
				if got := getTerminal(t, srv, id); !got.UnresolvedReported || got.SpawnMayHaveBeenSent || got.Result != nil {
					t.Fatalf("lost report before claim: %+v", got)
				}
			case "unresolved":
				srv.SetSpawnSent(t, id, true)
				srv.MarkUnresolved(t, id)
			case "other holder started a later boot":
				srv.StartAnotherHolder(t)
				next := open(t, srv, srv.Workspace)
				next.handshake(t, srv.WorkspaceID, "later-run")
				if next.next(t).GetWelcome().GetStartSequence() <= target.Start {
					t.Fatal("missing newer boot assignment")
				}
			case "later boot":
				next := open(t, srv, srv.Workspace)
				next.answer = p.answer
				next.handshake(t, srv.WorkspaceID, "another-run")
				welcome := next.next(t).GetWelcome()
				target.Start, target.Epoch = welcome.GetStartSequence(), welcome.GetEpoch()
				p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_SUPERSEDED)
				next.hello(t, target.Start)
				waitForRoute(t, srv, srv.WorkspaceID)
			case "different terminal":
				other := domain.NewTerminalID()
				_ = captureSpawn(t, srv, target, other, []string{"true"})
				job.TerminalID = other.UUID()
			case "different workspace":
				other := srv.NewWorkspace(t)
				connectDaemon(t, srv, other)
				job.TerminalID = createTerminal(t, srv, other.WorkspaceID).ID.UUID()
			}
			before := sends.Load()
			want := process.ErrNotConnected
			if scenario == "different terminal" {
				want = process.ErrCommandUnreadable
			}
			if err := receiver.ForwardSpawn(ctx, target, srv.WorkspaceID, job); !errors.Is(err, want) || sends.Load() != before {
				t.Fatalf("unavailable task: %d sends, error = %v, want %v", sends.Load()-before, err, want)
			}
		})
	}
}

func (f *capturedForward) Resolve(context.Context, uuid.UUID, public.WorkspaceID) (link.Route, error) {
	return f.target, nil
}

func (f *capturedForward) ForwardSpawn(_ context.Context, target link.Route, _ public.WorkspaceID, job shared.ForwardedSpawn) (bool, error) {
	if f.target != target || !f.job.Command.IsZero() {
		return false, process.ErrNotSent
	}
	f.job = job
	return true, context.DeadlineExceeded
}

func captureSpawn(t *testing.T, srv *linktest.Server, target link.Route, id domain.TerminalID, args []string) shared.ForwardedSpawn {
	t.Helper()
	forwarder := &capturedForward{target: target}
	_, err := srv.RemoteCaller(forwarder).Launch(srv.Manager(t.Context()), domain.LaunchInput{TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, TerminalID: id, Argv: args})
	_ = apperrtest.RequireCode(t, err, public.CodeOutcomeUnknown)
	if forwarder.job.Command.IsZero() || getTerminal(t, srv, id).SpawnMayHaveBeenSent {
		t.Fatal("attempt was not captured before the claim")
	}
	return forwarder.job
}

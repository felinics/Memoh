package integration_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// Keep the original envelope in flight while the caller loses its reply.
type delayedSpawnPeer struct {
	spawnPeer
	target shared.Route
	job    shared.ForwardedSpawn
}

func (f *delayedSpawnPeer) ForwardSpawn(_ context.Context, target shared.Route, _ public.WorkspaceID, job shared.ForwardedSpawn) (bool, error) {
	f.target, f.job = target, job
	return true, context.DeadlineExceeded
}

func TestForwardedSpawnRechecksMembershipAfterRegistrationLock(t *testing.T) {
	for _, change := range []string{"member removed", "expired", "attempt changed", "already claimed", "unchanged"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			p := newWorkspaceCase(t)
			p.daemon.pty = true
			peer := &delayedSpawnPeer{p: p, holder: uuid.NewV7()}
			daemon := remoteDaemon(peer, peer)
			caller := process.New(process.Dependencies{
				Base: p.svc.processService.Base, Events: p.events,
				Daemon: daemon, Terminals: p.termAdapter, ToolIndex: p.toolIndex, Routes: daemon.LookupRoute,
			})
			id := domain.NewExecutionID()
			_, launchErr := caller.Launch(p.dispatchMember(t), process.LaunchInput{
				TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: id, Script: "once",
			})
			_ = apperrtest.RequireCode(t, launchErr, public.CodeOutcomeUnknown)
			before := p.storedExecution(t, p.tenantID, id)
			if peer.job.Command.Script != "once" || before.SpawnMayHaveBeenSent || before.Initiator != p.memberID {
				t.Fatal("expected the member's original unclaimed script attempt")
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var clock atomic.Int64
			clock.Store(peer.job.ExpiresAt - 1)
			p.svc.processService.Now = func() time.Time { return time.UnixMilli(clock.Load()) }
			deliver := func() error {
				_, err := peer.spawnPeer.ForwardSpawn(ctx, peer.target, p.ID, peer.job)
				return err
			}
			err := p.whileHolding(t, func(c context.Context, tx db.Tx) error {
				if _, err := p.store.LockRegistration(c, tx, p.tenantID, p.ID); err != nil {
					return err
				}
				return nil
			}, deliver, func() {
				switch change {
				case "already claimed":
					// Compete after the holder has read Redis and is waiting on PostgreSQL.
					_, claimErr := p.terminals.Claim(ctx, terminals.ClaimRequest{
						TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: id,
						CredentialID: before.CredentialID, BootSequence: before.BootSequence,
						ConnectionEpoch: p.daemon.epoch, AccessRevision: peer.job.Command.AccessRevision,
					})
					if claimErr != nil {
						t.Fatal(claimErr)
					}
				case "member removed":
					p.tenants.removeMember(p.tenantID, before.Initiator)
				case "expired":
					clock.Store(peer.job.ExpiresAt)
				case "attempt changed":
					replacement := before
					replacement.BootSequence++
					replaceAttempt(ctx, t, p.redis, replacement, p.daemon.epoch)
				}
			})
			want := before
			if change == "unchanged" {
				if err != nil || len(p.daemon.spawns) != 1 || p.daemon.spawns[0].Script != "once" || p.daemon.spawns[0].ExecutionID != id {
					t.Fatalf("valid claim: sends = %d, error = %v", len(p.daemon.spawns), err)
				}
				if replayErr := deliver(); !errors.Is(replayErr, process.ErrNotConnected) || len(p.daemon.spawns) != 1 {
					t.Fatalf("replay: sends = %d, error = %v", len(p.daemon.spawns), replayErr)
				}
			} else if !errors.Is(err, process.ErrNotConnected) || len(p.daemon.spawns) != 0 {
				t.Fatalf("invalid claim: sends = %d, error = %v", len(p.daemon.spawns), err)
			}
			want.SpawnMayHaveBeenSent = change == "unchanged" || change == "already claimed"
			if change == "attempt changed" {
				want.BootSequence++
			}
			if p.storedExecution(t, p.tenantID, id) != want || p.events.Len() != 0 || p.terminalRecord(t, id).StartConfirmed {
				t.Fatal("holder changed the attempt or invented startup evidence")
			}
		})
	}
}

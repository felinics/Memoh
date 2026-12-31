package integration_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/revocation"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type checkedRevocations struct {
	revocation.Notifier
	ready   <-chan struct{}
	checked chan<- domain.CredentialID
}

func (w checkedRevocations) WatchRevocation(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, id domain.CredentialID, check func(context.Context)) error {
	if w.ready != nil {
		select {
		case <-w.ready:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return w.Notifier.WatchRevocation(ctx, tenant, workspace, id, func(signalCtx context.Context) {
		check(signalCtx)
		select {
		case w.checked <- id:
		case <-ctx.Done():
		}
	})
}

// Both holders use separate Redis connections in the same isolated namespace.
func linkRedisClients(t *testing.T) (*redis.Client, *redis.Client) {
	t.Helper()
	cfg := redistest.Connect(t).NewConfig()
	openClient := func() *redis.Client {
		client, err := redis.Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	return openClient(), openClient()
}

func waitForCredentialCheck(t *testing.T, checked <-chan domain.CredentialID, id domain.CredentialID) {
	t.Helper()
	timer := time.NewTimer(linkWaitTimeout)
	defer timer.Stop()
	for {
		select {
		case got := <-checked:
			if got == id {
				return
			}
		case <-timer.C:
			t.Fatal("credential was not checked")
		}
	}
}

func TestRevocationClosesConnectionsOnAnotherHolder(t *testing.T) {
	t.Parallel()
	first, second := linkRedisClients(t)
	srv := newLinkServerWithRevocations(t, first, nil)
	ctx := t.Context()
	oldAPI := srv.API
	oldDaemon := srv.Daemon
	other := srv.NewWorkspace(t)
	connectLinkDaemon(t, srv, other)
	routed := openLinkPeer(t, srv, srv.linkWorkspace)
	routed.capabilities = []string{"pty", "exec_v1"}
	routed.handshake(t, srv.WorkspaceID, "instance")
	welcome := routed.next(t).GetWelcome()
	routed.hello(t, welcome.GetStartSequence())
	waitForConnectionRoute(t, srv, srv.WorkspaceID)
	route := shared.Route{Holder: srv.Receiver.Holder, Credential: srv.CredentialID, Start: welcome.GetStartSequence(), Epoch: welcome.GetEpoch()}
	routes := srv.redisRoutes(first, 0)
	if ok, err := routes.Publish(ctx, srv.TenantID, srv.WorkspaceID, route); !ok || err != nil {
		t.Fatalf("publish: %v, %v", ok, err)
	}
	id := linkLaunchExecution(t, srv, srv.WorkspaceID).ID
	waiting := openLinkPeer(t, srv, srv.linkWorkspace)
	waiting.handshake(t, srv.WorkspaceID, "instance")
	possible := waiting.next(t).GetWelcome()
	waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
	waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
	srv.StartRevocationHolder(t, second)
	linkRevoke(t, srv, srv.linkWorkspace)
	routed.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
	waiting.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
	if got := linkGetExecutionRecord(t, srv, srv.WorkspaceID, id); got.Result != nil {
		t.Fatalf("result after remote revocation: %+v", got)
	}
	if _, err := oldDaemon.CurrentBoot(ctx, srv.TenantID, srv.WorkspaceID); err == nil {
		t.Fatal("revoked local route is still active")
	}
	if _, ok, err := routes.Lookup(ctx, srv.TenantID, srv.WorkspaceID); err != nil || ok {
		t.Fatalf("revoked route lookup: %v, %v", ok, err)
	}
	for _, epoch := range []uint64{route.Epoch, possible.GetEpoch()} {
		route.Epoch = epoch
		if ok, err := routes.Publish(ctx, srv.TenantID, srv.WorkspaceID, route); ok || err != nil {
			t.Fatalf("accepted a late registration or writeback: %v, %v", ok, err)
		}
	}
	if _, err := oldAPI.Launch(srv.Member(ctx), process.LaunchInput{TenantID: srv.TenantID, WorkspaceID: other.WorkspaceID, ExecutionID: domain.NewExecutionID(), Script: "true"}); err != nil {
		t.Fatalf("unrelated connection was affected: %v", err)
	}
}

func TestRevocationSignalsCannotReplaceDatabaseEvidence(t *testing.T) {
	t.Parallel()
	first, second := linkRedisClients(t)
	srv := newLinkServerWithRevocations(t, first, nil)
	ctx := t.Context()
	p := connectLinkDaemon(t, srv, srv.linkWorkspace)
	waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
	// A forged message on the exact channel cannot revoke an active credential.
	if err := second.Publish(ctx, revocation.Channel(srv.TenantID, srv.WorkspaceID, srv.CredentialID), "revoked"); err != nil {
		t.Fatal(err)
	}
	waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
	execution := linkLaunchExecution(t, srv, srv.WorkspaceID)
	// The same credential ID on a different tenant or Workspace does not name this subscription.
	for _, channel := range []string{revocation.Channel(uuid.NewV7(), srv.WorkspaceID, srv.CredentialID), revocation.Channel(srv.TenantID, public.NewWorkspaceID(), srv.CredentialID)} {
		if err := second.Publish(ctx, channel, "revoked"); err != nil {
			t.Fatal(err)
		}
	}
	srv.StartRevocationHolder(t, second)
	srv.Events.Err = errors.New("transaction rolled back")
	err := srv.Revoke(ctx)
	if err == nil {
		t.Fatal("revocation committed without the exit event")
	}
	srv.Events.Err = nil
	if result := linkGetExecutionRecord(t, srv, srv.WorkspaceID, execution.ID).Result; result != nil {
		t.Fatalf("rollback left a result: %+v", result)
	}
	routes := srv.redisRoutes(first, 0)
	if ok, routeErr := routes.Publish(ctx, srv.TenantID, srv.WorkspaceID, shared.Route{Holder: uuid.NewV7(), Credential: srv.CredentialID, Start: 1, Epoch: 1}); !ok || routeErr != nil {
		t.Fatalf("rollback left a Redis fence: %v, %v", ok, routeErr)
	}
	p.finishAndWait(t, srv, srv.WorkspaceID, exitReport(execution.ID.String(), 0, 0))
	linkRevoke(t, srv, srv.linkWorkspace)
	p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
	replacement := srv.BindDevice(t, srv.WorkspaceID)
	connectLinkDaemon(t, srv, replacement)
	waitForCredentialCheck(t, srv.Checked, replacement.CredentialID)
	_ = apperrtest.RequireCode(t, srv.Revoke(ctx), public.CodeConflict)
	if err = srv.API.NotifyRevocation(ctx, domain.WorkspaceCredential{ID: srv.CredentialID, TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID}); err != nil {
		t.Fatal(err)
	}
	linkLaunchExecution(t, srv, srv.WorkspaceID)
}

func TestRedisLateHelloAfterRemoteRevocationDoesNotAdoptTheRoute(t *testing.T) {
	t.Parallel()
	first, second := linkRedisClients(t)
	srv := newLinkServerWithRevocations(t, first, nil)
	testLateHelloAfterRevocation(t, srv, func() {
		waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
		srv.StartRevocationHolder(t, second)
		linkRevoke(t, srv, srv.linkWorkspace)
	})
}

func TestHolderCatchesARevocationBeforeSubscription(t *testing.T) {
	t.Parallel()
	first, second := linkRedisClients(t)
	ready := make(chan struct{})
	srv := newLinkServerWithRevocations(t, first, ready)
	p := connectLinkDaemon(t, srv, srv.linkWorkspace)
	srv.StartRevocationHolder(t, second)
	linkRevoke(t, srv, srv.linkWorkspace)
	close(ready)
	p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
}

func revokeWithUnavailablePublisher(t *testing.T, srv *linkServer, second *redis.Client) {
	t.Helper()
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	err := srv.Revoke(t.Context())
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != public.CodeDaemonFailed || !ae.Retryable {
		t.Fatalf("expected a retryable notification error, got %v", err)
	}
}

func TestRetryAfterRedisFailurePublishesOnlyTheMissingNotice(t *testing.T) {
	t.Parallel()
	first, second := linkRedisClients(t)
	srv := newLinkServerWithRevocations(t, first, nil)
	p := connectLinkDaemon(t, srv, srv.linkWorkspace)
	waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
	id := linkLaunchExecution(t, srv, srv.WorkspaceID).ID
	srv.StartRevocationHolder(t, second)
	revokeWithUnavailablePublisher(t, srv, second)
	if got := linkGetExecutionRecord(t, srv, srv.WorkspaceID, id); got.Result != nil {
		t.Fatal("notification failure lost the committed revocation")
	}
	srv.StartRevocationHolder(t, first)
	_ = apperrtest.RequireCode(t, srv.Revoke(t.Context()), public.CodeConflict)
	if err := srv.API.NotifyRevocation(t.Context(), domain.WorkspaceCredential{ID: srv.CredentialID, TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID}); err != nil {
		t.Fatal(err)
	}
	p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
	if got := srv.Events.Len(); got != 1 {
		t.Fatalf("retry produced %d access events, want one", got)
	}
}

func TestHolderRecoversRevocationWithoutPublishOrReconnect(t *testing.T) {
	for _, tc := range []struct {
		name    string
		withJob bool
	}{
		{name: "publisher disappeared after commit while idle"},
		{name: "publish failed during a process", withJob: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			first, second := linkRedisClients(t)
			srv := newLinkServerWithRevocations(t, first, nil)
			srv.SetRevocationInterval(t, 50*time.Millisecond)
			old := srv.Daemon
			p := connectLinkDaemon(t, srv, srv.linkWorkspace)
			checked := srv.Checked
			waitForCredentialCheck(t, checked, srv.CredentialID)
			routes := srv.redisRoutes(first, 0)
			route := shared.Route{Holder: srv.Receiver.Holder, Credential: srv.CredentialID, Start: 1, Epoch: 1}
			if ok, err := routes.Publish(t.Context(), srv.TenantID, srv.WorkspaceID, route); err != nil || !ok {
				t.Fatalf("initial route: %v, %v", ok, err)
			}
			if tc.withJob {
				id := linkLaunchExecution(t, srv, srv.WorkspaceID).ID
				srv.StartRevocationHolder(t, second)
				revokeWithUnavailablePublisher(t, srv, second)
				if got := linkGetExecutionRecord(t, srv, srv.WorkspaceID, id); got.Result != nil {
					t.Fatalf("result after failed notification: %+v", got)
				}
			} else {
				// Stop at the commit boundary. No Redis command is sent.
				srv.RevokeElsewhere(t)
			}
			p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
			if _, err := old.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
				t.Fatal("revoked local route is still active")
			}
			// Repair can finish after the close frame is delivered.
			for deadline := time.Now().Add(linkWaitTimeout); ; time.Sleep(5 * time.Millisecond) {
				if _, ok, err := routes.Lookup(t.Context(), srv.TenantID, srv.WorkspaceID); err != nil {
					t.Fatal(err)
				} else if !ok {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("revoked Redis route survived the lost notification")
				}
			}
			route.Epoch++
			if ok, err := routes.Publish(t.Context(), srv.TenantID, srv.WorkspaceID, route); err != nil || ok {
				t.Fatalf("late route after missed notification: %v, %v", ok, err)
			}
			select {
			case <-checked:
				t.Fatal("unexpected notification or resubscription")
			default:
			}
		})
	}
}

func TestRedisCredentialReadTimeoutDoesNotRevokeAConnection(t *testing.T) {
	t.Parallel()
	first, second := linkRedisClients(t)
	srv := newLinkServerWithRevocations(t, first, nil)
	srv.SetRevocationInterval(t, 50*time.Millisecond)
	p := connectLinkDaemon(t, srv, srv.linkWorkspace)
	waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
	release := srv.BlockCredentialReads(t)
	if err := second.Publish(t.Context(), revocation.Channel(srv.TenantID, srv.WorkspaceID, srv.CredentialID), "revoked"); err != nil {
		t.Fatal(err)
	}
	waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
	requireConnectionAfterFailedCheck(t, srv, p, release)
}

func newRedisLinkServer(t *testing.T) *linkServer {
	t.Helper()
	first, _ := linkRedisClients(t)
	return newLinkServerWithRevocations(t, first, nil)
}

func TestRedisSilentConnectionChecksForAMissedRevocationBeforeClosing(t *testing.T) {
	testSilentConnectionClose(t, newRedisLinkServer)
}

func TestRedisSilentConnectionStopsBeforeTheFinalCredentialRead(t *testing.T) {
	t.Parallel()
	testBlockedFinalRead(t, newRedisLinkServer(t))
}

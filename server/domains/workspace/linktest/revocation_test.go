package linktest_test

import (
	"errors"
	"testing"
	"time"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

// Both holders use separate Redis connections in the same isolated namespace.
func revocationClients(t *testing.T) (*redis.Client, *redis.Client) {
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
	timer := time.NewTimer(waitTimeout)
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
	first, second := revocationClients(t)
	srv := linktest.NewWithRevocations(t, first)
	ctx := t.Context()
	oldAPI := srv.API
	oldDaemon := srv.Daemon
	other := srv.NewWorkspace(t)
	connectDaemon(t, srv, other)
	routed := open(t, srv, srv.Workspace)
	routed.handshake(t, srv.WorkspaceID, "instance")
	welcome := routed.next(t).GetWelcome()
	routed.hello(t, welcome.GetStartSequence())
	waitForRoute(t, srv, srv.WorkspaceID)
	route := link.Route{Holder: srv.Receiver.Holder, Credential: srv.CredentialID, Start: welcome.GetStartSequence(), Epoch: welcome.GetEpoch()}
	routes := link.RedisRoutes{Client: first}
	if ok, err := routes.Publish(ctx, srv.TenantID, srv.WorkspaceID, route); !ok || err != nil {
		t.Fatalf("publish: %v, %v", ok, err)
	}
	id := createTerminal(t, srv, srv.WorkspaceID).ID
	waiting := open(t, srv, srv.Workspace)
	waiting.handshake(t, srv.WorkspaceID, "instance")
	possible := waiting.next(t).GetWelcome()
	waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
	waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
	srv.StartRevocationHolder(t, second)
	revoke(t, srv, srv.Workspace)
	routed.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
	waiting.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
	if got := getTerminal(t, srv, id); got.Result != nil || got.AccessRevokedAt == nil || got.AccessRevokedAt.IsZero() || !got.KillRequested {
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
	if _, err := oldAPI.Launch(srv.Manager(ctx), domain.LaunchInput{TenantID: srv.TenantID, WorkspaceID: other.WorkspaceID, TerminalID: domain.NewTerminalID(), Argv: []string{"true"}}); err != nil {
		t.Fatalf("unrelated connection was affected: %v", err)
	}
}

func TestRevocationSignalsCannotReplaceDatabaseEvidence(t *testing.T) {
	t.Parallel()
	first, second := revocationClients(t)
	srv := linktest.NewWithRevocations(t, first)
	ctx := t.Context()
	p := connectDaemon(t, srv, srv.Workspace)
	waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
	// A forged message on the exact channel cannot revoke an active credential.
	if err := second.Publish(ctx, link.RevocationChannel(srv.TenantID, srv.WorkspaceID, srv.CredentialID), "revoked"); err != nil {
		t.Fatal(err)
	}
	waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
	trm := createTerminal(t, srv, srv.WorkspaceID)
	// The same credential ID on a different tenant or Workspace does not name this subscription.
	for _, channel := range []string{link.RevocationChannel(uuid.NewV7(), srv.WorkspaceID, srv.CredentialID), link.RevocationChannel(srv.TenantID, public.NewWorkspaceID(), srv.CredentialID)} {
		if err := second.Publish(ctx, channel, "revoked"); err != nil {
			t.Fatal(err)
		}
	}
	srv.StartRevocationHolder(t, second)
	srv.Events.Err = errors.New("transaction rolled back")
	_, err := srv.API.RevokeCredential(srv.Manager(ctx), domain.RevokeCredentialInput{TenantID: srv.TenantID, CredentialID: srv.CredentialID})
	if err == nil {
		t.Fatal("revocation committed without the exit event")
	}
	srv.Events.Err = nil
	if result := getTerminal(t, srv, trm.ID).Result; result != nil {
		t.Fatalf("rollback left a result: %+v", result)
	}
	routes := link.RedisRoutes{Client: first}
	if ok, routeErr := routes.Publish(ctx, srv.TenantID, srv.WorkspaceID, link.Route{Holder: uuid.NewV7(), Credential: srv.CredentialID, Start: 1, Epoch: 1}); !ok || routeErr != nil {
		t.Fatalf("rollback left a Redis fence: %v, %v", ok, routeErr)
	}
	p.sendExit(t, trm.ID)
	p.requireEventAck(t, trm.ID)
	revoke(t, srv, srv.Workspace)
	p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
	replacement := srv.IssueCredential(t, srv.WorkspaceID)
	connectDaemon(t, srv, replacement)
	waitForCredentialCheck(t, srv.Checked, replacement.CredentialID)
	revoke(t, srv, srv.Workspace)
	createTerminal(t, srv, srv.WorkspaceID)
}

func TestLateHelloAfterRemoteRevocationDoesNotAdoptTheRoute(t *testing.T) {
	t.Parallel()
	first, second := revocationClients(t)
	srv := linktest.NewWithRevocations(t, first)
	p := open(t, srv, srv.Workspace)
	p.handshake(t, srv.WorkspaceID, "instance")
	welcome := p.next(t).GetWelcome()
	waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
	old := srv.Daemon
	srv.StartRevocationHolder(t, second)
	revoke(t, srv, srv.Workspace)
	_ = p.trySend(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: &linkv1.Hello{StartSequence: welcome.GetStartSequence()}}})
	p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
	_ = p.requireEndedWithout(t, func(msg *linkv1.ConnectResponse) bool { return msg.GetCommand() != nil })
	if _, err := old.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
		t.Fatal("late Hello installed a revoked route")
	}
}

func TestHolderCatchesARevocationBeforeSubscription(t *testing.T) {
	t.Parallel()
	first, second := revocationClients(t)
	ready := make(chan struct{})
	srv := linktest.NewWithDelayedSubscription(t, first, ready)
	p := connectDaemon(t, srv, srv.Workspace)
	srv.StartRevocationHolder(t, second)
	revoke(t, srv, srv.Workspace)
	close(ready)
	p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
}

func revokeWithUnavailablePublisher(t *testing.T, srv *linktest.Server, second *redis.Client) {
	t.Helper()
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	_, err := srv.API.RevokeCredential(srv.Manager(t.Context()), domain.RevokeCredentialInput{TenantID: srv.TenantID, CredentialID: srv.CredentialID})
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != public.CodeDaemonFailed || !ae.Retryable {
		t.Fatalf("expected a retryable notification error, got %v", err)
	}
}

func TestRetryAfterRedisFailurePublishesOnlyTheMissingNotice(t *testing.T) {
	t.Parallel()
	first, second := revocationClients(t)
	srv := linktest.NewWithRevocations(t, first)
	p := connectDaemon(t, srv, srv.Workspace)
	waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
	id := createTerminal(t, srv, srv.WorkspaceID).ID
	srv.StartRevocationHolder(t, second)
	revokeWithUnavailablePublisher(t, srv, second)
	if got := getTerminal(t, srv, id); got.Result != nil || got.AccessRevokedAt == nil || got.AccessRevokedAt.IsZero() || !got.KillRequested {
		t.Fatal("notification failure lost the committed revocation")
	}
	srv.StartRevocationHolder(t, first)
	revoke(t, srv, srv.Workspace)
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
			first, second := revocationClients(t)
			srv := linktest.NewWithRevocations(t, first)
			srv.SetRevocationInterval(t, 50*time.Millisecond)
			old := srv.Daemon
			p := connectDaemon(t, srv, srv.Workspace)
			checked := srv.Checked
			waitForCredentialCheck(t, checked, srv.CredentialID)
			routes := link.RedisRoutes{Client: first}
			route := link.Route{Holder: srv.Receiver.Holder, Credential: srv.CredentialID, Start: 1, Epoch: 1}
			if ok, err := routes.Publish(t.Context(), srv.TenantID, srv.WorkspaceID, route); err != nil || !ok {
				t.Fatalf("initial route: %v, %v", ok, err)
			}
			if tc.withJob {
				id := createTerminal(t, srv, srv.WorkspaceID).ID
				srv.StartRevocationHolder(t, second)
				revokeWithUnavailablePublisher(t, srv, second)
				if got := getTerminal(t, srv, id); got.Result != nil || got.AccessRevokedAt == nil || got.AccessRevokedAt.IsZero() || !got.KillRequested {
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
			for deadline := time.Now().Add(waitTimeout); ; time.Sleep(5 * time.Millisecond) {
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

func TestCredentialReadTimeoutDoesNotRevokeAConnection(t *testing.T) {
	t.Parallel()
	first, second := revocationClients(t)
	srv := linktest.NewWithRevocations(t, first)
	srv.SetRevocationInterval(t, 50*time.Millisecond)
	p := connectDaemon(t, srv, srv.Workspace)
	waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
	release := srv.BlockCredentialReads(t)
	if err := second.Publish(t.Context(), link.RevocationChannel(srv.TenantID, srv.WorkspaceID, srv.CredentialID), "revoked"); err != nil {
		t.Fatal(err)
	}
	waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
	if msg := p.next(t); msg.GetHeartbeat() == nil {
		t.Fatalf("connection did not survive the failed check: %v", msg)
	}
	release()
	srv.RevokeElsewhere(t)
	p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
}

func TestSilentConnectionChecksForAMissedRevocationBeforeClosing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		hello  bool
		active bool
	}{
		{name: "waiting for Hello"},
		{name: "idle after Hello", hello: true},
		{name: "active credential keeps the ordinary close reason", hello: true, active: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			first, _ := revocationClients(t)
			srv := linktest.NewWithRevocations(t, first)
			// A silent connection can time out before its next credential check.
			srv.SetSilenceLimit(t, time.Second)
			p := open(t, srv, srv.Workspace)
			p.handshake(t, srv.WorkspaceID, "instance")
			welcome := p.next(t).GetWelcome()
			if tc.hello {
				p.hello(t, welcome.GetStartSequence())
				waitForRoute(t, srv, srv.WorkspaceID)
			}
			waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
			if tc.active {
				p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
				return
			}
			srv.RevokeElsewhere(t)
			p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
		})
	}
}

func TestSilentConnectionStopsBeforeTheFinalCredentialRead(t *testing.T) {
	t.Parallel()
	first, _ := revocationClients(t)
	srv := linktest.NewWithRevocations(t, first)
	srv.SetSilenceLimit(t, time.Second)
	p := connectDaemon(t, srv, srv.Workspace)
	waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
	release := srv.BlockCredentialReads(t)
	defer release()
	srv.WaitForBlockedCredentialRead(t)
	if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
		t.Error("silent connection still accepted commands while its credential read was blocked")
	}
	_ = p.trySend(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
	select {
	case msg := <-p.received:
		if msg.GetClose() == nil || msg.GetClose().GetReason() != linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED {
			t.Fatalf("expected only the ordinary close while the credential read was blocked, got %v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the credential read extended the close deadline")
	}
}

func TestStandaloneHolderChecksRevocationWithoutAPublisher(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	srv.SetRevocationInterval(t, 50*time.Millisecond)
	p := connectDaemon(t, srv, srv.Workspace)
	srv.RevokeElsewhere(t)
	p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
	if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
		t.Fatal("standalone route still active")
	}
}

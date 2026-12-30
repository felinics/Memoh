package integration_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/routing"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type pausedPublication struct {
	routing.Table
	after  bool
	paused chan struct{}
	resume chan struct{}
}

type pausedLookup struct {
	routing.Table
	paused, resume chan struct{}
}

func TestHelloPublishesAndDisconnectRemovesTheExactRoute(t *testing.T) {
	t.Parallel()
	first, second := linkRedisClients(t)
	srv := newLinkServerWithRevocations(t, first, nil)
	routes := srv.redisRoutes(second, 0)
	srv.StartRoutedHolder(t, srv.redisRoutes(first, 0))
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.handshake(t, srv.WorkspaceID, "instance")
	welcome := p.next(t).GetWelcome()
	if _, ok, err := routes.Lookup(t.Context(), srv.TenantID, srv.WorkspaceID); err != nil || ok {
		t.Fatalf("route before Hello: %v, %v", ok, err)
	}
	p.hello(t, welcome.GetStartSequence())
	waitForConnectionRoute(t, srv, srv.WorkspaceID)
	want := shared.Route{Holder: srv.Receiver.Holder, Credential: srv.CredentialID, Start: welcome.GetStartSequence(), Epoch: welcome.GetEpoch()}
	if got, ok, err := routes.Lookup(t.Context(), srv.TenantID, srv.WorkspaceID); err != nil || !ok || got != want {
		t.Fatalf("route after Hello: %+v, %v, %v, want %+v", got, ok, err, want)
	}
	if err := p.stream.Close(); err != nil {
		t.Fatal(err)
	}
	waitForNoConnectionRoute(t, srv)
	waitForSharedRoute(t, routes, srv, shared.Route{})
	if ok, err := routes.Publish(t.Context(), srv.TenantID, srv.WorkspaceID, want); err != nil || ok {
		t.Fatalf("late refresh after disconnect: %v, %v", ok, err)
	}
}

func waitForSharedRoute(t *testing.T, routes routing.Table, srv *linkServer, want shared.Route) {
	t.Helper()
	linkRequireEventually(t, "the exact shared route", func() bool {
		got, ok, err := routes.Lookup(t.Context(), srv.TenantID, srv.WorkspaceID)
		if err != nil {
			t.Fatal(err)
		}
		return ok == (want != (shared.Route{})) && got == want
	})
}

func (p pausedPublication) Publish(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, r shared.Route) (bool, error) {
	if p.after {
		if ok, err := p.Table.Publish(ctx, tenant, workspace, r); !ok || err != nil {
			return ok, err
		}
	}
	close(p.paused)
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-p.resume:
	}
	if p.after {
		return true, nil
	}
	return p.Table.Publish(ctx, tenant, workspace, r)
}

func TestRevocationBetweenActivationAndLocalAdoption(t *testing.T) {
	for _, after := range []bool{false, true} {
		name := "before publication"
		if after {
			name = "while the publish response is in flight"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			first, second := linkRedisClients(t)
			srv := newLinkServerWithRevocations(t, first, make(chan struct{}))
			source := srv.redisRoutes(first, 0)
			paused := pausedPublication{Table: source, after: after, paused: make(chan struct{}), resume: make(chan struct{})}
			srv.StartRoutedHolder(t, paused)
			old := srv.Daemon
			p, boot := linkNewRun(t, srv, "instance")
			p.hello(t, boot)
			select {
			case <-paused.paused:
			case <-time.After(linkWaitTimeout):
				t.Fatal("publication did not start after Hello")
			}
			if _, err := old.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
				t.Fatal("local route was adopted before Redis accepted registration")
			}
			srv.StartRevocationHolder(t, second)
			linkRevoke(t, srv, srv.linkWorkspace)
			close(paused.resume)
			p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
			if _, err := old.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
				t.Fatal("local route was adopted despite a revocation")
			}
			waitForSharedRoute(t, paused.Table, srv, shared.Route{})
		})
	}
}

func adoptShared(t *testing.T, srv *linkServer, observed routing.Table, instance string) (*linkPeer, shared.Route) {
	t.Helper()
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.capabilities = []string{"pty", "exec_v1"}
	p.handshake(t, srv.WorkspaceID, instance)
	welcome := p.next(t).GetWelcome()
	p.hello(t, welcome.GetStartSequence())
	route := shared.Route{Holder: srv.Receiver.Holder, Credential: srv.CredentialID, Start: welcome.GetStartSequence(), Epoch: welcome.GetEpoch()}
	waitForSharedRoute(t, observed, srv, route)
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
	if p.next(t).GetHeartbeat() == nil {
		t.Fatal("adopted connection did not answer")
	}
	return p, route
}

func TestRedisRouteFollowsReconnectAndNewDaemon(t *testing.T) {
	t.Parallel()
	first, second := linkRedisClients(t)
	srv := newLinkServerWithRevocations(t, first, nil)
	observed := routing.Table{Client: second}
	srv.StartRoutedHolder(t, srv.redisRoutes(first, 0))
	p, old := adoptShared(t, srv, observed, "same")
	reconnected, next := adoptShared(t, srv, observed, "same")
	if next.Start != old.Start || next.Epoch <= old.Epoch || next.Holder != old.Holder {
		t.Fatalf("wrong reconnect: %+v -> %+v", old, next)
	}
	p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
	waitForSharedRoute(t, observed, srv, next)
	_, latest := adoptShared(t, srv, observed, "new")
	if latest.Start <= next.Start || latest.Epoch <= next.Epoch {
		t.Fatalf("wrong replacement: %+v -> %+v", next, latest)
	}
	reconnected.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_SUPERSEDED)
	waitForSharedRoute(t, observed, srv, latest)
}

func TestFormerHolderCannotDeleteANewerRoute(t *testing.T) {
	t.Parallel()
	first, second := linkRedisClients(t)
	srv := newLinkServerWithRevocations(t, first, nil)
	observed := srv.redisRoutes(second, 0)
	srv.StartRoutedHolder(t, srv.redisRoutes(first, 50*time.Millisecond))
	p, old := adoptShared(t, srv, observed, "same")
	former := srv.Daemon
	srv.StartRoutedHolder(t, observed)
	_, next := adoptShared(t, srv, observed, "same")
	if next.Start != old.Start || next.Epoch <= old.Epoch || next.Holder == old.Holder {
		t.Fatalf("wrong handoff: %+v -> %+v", old, next)
	}
	p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
	if _, err := former.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
		t.Fatal("former holder is still routing commands")
	}
	if err := observed.Remove(t.Context(), srv.TenantID, srv.WorkspaceID, old); err != nil {
		t.Fatal(err)
	}
	waitForSharedRoute(t, observed, srv, next)
}

func (p pausedLookup) Lookup(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID) (shared.Route, bool, error) {
	route, ok, err := p.Table.Lookup(ctx, tenant, workspace)
	if err != nil || !ok {
		return route, ok, err
	}
	close(p.paused)
	select {
	case <-ctx.Done():
		return shared.Route{}, false, ctx.Err()
	case <-p.resume:
		return route, ok, nil
	}
}

func TestStaleSuccessfulLookupCannotAdoptAConnection(t *testing.T) {
	for _, tc := range []struct {
		name    string
		revoked bool
	}{
		{name: "revoked credential", revoked: true},
		{name: "a later Hello committed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			first, second := linkRedisClients(t)
			srv := newLinkServerWithRevocations(t, first, make(chan struct{}))
			source := srv.redisRoutes(first, 0)
			paused := pausedLookup{Table: source, paused: make(chan struct{}), resume: make(chan struct{})}
			srv.StartRoutedHolder(t, paused)
			old := srv.Daemon
			p, boot := linkNewRun(t, srv, "same")
			p.hello(t, boot)
			select {
			case <-paused.paused:
			case <-time.After(linkWaitTimeout):
				t.Fatal("no successful lookup")
			}
			var want shared.Route
			reason := linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED
			if tc.revoked {
				srv.StartRevocationHolder(t, second)
				linkRevoke(t, srv, srv.linkWorkspace)
				reason = linkv1.CloseReason_CLOSE_REASON_REVOKED
			} else {
				table := srv.redisRoutes(second, 0)
				srv.StartRoutedHolder(t, table)
				_, want = adoptShared(t, srv, table, "same")
			}
			close(paused.resume)
			_ = p.trySend(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
			p.requireClosedAs(t, reason)
			if _, err := old.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
				t.Fatal("stale lookup installed a local route")
			}
			waitForSharedRoute(t, paused.Table, srv, want)
		})
	}
}

func TestFormerHolderLetsPostgresIdentifyANewerDaemon(t *testing.T) {
	t.Parallel()
	first, second := linkRedisClients(t)
	srv := newLinkServerWithRevocations(t, first, nil)
	observed := srv.redisRoutes(second, 0)
	srv.StartRoutedHolder(t, srv.redisRoutes(first, 50*time.Millisecond))
	p, old := adoptShared(t, srv, observed, "old")
	srv.StartRoutedHolder(t, observed)
	_, next := adoptShared(t, srv, observed, "new")
	if next.Start <= old.Start || next.Holder == old.Holder {
		t.Fatalf("wrong replacement: %+v -> %+v", old, next)
	}
	p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
	retry := openLinkPeer(t, srv, srv.linkWorkspace)
	_ = retry.tryHandshake(srv.WorkspaceID, "old")
	err := retry.requireEndedWithout(t, func(msg *linkv1.ConnectResponse) bool { return msg.GetWelcome() != nil })
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeSuperseded)
	waitForSharedRoute(t, observed, srv, next)
}

func TestRedisFailureRequiresOnlyReconnectAndKeepsExecutionUnfinished(t *testing.T) {
	t.Parallel()
	first, second := linkRedisClients(t)
	srv := newLinkServerWithRevocations(t, second, nil)
	observed := srv.redisRoutes(second, 0)
	srv.StartRoutedHolder(t, srv.redisRoutes(first, 100*time.Millisecond))
	p, route := adoptShared(t, srv, observed, "same")
	id := linkLaunchExecution(t, srv, srv.WorkspaceID).ID
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
	waitForNoConnectionRoute(t, srv)
	retry, boot := linkNewRun(t, srv, "same")
	retry.hello(t, boot)
	retry.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
	waitForNoConnectionRoute(t, srv)
	if got := linkResultOf(t, srv, srv.WorkspaceID, id); got != "" || srv.Events.Len() != 0 {
		t.Fatalf("route table failure changed execution state: %q, %d events", got, srv.Events.Len())
	}
	srv.StartRoutedHolder(t, observed)
	live, next := adoptShared(t, srv, observed, "same")
	if next.Start != route.Start || next.Epoch <= route.Epoch {
		t.Fatalf("daemon did not reconnect to its own run: %+v -> %+v", route, next)
	}
	live.finishAndWait(t, srv, srv.WorkspaceID, exitReport(id.String(), 0, 0))
}

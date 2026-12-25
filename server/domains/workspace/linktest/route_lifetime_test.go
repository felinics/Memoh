package linktest_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

// Hold the real Redis request or its response between activation and local adoption.
type pausedPublication struct {
	link.RedisRoutes
	after  bool
	paused chan struct{}
	resume chan struct{}
}

// Delay the successful lookup response until the credential or generation has changed.
type pausedLookup struct {
	link.RedisRoutes
	paused, resume chan struct{}
}

type pausedMaintenance struct {
	link.RedisRoutes
	resume chan struct{}
}

func TestHelloPublishesAndDisconnectRemovesTheExactRoute(t *testing.T) {
	t.Parallel()
	first, second := revocationClients(t)
	srv := linktest.NewWithRevocations(t, first)
	routes := link.RedisRoutes{Client: second}
	srv.StartRoutedHolder(t, link.RedisRoutes{Client: first})
	p := open(t, srv, srv.Workspace)
	p.handshake(t, srv.WorkspaceID, "instance")
	welcome := p.next(t).GetWelcome()
	if _, ok, err := routes.Lookup(t.Context(), srv.TenantID, srv.WorkspaceID); err != nil || ok {
		t.Fatalf("route before Hello: %v, %v", ok, err)
	}
	p.hello(t, welcome.GetStartSequence())
	waitForRoute(t, srv, srv.WorkspaceID)
	want := link.Route{Holder: srv.Receiver.Holder, Credential: srv.CredentialID, Start: welcome.GetStartSequence(), Epoch: welcome.GetEpoch()}
	if got, ok, err := routes.Lookup(t.Context(), srv.TenantID, srv.WorkspaceID); err != nil || !ok || got != want {
		t.Fatalf("route after Hello: %+v, %v, %v, want %+v", got, ok, err, want)
	}
	if err := p.stream.Close(); err != nil {
		t.Fatal(err)
	}
	waitForNoRoute(t, srv)
	waitForSharedRoute(t, routes, srv, link.Route{})
	if ok, err := routes.Publish(t.Context(), srv.TenantID, srv.WorkspaceID, want); err != nil || ok {
		t.Fatalf("late refresh after disconnect: %v, %v", ok, err)
	}
}

func waitForSharedRoute(t *testing.T, routes link.RedisRoutes, srv *linktest.Server, want link.Route) {
	t.Helper()
	requireEventually(t, "the exact shared route", func() bool {
		got, ok, err := routes.Lookup(t.Context(), srv.TenantID, srv.WorkspaceID)
		if err != nil {
			t.Fatal(err)
		}
		return ok == (want != (link.Route{})) && got == want
	})
}

func (p pausedPublication) Publish(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, r link.Route) (bool, error) {
	if p.after {
		if ok, err := p.RedisRoutes.Publish(ctx, tenant, workspace, r); !ok || err != nil {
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
	return p.RedisRoutes.Publish(ctx, tenant, workspace, r)
}

func TestRevocationBetweenActivationAndLocalAdoption(t *testing.T) {
	for _, after := range []bool{false, true} {
		name := "before publication"
		if after {
			name = "while the publish response is in flight"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			first, second := revocationClients(t)
			// No subscription can rescue a missed registration check.
			srv := linktest.NewWithDelayedSubscription(t, first, make(chan struct{}))
			source := link.RedisRoutes{Client: first}
			dir := pausedPublication{RedisRoutes: source, after: after, paused: make(chan struct{}), resume: make(chan struct{})}
			srv.StartRoutedHolder(t, dir)
			old := srv.Daemon
			p, boot := newRun(t, srv, "instance")
			p.hello(t, boot)
			select {
			case <-dir.paused:
			case <-time.After(waitTimeout):
				t.Fatal("publication did not start after Hello")
			}
			if _, err := old.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
				t.Fatal("local route was adopted before Redis accepted registration")
			}
			srv.StartRevocationHolder(t, second)
			revoke(t, srv, srv.Workspace)
			close(dir.resume)
			p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
			if _, err := old.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
				t.Fatal("local route was adopted despite a revocation")
			}
			waitForSharedRoute(t, dir.RedisRoutes, srv, link.Route{})
		})
	}
}

func adoptShared(t *testing.T, srv *linktest.Server, observed link.RedisRoutes, instance string) (*peer, link.Route) {
	t.Helper()
	p := open(t, srv, srv.Workspace)
	p.handshake(t, srv.WorkspaceID, instance)
	welcome := p.next(t).GetWelcome()
	p.hello(t, welcome.GetStartSequence())
	route := link.Route{Holder: srv.Receiver.Holder, Credential: srv.CredentialID, Start: welcome.GetStartSequence(), Epoch: welcome.GetEpoch()}
	waitForSharedRoute(t, observed, srv, route)
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
	if p.next(t).GetHeartbeat() == nil {
		t.Fatal("adopted connection did not answer")
	}
	return p, route
}

func TestRedisRouteFollowsReconnectAndNewDaemon(t *testing.T) {
	t.Parallel()
	first, second := revocationClients(t)
	srv := linktest.NewWithRevocations(t, first)
	observed := link.RedisRoutes{Client: second}
	srv.StartRoutedHolder(t, link.RedisRoutes{Client: first})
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
	first, second := revocationClients(t)
	srv := linktest.NewWithRevocations(t, first)
	observed := link.RedisRoutes{Client: second}
	srv.StartRoutedHolder(t, link.RedisRoutes{Client: first, RefreshInterval: 50 * time.Millisecond})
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

func (p pausedLookup) Lookup(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID) (link.Route, bool, error) {
	route, ok, err := p.RedisRoutes.Lookup(ctx, tenant, workspace)
	if err != nil || !ok {
		return route, ok, err
	}
	close(p.paused)
	select {
	case <-ctx.Done():
		return link.Route{}, false, ctx.Err()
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
			first, second := revocationClients(t)
			srv := linktest.NewWithDelayedSubscription(t, first, make(chan struct{}))
			source := link.RedisRoutes{Client: first}
			dir := pausedLookup{RedisRoutes: source, paused: make(chan struct{}), resume: make(chan struct{})}
			srv.StartRoutedHolder(t, dir)
			old := srv.Daemon
			p, boot := newRun(t, srv, "same")
			p.hello(t, boot)
			select {
			case <-dir.paused:
			case <-time.After(waitTimeout):
				t.Fatal("no successful lookup")
			}
			var want link.Route
			reason := linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED
			if tc.revoked {
				srv.StartRevocationHolder(t, second)
				revoke(t, srv, srv.Workspace)
				reason = linkv1.CloseReason_CLOSE_REASON_REVOKED
			} else {
				directory := link.RedisRoutes{Client: second}
				srv.StartRoutedHolder(t, directory)
				_, want = adoptShared(t, srv, directory, "same")
			}
			close(dir.resume)
			_ = p.trySend(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
			p.requireClosedAs(t, reason)
			if _, err := old.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
				t.Fatal("stale lookup installed a local route")
			}
			waitForSharedRoute(t, dir.RedisRoutes, srv, want)
		})
	}
}

func TestFormerHolderLetsPostgresIdentifyANewerDaemon(t *testing.T) {
	t.Parallel()
	first, second := revocationClients(t)
	srv := linktest.NewWithRevocations(t, first)
	observed := link.RedisRoutes{Client: second}
	srv.StartRoutedHolder(t, link.RedisRoutes{Client: first, RefreshInterval: 50 * time.Millisecond})
	p, old := adoptShared(t, srv, observed, "old")
	srv.StartRoutedHolder(t, observed)
	_, next := adoptShared(t, srv, observed, "new")
	if next.Start <= old.Start || next.Holder == old.Holder {
		t.Fatalf("wrong replacement: %+v -> %+v", old, next)
	}
	p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
	retry := open(t, srv, srv.Workspace)
	_ = retry.tryHandshake(srv.WorkspaceID, "old")
	err := retry.requireEndedWithout(t, func(msg *linkv1.ConnectResponse) bool { return msg.GetWelcome() != nil })
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeSuperseded)
	waitForSharedRoute(t, observed, srv, next)
}

func (p pausedMaintenance) Maintain(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, r link.Route, repaired func()) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.resume:
		return p.RedisRoutes.Maintain(ctx, tenant, workspace, r, repaired)
	}
}

func TestMissingRouteRepairsAndReadsPendingKills(t *testing.T) {
	t.Parallel()
	first, second := revocationClients(t)
	srv := linktest.NewWithRevocations(t, first)
	observed := link.RedisRoutes{Client: second}
	connectDaemon(t, srv, srv.Workspace)
	pending := createTerminal(t, srv, srv.WorkspaceID).ID
	barrier := createTerminal(t, srv, srv.WorkspaceID).ID
	srv.SetSpawnSent(t, pending, false)
	srv.Restart(t)
	kill(t, srv, barrier)
	source := link.RedisRoutes{Client: first, RefreshInterval: 50 * time.Millisecond}
	dir := pausedMaintenance{RedisRoutes: source, resume: make(chan struct{})}
	srv.StartRoutedHolder(t, dir)
	kills := make(chan string, 8)
	p := open(t, srv, srv.Workspace)
	p.answer = recordKills(kills)
	p.handshake(t, srv.WorkspaceID, "next")
	welcome := p.next(t).GetWelcome()
	p.sendHello(t, &linkv1.Hello{StartSequence: welcome.GetStartSequence(), Complete: true, LiveTerminalIds: []string{barrier.String()}})
	route := link.Route{Holder: srv.Receiver.Holder, Credential: srv.CredentialID, Start: welcome.GetStartSequence(), Epoch: welcome.GetEpoch()}
	waitForRoute(t, srv, srv.WorkspaceID)
	waitForSharedRoute(t, observed, srv, route)
	requireKill(t, kills, barrier)
	p.sendExit(t, barrier)
	p.requireEventAck(t, barrier)
	// Simulate a delayed spawn marker that became visible after this Hello.
	srv.SetSpawnSent(t, pending, true)
	id := createTerminal(t, srv, srv.WorkspaceID).ID
	// This listener can commit a kill but has no in-process route to the daemon.
	srv.StartRevocationHolder(t, second)
	raw, err := second.Raw(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	key := second.Key("workspace:{" + srv.TenantID.String() + ":" + srv.WorkspaceID.String() + "}:route")
	if n, err := raw.Do(t.Context(), raw.B().Del().Key(key).Build()).AsInt64(); err != nil || n != 1 {
		t.Fatalf("could not simulate loss of the shared hint: %d, %v", n, err)
	}
	kill(t, srv, id)
	waitForSharedRoute(t, observed, srv, link.Route{})
	close(dir.resume)
	requireKill(t, kills, id, barrier)
	if got := resultOf(t, srv, pending); got != "" {
		t.Fatalf("repair reused the complete Hello to declare a result: %q", got)
	}
	waitForSharedRoute(t, observed, srv, route)
	if got := resultOf(t, srv, id); got != "" {
		t.Fatalf("repair declared a result without a daemon event: %q", got)
	}
}

func TestRedisFailureRequiresOnlyReconnectAndKeepsTerminalUnfinished(t *testing.T) {
	t.Parallel()
	first, second := revocationClients(t)
	srv := linktest.NewWithRevocations(t, second)
	observed := link.RedisRoutes{Client: second}
	srv.StartRoutedHolder(t, link.RedisRoutes{Client: first, RefreshInterval: 100 * time.Millisecond})
	p, route := adoptShared(t, srv, observed, "same")
	id := createTerminal(t, srv, srv.WorkspaceID).ID
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
	waitForNoRoute(t, srv)
	retry, boot := newRun(t, srv, "same")
	retry.hello(t, boot)
	retry.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
	waitForNoRoute(t, srv)
	if got := resultOf(t, srv, id); got != "" || srv.Events.Len() != 0 {
		t.Fatalf("directory failure changed terminal state: %q, %d events", got, srv.Events.Len())
	}
	srv.StartRoutedHolder(t, observed)
	live, next := adoptShared(t, srv, observed, "same")
	if next.Start != route.Start || next.Epoch <= route.Epoch {
		t.Fatalf("daemon did not reconnect to its own run: %+v -> %+v", route, next)
	}
	live.sendExit(t, id)
	live.requireEventAck(t, id)
}

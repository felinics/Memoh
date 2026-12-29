package integration_test

import (
	"testing"

	"connectrpc.com/connect/v2"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestNewInstanceClosesTheOlderOneBeforeItsHello(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	older := connectLinkDaemon(t, srv, srv.linkWorkspace)
	newer := openLinkPeer(t, srv, srv.linkWorkspace)
	newer.handshake(t, srv.WorkspaceID, "newer")
	boot := newer.next(t).GetWelcome().GetStartSequence()
	older.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_SUPERSEDED)
	if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
		t.Fatal("the older instance still has the route")
	}

	newer.hello(t, boot)
	waitForConnectionRoute(t, srv, srv.WorkspaceID)
	refused := openLinkPeer(t, srv, srv.linkWorkspace)
	_ = refused.tryHandshake(srv.WorkspaceID, "instance")
	err := refused.requireEndedWithout(t, func(msg *linkv1.ConnectResponse) bool { return msg.GetWelcome() != nil })
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeSuperseded)
	if got, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err != nil || got.Sequence != boot {
		t.Fatalf("route = (%+v, %v), want start sequence %d", got, err, boot)
	}
}

func TestHelloOfAnInstanceReplacedDuringItsHandshakeIsRefused(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	older := openLinkPeer(t, srv, srv.linkWorkspace)
	older.handshake(t, srv.WorkspaceID, "older")
	boot := older.next(t).GetWelcome().GetStartSequence()
	newer := openLinkPeer(t, srv, srv.linkWorkspace)
	newer.handshake(t, srv.WorkspaceID, "newer")
	newer.next(t)
	_ = older.trySend(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: &linkv1.Hello{StartSequence: boot}}})
	older.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_SUPERSEDED)
	if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
		t.Fatal("a replaced instance got the route")
	}
}

func TestReconnectingInstanceIsNotSuperseded(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	first := connectLinkDaemon(t, srv, srv.linkWorkspace)
	second := openLinkPeer(t, srv, srv.linkWorkspace)
	second.handshake(t, srv.WorkspaceID, "instance")
	second.hello(t, second.next(t).GetWelcome().GetStartSequence())
	first.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
}

func TestSupersededInstanceCannotUpgradeOnReconnect(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	older := connectLinkDaemon(t, srv, srv.linkWorkspace)
	if err := older.stream.Close(); err != nil {
		t.Fatal(err)
	}
	waitForNoConnectionRoute(t, srv)
	newer := openLinkPeer(t, srv, srv.linkWorkspace)
	newer.handshake(t, srv.WorkspaceID, "newer")
	welcome := newer.next(t).GetWelcome()
	newer.hello(t, welcome.GetStartSequence())
	waitForConnectionRoute(t, srv, srv.WorkspaceID)

	srv.links.SetMinimumClientRelease(10)
	refused := openLinkPeer(t, srv, srv.linkWorkspace)
	_ = refused.tryHandshake(srv.WorkspaceID, " instance ")
	err := refused.requireEndedWithout(t, func(*linkv1.ConnectResponse) bool { return true })
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeSuperseded)

	// Neither reconnecting nor presenting a previously unseen ID can take
	// over the current connection just to receive the release floor.
	for _, id := range []string{"newer", "unseen"} {
		p := openLinkPeer(t, srv, srv.linkWorkspace)
		p.handshake(t, srv.WorkspaceID, id)
		if msg := p.next(t); msg.GetUpgradeRequired().GetMinimumRelease() != 10 {
			t.Fatalf("%s: expected upgrade, got %v", id, msg)
		}
		_ = p.requireEndedWithout(t, func(*linkv1.ConnectResponse) bool { return true })
	}
	if got, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err != nil || got.Sequence != welcome.GetStartSequence() {
		t.Fatalf("outdated handshake displaced the current route: %+v, %v", got, err)
	}
	srv.links.SetMinimumClientRelease(0)
	next := openLinkPeer(t, srv, srv.linkWorkspace)
	next.handshake(t, srv.WorkspaceID, "next")
	if got := next.next(t).GetWelcome(); got.GetStartSequence() != welcome.GetStartSequence()+1 || got.GetEpoch() != welcome.GetEpoch()+1 {
		t.Fatalf("outdated handshake consumed a boot or epoch: %v then %v", welcome, got)
	}
}

func TestOutdatedHandshakeRequiresValidMachineBinding(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	srv.links.SetMinimumClientRelease(10)
	for _, tc := range []struct {
		workspace public.WorkspaceID
		instance  string
		status    connect.Code
		code      string
	}{
		{public.NewWorkspaceID(), "new", connect.CodePermissionDenied, public.CodeWorkspaceMismatch},
		{srv.WorkspaceID, "", connect.CodeInvalidArgument, public.CodeInvalidInput},
	} {
		p := openLinkPeer(t, srv, srv.linkWorkspace)
		_ = p.tryHandshake(tc.workspace, tc.instance)
		err := p.requireEndedWithout(t, func(*linkv1.ConnectResponse) bool { return true })
		rpckittest.RequireCode(t, err, tc.status, tc.code)
	}
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	srv.RevokeElsewhere(t)
	_ = p.tryHandshake(srv.WorkspaceID, "new")
	err := p.requireEndedWithout(t, func(*linkv1.ConnectResponse) bool { return true })
	rpckittest.RequireCode(t, err, connect.CodeUnauthenticated, public.CodeCredentialRevoked)
}

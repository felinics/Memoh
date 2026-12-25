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
	waitForLinkRoute(t, srv, srv.WorkspaceID)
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

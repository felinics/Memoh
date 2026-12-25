package linktest_test

import (
	"testing"

	"connectrpc.com/connect/v2"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

// The older instance must stop as soon as the newer one has its start
// sequence: the newer one may never send its Hello.
func TestNewInstanceClosesTheOlderOneBeforeItsHello(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	older := connectDaemon(t, srv, srv.Workspace)
	newer := open(t, srv, srv.Workspace)
	newer.handshake(t, srv.WorkspaceID, "newer")
	boot := newer.next(t).GetWelcome().GetStartSequence()
	older.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_SUPERSEDED)
	if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
		t.Fatal("the older instance still has the route")
	}

	newer.hello(t, boot)
	waitForRoute(t, srv, srv.WorkspaceID)
	refused := open(t, srv, srv.Workspace)
	_ = refused.tryHandshake(srv.WorkspaceID, "instance")
	err := refused.requireEndedWithout(t, func(msg *linkv1.ConnectResponse) bool { return msg.GetWelcome() != nil })
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeSuperseded)
	if got, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err != nil || got.Sequence != boot {
		t.Fatalf("route = (%+v, %v), want start sequence %d", got, err, boot)
	}
}

func TestHelloOfAnInstanceReplacedDuringItsHandshakeIsRefused(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	older := open(t, srv, srv.Workspace)
	older.handshake(t, srv.WorkspaceID, "older")
	boot := older.next(t).GetWelcome().GetStartSequence()
	newer := open(t, srv, srv.Workspace)
	newer.handshake(t, srv.WorkspaceID, "newer")
	newer.next(t)
	_ = older.trySend(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: &linkv1.Hello{StartSequence: boot}}})
	older.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_SUPERSEDED)
	if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
		t.Fatal("a replaced instance got the route")
	}
}

// A daemon terminates every terminal when it is superseded, so its own newer
// connection must not be reported as such.
func TestReconnectingInstanceIsNotSuperseded(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	first := connectDaemon(t, srv, srv.Workspace)
	second := open(t, srv, srv.Workspace)
	second.handshake(t, srv.WorkspaceID, "instance")
	second.hello(t, second.next(t).GetWelcome().GetStartSequence())
	first.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
}

// requireClosedAs waits for the server's close message.
func (p *peer) requireClosedAs(t *testing.T, want linkv1.CloseReason) {
	t.Helper()
	msg := p.next(t)
	if msg.GetClose() == nil || msg.GetClose().GetReason() != want {
		t.Fatalf("message = %+v, want the connection closed as %s", msg, want)
	}
}

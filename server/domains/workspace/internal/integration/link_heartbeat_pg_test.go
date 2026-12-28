package integration_test

import (
	"testing"
	"time"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
)

const linkSilenceLimit = 400 * time.Millisecond

func TestSilentConnectionIsEnded(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	srv.SetSilenceLimit(t, linkSilenceLimit)
	p := connectLinkDaemon(t, srv, srv.linkWorkspace)
	_ = p.requireEndedWithout(t, func(*linkv1.ConnectResponse) bool { return false })
	waitForNoConnectionRoute(t, srv)
}

func TestConnectionWithoutHelloIsEnded(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	srv.SetSilenceLimit(t, linkSilenceLimit)
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.handshake(t, srv.WorkspaceID, "instance")
	_ = p.requireEndedWithout(t, func(*linkv1.ConnectResponse) bool { return false })
}

func TestHeartbeatsKeepAConnectionOpenAndAreAnswered(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	srv.SetSilenceLimit(t, linkSilenceLimit)
	p := connectLinkDaemon(t, srv, srv.linkWorkspace)
	for start := time.Now(); time.Since(start) < 3*linkSilenceLimit; time.Sleep(linkSilenceLimit / 8) {
		p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
		if msg := p.next(t); msg.GetHeartbeat() == nil {
			t.Fatalf("answer = %v, want a heartbeat", msg)
		}
	}
	if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err != nil {
		t.Fatalf("CurrentBoot: %v", err)
	}
}

func waitForNoConnectionRoute(t *testing.T, srv *linkServer) {
	t.Helper()
	for deadline := time.Now().Add(linkWaitTimeout); ; time.Sleep(5 * time.Millisecond) {
		if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the route of a silent connection was kept")
		}
	}
}

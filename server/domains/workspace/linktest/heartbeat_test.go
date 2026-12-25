package linktest_test

import (
	"testing"
	"time"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
)

const silenceLimit = 400 * time.Millisecond

func TestSilentConnectionIsEnded(t *testing.T) {
	srv := linktest.New(t)
	srv.SetSilenceLimit(t, silenceLimit)
	p := connectDaemon(t, srv, srv.Workspace)
	_ = p.requireEndedWithout(t, func(*linkv1.ConnectResponse) bool { return false })
	waitForNoRoute(t, srv)
}

func TestConnectionWithoutHelloIsEnded(t *testing.T) {
	srv := linktest.New(t)
	srv.SetSilenceLimit(t, silenceLimit)
	p := open(t, srv, srv.Workspace)
	p.handshake(t, srv.WorkspaceID, "instance")
	_ = p.requireEndedWithout(t, func(*linkv1.ConnectResponse) bool { return false })
}

func TestHeartbeatsKeepAConnectionOpenAndAreAnswered(t *testing.T) {
	srv := linktest.New(t)
	srv.SetSilenceLimit(t, silenceLimit)
	p := connectDaemon(t, srv, srv.Workspace)
	for start := time.Now(); time.Since(start) < 3*silenceLimit; time.Sleep(silenceLimit / 8) {
		p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
		if msg := p.next(t); msg.GetHeartbeat() == nil {
			t.Fatalf("answer = %v, want a heartbeat", msg)
		}
	}
	if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err != nil {
		t.Fatalf("CurrentBoot: %v", err)
	}
}

func waitForNoRoute(t *testing.T, srv *linktest.Server) {
	t.Helper()
	for deadline := time.Now().Add(waitTimeout); ; time.Sleep(5 * time.Millisecond) {
		if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the route of a silent connection was kept")
		}
	}
}

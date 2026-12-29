package integration_test

import (
	"testing"
	"time"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
)

func TestStandaloneHolderChecksRevocationWithoutAPublisher(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	srv.SetRevocationInterval(t, 50*time.Millisecond)
	p := connectLinkDaemon(t, srv, srv.linkWorkspace)
	srv.RevokeElsewhere(t)
	p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
	if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
		t.Fatal("standalone route still active")
	}
}

func TestLateHelloAfterRemoteRevocationDoesNotAdoptTheRoute(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	testLateHelloAfterRevocation(t, srv, func() { srv.RevokeElsewhere(t) })
}

func testLateHelloAfterRevocation(t *testing.T, srv *linkServer, revoke func()) {
	t.Helper()
	original := srv.Daemon
	p, boot := linkNewRun(t, srv, "instance")
	revoke()
	_ = p.trySend(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: &linkv1.Hello{StartSequence: boot}}})
	p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
	_ = p.requireEndedWithout(t, func(msg *linkv1.ConnectResponse) bool { return msg.GetCommand() != nil })
	if _, err := original.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
		t.Fatal("late Hello installed a revoked route")
	}
}

func TestCredentialReadTimeoutDoesNotRevokeAConnection(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	srv.SetRevocationInterval(t, 50*time.Millisecond)
	p := connectLinkDaemon(t, srv, srv.linkWorkspace)
	release := srv.BlockCredentialReads(t)
	srv.WaitForBlockedCredentialRead(t)
	// Exceed the 3s credential check timeout so the periodic read times out cleanly.
	time.Sleep(3300 * time.Millisecond)
	requireConnectionAfterFailedCheck(t, srv, p, release)
}

func requireConnectionAfterFailedCheck(t *testing.T, srv *linkServer, p *linkPeer, release func()) {
	t.Helper()
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
	if msg := p.next(t); msg.GetHeartbeat() == nil {
		t.Fatalf("connection did not survive the failed check: %v", msg)
	}
	release()
	srv.RevokeElsewhere(t)
	p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
}

func TestSilentConnectionChecksForAMissedRevocationBeforeClosing(t *testing.T) {
	testSilentConnectionClose(t, newLinkServer)
}

func testSilentConnectionClose(t *testing.T, newServer func(*testing.T) *linkServer) {
	t.Helper()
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
			srv := newServer(t)
			p := openSilentConnection(t, srv, tc.hello)
			if tc.active {
				p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
				return
			}
			srv.RevokeElsewhere(t)
			p.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_REVOKED)
		})
	}
}

// Silence can end a connection before the next periodic credential check.
func openSilentConnection(t *testing.T, srv *linkServer, hello bool) *linkPeer {
	t.Helper()
	srv.SetSilenceLimit(t, time.Second)
	p, boot := linkNewRun(t, srv, "instance")
	if hello {
		p.hello(t, boot)
		waitForConnectionRoute(t, srv, srv.WorkspaceID)
	}
	if srv.revocationRedis != nil {
		waitForCredentialCheck(t, srv.Checked, srv.CredentialID)
	}
	return p
}

func TestSilentConnectionStopsBeforeTheFinalCredentialRead(t *testing.T) {
	t.Parallel()
	testBlockedFinalRead(t, newLinkServer(t))
}

func testBlockedFinalRead(t *testing.T, srv *linkServer) {
	t.Helper()
	p := openSilentConnection(t, srv, true)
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

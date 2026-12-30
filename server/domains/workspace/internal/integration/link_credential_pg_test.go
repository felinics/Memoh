package integration_test

import (
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestHandshakeNamingAnotherWorkspaceIsRefused(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	other := srv.NewWorkspace(t)
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.handshake(t, other.WorkspaceID, "instance")
	err := p.requireEndedWithout(t, func(msg *linkv1.ConnectResponse) bool { return msg.GetWelcome() != nil })
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, public.CodeWorkspaceMismatch)
}

func TestRevokingACredentialClosesItsConnectionsAndRefusesNewOnes(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	other := srv.NewWorkspace(t)
	otherPeer := connectLinkDaemon(t, srv, other)
	routed := connectLinkDaemon(t, srv, srv.linkWorkspace)
	// This connection has its Welcome but no route when the credential is revoked.
	waiting := openLinkPeer(t, srv, srv.linkWorkspace)
	waiting.handshake(t, srv.WorkspaceID, "instance")
	waiting.next(t)

	linkRevoke(t, srv, srv.linkWorkspace)

	for name, p := range map[string]*linkPeer{"routed": routed, "waiting for Hello": waiting} {
		if reason := p.next(t).GetClose().GetReason(); reason != linkv1.CloseReason_CLOSE_REASON_REVOKED {
			t.Fatalf("%s connection close reason = %v, want revoked", name, reason)
		}
		err := p.requireEndedWithout(t, func(*linkv1.ConnectResponse) bool { return true })
		rpckittest.RequireCode(t, err, connect.CodeUnauthenticated, public.CodeCredentialRevoked)
	}
	if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
		t.Fatal("revoked Workspace still has a route")
	}
	refused := openLinkPeer(t, srv, srv.linkWorkspace)
	_ = refused.tryHandshake(srv.WorkspaceID, "instance")
	err := refused.requireEndedWithout(t, func(*linkv1.ConnectResponse) bool { return true })
	rpckittest.RequireCode(t, err, connect.CodeUnauthenticated, public.CodeCredentialRevoked)

	execution := linkLaunchExecution(t, srv, other.WorkspaceID)
	otherPeer.finishAndWait(t, srv, other.WorkspaceID, exitReport(execution.ID.String(), 0, 0))
}

func TestAReissuedCredentialConnectsAgain(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	connectLinkDaemon(t, srv, srv.linkWorkspace)
	linkRevoke(t, srv, srv.linkWorkspace)
	connectLinkDaemon(t, srv, srv.IssueCredential(t, srv.WorkspaceID))
	linkLaunchExecution(t, srv, srv.WorkspaceID)
}

func TestNoConnectionOutlivesAConcurrentRevocation(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	peers := make([]*linkPeer, 12)
	for i := range peers {
		peers[i] = openLinkPeer(t, srv, srv.linkWorkspace)
	}
	var wg sync.WaitGroup
	for _, p := range peers {
		wg.Go(func() {
			_ = p.tryHandshake(srv.WorkspaceID, "instance")
			if msg, ok := <-p.received; ok && msg.GetWelcome() != nil {
				_ = p.trySend(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: &linkv1.Hello{StartSequence: msg.GetWelcome().GetStartSequence()}}})
			}
		})
	}
	time.Sleep(10 * time.Millisecond)
	linkRevoke(t, srv, srv.linkWorkspace)
	if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
		t.Fatal("revoked Workspace has a route")
	}
	wg.Wait()
	for _, p := range peers {
		_ = p.requireEndedWithout(t, func(*linkv1.ConnectResponse) bool { return false })
	}
	if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
		t.Fatal("revoked Workspace gained a route")
	}
}

func TestRevocationDoesNotWaitForAStalledDaemon(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	stalled := openLinkPeer(t, srv, srv.linkWorkspace)
	if err := stalled.trySend(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{
		WorkspaceId: srv.WorkspaceID.String(), InstanceId: "instance", Capabilities: []string{"pty", "exec_v1"},
		MinProtocolVersion: uint32(linkVersion), ProtocolVersion: linkVersion,
	}}}); err != nil {
		t.Fatalf("send handshake: %v", err)
	}
	welcome, err := stalled.stream.Receive()
	if err != nil {
		t.Fatalf("receive Welcome: %v", err)
	}
	stalled.hello(t, welcome.GetWelcome().GetStartSequence())
	waitForConnectionRoute(t, srv, srv.WorkspaceID)

	argument := strings.Repeat("x", 1<<20)
	failed := make(chan error, 16)
	ids := make([]domain.ExecutionID, cap(failed))
	for i := range ids {
		id := domain.NewExecutionID()
		ids[i] = id
		go func() {
			_, err := srv.API.Launch(srv.Member(t.Context()), process.LaunchInput{
				TenantID: srv.TenantID, ExecutionID: id, WorkspaceID: srv.WorkspaceID, Script: argument,
			})
			failed <- err
		}()
	}
	for deadline := time.Now().Add(8 * time.Second); len(ids) > 0; {
		execution, err := srv.API.GetExecutionRecord(t.Context(), process.GetExecutionRecordInput{TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, ExecutionID: ids[0]})
		switch {
		case err == nil && execution.SpawnMayHaveBeenSent:
			ids = ids[1:]
		case time.Now().After(deadline):
			t.Fatalf("%d spawns were not sent", len(ids))
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	started := time.Now()
	linkRevoke(t, srv, srv.linkWorkspace)
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("revocation took %v", elapsed)
	}
	for range cap(failed) {
		select {
		case err := <-failed:
			if err == nil {
				t.Fatal("a spawn succeeded without a reply")
			}
		case <-time.After(linkWaitTimeout):
			t.Fatal("a spawn is still blocked on the revoked connection")
		}
	}
}

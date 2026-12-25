package linktest_test

import (
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestHandshakeNamingAnotherWorkspaceIsRefused(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	other := srv.NewWorkspace(t)
	p := open(t, srv, srv.Workspace)
	p.handshake(t, other.WorkspaceID, "instance")
	err := p.requireEndedWithout(t, func(msg *linkv1.ConnectResponse) bool { return msg.GetWelcome() != nil })
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, public.CodeWorkspaceMismatch)
}

func TestRevokingACredentialClosesItsConnectionsAndRefusesNewOnes(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	other := srv.NewWorkspace(t)
	otherPeer := connectDaemon(t, srv, other)
	routed := connectDaemon(t, srv, srv.Workspace)
	// This connection has its Welcome but no route when the credential is revoked.
	waiting := open(t, srv, srv.Workspace)
	waiting.handshake(t, srv.WorkspaceID, "instance")
	waiting.next(t)

	revoke(t, srv, srv.Workspace)

	for name, p := range map[string]*peer{"routed": routed, "waiting for Hello": waiting} {
		if reason := p.next(t).GetClose().GetReason(); reason != linkv1.CloseReason_CLOSE_REASON_REVOKED {
			t.Fatalf("%s connection close reason = %v, want revoked", name, reason)
		}
		err := p.requireEndedWithout(t, func(*linkv1.ConnectResponse) bool { return true })
		rpckittest.RequireCode(t, err, connect.CodeUnauthenticated, public.CodeCredentialRevoked)
	}
	if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
		t.Fatal("revoked Workspace still has a route")
	}
	refused := open(t, srv, srv.Workspace)
	_ = refused.tryHandshake(srv.WorkspaceID, "instance")
	err := refused.requireEndedWithout(t, func(*linkv1.ConnectResponse) bool { return true })
	rpckittest.RequireCode(t, err, connect.CodeUnauthenticated, public.CodeCredentialRevoked)

	terminal := createTerminal(t, srv, other.WorkspaceID)
	otherPeer.sendExit(t, terminal.ID)
	if otherPeer.next(t).GetEventAck() == nil {
		t.Fatal("another Workspace's connection stopped working")
	}
}

func TestAReissuedCredentialConnectsAgain(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	connectDaemon(t, srv, srv.Workspace)
	revoke(t, srv, srv.Workspace)
	connectDaemon(t, srv, srv.IssueCredential(t, srv.WorkspaceID))
	createTerminal(t, srv, srv.WorkspaceID)
}

// TestNoConnectionOutlivesAConcurrentRevocation opens connections while the
// credential is being revoked. Each must be refused or closed.
func TestNoConnectionOutlivesAConcurrentRevocation(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	peers := make([]*peer, 12)
	for i := range peers {
		peers[i] = open(t, srv, srv.Workspace)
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
	revoke(t, srv, srv.Workspace)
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

func revoke(t *testing.T, srv *linktest.Server, w linktest.Workspace) {
	t.Helper()
	if _, err := srv.API.RevokeCredential(srv.Manager(t.Context()), domain.RevokeCredentialInput{TenantID: srv.TenantID, CredentialID: w.CredentialID}); err != nil {
		t.Fatalf("RevokeCredential: %v", err)
	}
}

// TestRevocationDoesNotWaitForAStalledDaemon fills the connection of a daemon
// that never reads, so that every send to it blocks.
func TestRevocationDoesNotWaitForAStalledDaemon(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	stalled := open(t, srv, srv.Workspace)
	if err := stalled.trySend(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{
		WorkspaceId: srv.WorkspaceID.String(), InstanceId: "instance",
		ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_EXECUTION_TIMEOUT,
	}}}); err != nil {
		t.Fatalf("send handshake: %v", err)
	}
	welcome, err := stalled.stream.Receive()
	if err != nil {
		t.Fatalf("receive Welcome: %v", err)
	}
	stalled.hello(t, welcome.GetWelcome().GetStartSequence())
	waitForRoute(t, srv, srv.WorkspaceID)

	argument := strings.Repeat("x", 1<<20)
	failed := make(chan error, 16)
	ids := make([]domain.TerminalID, cap(failed))
	for i := range ids {
		id := domain.NewTerminalID()
		ids[i] = id
		go func() {
			_, err := srv.API.Launch(srv.Manager(t.Context()), domain.LaunchInput{
				TenantID: srv.TenantID, TerminalID: id, WorkspaceID: srv.WorkspaceID, Argv: []string{argument},
			})
			failed <- err
		}()
	}
	// Storing the commands takes a while. Revocation waits for that, but not for the sends that follow.
	for deadline := time.Now().Add(8 * time.Second); len(ids) > 0; {
		terminal, err := srv.API.GetTerminal(t.Context(), domain.GetTerminalInput{TenantID: srv.TenantID, TerminalID: ids[0]})
		switch {
		case err == nil && terminal.SpawnMayHaveBeenSent:
			ids = ids[1:]
		case time.Now().After(deadline):
			t.Fatalf("%d spawns were not sent", len(ids))
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	started := time.Now()
	revoke(t, srv, srv.Workspace)
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("revocation took %v", elapsed)
	}
	for range cap(failed) {
		select {
		case err := <-failed:
			if err == nil {
				t.Fatal("a spawn succeeded without a reply")
			}
		case <-time.After(waitTimeout):
			t.Fatal("a spawn is still blocked on the revoked connection")
		}
	}
}

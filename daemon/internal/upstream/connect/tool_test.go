//go:build linux || darwin

package connect_test

import (
	"bytes"
	"context"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
	upstreamconnect "github.com/felinics/memoh/v2/daemon/internal/upstream/connect"
)

func openCLILink(t *testing.T, selected ...string) (upstream.Conn, *ptyLink) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	peer := newPTYPeer(ctx, peerVersion)
	peer.capabilities, peer.welcome.Capabilities = selected, selected
	rpc := connect.NewServer()
	linkv1connect.RegisterLinkServiceHandler(rpc, peer)
	dialer := upstreamconnect.NewDialer(connect.NewClient(connectinprocess.New(rpc)), ptyWorkspaceID)
	if _, err := dialer.Identify(ctx); err != nil {
		t.Fatal(err)
	}
	conn, err := dialer.Dial(ctx, "instance")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err = conn.SendHello(ctx, upstream.Hello{StartSeq: conn.StartSeq()}); err != nil {
		t.Fatal(err)
	}
	select {
	case link := <-peer.ready:
		return conn, link
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return nil, nil
	}
}

func sendSpawnWithCred(t *testing.T, conn upstream.Conn, link *ptyLink, seq uint64, cred []byte) upstream.Command {
	t.Helper()
	wire := spawnCommand(ptyID, "echo ok", &linkv1.SpawnSpec{ToolCredential: cred})
	wire.Id, wire.StartSequence = uuid.NewV7().String(), seq
	if err := link.stream.Send(&linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Command{Command: wire}}); err != nil {
		t.Fatal(err)
	}
	cmd, err := conn.Recv(t.Context())
	if err != nil || cmd.ID != wire.GetId() {
		t.Fatalf("Recv = (%+v, %v)", cmd, err)
	}
	return cmd
}

func TestToolCredentialRequiresCliV3ValidBytesAndCurrentBoot(t *testing.T) {
	t.Parallel()
	validCred := bytes.Repeat([]byte{0x7e}, upstream.ToolCredentialSize)

	// Without cli_v3 negotiated, tool_credential must be rejected cleanly.
	plainConn, plainLink := openCLILink(t, "pty", "exec_v1")
	if cmd := sendSpawnWithCred(t, plainConn, plainLink, ptyBoot, validCred); cmd.Kind != 0 || cmd.Spawn.ToolCredential != nil {
		t.Fatalf("accepted tool_credential without cli_v3: %+v", cmd)
	}
	if cmd := sendSpawnWithCred(t, plainConn, plainLink, ptyBoot, nil); cmd.Kind != upstream.CommandSpawn || cmd.Spawn.ToolCredential != nil {
		t.Fatalf("ordinary spawn rejected without cli_v3: %+v", cmd)
	}

	// With cli_v3 negotiated, only non-zero 32-byte credentials on the matching boot pass.
	cliConn, cliLink := openCLILink(t, "pty", "exec_v1", "cli_v3")
	for _, bad := range [][]byte{
		make([]byte, upstream.ToolCredentialSize),
		bytes.Repeat([]byte{1}, upstream.ToolCredentialSize-1),
		bytes.Repeat([]byte{1}, upstream.ToolCredentialSize+1),
	} {
		if cmd := sendSpawnWithCred(t, cliConn, cliLink, ptyBoot, bad); cmd.Kind != 0 || cmd.Spawn.ToolCredential != nil {
			t.Fatalf("accepted invalid credential len=%d: %+v", len(bad), cmd)
		}
	}
	if cmd := sendSpawnWithCred(t, cliConn, cliLink, ptyBoot+1, validCred); cmd.Kind != 0 || cmd.Spawn.ToolCredential != nil {
		t.Fatalf("accepted credential on wrong boot: %+v", cmd)
	}
	if cmd := sendSpawnWithCred(t, cliConn, cliLink, ptyBoot, validCred); cmd.Kind != upstream.CommandSpawn || !bytes.Equal(cmd.Spawn.ToolCredential, validCred) {
		t.Fatalf("valid cli_v3 credential rejected: %+v", cmd)
	}
}

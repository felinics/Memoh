//go:build linux || darwin

package connect_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect/v2/connecthttp"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/cli/memohd/internal/daemon"
	"github.com/felinics/memoh/v2/cli/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/cli/memohd/internal/store"
	upstreamconnect "github.com/felinics/memoh/v2/cli/memohd/internal/upstream/connect"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestMain(m *testing.M) {
	proctest.MainWith(func() int { return linktest.RunMain(m) })
}

func TestEchoCommandRunsEndToEndOverWebSocket(t *testing.T) {
	srv := linktest.New(t)
	client := rpckit.NewClient(srv.HTTPClient(), srv.URL, connecthttp.WithWebSocket())
	dialer := upstreamconnect.NewDialer(client, srv.WorkspaceID.String())

	stateDir := t.TempDir()
	st, err := store.Open(t.Context(), filepath.Join(stateDir, "memohd.db"))
	if err != nil {
		t.Fatalf("open daemon store: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close daemon store: %v", closeErr)
		}
	})
	runCtx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	d := daemon.New(daemon.Config{
		Store: st, Dialer: dialer, OutputDir: filepath.Join(stateDir, "output"), WorkspaceID: srv.WorkspaceID.String(),
		RedialDelay: 20 * time.Millisecond, OutputPollInterval: 20 * time.Millisecond,
	})
	go func() { done <- d.Run(runCtx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case runErr := <-done:
			if runErr != nil && !errors.Is(runErr, context.Canceled) {
				t.Errorf("daemon Run: %v", runErr)
			}
		case <-time.After(10 * time.Second):
			t.Error("daemon did not stop")
		}
	})

	awaitRoute(t, srv)
	in := srv.Attempt("/bin/sh", "-c", "printf hi")
	terminalID := in.TerminalID.String()
	terminal, err := srv.API.Launch(srv.Manager(t.Context()), in)
	if err != nil || terminal.ID.String() != terminalID || terminal.BootSequence == 0 || !terminal.SpawnMayHaveBeenSent || terminal.Ref == "" {
		t.Fatalf("CreateTerminal did not confirm the command: %+v, %v", terminal, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for terminal.Result == nil {
		if time.Now().After(deadline) {
			t.Fatal("terminal did not receive a final result")
		}
		time.Sleep(20 * time.Millisecond)
		terminal, err = srv.Lookup(t.Context(), terminalID)
		if err != nil {
			t.Fatalf("GetTerminal: %v", err)
		}
	}
	result := terminal.Result
	if result.Result != "exit" || result.ExitCode == nil || *result.ExitCode != 0 {
		t.Fatalf("terminal result = %+v, want exit 0", result)
	}
	if result.StdoutOffset == nil || *result.StdoutOffset != 2 || result.StderrOffset == nil || *result.StderrOffset != 0 {
		t.Fatalf("final output offsets = stdout %v stderr %v, want 2 and 0", result.StdoutOffset, result.StderrOffset)
	}

	for string(srv.Output.Read(t.Context(), terminal, "stdout", 0, 10)) != "hi" {
		if time.Now().After(deadline) {
			t.Fatal("output was not pushed to the server cache")
		}
		time.Sleep(20 * time.Millisecond)
	}
	output, err := srv.API.ReadProcessOutput(srv.Manager(t.Context()), terminal, "stdout", 0, 1024)
	if err != nil || string(output.Data) != "hi" || output.Offset != 0 || !output.EOF {
		t.Fatalf("unexpected output: %+v %v", output, err)
	}
	if srv.Events.Len() != 1 {
		t.Fatalf("published process result notifications = %d, want 1", srv.Events.Len())
	}
}

func TestLateHelloFromAnOlderEpochDoesNotReplaceTheCurrentRoute(t *testing.T) {
	srv := linktest.New(t)
	client := linkv1connect.NewLinkServiceClient(rpckit.NewClient(srv.HTTPClient(), srv.URL, connecthttp.WithWebSocket()))
	older, olderWelcome := openHandshake(t, client, srv, "shared-instance")
	defer func() { _ = older.Close() }()
	newer, newerWelcome := openHandshake(t, client, srv, "shared-instance")
	defer func() { _ = newer.Close() }()
	if olderWelcome.GetStartSequence() != newerWelcome.GetStartSequence() || olderWelcome.GetEpoch() >= newerWelcome.GetEpoch() {
		t.Fatalf("unexpected assignments: older %+v newer %+v", olderWelcome, newerWelcome)
	}
	sendHello(t, newer, newerWelcome.GetStartSequence())
	createAndAnswer(t, srv, newer)

	// The older connection delivers its Hello after the newer connection has
	// already routed a command. It must not take over the route.
	sendHello(t, older, olderWelcome.GetStartSequence())
	createAndAnswer(t, srv, newer)
	if msg, err := older.Receive(); err == nil && msg.GetClose() == nil {
		t.Fatalf("older connection remained usable after its stale Hello: %+v", msg)
	}
}

func openHandshake(t *testing.T, client linkv1connect.LinkServiceClient, srv *linktest.Server, instanceID string) (linkv1connect.LinkServiceConnectClientStream, *linkv1.Welcome) {
	t.Helper()
	stream, err := client.Connect(t.Context())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err = stream.Send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{
		WorkspaceId: srv.WorkspaceID.String(), InstanceId: instanceID,
		ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_EXECUTION_TIMEOUT,
	}}}); err != nil {
		t.Fatalf("send handshake: %v", err)
	}
	msg, err := stream.Receive()
	if err != nil {
		t.Fatalf("receive Welcome: %v", err)
	}
	welcome := msg.GetWelcome()
	if welcome == nil {
		t.Fatalf("first server message = %+v, want Welcome", msg)
	}
	return stream, welcome
}

func sendHello(t *testing.T, stream linkv1connect.LinkServiceConnectClientStream, startSequence uint64) {
	t.Helper()
	if err := stream.Send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: &linkv1.Hello{StartSequence: startSequence}}}); err != nil {
		t.Fatalf("send Hello: %v", err)
	}
}

func createAndAnswer(t *testing.T, srv *linktest.Server, stream linkv1connect.LinkServiceConnectClientStream) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon route was not adopted")
		}
		time.Sleep(10 * time.Millisecond)
	}
	in := srv.Attempt("/bin/true")
	id := in.TerminalID.String()
	created := make(chan error, 1)
	go func() {
		_, err := srv.API.Launch(srv.Manager(t.Context()), in)
		created <- err
	}()
	type received struct {
		msg *linkv1.ConnectResponse
		err error
	}
	reply := make(chan received, 1)
	go func() {
		msg, err := stream.Receive()
		reply <- received{msg: msg, err: err}
	}()
	var command *linkv1.Command
	select {
	case err := <-created:
		t.Fatalf("CreateTerminal returned before a spawn command: %v", err)
	case got := <-reply:
		if got.err != nil {
			t.Fatalf("receive command on the current route: %v", got.err)
		}
		command = got.msg.GetCommand()
		if command.GetKind() != linkv1.CommandKind_COMMAND_KIND_SPAWN || command.GetTerminalId() != id {
			t.Fatalf("current route received %+v instead of a spawn command", got.msg)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for a spawn command")
	}
	if err := stream.Send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Reply{Reply: &linkv1.CommandReply{
		CommandId: command.GetId(), Status: linkv1.ReplyStatus_REPLY_STATUS_OK,
	}}}); err != nil {
		t.Fatalf("reply to spawn: %v", err)
	}
	if err := <-created; err != nil {
		t.Fatalf("CreateTerminal: %v", err)
	}
}

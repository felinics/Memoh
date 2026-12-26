//go:build linux || darwin

package connect_test

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
	upstreamconnect "github.com/felinics/memoh/v2/daemon/memohd/internal/upstream/connect"
)

const (
	ptyBoot    = 7
	ptyID      = "trm_pty"
	ptyVersion = linkv1.ProtocolVersion_PROTOCOL_VERSION_EXECUTION_TIMEOUT
)

type ptyPeer struct {
	ready    chan *ptyLink
	done     <-chan struct{}
	identity *linkv1.Identity
}

type ptyLink struct {
	stream   linkv1connect.LinkServiceConnectServerStream
	incoming chan *linkv1.ConnectRequest
	done     <-chan struct{}
	result   *linkv1.FinalEvent
	seq      uint64
}

func (p *ptyPeer) GetIdentity(context.Context, *linkv1.GetIdentityRequest) (*linkv1.GetIdentityResponse, error) {
	return &linkv1.GetIdentityResponse{Identity: p.identity, ProtocolVersion: ptyVersion}, nil
}

func (p *ptyPeer) Connect(ctx context.Context, stream linkv1connect.LinkServiceConnectServerStream) error {
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	if !first.GetHandshake().GetSupportsPty() || first.GetHandshake().GetProtocolVersion() != ptyVersion {
		return errors.New("missing PTY capability or incompatible version")
	}
	welcome := &linkv1.Welcome{StartSequence: ptyBoot, Epoch: 1, Identity: p.identity, ProtocolVersion: ptyVersion}
	if err = stream.Send(&linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Welcome{Welcome: welcome}}); err != nil {
		return err
	}
	second, err := stream.Receive()
	if err != nil {
		return err
	}
	if second.GetHello().GetStartSequence() != ptyBoot {
		return errors.New("missing Hello")
	}
	link := &ptyLink{stream: stream, incoming: make(chan *linkv1.ConnectRequest), done: p.done}
	select {
	case p.ready <- link:
	case <-ctx.Done():
		return ctx.Err()
	case <-p.done:
		return nil
	}
	defer close(link.incoming)
	for {
		msg, err := stream.Receive()
		if err != nil {
			return err
		}
		select {
		case link.incoming <- msg:
		case <-p.done:
			return nil
		}
	}
}

func openPTYLink(t *testing.T) *ptyLink {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	peer := &ptyPeer{
		ready: make(chan *ptyLink), done: ctx.Done(),
		identity: &linkv1.Identity{InstallationId: "server", TenantId: "tenant", WorkspaceId: "wks_pty"},
	}
	rpc := connectrpc.NewServer()
	linkv1connect.RegisterLinkServiceHandler(rpc, peer)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc, connecthttp.WithWebSocket())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	dialer := upstreamconnect.NewDialer(connectrpc.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL, connecthttp.WithWebSocket())), peer.identity.GetWorkspaceId())
	dir := t.TempDir()
	st, err := store.Open(t.Context(), filepath.Join(dir, daemon.StateFile))
	if err != nil {
		t.Fatal(err)
	}
	d := daemon.New(daemon.Config{Store: st, Dialer: dialer, OutputDir: filepath.Join(dir, daemon.OutputDir), WorkspaceID: peer.identity.GetWorkspaceId()})
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if runErr := <-done; !errors.Is(runErr, context.Canceled) {
			t.Errorf("daemon stopped: %v", runErr)
		}
		records, listErr := st.List(context.WithoutCancel(t.Context()))
		if listErr != nil {
			t.Error(listErr)
		}
		for _, rec := range records {
			if !rec.Ended && rec.Identity != nil {
				_, _ = proc.Terminate(*rec.Identity)
			}
		}
		if closeErr := st.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	select {
	case stream := <-peer.ready:
		return stream
	case <-ctx.Done():
		t.Fatal("no PTY handshake")
		return nil
	}
}

// A final event may arrive before the reply to the write that ended the shell.
func (l *ptyLink) receive(t *testing.T) *linkv1.CommandReply {
	t.Helper()
	var msg *linkv1.ConnectRequest
	select {
	case msg = <-l.incoming:
		if msg == nil {
			t.Fatal("PTY connection closed")
		}
	case <-l.done:
		t.Fatal("timed out waiting for daemon message")
	}
	if event := msg.GetEvent(); event != nil {
		if l.result != nil {
			t.Fatal("second final event")
		}
		l.result = event
		ack := &linkv1.EventAck{EventId: event.GetEventId(), TerminalId: event.GetTerminalId()}
		if err := l.stream.Send(&linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_EventAck{EventAck: ack}}); err != nil {
			t.Fatal(err)
		}
		return nil
	}
	if msg.GetReply() == nil {
		t.Fatalf("unexpected daemon message: %T", msg.GetBody())
	}
	return msg.GetReply()
}

func (l *ptyLink) call(t *testing.T, cmd *linkv1.Command, want linkv1.ReplyStatus) *linkv1.ViewerDelta {
	t.Helper()
	cmd.Id = uuid.NewV7().String()
	cmd.TerminalId = ptyID
	if cmd.GetStartSequence() == 0 {
		cmd.StartSequence = ptyBoot
	}
	if err := l.stream.Send(&linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Command{Command: cmd}}); err != nil {
		t.Fatal(err)
	}
	for {
		reply := l.receive(t)
		if reply == nil {
			continue
		}
		if reply.GetCommandId() != cmd.GetId() || reply.GetStatus() != want {
			t.Fatalf("reply to %s = %v, want %s", cmd.GetKind(), reply, want)
		}
		return reply.GetViewerDelta()
	}
}

func (l *ptyLink) next(t *testing.T) *linkv1.ViewerDelta {
	t.Helper()
	for {
		d := l.call(t, &linkv1.Command{Kind: linkv1.CommandKind_COMMAND_KIND_READ_VIEWER, AfterSeq: l.seq}, linkv1.ReplyStatus_REPLY_STATUS_OK)
		if d == nil {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		if d.GetSeq() != l.seq+1 || len(d.GetOutput()) > 4096 {
			t.Fatalf("invalid delta after %d: %+v", l.seq, d)
		}
		l.seq = d.GetSeq()
		return d
	}
}

func TestPTYCommandsOverWebSocket(t *testing.T) {
	t.Parallel()
	link := openPTYLink(t)
	const ok = linkv1.ReplyStatus_REPLY_STATUS_OK
	const bad = linkv1.ReplyStatus_REPLY_STATUS_ERROR
	const stale = linkv1.ReplyStatus_REPLY_STATUS_STALE_BOOT
	const spawn = linkv1.CommandKind_COMMAND_KIND_SPAWN_PTY
	const update = linkv1.CommandKind_COMMAND_KIND_UPDATE_VIEWER
	const read = linkv1.CommandKind_COMMAND_KIND_READ_VIEWER
	spec := proctest.Shell(`stty -echo; printf 'ready'; read -r line; printf '%s:' "$line"; stty size; read -r line; exit 17`)
	start := &linkv1.Command{Kind: spawn, Argv: spec.Args, Env: spec.Env}
	for _, size := range []*linkv1.PtySize{nil, {Rows: 0, Cols: 80}, {Rows: 24, Cols: 32768}, {Rows: 65560, Cols: 80}} {
		start.PtySize = size
		link.call(t, start, bad)
	}
	start.PtySize = &linkv1.PtySize{Rows: 24, Cols: 80}
	start.Kind = linkv1.CommandKind_COMMAND_KIND_SPAWN
	link.call(t, start, bad)
	start.Kind = spawn
	link.call(t, &linkv1.Command{Kind: read}, linkv1.ReplyStatus_REPLY_STATUS_NOT_FOUND)
	start.StartSequence = math.MaxInt64 + 1
	link.call(t, start, bad)
	start.StartSequence = ptyBoot - 1
	link.call(t, start, stale)
	start.StartSequence = ptyBoot
	start.Stdin = true
	link.call(t, start, bad)
	start.Stdin = false
	start.TimeoutNanos = -1
	link.call(t, start, bad)
	start.TimeoutNanos = 0
	link.call(t, start, ok)
	link.call(t, &linkv1.Command{Kind: linkv1.CommandKind_COMMAND_KIND_KILL, TimeoutNanos: 1}, bad)
	link.call(t, &linkv1.Command{Kind: linkv1.CommandKind_COMMAND_KIND_KILL, StartSequence: math.MaxUint64}, bad)
	link.call(t, &linkv1.Command{Kind: linkv1.CommandKind_COMMAND_KIND_CLOSE_STDIN, StartSequence: ptyBoot - 1}, stale)
	link.call(t, &linkv1.Command{Kind: linkv1.CommandKind_COMMAND_KIND_CLOSE_STDIN}, linkv1.ReplyStatus_REPLY_STATUS_NOT_APPLIED)
	link.call(t, start, ok)
	link.call(t, &linkv1.Command{Kind: update, StartSequence: ptyBoot - 1}, stale)
	link.call(t, &linkv1.Command{Kind: read, StartSequence: ptyBoot - 1}, stale)
	link.call(t, &linkv1.Command{Kind: read, AfterSeq: 999}, linkv1.ReplyStatus_REPLY_STATUS_INVALID_CURSOR)
	wantSize := func(rows, cols uint32) {
		t.Helper()
		d := link.next(t)
		if d.GetSize().GetRows() != rows || d.GetSize().GetCols() != cols || len(d.GetOutput()) != 0 {
			t.Fatalf("got %v, want %d x %d", d, rows, cols)
		}
	}
	wantOutput := func(want string) {
		t.Helper()
		var got strings.Builder
		for got.Len() < len(want) {
			d := link.next(t)
			if d.GetSize() != nil || len(d.GetOutput()) == 0 {
				t.Fatalf("expected output: %v", d)
			}
			got.Write(d.GetOutput())
		}
		if got.String() != want {
			t.Fatalf("output = %q, want %q", got.String(), want)
		}
	}
	wantSize(24, 80)
	wantOutput("ready")
	link.call(t, &linkv1.Command{Kind: update}, bad)
	link.call(t, &linkv1.Command{Kind: update, Viewer: &linkv1.ViewerUpdate{
		ViewerId: "one", Session: 1, Seq: 1, Size: &linkv1.PtySize{Rows: 65560, Cols: 110},
	}}, bad)
	viewer := &linkv1.ViewerUpdate{ViewerId: "one", Session: 1, Seq: 1, Size: &linkv1.PtySize{Rows: 42, Cols: 110}}
	change := &linkv1.Command{Kind: update, Viewer: viewer}
	link.call(t, change, ok)
	wantSize(42, 110)
	viewer.Seq = 2
	viewer.Size.Rows = 32
	link.call(t, change, ok)
	wantSize(32, 110)
	link.call(t, &linkv1.Command{Kind: update, Viewer: &linkv1.ViewerUpdate{ViewerId: "two", Session: 1, Seq: 1, Size: &linkv1.PtySize{Rows: 50, Cols: 90}}}, ok)
	wantSize(32, 90)
	viewer.Seq = 3
	viewer.Detach = true
	viewer.Size = nil
	link.call(t, change, ok)
	wantSize(50, 90)
	if d := link.call(t, &linkv1.Command{Kind: read, AfterSeq: link.seq}, ok); d != nil {
		t.Fatalf("unexpected delta while quiet: %v", d)
	}
	write := func(line string) {
		t.Helper()
		link.call(t, &linkv1.Command{Kind: linkv1.CommandKind_COMMAND_KIND_WRITE_STDIN, WriteId: uuid.NewV7().String(), Data: []byte(line + "\n")}, ok)
	}
	write("text")
	wantOutput("text:50 90\r\n")
	write("exit")
	if link.result == nil {
		link.receive(t)
	}
	result := link.result
	if result.GetTerminalId() != ptyID || result.GetResult() != linkv1.ResultKind_RESULT_KIND_EXIT || result.GetExitCode() != 17 || result.StdoutOffset != nil || result.StderrOffset != nil {
		t.Fatalf("unexpected PTY result: %v", result)
	}
}

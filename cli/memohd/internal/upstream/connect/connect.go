// Package connect connects memohd to the terminal link over ConnectRPC. The
// caller chooses the HTTP transport, including connecthttp.WithWebSocket.
package connect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/cli/memohd/internal/upstream"
)

const (
	// handshakeTimeout bounds the wait for the Welcome, so that a server
	// that accepts the stream and stays silent does not hold the daemon.
	handshakeTimeout = 30 * time.Second

	// heartbeatInterval is how often a heartbeat is sent. The server answers
	// each one, so a connection that brings nothing for silenceLimit is dead.
	heartbeatInterval = 10 * time.Second
	silenceLimit      = 30 * time.Second

	// revokedCode is the error code the server refuses a revoked credential
	// with, supersededCode the one for a replaced daemon instance, and
	// protocolCode the one for an unsupported protocol version.
	revokedCode    = "workspace.credential_revoked" // #nosec G101 -- public error code, not secret material.
	supersededCode = "workspace.superseded"
	protocolCode   = "workspace.protocol_unsupported"

	// protocolVersion is the only link protocol this daemon speaks.
	protocolVersion = linkv1.ProtocolVersion_PROTOCOL_VERSION_EXECUTION_TIMEOUT
)

var (
	_ upstream.Dialer = (*Dialer)(nil)
	_ upstream.Conn   = (*Conn)(nil)
)

// Dialer opens links for one Workspace.
type Dialer struct {
	// SupportsFiles advertises an explicitly configured local root.
	SupportsFiles bool
	client        linkv1connect.LinkServiceClient
	workspaceID   string

	handshakeTimeout, heartbeatInterval, silenceLimit time.Duration
}

// Conn is one adopted link. A single receive loop demultiplexes commands and
// acknowledgements so Recv can coexist with PushEvent and PushOutput.
type Conn struct {
	stream   linkv1connect.LinkServiceConnectClientStream
	cancel   context.CancelFunc
	startSeq int64
	identity upstream.Identity

	heartbeatInterval, silenceLimit time.Duration

	sendMu sync.Mutex
	done   chan struct{}
	once   sync.Once
	// closeErr is written before done is closed.
	closeErr error

	commands chan upstream.Command

	pendingMu sync.Mutex
	events    map[string]chan eventAnswer
	outputs   map[uint64]chan outputAnswer
	requestID uint64
}

// eventAnswer is the server's answer to an event: stored if err is nil.
type eventAnswer struct {
	// terminalID is the terminal an acknowledgement names.
	terminalID string
	err        error
}

type outputAnswer struct {
	ack upstream.OutputAck
	err error
}

// NewDialer returns a Workspace-scoped dialer. Authentication belongs to the
// ConnectRPC client's HTTP transport.
func NewDialer(client *connectrpc.Client, workspaceID string) *Dialer {
	return &Dialer{
		client: linkv1connect.NewLinkServiceClient(client), workspaceID: workspaceID,
		handshakeTimeout: handshakeTimeout, heartbeatInterval: heartbeatInterval, silenceLimit: silenceLimit,
	}
}

// Identify implements upstream.Dialer.
func (d *Dialer) Identify(ctx context.Context) (upstream.Identity, error) {
	resp, err := d.client.GetIdentity(ctx, &linkv1.GetIdentityRequest{ProtocolVersion: protocolVersion})
	if err != nil {
		// A server without this method predates the protocol version.
		if connectrpc.CodeOf(err) == connectrpc.CodeUnimplemented {
			return upstream.Identity{}, fmt.Errorf("%w: %w", upstream.ErrIncompatible, err)
		}
		return upstream.Identity{}, closeError(err)
	}
	return identityFromProto(resp.GetProtocolVersion(), resp.GetIdentity())
}

func identityFromProto(version linkv1.ProtocolVersion, id *linkv1.Identity) (upstream.Identity, error) {
	if version != protocolVersion {
		return upstream.Identity{}, fmt.Errorf("%w: the server speaks %s", upstream.ErrIncompatible, version)
	}
	if id.GetInstallationId() == "" || id.GetTenantId() == "" || id.GetWorkspaceId() == "" {
		return upstream.Identity{}, errors.New("upstream connect: the server sent an incomplete identity")
	}
	return upstream.Identity{InstallationID: id.GetInstallationId(), TenantID: id.GetTenantId(), WorkspaceID: id.GetWorkspaceId()}, nil
}

// Dial performs the instance handshake and returns after the server assigns
// the instance's start sequence. Hello is sent separately by the daemon.
func (d *Dialer) Dial(ctx context.Context, instanceID string) (upstream.Conn, error) {
	ctx, cancel := context.WithCancel(ctx)
	overdue := time.AfterFunc(d.handshakeTimeout, cancel)
	conn, err := d.handshake(ctx, instanceID)
	if !overdue.Stop() {
		// The timer has canceled the stream, even if the Welcome arrived.
		if err == nil {
			_ = conn.stream.Close()
		}
		err = errors.New("upstream connect: the server took too long to answer the handshake")
	}
	if err != nil {
		cancel()
		return nil, err
	}
	conn.cancel = cancel
	go conn.receiveLoop()
	return conn, nil
}

func (d *Dialer) handshake(ctx context.Context, instanceID string) (_ *Conn, err error) {
	stream, err := d.client.Connect(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = stream.Close()
		}
	}()
	if err = stream.Send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{
		WorkspaceId: d.workspaceID, InstanceId: instanceID, ProtocolVersion: protocolVersion, SupportsPty: true, SupportsFiles: d.SupportsFiles, Os: runtime.GOOS, Arch: runtime.GOARCH,
	}}}); err != nil && !errors.Is(err, io.EOF) {
		return nil, closeError(err)
	}
	// Send returns io.EOF when the server already ended the stream; Receive
	// then returns the reason.
	msg, err := stream.Receive()
	if err != nil {
		return nil, closeError(err)
	}
	if reason := closeReason(msg); reason != nil {
		return nil, reason
	}
	welcome := msg.GetWelcome()
	startSequence := welcome.GetStartSequence()
	if startSequence == 0 || startSequence > math.MaxInt64 {
		return nil, errors.New("upstream connect: expected a Welcome with a start sequence")
	}
	identity, err := identityFromProto(welcome.GetProtocolVersion(), welcome.GetIdentity())
	if err != nil {
		return nil, err
	}
	return &Conn{
		stream: stream, startSeq: int64(startSequence), identity: identity,
		heartbeatInterval: d.heartbeatInterval, silenceLimit: d.silenceLimit,
		commands: make(chan upstream.Command, 16), done: make(chan struct{}),
		events: make(map[string]chan eventAnswer), outputs: make(map[uint64]chan outputAnswer),
	}, nil
}

// StartSeq implements upstream.Conn.
func (c *Conn) StartSeq() int64 { return c.startSeq }

// Identity implements upstream.Conn.
func (c *Conn) Identity() upstream.Identity { return c.identity }

// SendHello implements upstream.Conn.
func (c *Conn) SendHello(_ context.Context, hello upstream.Hello) error {
	seq := hello.StartSeq
	if seq <= 0 || seq != c.startSeq {
		return errors.New("upstream connect: Hello does not match the assigned start sequence")
	}
	msg := &linkv1.Hello{StartSequence: uint64(seq), LiveTerminalIds: slices.Clone(hello.Live)}
	msg.Complete = hello.Complete && len(hello.Overflow) == 0
	for _, pending := range hello.Pending {
		msg.PendingEvents = append(msg.PendingEvents, &linkv1.PendingEvent{EventId: pending.EventID, TerminalId: pending.TerminalID})
	}
	for _, event := range hello.Quarantined {
		msg.QuarantinedEvents = append(msg.QuarantinedEvents, &linkv1.PendingEvent{EventId: event.EventID, TerminalId: event.TerminalID})
	}
	if err := c.send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: msg}}); err != nil {
		return err
	}
	for page := range slices.Chunk(hello.Overflow, 512) {
		report := &linkv1.UnresolvedReport{TerminalIds: page}
		if err := c.send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Unresolved{Unresolved: report}}); err != nil {
			return err
		}
	}
	go c.sendHeartbeats()
	return nil
}

// Recv implements upstream.Conn.
func (c *Conn) Recv(ctx context.Context) (upstream.Command, error) {
	select {
	case <-ctx.Done():
		return upstream.Command{}, ctx.Err()
	case <-c.done:
		return upstream.Command{}, c.closeErr
	case command := <-c.commands:
		return command, nil
	}
}

// Reply implements upstream.Conn.
func (c *Conn) Reply(_ context.Context, reply upstream.Reply) error {
	if reply.File != nil {
		return c.send(fileReply(reply))
	}
	msg := &linkv1.CommandReply{CommandId: reply.CommandID, Status: replyStatus(reply.Status)}
	if reply.Output != nil {
		msg.Output = reply.Output.Data
	}
	if delta := reply.ViewerDelta; delta != nil {
		msg.ViewerDelta = &linkv1.ViewerDelta{Seq: delta.Seq, Output: delta.Output}
		if delta.Size != (upstream.PTYSize{}) {
			msg.ViewerDelta.Size = &linkv1.PtySize{Rows: delta.Size.Rows, Cols: delta.Size.Cols}
		}
	}
	return c.send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Reply{Reply: msg}})
}

// PushEvent implements upstream.Conn.
func (c *Conn) PushEvent(ctx context.Context, event upstream.Event) error {
	waiter := make(chan eventAnswer, 1)
	c.pendingMu.Lock()
	c.events[event.ID] = waiter
	c.pendingMu.Unlock()
	defer func() {
		c.pendingMu.Lock()
		delete(c.events, event.ID)
		c.pendingMu.Unlock()
	}()
	msg := &linkv1.FinalEvent{EventId: event.ID, TerminalId: event.TerminalID, Result: resultKind(event.Result.Kind), Signal: event.Result.Signal}
	if event.Result.Kind == upstream.ResultExit {
		exit := event.Result.ExitCode
		if exit < math.MinInt32 || exit > math.MaxInt32 {
			return &upstream.RejectedError{Reason: upstream.RejectInvalid}
		}
		code := int32(exit)
		msg.ExitCode = &code
	}
	if event.Result.StartFailure != nil {
		reason := string(event.Result.StartFailure.Reason)
		if event.Result.StartFailure.Message != "" {
			reason += ": " + event.Result.StartFailure.Message
		}
		msg.FailureReason = plainText(reason)
	}
	if event.Result.Output != nil {
		stdout, stderr := event.Result.Output.Stdout, event.Result.Output.Stderr
		msg.StdoutOffset, msg.StderrOffset = &stdout, &stderr
		msg.OutputMayBeIncomplete = event.Result.Output.Incomplete
	}
	if err := c.send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Event{Event: msg}}); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return upstream.ErrClosed
	case answer := <-waiter:
		if answer.err == nil && answer.terminalID != event.TerminalID {
			return fmt.Errorf("upstream connect: event %s was acknowledged for another terminal: %w", event.ID, upstream.ErrRetry)
		}
		return answer.err
	}
}

// PushOutput implements upstream.Conn.
func (c *Conn) PushOutput(ctx context.Context, chunk upstream.Chunk) (upstream.OutputAck, error) {
	waiter := make(chan outputAnswer, 1)
	c.pendingMu.Lock()
	c.requestID++
	requestID := c.requestID
	c.outputs[requestID] = waiter
	c.pendingMu.Unlock()
	defer func() {
		c.pendingMu.Lock()
		delete(c.outputs, requestID)
		c.pendingMu.Unlock()
	}()
	if err := c.send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Output{Output: &linkv1.OutputChunk{
		TerminalId: chunk.TerminalID, Channel: channelToProto(chunk.Channel), Offset: chunk.Offset, Data: chunk.Data, RequestId: requestID,
	}}}); err != nil {
		return upstream.OutputAck{}, err
	}
	select {
	case <-ctx.Done():
		return upstream.OutputAck{}, ctx.Err()
	case <-c.done:
		return upstream.OutputAck{}, upstream.ErrClosed
	case answer := <-waiter:
		return answer.ack, answer.err
	}
}

// Close implements upstream.Conn.
func (c *Conn) Close() error {
	c.cancel()
	err := c.stream.Close()
	c.closeDone(upstream.ErrClosed)
	return err
}

func (c *Conn) send(msg *linkv1.ConnectRequest) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	return c.stream.Send(msg)
}

func (c *Conn) closeDone(err error) {
	c.once.Do(func() {
		c.closeErr = err
		close(c.done)
	})
}

// closeError adds ErrRevoked, ErrSuperseded, ErrIncompatible, or
// ErrUnauthorized to err when the server gave that reason, and returns err
// unchanged otherwise.
func closeError(err error) error {
	connectErr, ok := errors.AsType[*connectrpc.Error](err)
	if !ok {
		return err
	}
	for _, detail := range connectErr.Details() {
		value, valueErr := connectproto.UnmarshalErrorDetail(detail)
		if valueErr != nil {
			continue
		}
		info, isDetail := value.(*commonv1.ErrorDetail)
		switch {
		case isDetail && info.GetCode() == revokedCode:
			return fmt.Errorf("%w: %w", upstream.ErrRevoked, err)
		case isDetail && info.GetCode() == supersededCode:
			return fmt.Errorf("%w: %w", upstream.ErrSuperseded, err)
		case isDetail && info.GetCode() == protocolCode:
			return fmt.Errorf("%w: %w", upstream.ErrIncompatible, err)
		}
	}
	if connectErr.Code() == connectrpc.CodeUnauthenticated {
		return fmt.Errorf("%w: %w", upstream.ErrUnauthorized, err)
	}
	return err
}

// closeReason returns the error for a close that connecting again cannot
// undo, or nil.
func closeReason(msg *linkv1.ConnectResponse) error {
	switch msg.GetClose().GetReason() {
	case linkv1.CloseReason_CLOSE_REASON_REVOKED:
		return upstream.ErrRevoked
	case linkv1.CloseReason_CLOSE_REASON_SUPERSEDED:
		return upstream.ErrSuperseded
	default:
		return nil
	}
}

// sendHeartbeats runs until the connection ends. A send blocked by a dead
// network ends with it, because the answers stop too.
func (c *Conn) sendHeartbeats() {
	ticker := time.NewTicker(c.heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-ticker.C:
		}
		if err := c.send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}}); err != nil {
			return
		}
	}
}

func (c *Conn) receiveLoop() {
	closeErr := upstream.ErrClosed
	// The limit applies to the wait for a message, not to handling it.
	silence := time.AfterFunc(c.silenceLimit, c.cancel)
	defer silence.Stop()
	for {
		silence.Reset(c.silenceLimit)
		msg, err := c.stream.Receive()
		silence.Stop()
		if err != nil {
			if reason := closeError(err); errors.Is(reason, upstream.ErrRevoked) || errors.Is(reason, upstream.ErrSuperseded) {
				closeErr = reason
			}
			break
		}
		if reason := closeReason(msg); reason != nil {
			closeErr = reason
		}
		if !c.dispatch(msg) {
			break
		}
	}
	c.closeDone(closeErr)
}

// dispatch hands a message to the call waiting for it and reports whether the
// connection continues.
func (c *Conn) dispatch(msg *linkv1.ConnectResponse) bool {
	switch body := msg.GetBody().(type) {
	case *linkv1.ConnectResponse_FileRequest:
		if body.FileRequest.GetId() == "" {
			return false
		}
		select {
		case c.commands <- fileCommand(body.FileRequest):
		case <-c.done:
			return false
		}
	case *linkv1.ConnectResponse_Command:
		command, err := commandFromProto(body.Command)
		if err != nil {
			return false
		}
		select {
		case c.commands <- command:
		case <-c.done:
			return false
		}
	case *linkv1.ConnectResponse_EventAck:
		answer(c, c.events, body.EventAck.GetEventId(), eventAnswer{terminalID: body.EventAck.GetTerminalId()})
	case *linkv1.ConnectResponse_EventReject:
		answer(c, c.events, body.EventReject.GetEventId(), eventAnswer{err: &upstream.RejectedError{Reason: eventRejectReason(body.EventReject.GetReason())}})
	case *linkv1.ConnectResponse_EventRetry:
		answer(c, c.events, body.EventRetry.GetEventId(), eventAnswer{err: upstream.ErrRetry})
	case *linkv1.ConnectResponse_OutputAck:
		answer(c, c.outputs, body.OutputAck.GetRequestId(), outputAnswer{ack: upstream.OutputAck{Accepted: body.OutputAck.GetAccepted(), Length: body.OutputAck.GetLength()}})
	case *linkv1.ConnectResponse_OutputReject:
		answer(c, c.outputs, body.OutputReject.GetRequestId(), outputAnswer{err: outputRejectError(body.OutputReject.GetReason())})
	case *linkv1.ConnectResponse_Close:
		return false
	}
	return true
}

// answer hands an answer to the call waiting for it. An answer nobody waits
// for, or a repeated one, is dropped.
func answer[K comparable, A any](c *Conn, waiters map[K]chan A, key K, a A) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	select {
	case waiters[key] <- a:
	default:
	}
}

func eventRejectReason(reason linkv1.EventRejectReason) upstream.RejectReason {
	switch reason {
	case linkv1.EventRejectReason_EVENT_REJECT_REASON_TERMINAL_UNAVAILABLE:
		return upstream.RejectUnavailable
	case linkv1.EventRejectReason_EVENT_REJECT_REASON_INVALID_EVENT:
		return upstream.RejectInvalid
	case linkv1.EventRejectReason_EVENT_REJECT_REASON_RESULT_CONFLICT:
		return upstream.RejectConflict
	default:
		return upstream.RejectOther
	}
}

// outputRejectError treats a reason it does not know as temporary.
func outputRejectError(reason linkv1.OutputRejectReason) error {
	switch reason {
	case linkv1.OutputRejectReason_OUTPUT_REJECT_REASON_TERMINAL_UNAVAILABLE:
		return &upstream.RejectedError{Reason: upstream.RejectUnavailable}
	case linkv1.OutputRejectReason_OUTPUT_REJECT_REASON_INVALID_CHUNK:
		return &upstream.RejectedError{Reason: upstream.RejectInvalid}
	default:
		return upstream.ErrRetry
	}
}

// plainText replaces what the server does not accept in text: malformed UTF-8
// and NUL. The replacement is the same every time an event is sent.
func plainText(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "\uFFFD")
}

// A malformed PTY request must never run as a plain command. Leave the
// command kind unset on failure for an error reply on this connection.
func spawnFromProto(msg *linkv1.Command, command upstream.Command) upstream.Command {
	if msg.GetTimeoutNanos() < 0 {
		return command
	}
	if msg.GetKind() == linkv1.CommandKind_COMMAND_KIND_SPAWN_PTY {
		if msg.GetStdin() || msg.GetPtySize() == nil {
			return command
		}
		command.Kind = upstream.CommandSpawnPTY
		command.Size = sizeFromProto(msg.GetPtySize())
	} else {
		if msg.GetPtySize() != nil {
			return command
		}
		command.Kind = upstream.CommandSpawn
	}
	command.Spawn = upstream.SpawnSpec{
		Timeout: time.Duration(msg.GetTimeoutNanos()), Stdin: msg.GetStdin(),
		Args: msg.GetArgv(), Env: msg.GetEnv(), Dir: msg.GetDir(), Directories: msg.GetDirectories(),
	}
	return command
}

func commandFromProto(msg *linkv1.Command) (upstream.Command, error) {
	command := upstream.Command{ID: msg.GetId(), TerminalID: msg.GetTerminalId()}
	seq := msg.GetStartSequence()
	if seq > math.MaxInt64 {
		return command, nil
	}
	command.StartSeq = int64(seq)
	kind := msg.GetKind()
	if kind == linkv1.CommandKind_COMMAND_KIND_SPAWN || kind == linkv1.CommandKind_COMMAND_KIND_SPAWN_PTY {
		return spawnFromProto(msg, command), nil
	}
	if msg.GetTimeoutNanos() != 0 || msg.GetStdin() || msg.GetPtySize() != nil {
		return command, nil
	}
	switch kind {
	case linkv1.CommandKind_COMMAND_KIND_UPDATE_VIEWER:
		command.Kind, command.Viewer = upstream.CommandUpdateViewer, viewerFromProto(msg.GetViewer())
	case linkv1.CommandKind_COMMAND_KIND_READ_VIEWER:
		command.Kind, command.AfterSeq = upstream.CommandReadViewer, msg.GetAfterSeq()
	case linkv1.CommandKind_COMMAND_KIND_KILL:
		command.Kind = upstream.CommandKill
	case linkv1.CommandKind_COMMAND_KIND_READ_OUTPUT:
		command.Kind = upstream.CommandReadOutput
		command.Read = upstream.ReadRequest{Channel: channelFromProto(msg.GetChannel()), Offset: msg.GetOffset(), Limit: int(msg.GetLimit())}
	case linkv1.CommandKind_COMMAND_KIND_CLOSE_STDIN:
		command.Kind = upstream.CommandCloseStdin
	case linkv1.CommandKind_COMMAND_KIND_WRITE_STDIN:
		id, err := uuid.Parse(msg.GetWriteId())
		if err != nil {
			return upstream.Command{}, fmt.Errorf("upstream connect: invalid write ID: %w", err)
		}
		command.Kind, command.Write = upstream.CommandWriteStdin, upstream.WriteRequest{ID: id, Data: msg.GetData()}
	default:
		return upstream.Command{}, fmt.Errorf("upstream connect: unknown command kind %s", msg.GetKind())
	}
	return command, nil
}

func viewerFromProto(v *linkv1.ViewerUpdate) upstream.ViewerUpdate {
	return upstream.ViewerUpdate{
		ViewerID: v.GetViewerId(), Session: v.GetSession(), Seq: v.GetSeq(),
		Detach: v.GetDetach(), Size: sizeFromProto(v.GetSize()),
	}
}

func sizeFromProto(size *linkv1.PtySize) upstream.PTYSize {
	return upstream.PTYSize{Rows: size.GetRows(), Cols: size.GetCols()}
}

func replyStatus(status upstream.ReplyStatus) linkv1.ReplyStatus {
	switch status {
	case upstream.ReplyOK:
		return linkv1.ReplyStatus_REPLY_STATUS_OK
	case upstream.ReplyStaleBoot:
		return linkv1.ReplyStatus_REPLY_STATUS_STALE_BOOT
	case upstream.ReplyFinal:
		return linkv1.ReplyStatus_REPLY_STATUS_FINAL
	case upstream.ReplyStartFailed:
		return linkv1.ReplyStatus_REPLY_STATUS_START_FAILED
	case upstream.ReplyNotFound:
		return linkv1.ReplyStatus_REPLY_STATUS_NOT_FOUND
	case upstream.ReplyNotApplied:
		return linkv1.ReplyStatus_REPLY_STATUS_NOT_APPLIED
	case upstream.ReplyUnknown:
		return linkv1.ReplyStatus_REPLY_STATUS_UNKNOWN_OUTCOME
	case upstream.ReplySnapshotRequired:
		return linkv1.ReplyStatus_REPLY_STATUS_SNAPSHOT_REQUIRED
	case upstream.ReplyInvalidCursor:
		return linkv1.ReplyStatus_REPLY_STATUS_INVALID_CURSOR
	default:
		return linkv1.ReplyStatus_REPLY_STATUS_ERROR
	}
}

func resultKind(result upstream.ResultKind) linkv1.ResultKind {
	switch result {
	case upstream.ResultExit:
		return linkv1.ResultKind_RESULT_KIND_EXIT
	case upstream.ResultStartFailed:
		return linkv1.ResultKind_RESULT_KIND_START_FAILED
	case upstream.ResultKill:
		return linkv1.ResultKind_RESULT_KIND_KILL
	case upstream.ResultTimeout:
		return linkv1.ResultKind_RESULT_KIND_TIMEOUT
	case upstream.ResultDied:
		return linkv1.ResultKind_RESULT_KIND_DIED
	case upstream.ResultCanceled:
		return linkv1.ResultKind_RESULT_KIND_CANCELED
	default:
		return linkv1.ResultKind_RESULT_KIND_UNSPECIFIED
	}
}

func channelToProto(channel upstream.Channel) linkv1.Channel {
	if channel == upstream.ChannelStderr {
		return linkv1.Channel_CHANNEL_STDERR
	}
	return linkv1.Channel_CHANNEL_STDOUT
}

func channelFromProto(channel linkv1.Channel) upstream.Channel {
	if channel == linkv1.Channel_CHANNEL_STDERR {
		return upstream.ChannelStderr
	}
	return upstream.ChannelStdout
}

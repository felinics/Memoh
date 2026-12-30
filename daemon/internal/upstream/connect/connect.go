// Package connect implements the Workspace link for memohd over ConnectRPC. The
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
	"sync/atomic"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/proc"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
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
	revokedCode    = "workspace.credential_revoked"
	supersededCode = "workspace.superseded"
	protocolCode   = "workspace.protocol_unsupported"

	protocolVersion = linkv1.ProtocolVersion_PROTOCOL_VERSION_TERMINAL
	capabilityPTY   = "pty"
	capabilityFiles = "files_v3"
	capabilityCLI   = "cli_v3"
	capabilityACP   = "acp_v1"
	capabilityExec  = "exec_v1"
)

var (
	_ upstream.Dialer = (*Dialer)(nil)
	_ upstream.Conn   = (*Conn)(nil)
)

// Dialer opens links for one Workspace.
type Dialer struct {
	// SupportsFiles advertises an explicitly configured local root.
	SupportsFiles bool
	// OnReady requests a heartbeat immediately after Hello and reports its
	// reply. A Welcome alone does not mean the server adopted this link.
	OnReady     func()
	client      linkv1connect.LinkServiceClient
	workspaceID string
	verified    atomic.Pointer[linkSelection]

	handshakeTimeout, heartbeatInterval, silenceLimit time.Duration
}

type linkSelection struct {
	identity upstream.Identity
	version  linkv1.ProtocolVersion
}

// Conn is one adopted link. A single receive loop demultiplexes commands,
// file requests, and heartbeats.
type Conn struct {
	stream       linkv1connect.LinkServiceConnectClientStream
	ctx          context.Context
	cancelCause  context.CancelCauseFunc
	startSeq     int64
	epoch        uint64
	identity     upstream.Identity
	capabilities []string

	heartbeatInterval, silenceLimit time.Duration

	sendMu        sync.Mutex
	commands      chan upstream.Command
	liveSource    atomic.Pointer[func() []string]
	awaitingReady atomic.Bool
	onReady       func()

	pendingMu  sync.Mutex
	replyKinds map[string]upstream.CommandKind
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
	resp, err := d.client.GetIdentity(ctx, &linkv1.GetIdentityRequest{
		MinProtocolVersion: uint32(protocolVersion), ProtocolVersion: protocolVersion, Capabilities: d.capabilities(),
		ClientRelease: clientversion.Number(),
	})
	if err != nil {
		return upstream.Identity{}, closeError(err)
	}
	selection, err := d.checkSelection(resp.GetProtocolVersion(), resp.GetCapabilities(), resp.GetIdentity())
	if err != nil {
		return upstream.Identity{}, err
	}
	if minimum := resp.GetMinimumRelease(); minimum > clientversion.Number() {
		return upstream.Identity{}, &clientversion.RequiredError{Minimum: minimum}
	}
	d.verified.Store(&selection)
	return selection.identity, nil
}

// Dial performs the instance handshake and returns after the server assigns
// the instance's start sequence. Hello is sent separately by the daemon.
func (d *Dialer) Dial(ctx context.Context, instanceID string) (upstream.Conn, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	overdue := time.AfterFunc(d.handshakeTimeout, func() { cancel(nil) })
	conn, err := d.handshake(ctx, instanceID)
	if !overdue.Stop() && (err == nil || errors.Is(err, context.Canceled)) {
		if err == nil {
			_ = conn.stream.Close()
		}
		err = errors.New("upstream connect: the server took too long to answer the handshake")
	}
	if err != nil {
		cancel(nil)
		return nil, err
	}
	conn.ctx, conn.cancelCause = ctx, cancel
	conn.onReady = d.OnReady
	go conn.receiveLoop()
	return conn, nil
}

func (d *Dialer) capabilities() []string {
	offered := []string{capabilityPTY, capabilityExec, capabilityACP}
	if d.SupportsFiles {
		offered = append(offered, capabilityFiles)
	}
	if upstream.SupportsCLI {
		offered = append(offered, capabilityCLI)
	}
	return offered
}

func (d *Dialer) checkSelection(version linkv1.ProtocolVersion, capabilities []string, id *linkv1.Identity) (linkSelection, error) {
	if version != protocolVersion {
		return linkSelection{}, fmt.Errorf("%w: the server selected version %d", upstream.ErrIncompatible, version)
	}
	offered := d.capabilities()
	for i, capability := range capabilities {
		if !slices.Contains(offered, capability) || slices.Contains(capabilities[:i], capability) {
			return linkSelection{}, fmt.Errorf("%w: the server selected an unadvertised or repeated capability", upstream.ErrIncompatible)
		}
	}
	if id.GetInstallationId() == "" || id.GetTenantId() == "" || id.GetWorkspaceId() == "" || id.GetWorkspaceId() != d.workspaceID {
		return linkSelection{}, fmt.Errorf("%w: incomplete identity or wrong Workspace", upstream.ErrIncompatible)
	}
	identity := upstream.Identity{InstallationID: id.GetInstallationId(), TenantID: id.GetTenantId(), WorkspaceID: id.GetWorkspaceId()}
	return linkSelection{identity: identity, version: version}, nil
}

func (d *Dialer) handshake(ctx context.Context, instanceID string) (_ *Conn, err error) {
	stream, err := d.client.Connect(ctx)
	if err != nil {
		return nil, closeError(err)
	}
	defer func() {
		if err != nil {
			_ = stream.Close()
		}
	}()
	if err = stream.Send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{
		WorkspaceId: d.workspaceID, InstanceId: instanceID, Os: runtime.GOOS, Arch: runtime.GOARCH,
		MinProtocolVersion: uint32(protocolVersion), ProtocolVersion: protocolVersion, Capabilities: d.capabilities(),
		ClientRelease: clientversion.Number(),
		Interpreters:  proc.DiscoverInterpreterNames(),
	}}}); err != nil && !errors.Is(err, io.EOF) {
		return nil, closeError(err)
	}
	msg, err := stream.Receive()
	if err != nil {
		return nil, closeError(err)
	}
	if reason := closeReason(msg); reason != nil {
		return nil, reason
	}
	if msg.GetUpgradeRequired() != nil {
		return nil, fmt.Errorf("%w: invalid upgrade requirement instead of Welcome", upstream.ErrIncompatible)
	}
	welcome := msg.GetWelcome()
	startSequence := welcome.GetStartSequence()
	if startSequence == 0 || startSequence > math.MaxInt64 {
		return nil, errors.New("upstream connect: expected a Welcome with a start sequence")
	}
	if welcome.GetEpoch() == 0 {
		return nil, fmt.Errorf("%w: missing connection epoch", upstream.ErrIncompatible)
	}
	selection, err := d.checkSelection(welcome.GetProtocolVersion(), welcome.GetCapabilities(), welcome.GetIdentity())
	if err != nil {
		return nil, err
	}
	if verified := d.verified.Load(); verified != nil && *verified != selection {
		return nil, fmt.Errorf("%w: Welcome changed the verified identity or version", upstream.ErrIncompatible)
	}
	return &Conn{
		stream: stream, startSeq: int64(startSequence), identity: selection.identity, capabilities: welcome.GetCapabilities(),
		epoch:             welcome.GetEpoch(),
		heartbeatInterval: d.heartbeatInterval, silenceLimit: d.silenceLimit,
		commands:   make(chan upstream.Command, 16),
		replyKinds: make(map[string]upstream.CommandKind),
	}, nil
}

// Context implements upstream.Conn.
func (c *Conn) Context() context.Context { return c.ctx }

// StartSeq implements upstream.Conn.
func (c *Conn) StartSeq() int64 { return c.startSeq }

// Identity implements upstream.Conn.
func (c *Conn) Identity() upstream.Identity { return c.identity }

// SetLiveSource implements upstream.Conn.
func (c *Conn) SetLiveSource(fn func() []string) {
	if fn == nil {
		c.liveSource.Store(nil)
		return
	}
	c.liveSource.Store(&fn)
}

// SendHello implements upstream.Conn.
func (c *Conn) SendHello(_ context.Context, hello upstream.Hello) error {
	seq := hello.StartSeq
	if seq <= 0 || seq != c.startSeq {
		return errors.New("upstream connect: Hello does not match the assigned start sequence")
	}
	if len(hello.Live) > upstream.MaxLiveExecutions {
		return fmt.Errorf("upstream connect: %d live executions exceeds limit %d", len(hello.Live), upstream.MaxLiveExecutions)
	}
	msg := &linkv1.Hello{StartSequence: uint64(seq), LiveExecutionIds: slices.Clone(hello.Live)}
	if err := c.send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: msg}}); err != nil {
		return err
	}
	if c.onReady != nil {
		c.awaitingReady.Store(true)
		if err := c.heartbeat(msg.GetLiveExecutionIds()); err != nil {
			return err
		}
	}
	go c.sendHeartbeats()
	return nil
}

// Recv implements upstream.Conn.
func (c *Conn) Recv(ctx context.Context) (upstream.Command, error) {
	var command upstream.Command
	select {
	case <-ctx.Done():
	case <-c.ctx.Done():
	case command = <-c.commands:
	}
	if err := c.closeCause(); err != nil {
		return upstream.Command{}, err
	}
	if err := ctx.Err(); err != nil {
		return upstream.Command{}, err
	}
	if command.File == nil {
		c.pendingMu.Lock()
		defer c.pendingMu.Unlock()
		if _, exists := c.replyKinds[command.ID]; exists {
			return upstream.Command{}, errors.New("upstream connect: duplicate pending command ID")
		}
		c.replyKinds[command.ID] = command.Kind
	}
	return command, nil
}

// Reply implements upstream.Conn.
func (c *Conn) Reply(_ context.Context, reply upstream.Reply) error {
	if reply.File != nil {
		if reply.Status != 0 || reply.OutputRange != nil {
			return errors.New("upstream connect: mixed command and file reply")
		}
		return c.send(fileReply(reply))
	}
	if reply.ACPAck != nil {
		return c.send(&linkv1.ConnectRequest{
			Body: &linkv1.ConnectRequest_AcpEvent{
				AcpEvent: &linkv1.AcpEvent{
					RequestId: reply.CommandID,
					BridgeId:  reply.ACPAck.BridgeID,
					Body: &linkv1.AcpEvent_Ack{
						Ack: &linkv1.AcpAck{
							Ok:    reply.ACPAck.OK,
							Error: plainText(reply.ACPAck.Error),
						},
					},
				},
			},
		})
	}
	c.pendingMu.Lock()
	kind, pending := c.replyKinds[reply.CommandID]
	delete(c.replyKinds, reply.CommandID)
	c.pendingMu.Unlock()
	msg := commandReply(kind, reply)
	if !pending || msg == nil {
		return errors.New("upstream connect: reply does not match a pending command")
	}
	return c.send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Reply{Reply: msg}})
}

// SendEvent implements upstream.Conn.
func (c *Conn) SendEvent(_ context.Context, event upstream.Event) error {
	if c.ctx.Err() != nil {
		return upstream.ErrClosed
	}
	kind := resultKind(event.Result.Kind)
	if event.ID == "" || event.ExecutionID == "" || kind == linkv1.ResultKind_RESULT_KIND_UNSPECIFIED {
		return errors.New("upstream connect: invalid final event")
	}
	msg := &linkv1.FinalEvent{
		EventId:     event.ID,
		ExecutionId: event.ExecutionID,
		Result:      kind,
		Signal:      event.Result.Signal,
	}
	if event.Result.Kind == upstream.ResultExit {
		exit := event.Result.ExitCode
		if exit < math.MinInt32 || exit > math.MaxInt32 {
			return errors.New("upstream connect: exit code out of range")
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
		stdout := event.Result.Output.Stdout
		msg.StdoutOffset = &stdout
		msg.OutputMayBeIncomplete = event.Result.Output.Incomplete
	}
	return c.send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Event{Event: msg}})
}

// Close implements upstream.Conn.
func (c *Conn) Close() error {
	c.cancel()
	return c.stream.Close()
}

func (c *Conn) cancel() { c.cancelCause(upstream.ErrClosed) }

func (c *Conn) closeCause() error { return context.Cause(c.ctx) }

func (c *Conn) send(msg *linkv1.ConnectRequest) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	return c.stream.Send(msg)
}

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
	if connectErr.Code() == connectrpc.CodeUnimplemented {
		return fmt.Errorf("%w: %w", upstream.ErrIncompatible, err)
	}
	if connectErr.Code() == connectrpc.CodeUnauthenticated {
		return fmt.Errorf("%w: %w", upstream.ErrUnauthorized, err)
	}
	return err
}

func closeReason(msg *linkv1.ConnectResponse) error {
	if upgrade := msg.GetUpgradeRequired(); upgrade != nil && knownMessage(msg) && knownMessage(upgrade) {
		if minimum := upgrade.GetMinimumRelease(); minimum > clientversion.Number() {
			return &clientversion.RequiredError{Minimum: minimum}
		}
	}
	switch msg.GetClose().GetReason() {
	case linkv1.CloseReason_CLOSE_REASON_REVOKED:
		return upstream.ErrRevoked
	case linkv1.CloseReason_CLOSE_REASON_SUPERSEDED:
		return upstream.ErrSuperseded
	default:
		return nil
	}
}

func (c *Conn) heartbeat(live []string) error {
	hb := &linkv1.Heartbeat{ClientRelease: clientversion.Number(), LiveExecutionIds: live}
	return c.send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: hb}})
}

func (c *Conn) sendHeartbeats() {
	ticker := time.NewTicker(c.heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
		}
		var live []string
		if src := c.liveSource.Load(); src != nil && *src != nil {
			live = (*src)()
			if len(live) > upstream.MaxLiveExecutions {
				// Never truncate live_execution_ids; dropping one would let
				// the server expire a running terminal.
				c.cancel()
				return
			}
		}
		if err := c.heartbeat(live); err != nil {
			return
		}
	}
}

func (c *Conn) receiveLoop() {
	closeErr := upstream.ErrClosed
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
			break
		}
		if msg.GetUpgradeRequired() != nil {
			continue
		}
		if !c.dispatch(msg) {
			break
		}
	}
	c.cancelCause(closeErr)
}

func (c *Conn) dispatch(msg *linkv1.ConnectResponse) bool {
	switch body := msg.GetBody().(type) {
	case *linkv1.ConnectResponse_FileRequest:
		if body == nil || !slices.Contains(c.capabilities, capabilityFiles) {
			return false
		}
		return c.enqueue(fileCommand(body.FileRequest))
	case *linkv1.ConnectResponse_AcpRequest:
		if body == nil || body.AcpRequest == nil || !slices.Contains(c.capabilities, capabilityACP) {
			return false
		}
		return c.enqueue(c.acpCommandFromProto(body.AcpRequest))
	case *linkv1.ConnectResponse_Command:
		return body != nil && c.enqueue(c.commandFromProto(body.Command))
	case *linkv1.ConnectResponse_Heartbeat:
		return body != nil && c.acceptHeartbeat(body.Heartbeat)
	case *linkv1.ConnectResponse_ProbeExecutors:
		return c.dispatchProbeExecutors(body)
	default:
		return false
	}
}

func (c *Conn) acceptHeartbeat(hb *linkv1.Heartbeat) bool {
	if hb == nil {
		return false
	}
	if c.awaitingReady.CompareAndSwap(true, false) && c.ctx.Err() == nil {
		c.onReady()
	}
	return true
}

func (c *Conn) dispatchProbeExecutors(body *linkv1.ConnectResponse_ProbeExecutors) bool {
	if body == nil || body.ProbeExecutors == nil || body.ProbeExecutors.GetRequestId() == "" {
		return false
	}
	go c.replyProbeExecutors(body.ProbeExecutors.GetRequestId())
	return true
}

func (c *Conn) replyProbeExecutors(requestID string) {
	names := proc.RefreshInterpreterNames()
	_ = c.send(&linkv1.ConnectRequest{
		Body: &linkv1.ConnectRequest_ProbeExecutorsReply{
			ProbeExecutorsReply: &linkv1.ProbeExecutorsReply{
				RequestId:    requestID,
				Interpreters: names,
			},
		},
	})
}

func (c *Conn) enqueue(cmd upstream.Command) bool {
	if cmd.ID == "" {
		return false
	}
	select {
	case c.commands <- cmd:
		return true
	case <-c.ctx.Done():
		return false
	}
}

func plainText(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "\uFFFD")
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

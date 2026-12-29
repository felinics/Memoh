package link

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	acpControlTimeout = 30 * time.Second
	acpLineBufferSize = 256
)

// ACPTarget describes the live connected daemon metadata used to bind an ACP subprocess.
type ACPTarget struct {
	CredentialID    domain.CredentialID
	BootSequence    uint64
	ConnectionEpoch uint64
	SupportsCLI     bool
}

// ACPToolOptions carries optional managed CLI credential material for one ACP subprocess.
type ACPToolOptions struct {
	Access         shared.ForwardAccess
	ExecutionID    string
	ToolCredential []byte
	OnClose        func()
}

type acpStreamBridge struct {
	access  shared.ForwardAccess
	conn    *serverConn
	id      string
	lines   chan string
	closed  chan struct{}
	once    sync.Once
	onClose func()
	errMu   sync.Mutex
	exitErr error
}

// SendLine forwards one JSON-RPC line to the daemon's ACP subprocess stdin.
func (b *acpStreamBridge) SendLine(ctx context.Context, line string) error {
	select {
	case <-b.closed:
		return b.err()
	default:
	}
	return b.conn.sendACPRequest(ctx, &linkv1.AcpRequest{
		BridgeId: b.id,
		Action:   &linkv1.AcpRequest_Send{Send: &linkv1.AcpSend{Line: line}},
	})
}

// RecvLine reads the next JSON-RPC line emitted by the ACP subprocess stdout.
func (b *acpStreamBridge) RecvLine(ctx context.Context) (string, error) {
	line, err := b.receive(ctx)
	if check := b.conn.checkACPAccess(ctx, b.access); check != nil {
		return "", check
	}
	return line, err
}

// Close requests daemon termination of the ACP subprocess and releases local state.
func (b *acpStreamBridge) Close(ctx context.Context) error {
	b.conn.removeACPBridge(b.id)
	b.fail(io.EOF)
	closeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return b.conn.sendACPRequest(closeCtx, &linkv1.AcpRequest{
		BridgeId: b.id,
		Action:   &linkv1.AcpRequest_Close{Close: &linkv1.AcpClose{}},
	})
}

func (b *acpStreamBridge) receive(ctx context.Context) (string, error) {
	select {
	case line := <-b.lines:
		return line, nil
	default:
	}
	select {
	case line := <-b.lines:
		return line, nil
	case <-b.closed:
		select {
		case line := <-b.lines:
			return line, nil
		default:
			return "", b.err()
		}
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (b *acpStreamBridge) fail(err error) {
	b.errMu.Lock()
	if b.exitErr == nil {
		b.exitErr = err
	}
	b.errMu.Unlock()
	b.once.Do(func() {
		close(b.closed)
		if b.onClose != nil {
			b.onClose()
		}
	})
}

func (b *acpStreamBridge) err() error {
	b.errMu.Lock()
	defer b.errMu.Unlock()
	if b.exitErr != nil {
		return b.exitErr
	}
	return io.EOF
}

// ActiveACPTarget inspects the currently connected daemon for wsID and returns its boot metadata
// and negotiated CLI capability when ACP is supported.
func (s *Service) ActiveACPTarget(tenantID uuid.UUID, wsID public.WorkspaceID) (ACPTarget, error) {
	if s == nil || s.registry == nil {
		return ACPTarget{}, public.ErrWorkspaceOffline
	}
	entry, ok := s.registry.Current(wsID)
	if !ok || entry == nil || entry.TenantID != tenantID || entry.Peer == nil || entry.Peer.Closed() {
		return ACPTarget{}, public.ErrWorkspaceOffline
	}
	sc, ok := entry.Peer.(*serverConn)
	if !ok || !sc.caps.SupportsACP {
		return ACPTarget{}, public.ErrUnsupported
	}
	return ACPTarget{
		CredentialID:    entry.CredentialID,
		BootSequence:    entry.Assignment.StartSequence,
		ConnectionEpoch: entry.Assignment.Epoch,
		SupportsCLI:     sc.caps.SupportsCLI,
	}, nil
}

// OpenACPWithTool opens an ACP stdio bridge with optional managed memoh CLI credentials.
func (s *Service) OpenACPWithTool(ctx context.Context, req sessionpub.ACPOpenRequest, tool ACPToolOptions) (sessionpub.ACPSession, error) {
	defer clear(tool.ToolCredential)
	if s == nil || s.registry == nil {
		if tool.OnClose != nil {
			tool.OnClose()
		}
		return nil, public.ErrWorkspaceOffline
	}
	entry, ok := s.registry.Current(req.WorkspaceID)
	if !ok || entry == nil || entry.TenantID != req.TenantID || entry.Peer == nil || entry.Peer.Closed() {
		if tool.OnClose != nil {
			tool.OnClose()
		}
		return nil, public.ErrWorkspaceOffline
	}
	sc, ok := entry.Peer.(*serverConn)
	if !ok {
		if tool.OnClose != nil {
			tool.OnClose()
		}
		return nil, public.ErrUnsupported
	}
	if !sc.caps.SupportsACP {
		if tool.OnClose != nil {
			tool.OnClose()
		}
		return nil, public.ErrUnsupported
	}
	return sc.openACP(ctx, req, tool)
}

func (c *serverConn) openACP(ctx context.Context, req sessionpub.ACPOpenRequest, tool ACPToolOptions) (sessionpub.ACPSession, error) {
	bridgeID := "acp_" + uuid.NewV7().String()
	bridge := &acpStreamBridge{
		conn: c, access: tool.Access,
		id:      bridgeID,
		lines:   make(chan string, acpLineBufferSize),
		closed:  make(chan struct{}),
		onClose: tool.OnClose,
	}
	c.acpMu.Lock()
	if c.Closed() {
		c.acpMu.Unlock()
		if tool.OnClose != nil {
			tool.OnClose()
		}
		return nil, public.ErrWorkspaceOffline
	}
	if c.acpBridges == nil {
		c.acpBridges = make(map[string]*acpStreamBridge)
	}
	c.acpBridges[bridgeID] = bridge
	c.acpMu.Unlock()

	openSpec := &linkv1.AcpOpen{
		Command: req.Command,
		Args:    slices.Clone(req.Args),
		Dir:     req.Directory,
		Env:     slices.Clone(req.Env),
	}
	if c.caps.SupportsCLI && len(tool.ToolCredential) > 0 && tool.ExecutionID != "" {
		cred := slices.Clone(tool.ToolCredential)
		defer clear(cred)
		openSpec.ToolCredential = cred
		openSpec.ExecutionId = tool.ExecutionID
	}
	openErr := c.sendACPRequest(ctx, &linkv1.AcpRequest{
		BridgeId: bridgeID,
		Action:   &linkv1.AcpRequest_Open{Open: openSpec},
	})
	if openErr != nil {
		c.removeACPBridge(bridgeID)
		bridge.fail(openErr)
		return nil, openErr
	}
	return bridge, nil
}

func (c *serverConn) sendACPRequest(ctx context.Context, req *linkv1.AcpRequest) error {
	if c.Closed() {
		return public.ErrWorkspaceOffline
	}
	reqID := uuid.NewV7().String()
	req.RequestId = reqID
	ackCh := make(chan *linkv1.AcpAck, 1)
	c.acpMu.Lock()
	if c.acpPending == nil {
		c.acpPending = make(map[string]chan *linkv1.AcpAck)
	}
	c.acpPending[reqID] = ackCh
	c.acpMu.Unlock()
	defer func() {
		c.acpMu.Lock()
		delete(c.acpPending, reqID)
		c.acpMu.Unlock()
	}()

	msg := &linkv1.ConnectResponse{
		Body: &linkv1.ConnectResponse_AcpRequest{
			AcpRequest: req,
		},
	}
	if err := c.sendACPFrame(ctx, msg, req); err != nil {
		return err
	}

	callCtx := ctx
	var cancel context.CancelFunc
	if _, has := ctx.Deadline(); !has {
		callCtx, cancel = context.WithTimeout(ctx, acpControlTimeout)
		defer cancel()
	}
	select {
	case ack := <-ackCh:
		if ack == nil {
			return public.ErrWorkspaceOffline
		}
		if !ack.GetOk() {
			msgText := ack.GetError()
			if msgText == "" {
				msgText = "acp request rejected by daemon"
			}
			return errors.New(msgText)
		}
		return nil
	case <-c.done:
		return public.ErrWorkspaceOffline
	case <-callCtx.Done():
		return callCtx.Err()
	}
}

func (c *serverConn) checkACPAccess(ctx context.Context, access shared.ForwardAccess) error {
	if c.entry == nil {
		return public.ErrWorkspaceOffline
	}
	_, err := c.checkTarget(ctx, access, shared.OperationTarget{Route: c.entry.Route()})
	return err
}

// Opening a process and writing stdin require the same live access under
// the send lock. Cleanup must still work when the member loses access.
func (c *serverConn) sendACPFrame(ctx context.Context, msg *linkv1.ConnectResponse, req *linkv1.AcpRequest) error {
	if req.GetClose() != nil {
		return c.send(ctx, msg)
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	c.acpMu.Lock()
	bridge := c.acpBridges[req.GetBridgeId()]
	c.acpMu.Unlock()
	if bridge == nil {
		return public.ErrWorkspaceOffline
	}
	if err := c.checkACPAccess(ctx, bridge.access); err != nil {
		return err
	}
	return c.stream.Send(msg)
}

func (c *serverConn) handleACPEvent(ev *linkv1.AcpEvent) {
	if ev == nil {
		return
	}
	switch body := ev.GetBody().(type) {
	case *linkv1.AcpEvent_Ack:
		c.handleACPAck(ev.GetRequestId(), body)
	case *linkv1.AcpEvent_Line:
		c.handleACPLine(ev.GetBridgeId(), body)
	case *linkv1.AcpEvent_Exited:
		c.handleACPExited(ev.GetBridgeId(), body)
	}
}

func (c *serverConn) handleACPAck(reqID string, body *linkv1.AcpEvent_Ack) {
	if body == nil || body.Ack == nil || reqID == "" {
		return
	}
	c.acpMu.Lock()
	ch := c.acpPending[reqID]
	delete(c.acpPending, reqID)
	c.acpMu.Unlock()
	if ch != nil {
		ch <- body.Ack
	}
}

func (c *serverConn) handleACPLine(bridgeID string, body *linkv1.AcpEvent_Line) {
	if body == nil || body.Line == nil {
		return
	}
	c.acpMu.Lock()
	bridge := c.acpBridges[bridgeID]
	c.acpMu.Unlock()
	if bridge == nil {
		return
	}
	select {
	case bridge.lines <- body.Line.GetLine():
	case <-bridge.closed:
	}
}

func (c *serverConn) handleACPExited(bridgeID string, body *linkv1.AcpEvent_Exited) {
	c.acpMu.Lock()
	bridge := c.acpBridges[bridgeID]
	delete(c.acpBridges, bridgeID)
	c.acpMu.Unlock()
	if bridge == nil {
		return
	}
	exitErr := io.EOF
	if body != nil && body.Exited != nil {
		if msg := body.Exited.GetMessage(); msg != "" {
			exitErr = fmt.Errorf("acp subprocess exited: %s", msg)
		} else if code := body.Exited.GetExitCode(); code != 0 {
			exitErr = fmt.Errorf("acp subprocess exited with code %d", code)
		}
	}
	bridge.fail(exitErr)
}

func (c *serverConn) removeACPBridge(bridgeID string) {
	c.acpMu.Lock()
	delete(c.acpBridges, bridgeID)
	c.acpMu.Unlock()
}

func (c *serverConn) closeAllACPBridges() {
	c.acpMu.Lock()
	bridges := make([]*acpStreamBridge, 0, len(c.acpBridges))
	for id, b := range c.acpBridges {
		bridges = append(bridges, b)
		delete(c.acpBridges, id)
	}
	pending := make([]chan *linkv1.AcpAck, 0, len(c.acpPending))
	for id, ch := range c.acpPending {
		pending = append(pending, ch)
		delete(c.acpPending, id)
	}
	c.acpMu.Unlock()
	for _, b := range bridges {
		b.fail(public.ErrWorkspaceOffline)
	}
	for _, ch := range pending {
		close(ch)
	}
}

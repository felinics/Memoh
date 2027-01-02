package link

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"connectrpc.com/connect/v2/connecthttp"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

const (
	closeTimeout           = 2 * time.Second
	defaultSilenceLimit    = 30 * time.Second
	credentialCheckTimeout = 3 * time.Second
	maxLiveExecutions      = 512

	protocolVersion = linkv1.ProtocolVersion_PROTOCOL_VERSION_TERMINAL
	capabilityPTY   = "pty"
	capabilityFiles = "files_v3"
	capabilityCLI   = "cli_v3"
	capabilityACP   = "acp_v1"
	capabilityExec  = "exec_v1"
)

var (
	errNotConfigured = errors.New("workspace link: service is not configured")

	_ linkv1connect.LinkServiceHandler = (*Service)(nil)
	_ connections.Peer                 = (*serverConn)(nil)
)

// Service accepts daemon links over ConnectRPC/WebSocket (Link v8).
type Service struct {
	// Revocations optionally watches for revocations committed on other holders.
	Revocations RevocationSource
	// RevokeRoute repairs a missing route fence after database confirmation.
	RevokeRoute func(context.Context, uuid.UUID, public.WorkspaceID, domain.CredentialID) error
	// Routes and Holder optionally publish this listener's accepted connections.
	Routes               RouteTable
	Holder               uuid.UUID
	TerminalsEnabled     bool
	connections          *connection.Service
	executions           ResultStore
	clientChecks         atomic.Pointer[ClientChecks]
	minimumClientRelease atomic.Uint64
	registry             *connections.Registry
	timing               Timing
}

// ResultStore checks outbound requests, renews live leases, and records single-shot final events.
type ResultStore interface {
	CheckLinkTarget(context.Context, shared.ForwardAccess, shared.OperationTarget) (domain.Execution, error)
	RecordExit(context.Context, process.RecordExitInput) (domain.Execution, error)
	RenewExecutions(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, cred domain.CredentialID, boot, epoch uint64, liveIDs []domain.ExecutionID) error
}

// Timing holds the limits of daemon connections. Zero fields take their defaults.
type Timing struct {
	SilenceLimit       time.Duration
	RevocationInterval time.Duration
}

type serverConn struct {
	stream        linkv1connect.LinkServiceConnectServerStream
	service       *Service
	entry         *connections.Entry
	capsMu        sync.RWMutex
	caps          connections.Capabilities
	clientRelease uint64

	silence    *time.Timer
	lastLogged time.Time
	unlogged   int

	calling   chan struct{}
	sendMu    sync.Mutex
	authorize func(context.Context, *operation, bool) error
	finished  atomic.Bool
	done      chan struct{}
	once      sync.Once

	upgradeMinimum uint64
	checkOnClose   bool
	reason         atomic.Int32

	fileSlots      chan struct{}
	forwarded      callWindow
	filePending    map[string]chan *linkv1.FileSystemReply
	pendingMu      sync.Mutex
	pending        map[string]chan *linkv1.CommandReply
	probeMu        sync.Mutex
	probePending   map[string]chan []string
	acpMu          sync.Mutex
	acpPending     map[string]chan *linkv1.AcpAck
	acpBridges     map[string]*acpStreamBridge
	acpAccessCheck func(context.Context, shared.ForwardAccess) error
}

// NewService returns a daemon link transport service backed by registry.
func NewService(connService *connection.Service, executions ResultStore, registry *connections.Registry, timing Timing) *Service {
	if registry == nil {
		registry = connections.NewRegistry()
	}
	return &Service{
		connections: connService,
		executions:  executions,
		registry:    registry,
		timing:      timing.withDefaults(),
	}
}

func (t Timing) withDefaults() Timing {
	return Timing{
		SilenceLimit:       cmp.Or(t.SilenceLimit, defaultSilenceLimit),
		RevocationInterval: cmp.Or(t.RevocationInterval, 30*time.Second),
	}
}

// Connect implements the daemon bidirectional Link v8 stream.
func (s *Service) Connect(ctx context.Context, stream linkv1connect.LinkServiceConnectServerStream) error {
	ac, err := requireWorkspaceCredential(ctx)
	if err != nil {
		return err
	}
	if info, ok := connecthttp.ServerInfoForContext(ctx); ok && !strings.HasPrefix(info.RequestProto(), "HTTP/1.") {
		return apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "the daemon link requires a WebSocket")
	}
	if s.connections == nil || s.executions == nil {
		return errNotConfigured
	}
	c := newServerConn(stream, s, ac.TenantID, domain.CredentialIDFromUUID(ac.ActorID))
	s.registry.Track(c.entry)
	return s.serveLink(ctx, c)
}

// GetIdentity implements the identity check a daemon makes before touching its state directory.
func (s *Service) GetIdentity(ctx context.Context, req *linkv1.GetIdentityRequest) (*linkv1.GetIdentityResponse, error) {
	ac, err := requireWorkspaceCredential(ctx)
	if err != nil {
		return nil, err
	}
	return s.identify(ctx, req, ac.TenantID, domain.CredentialIDFromUUID(ac.ActorID))
}

func (s *Service) serveLink(ctx context.Context, c *serverConn) error {
	defer s.registry.Remove(c.entry)
	defer c.silence.Stop()
	defer c.Close(connections.CloseUnspecified)

	ended := make(chan error, 1)
	linkCtx, stop := context.WithCancel(ctx)
	go func() { ended <- c.run(linkCtx) }()
	var err error
	select {
	case err = <-ended:
	case <-c.done:
	case <-ctx.Done():
		err = ctx.Err()
	}
	stop()
	closed := c.Closed()
	reason := c.finish(ctx, closed)
	if !closed {
		return err
	}
	if reason == linkv1.CloseReason_CLOSE_REASON_REVOKED {
		return public.ErrCredentialRevoked()
	}
	return nil
}

func (s *Service) identify(ctx context.Context, req *linkv1.GetIdentityRequest, tenant uuid.UUID, credential domain.CredentialID) (*linkv1.GetIdentityResponse, error) {
	version, capabilities, err := s.negotiateProtocol(req.GetMinProtocolVersion(), req.GetProtocolVersion(), req.GetCapabilities())
	if err != nil {
		return nil, err
	}
	if s.connections == nil {
		return nil, errNotConfigured
	}
	identity, err := s.connections.Identify(ctx, tenant, credential)
	if err != nil {
		return nil, err
	}
	return &linkv1.GetIdentityResponse{
		ProtocolVersion: version, Capabilities: capabilities, Identity: identityToProto(identity),
		MinimumRelease: s.requiredRelease(credential, req.GetClientRelease()),
	}, nil
}

func requireWorkspaceCredential(ctx context.Context) (authctx.AuthContext, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return authctx.AuthContext{}, err
	}
	if ac.Plane != authctx.PlaneMachine || ac.CredentialKind != authctx.CredentialMachine || ac.ActorID == uuid.Nil() {
		return authctx.AuthContext{}, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "a workspace machine credential is required")
	}
	return ac, nil
}

func (s *Service) negotiateProtocol(low uint32, high linkv1.ProtocolVersion, offered []string) (linkv1.ProtocolVersion, []string, error) {
	if low == 0 || low > uint32(protocolVersion) || high < protocolVersion {
		return 0, nil, apperr.New(apperr.KindPrecondition, public.CodeProtocolUnsupported, "the daemon's link protocol range is invalid or unsupported")
	}
	var allowed []string
	if s.TerminalsEnabled {
		allowed = []string{capabilityPTY, capabilityExec, capabilityFiles, capabilityCLI, capabilityACP}
	} else {
		allowed = []string{capabilityFiles, capabilityACP}
	}
	var selected []string
	for _, capability := range allowed {
		if slices.Contains(offered, capability) {
			selected = append(selected, capability)
		}
	}
	return protocolVersion, selected, nil
}

func identityToProto(identity connection.Identity) *linkv1.Identity {
	return &linkv1.Identity{
		InstallationId: identity.InstallationID.String(),
		TenantId:       iampub.FormatTenantID(identity.TenantID),
		WorkspaceId:    identity.WorkspaceID.String(),
	}
}

func closeReasonToProto(reason connections.CloseReason) linkv1.CloseReason {
	switch reason {
	case connections.CloseSuperseded:
		return linkv1.CloseReason_CLOSE_REASON_SUPERSEDED
	case connections.CloseRevoked:
		return linkv1.CloseReason_CLOSE_REASON_REVOKED
	default:
		return linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED
	}
}

func newServerConn(stream linkv1connect.LinkServiceConnectServerStream, service *Service, tenantID uuid.UUID, credentialID domain.CredentialID) *serverConn {
	c := &serverConn{
		stream:       stream,
		service:      service,
		done:         make(chan struct{}),
		pending:      make(map[string]chan *linkv1.CommandReply),
		filePending:  make(map[string]chan *linkv1.FileSystemReply),
		probePending: make(map[string]chan []string),
		fileSlots:    make(chan struct{}, 8),
		calling:      make(chan struct{}, 1),
	}
	c.authorize = c.checkOperation
	c.entry = &connections.Entry{Peer: c, TenantID: tenantID, CredentialID: credentialID}
	c.silence = time.AfterFunc(service.timing.SilenceLimit, c.closeAndCheckRevocation)
	return c
}

func (c *serverConn) Capabilities() connections.Capabilities {
	c.capsMu.RLock()
	caps := c.caps
	caps.Interpreters = slices.Clone(c.caps.Interpreters)
	c.capsMu.RUnlock()
	return caps
}

// ProbeExecutors asks the connected daemon to re-probe its builtin script executors
// and updates the connection's advertised interpreter catalog.
func (c *serverConn) ProbeExecutors(ctx context.Context) ([]string, error) {
	if c.Closed() {
		return nil, public.ErrWorkspaceOffline
	}
	reqID := uuid.NewV7().String()
	replyCh := make(chan []string, 1)
	c.probeMu.Lock()
	if c.probePending == nil {
		c.probePending = make(map[string]chan []string)
	}
	c.probePending[reqID] = replyCh
	c.probeMu.Unlock()
	defer func() {
		c.probeMu.Lock()
		delete(c.probePending, reqID)
		c.probeMu.Unlock()
	}()
	msg := &linkv1.ConnectResponse{
		Body: &linkv1.ConnectResponse_ProbeExecutors{
			ProbeExecutors: &linkv1.ProbeExecutorsRequest{RequestId: reqID},
		},
	}
	if err := c.send(ctx, msg); err != nil {
		return nil, err
	}
	callCtx := ctx
	var cancel context.CancelFunc
	if _, has := ctx.Deadline(); !has {
		callCtx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}
	select {
	case names, ok := <-replyCh:
		if !ok {
			return nil, public.ErrWorkspaceOffline
		}
		clean := sanitizeInterpreters(names)
		c.capsMu.Lock()
		c.caps.Interpreters = clean
		c.capsMu.Unlock()
		if c.service != nil && c.service.Routes != nil && c.entry != nil {
			caps := c.Capabilities()
			m := c.forwardRoute(c.service.Holder).Snapshot(c.entry.TenantID, c.entry.WorkspaceID, caps.Environment())
			m.CLI = caps.SupportsCLI
			m.ACP = caps.SupportsACP
			_ = c.service.Routes.Advertise(callCtx, m)
		}
		return slices.Clone(clean), nil
	case <-c.done:
		return nil, public.ErrWorkspaceOffline
	case <-callCtx.Done():
		return nil, callCtx.Err()
	}
}

func (c *serverConn) Close(reason connections.CloseReason) {
	if reason != connections.CloseUnspecified {
		c.reason.CompareAndSwap(0, int32(closeReasonToProto(reason)))
	}
	c.once.Do(func() {
		close(c.done)
		c.closeProbePending()
		c.closeAllACPBridges()
	})
}

func (c *serverConn) Closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return c.finished.Load()
	}
}

func (c *serverConn) handleProbeExecutorsReply(reply *linkv1.ProbeExecutorsReply) {
	if reply == nil || reply.GetRequestId() == "" {
		return
	}
	c.probeMu.Lock()
	ch := c.probePending[reply.GetRequestId()]
	delete(c.probePending, reply.GetRequestId())
	c.probeMu.Unlock()
	if ch != nil {
		ch <- slices.Clone(reply.GetInterpreters())
	}
}

func (c *serverConn) closeProbePending() {
	c.probeMu.Lock()
	pending := make([]chan []string, 0, len(c.probePending))
	for id, ch := range c.probePending {
		pending = append(pending, ch)
		delete(c.probePending, id)
	}
	c.probeMu.Unlock()
	for _, ch := range pending {
		close(ch)
	}
}

func (c *serverConn) closeReason() linkv1.CloseReason {
	return linkv1.CloseReason(c.reason.Load())
}

func (c *serverConn) setCapabilities(selected []string) {
	c.caps.SupportsExec = slices.Contains(selected, capabilityExec)
	c.caps.SupportsPTY = slices.Contains(selected, capabilityPTY)
	c.caps.SupportsFiles = slices.Contains(selected, capabilityFiles)
	c.caps.SupportsCLI = slices.Contains(selected, capabilityCLI)
	c.caps.SupportsACP = slices.Contains(selected, capabilityACP)
}

func sanitizeInterpreters(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, min(len(raw), 32))
	for _, item := range raw {
		if len(out) >= 32 {
			break
		}
		name := strings.TrimSpace(item)
		if name == "" || len(name) > 64 || strings.ContainsAny(name, ",\x00\r\n") || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

func (c *serverConn) next() (*linkv1.ConnectRequest, error) {
	c.silence.Reset(c.service.timing.SilenceLimit)
	defer c.silence.Stop()
	msg, err := c.stream.Receive()
	if c.Closed() {
		return nil, connections.ErrConnectionClosed
	}
	return msg, err
}

func (c *serverConn) run(ctx context.Context) error {
	if err := c.handshake(ctx); err != nil {
		return err
	}
	for !c.Closed() {
		msg, err := c.next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if c.Closed() {
			return nil
		}
		if err := c.receive(ctx, msg); err != nil {
			return err
		}
	}
	return nil
}

func (c *serverConn) handshake(ctx context.Context) error {
	first, err := c.next()
	if err != nil {
		return err
	}
	handshake := first.GetHandshake()
	if handshake == nil {
		return errors.New("workspace link: first message must be an instance handshake")
	}
	version, capabilities, err := c.service.negotiateProtocol(handshake.GetMinProtocolVersion(), handshake.GetProtocolVersion(), handshake.GetCapabilities())
	if err != nil {
		return err
	}
	workspaceID, err := public.ParseWorkspaceID(handshake.GetWorkspaceId())
	if err != nil {
		return fmt.Errorf("workspace link: invalid Workspace ID: %w", err)
	}
	if len(handshake.GetOs()) > 32 || len(handshake.GetArch()) > 32 {
		return errors.New("workspace link: invalid platform")
	}
	c.clientRelease = handshake.GetClientRelease()
	if minimum := c.service.requiredRelease(c.entry.CredentialID, c.clientRelease); minimum != 0 {
		return c.rejectOutdated(ctx, workspaceID, handshake.GetInstanceId(), minimum)
	}
	assignment, err := c.service.connections.Allocate(ctx, connection.AllocateInput{
		TenantID: c.entry.TenantID, CredentialID: c.entry.CredentialID, WorkspaceID: workspaceID, InstanceID: handshake.GetInstanceId(),
	})
	if err != nil {
		return fmt.Errorf("workspace link: allocate daemon boot: %w", err)
	}
	c.caps.OS, c.caps.Arch = handshake.GetOs(), handshake.GetArch()
	c.caps.Interpreters = sanitizeInterpreters(handshake.GetInterpreters())
	c.setCapabilities(capabilities)
	c.service.registry.Assign(c.entry, workspaceID, assignment)
	if !c.entry.CredentialID.IsZero() && c.service.Revocations != nil {
		go c.watchRevocation(ctx)
	}
	if err = c.send(ctx, &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Welcome{Welcome: &linkv1.Welcome{
		StartSequence: assignment.StartSequence, Epoch: assignment.Epoch,
		ProtocolVersion: version, Capabilities: capabilities, Identity: identityToProto(assignment.Identity),
	}}}); err != nil {
		return err
	}
	return c.acceptHello(ctx)
}

func (c *serverConn) acceptHello(ctx context.Context) error {
	second, err := c.next()
	if err != nil {
		return err
	}
	hello := second.GetHello()
	if hello == nil {
		return errors.New("workspace link: handshake must be followed by Hello")
	}
	if hello.GetStartSequence() != c.entry.Assignment.StartSequence {
		return errors.New("workspace link: Hello start sequence does not match the assigned boot")
	}
	liveIDs, err := parseLiveBatch(hello.GetLiveExecutionIds())
	if err != nil {
		return err
	}
	activated, err := c.service.connections.Activate(ctx, connection.ActivateInput{
		TenantID: c.entry.TenantID, CredentialID: c.entry.CredentialID, Epoch: c.entry.Assignment.Epoch,
	})
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == public.CodeCredentialRevoked && !c.entry.CredentialID.IsZero() {
			c.checkRevocation(ctx)
		}
		return fmt.Errorf("workspace link: activate connection: %w", err)
	}
	if !activated || !c.adoptRoute(ctx) {
		return errors.New("workspace link: Hello belongs to a closed connection or a superseded epoch")
	}
	c.renewLive(ctx, liveIDs)
	go c.checkMissedRevocations(ctx)
	return nil
}

func (c *serverConn) receive(ctx context.Context, msg *linkv1.ConnectRequest) error {
	if len(msg.ProtoReflect().GetUnknown()) != 0 {
		return errors.New("workspace link: unexpected fields on message")
	}
	switch body := msg.GetBody().(type) {
	case *linkv1.ConnectRequest_FileReply:
		deliver(c, c.filePending, body.FileReply.GetId(), body.FileReply)
		return nil
	case *linkv1.ConnectRequest_AcpEvent:
		c.handleACPEvent(body.AcpEvent)
		return nil
	case *linkv1.ConnectRequest_ProbeExecutorsReply:
		c.handleProbeExecutorsReply(body.ProbeExecutorsReply)
		return nil
	case *linkv1.ConnectRequest_Reply:
		if body == nil || body.Reply.GetCommandId() == "" {
			return errors.New("workspace link: command reply has no ID")
		}
		deliver(c, c.pending, body.Reply.GetCommandId(), body.Reply)
		return nil
	case *linkv1.ConnectRequest_Event:
		return c.handleEvent(ctx, body.Event)
	case *linkv1.ConnectRequest_Heartbeat:
		return c.heartbeat(ctx, body.Heartbeat)
	default:
		return errors.New("workspace link: unexpected message after Hello")
	}
}

func (c *serverConn) finish(ctx context.Context, closed bool) linkv1.CloseReason {
	stopped := make(chan linkv1.CloseReason, 1)
	go func() {
		var reason linkv1.CloseReason
		if closed {
			reason = c.finalReason(ctx)
		}
		c.sendMu.Lock()
		if closed && !c.finished.Load() {
			if reason == linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED {
				reason = c.closeReason()
			}
			_ = c.stream.Send(c.terminalResponse(reason))
		}
		c.finished.Store(true)
		c.sendMu.Unlock()
		stopped <- reason
	}()
	select {
	case reason := <-stopped:
		return reason
	case <-time.After(closeTimeout):
		c.finished.Store(true)
		if closed {
			return c.closeReason()
		}
		return linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED
	}
}

func (c *serverConn) checkSendRoute(ctx context.Context) error {
	if c.entry.CredentialID.IsZero() {
		return connections.ErrConnectionClosed
	}
	if c.service.Routes == nil {
		return nil
	}
	checkCtx, cancel := context.WithTimeout(ctx, credentialCheckTimeout)
	defer cancel()
	err := c.service.connections.CheckMachineInput(checkCtx, c.entry.Assignment, c.entry.CredentialID)
	if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == public.CodeSuperseded {
		return process.ErrBootChanged
	}
	if err != nil {
		return process.ErrNotConnected
	}
	return nil
}

func (c *serverConn) send(ctx context.Context, msg *linkv1.ConnectResponse) error {
	return c.sendOperation(ctx, msg, nil)
}

func (c *serverConn) sendOperation(ctx context.Context, msg *linkv1.ConnectResponse, op *operation) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if msg.GetCommand() != nil || msg.GetFileRequest() != nil {
		if err := c.beforeSend(ctx, op); err != nil {
			return errors.Join(connections.ErrNotSent, err)
		}
	} else if c.Closed() {
		return connections.ErrConnectionClosed
	}
	return c.stream.Send(msg)
}

func (c *serverConn) beforeSend(ctx context.Context, op *operation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var err error
	if op == nil {
		err = c.checkSendRoute(ctx)
	} else {
		err = c.authorize(ctx, op, true)
	}
	if err != nil {
		return err
	}
	if current, _ := c.service.registry.Current(c.entry.WorkspaceID); current != c.entry || c.Closed() {
		return connections.ErrConnectionClosed
	}
	return ctx.Err()
}

func (c *serverConn) call(ctx context.Context, command *linkv1.Command) (*linkv1.CommandReply, error) {
	return c.callOperation(ctx, command, nil)
}

func (c *serverConn) callOperation(ctx context.Context, command *linkv1.Command, op *operation) (*linkv1.CommandReply, error) {
	if !c.validOperation(command, op) || len(command.ProtoReflect().GetUnknown()) != 0 {
		return nil, fmt.Errorf("%w: invalid or unsupported operation", connections.ErrNotSent)
	}
	if command.GetId() == "" {
		command.Id = uuid.NewV7().String()
	}
	msg := &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Command{Command: command}}
	reply, err := exchange(ctx, c, msg, command.GetId(), c.pending, op)
	if err != nil {
		return nil, err
	}
	if !matchesCommand(command, reply) {
		c.Close(connections.CloseUnspecified)
		return nil, errors.New("workspace link: invalid command reply")
	}
	return reply, nil
}

func (c *serverConn) validOperation(cmd *linkv1.Command, call *operation) bool {
	switch op := cmd.GetOperation().(type) {
	case *linkv1.Command_Spawn:
		return op != nil && c.supportsMode(op.Spawn.GetSpec().GetTty()) && call.validSpawn(cmd)
	case *linkv1.Command_Kill:
		return op != nil && op.Kill != nil
	case *linkv1.Command_ReadOutput:
		return op != nil && op.ReadOutput != nil && op.ReadOutput.GetOffset() >= 0 && op.ReadOutput.GetLimit() > 0
	case *linkv1.Command_WriteStdin:
		return op != nil && (op.WriteStdin.GetCloseStdin() || len(op.WriteStdin.GetData()) > 0)
	default:
		return false
	}
}

func matchesCommand(cmd *linkv1.Command, reply *linkv1.CommandReply) bool {
	if len(reply.ProtoReflect().GetUnknown()) != 0 {
		return false
	}
	switch result := reply.GetResult().(type) {
	case *linkv1.CommandReply_Range:
		return result != nil && result.Range != nil && cmd.GetReadOutput() != nil && result.Range.GetOffset() >= 0
	case *linkv1.CommandReply_Status:
		return result != nil && matchesStatus(cmd, result.Status)
	default:
		return false
	}
}

func matchesStatus(cmd *linkv1.Command, status linkv1.ReplyStatus) bool {
	if status == linkv1.ReplyStatus_REPLY_STATUS_ERROR {
		return true
	}
	if status == linkv1.ReplyStatus_REPLY_STATUS_OK {
		return cmd.GetReadOutput() == nil
	}
	switch cmd.GetOperation().(type) {
	case *linkv1.Command_Spawn:
		return status == linkv1.ReplyStatus_REPLY_STATUS_STALE_BOOT ||
			status == linkv1.ReplyStatus_REPLY_STATUS_START_FAILED ||
			status == linkv1.ReplyStatus_REPLY_STATUS_FINAL
	case *linkv1.Command_ReadOutput:
		return status == linkv1.ReplyStatus_REPLY_STATUS_NOT_FOUND
	case *linkv1.Command_WriteStdin:
		return slices.Contains([]linkv1.ReplyStatus{
			linkv1.ReplyStatus_REPLY_STATUS_STALE_BOOT,
			linkv1.ReplyStatus_REPLY_STATUS_NOT_FOUND,
			linkv1.ReplyStatus_REPLY_STATUS_NOT_APPLIED,
			linkv1.ReplyStatus_REPLY_STATUS_UNKNOWN_OUTCOME,
		}, status)
	default:
		return false
	}
}

func exchange[T any](ctx context.Context, c *serverConn, msg *linkv1.ConnectResponse, id string, pending map[string]chan *T, op *operation) (*T, error) {
	reply := make(chan *T, 1)
	c.pendingMu.Lock()
	pending[id] = reply
	c.pendingMu.Unlock()
	defer func() { c.pendingMu.Lock(); delete(pending, id); c.pendingMu.Unlock() }()
	if c.Closed() {
		return nil, errors.Join(connections.ErrNotSent, connections.ErrConnectionClosed)
	}
	select {
	case c.calling <- struct{}{}:
	case <-ctx.Done():
		return nil, errors.Join(connections.ErrNotSent, ctx.Err())
	case <-c.done:
		return nil, errors.Join(connections.ErrNotSent, connections.ErrConnectionClosed)
	}
	sent := make(chan error, 1)
	go func() {
		defer func() { <-c.calling }()
		sent <- c.sendOperation(ctx, msg, op)
	}()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.done:
			return nil, connections.ErrConnectionClosed
		case err := <-sent:
			if err != nil {
				return nil, err
			}
			sent = nil
		case got := <-reply:
			if op != nil && (op.spawn != nil || !op.route.ValidForward()) {
				if err := c.authorize(ctx, op, false); err != nil {
					return nil, public.ErrOutcomeUnknown
				}
			}
			return got, nil
		}
	}
}

func deliver[T any](c *serverConn, pending map[string]chan *T, id string, reply *T) {
	c.pendingMu.Lock()
	waiter := pending[id]
	c.pendingMu.Unlock()
	if waiter != nil {
		select {
		case waiter <- reply:
		default:
		}
	}
}

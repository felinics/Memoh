package link

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"connectrpc.com/connect/v2/connecthttp"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// closeTimeout bounds how long a closed connection waits for the daemon to
// take the close reason.
const closeTimeout = 2 * time.Second

// defaultSilenceLimit is three times the heartbeat interval of daemons.
const defaultSilenceLimit = 30 * time.Second

// protocolVersion is the only link protocol this server speaks.
const protocolVersion = linkv1.ProtocolVersion_PROTOCOL_VERSION_EXECUTION_TIMEOUT

var (
	errConnectionClosed = fmt.Errorf("workspace link: connection is closed: %w", process.ErrNotConnected)
	// errNotSent marks the errors of a call whose command was never written to the connection.
	errNotSent       = errors.New("workspace link: command was not sent")
	errNotConfigured = errors.New("workspace link: service is not configured")
)

var _ linkv1connect.LinkServiceHandler = (*Service)(nil)

// Service accepts daemon links. Terminal results are committed through the
// workspace domain before their acknowledgements are sent.
type Service struct {
	// Revocations optionally watches for revocations committed on other holders.
	Revocations RevocationSource
	// Routes and Holder optionally publish this listener's accepted connections.
	Routes      RouteDirectory
	Holder      uuid.UUID
	connections *connection.Service
	terminals   ResultStore
	registry    *Registry
	output      OutputCache
	timing      Timing
}

// ResultStore exposes only the records required to accept daemon messages.
type ResultStore interface {
	RecordExit(context.Context, domain.RecordExitInput) (domain.Terminal, error)
}

// Timing holds the limits of daemon connections. Zero fields take their defaults.
type Timing struct {
	// SilenceLimit is how long a connection may bring no message before it is ended. Daemons send a heartbeat every
	// 10 seconds.
	SilenceLimit time.Duration
	// RevocationInterval bounds the wait after a dropped revocation notice.
	RevocationInterval time.Duration
}

type serverConn struct {
	stream       linkv1connect.LinkServiceConnectServerStream
	service      *Service
	tenantID     uuid.UUID
	credentialID domain.CredentialID

	// workspaceID and assignment are set by the handshake, before the
	// connection can become a route.
	supportsPTY   bool
	supportsFiles bool
	os, arch      string
	workspaceID   public.WorkspaceID
	assignment    connection.Assignment
	// assigned and adopted are guarded by the registry's mutex. Once assigned
	// is set, the registry may read workspaceID and assignment.
	assigned bool
	adopted  bool
	// silence closes the connection when it fires. It runs only while the run
	// goroutine waits for a message, not while it handles one.
	silence *time.Timer
	// lastLogged and unlogged limit the log of temporary failures.
	lastLogged time.Time
	unlogged   int

	// calling holds one token while a command is being sent.
	calling chan struct{}
	sendMu  sync.Mutex
	// finished is set before the RPC returns; the stream must not be used
	// after that.
	finished atomic.Bool
	done     chan struct{}
	once     sync.Once
	// reason and checkOnClose are written before done is closed.
	reason       linkv1.CloseReason
	checkOnClose bool

	fileSlots   chan struct{}
	filePending map[string]chan *linkv1.FileSystemReply
	pendingMu   sync.Mutex
	pending     map[string]chan *linkv1.CommandReply
}

// NewService returns a daemon link service.
func NewService(connections *connection.Service, terminals ResultStore, registry *Registry, output OutputCache, timing Timing) *Service {
	if registry == nil {
		registry = NewRegistry()
	}
	if output == nil {
		output = NewMemoryOutput()
	}
	return &Service{connections: connections, terminals: terminals, registry: registry, output: output, timing: timing.withDefaults()}
}

func (t Timing) withDefaults() Timing {
	return Timing{
		SilenceLimit:       cmp.Or(t.SilenceLimit, defaultSilenceLimit),
		RevocationInterval: cmp.Or(t.RevocationInterval, 30*time.Second),
	}
}

// Connect implements the daemon bidirectional link. The tenant, the credential,
// and through it the Workspace come from the authenticated request; what the
// daemon names in its messages is only checked against them.
func (s *Service) Connect(ctx context.Context, stream linkv1connect.LinkServiceConnectServerStream) error {
	ac, err := requireWorkspaceCredential(ctx)
	if err != nil {
		return err
	}
	// Returning from the RPC interrupts a blocked send only on a WebSocket,
	// which exists only over HTTP/1.
	if info, ok := connecthttp.ServerInfoForContext(ctx); ok && !strings.HasPrefix(info.RequestProto(), "HTTP/1.") {
		return apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "the daemon link requires a WebSocket")
	}
	if s.connections == nil || s.terminals == nil {
		return errNotConfigured
	}
	c := newServerConn(stream, s, ac.TenantID, domain.CredentialIDFromUUID(ac.ActorID))
	s.registry.track(c)
	defer s.registry.remove(c)
	defer c.silence.Stop()
	defer c.close(linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)

	// The stream is used on another goroutine so that a daemon that stops
	// reading or never sends its Hello cannot keep a closed connection open.
	ended := make(chan error, 1)
	linkCtx, stop := context.WithCancel(ctx)
	go func() { ended <- c.run(linkCtx) }()
	select {
	case err = <-ended:
	case <-c.done:
	case <-ctx.Done():
		err = ctx.Err()
	}
	stop()
	closed := c.closed()
	reason := c.finish(ctx, closed)
	if !closed {
		return err
	}
	if reason == linkv1.CloseReason_CLOSE_REASON_REVOKED {
		return public.ErrCredentialRevoked()
	}
	return nil
}

// GetIdentity implements the identity check a daemon makes before it touches
// its state directory.
func (s *Service) GetIdentity(ctx context.Context, req *linkv1.GetIdentityRequest) (*linkv1.GetIdentityResponse, error) {
	ac, err := requireWorkspaceCredential(ctx)
	if err != nil {
		return nil, err
	}
	if err = checkProtocol(req.GetProtocolVersion()); err != nil {
		return nil, err
	}
	if s.connections == nil {
		return nil, errNotConfigured
	}
	identity, err := s.connections.Identify(ctx, ac.TenantID, domain.CredentialIDFromUUID(ac.ActorID))
	if err != nil {
		return nil, err
	}
	return &linkv1.GetIdentityResponse{ProtocolVersion: protocolVersion, Identity: identityToProto(identity)}, nil
}

func requireWorkspaceCredential(ctx context.Context) (authctx.AuthContext, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return authctx.AuthContext{}, err
	}
	if ac.CredentialKind != authctx.CredentialWorkspace {
		return authctx.AuthContext{}, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "a Workspace credential is required")
	}
	return ac, nil
}

func checkProtocol(version linkv1.ProtocolVersion) error {
	if version != protocolVersion {
		return apperr.New(apperr.KindPrecondition, public.CodeProtocolUnsupported, "the daemon's link protocol version is not supported by this server")
	}
	return nil
}

func identityToProto(identity connection.Identity) *linkv1.Identity {
	return &linkv1.Identity{
		InstallationId: identity.InstallationID.String(), TenantId: identity.TenantID.String(), WorkspaceId: identity.WorkspaceID.String(),
	}
}

func newServerConn(stream linkv1connect.LinkServiceConnectServerStream, service *Service, tenantID uuid.UUID, credentialID domain.CredentialID) *serverConn {
	c := &serverConn{
		stream: stream, service: service, tenantID: tenantID, credentialID: credentialID,
		done: make(chan struct{}), pending: make(map[string]chan *linkv1.CommandReply), filePending: make(map[string]chan *linkv1.FileSystemReply), fileSlots: make(chan struct{}, 8),
		calling: make(chan struct{}, 1),
	}
	c.silence = time.AfterFunc(service.timing.SilenceLimit, c.closeAndCheckRevocation)
	return c
}

// next waits for the daemon's next message.
func (c *serverConn) next() (*linkv1.ConnectRequest, error) {
	c.silence.Reset(c.service.timing.SilenceLimit)
	defer c.silence.Stop()
	msg, err := c.stream.Receive()
	if c.closed() {
		return nil, errConnectionClosed
	}
	return msg, err
}

// run performs the handshake and then serves the daemon's messages.
func (c *serverConn) run(ctx context.Context) error {
	if err := c.handshake(ctx); err != nil {
		return err
	}
	for {
		msg, err := c.next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if c.closed() {
			return nil
		}
		if err := c.receive(ctx, msg); err != nil {
			return err
		}
	}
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
	if err = checkProtocol(handshake.GetProtocolVersion()); err != nil {
		return err
	}
	workspaceID, err := public.ParseWorkspaceID(handshake.GetWorkspaceId())
	if err != nil {
		return fmt.Errorf("workspace link: invalid Workspace ID: %w", err)
	}
	if len(handshake.GetOs()) > 32 || len(handshake.GetArch()) > 32 {
		return errors.New("workspace link: invalid platform")
	}
	assignment, err := c.service.connections.Allocate(ctx, connection.AllocateInput{
		TenantID: c.tenantID, CredentialID: c.credentialID, WorkspaceID: workspaceID, InstanceID: handshake.GetInstanceId(),
	})
	if err != nil {
		return fmt.Errorf("workspace link: allocate daemon boot: %w", err)
	}
	c.os, c.arch = handshake.GetOs(), handshake.GetArch()
	c.supportsPTY = handshake.GetSupportsPty()
	c.supportsFiles = handshake.GetSupportsFiles()
	c.service.registry.assign(c, workspaceID, assignment)
	if c.service.Revocations != nil {
		go c.watchRevocation(ctx)
	}
	if err = c.send(ctx, &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Welcome{Welcome: &linkv1.Welcome{
		StartSequence: assignment.StartSequence, Epoch: assignment.Epoch,
		ProtocolVersion: protocolVersion, Identity: identityToProto(assignment.Identity),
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
	if hello.GetStartSequence() != c.assignment.StartSequence {
		return errors.New("workspace link: Hello start sequence does not match the assigned boot")
	}
	snapshot := c.snapshotOf(hello)
	activated, err := c.service.connections.Activate(ctx, connection.ActivateInput{
		TenantID: c.tenantID, CredentialID: c.credentialID, Epoch: c.assignment.Epoch,
		Unresolved: snapshot.Undelivered,
	})
	if err != nil {
		// A late Hello can observe the revocation before its wake-up arrives.
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == public.CodeCredentialRevoked {
			c.checkRevocation(ctx)
		}
		return fmt.Errorf("workspace link: activate connection: %w", err)
	}
	if !activated || !c.adoptRoute(ctx, snapshot) {
		return errors.New("workspace link: Hello belongs to a closed connection or a superseded epoch")
	}
	// Membership removal may revoke credentials without a local publisher.
	go c.checkMissedRevocations(ctx)
	return nil
}

func (c *serverConn) receive(ctx context.Context, msg *linkv1.ConnectRequest) error {
	var answer *linkv1.ConnectResponse
	var err error
	switch body := msg.GetBody().(type) {
	case *linkv1.ConnectRequest_FileReply:
		deliver(c, c.filePending, body.FileReply.GetId(), body.FileReply)
		return nil
	case *linkv1.ConnectRequest_Reply:
		deliver(c, c.pending, body.Reply.GetCommandId(), body.Reply)
		return nil
	case *linkv1.ConnectRequest_Event:
		answer, err = c.answerEvent(ctx, body.Event)
	case *linkv1.ConnectRequest_Output:
		answer, err = c.answerOutput(ctx, body.Output)
	case *linkv1.ConnectRequest_Unresolved:
		ids := body.Unresolved.GetTerminalIds()
		if len(ids) > 512 {
			return errors.New("workspace link: excessive unresolved evidence page")
		}
		terminals := make([]domain.TerminalID, 0, len(ids))
		for _, raw := range ids {
			if id, parseErr := domain.ParseTerminalID(raw); parseErr == nil {
				terminals = append(terminals, id)
			}
		}
		return c.reportUnresolved(ctx, terminals)
	case *linkv1.ConnectRequest_Heartbeat:
		answer = &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}}
	default:
		return errors.New("workspace link: unexpected message after Hello")
	}
	if err != nil {
		return err
	}
	return c.send(ctx, answer)
}

// close ends the connection for reason without waiting for the daemon. Only
// the first reason counts.
func (c *serverConn) close(reason linkv1.CloseReason) {
	c.once.Do(func() {
		c.reason = reason
		close(c.done)
	})
}

func (c *serverConn) closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// finish stops all sends, so that the RPC can return, and first tells the
// daemon the close reason if the server closed the connection. A daemon that
// does not read is given up on after closeTimeout; returning from the RPC then
// interrupts the blocked send.
func (c *serverConn) finish(ctx context.Context, closed bool) linkv1.CloseReason {
	stopped := make(chan linkv1.CloseReason, 1)
	go func() {
		var reason linkv1.CloseReason
		if closed {
			reason = c.finalReason(ctx)
			_ = c.send(ctx, &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Close{Close: &linkv1.Close{Reason: reason}}})
		}
		c.sendMu.Lock()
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
			return c.reason
		}
		return linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED
	}
}

func (c *serverConn) send(ctx context.Context, msg *linkv1.ConnectResponse) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if msg.GetCommand() != nil || msg.GetFileRequest() != nil {
		// Recheck after waiting behind other writes. A send already inside
		// the transport can no longer be canceled reliably.
		if err := ctx.Err(); err != nil {
			return errors.Join(errNotSent, err)
		}
		if current, _ := c.service.registry.current(c.workspaceID); current != c || c.closed() || c.finished.Load() {
			return errors.Join(errNotSent, errConnectionClosed)
		}
	} else if c.finished.Load() || (msg.GetClose() == nil && c.closed()) {
		return errConnectionClosed
	}
	return c.stream.Send(msg)
}

func (c *serverConn) call(ctx context.Context, command *linkv1.Command) (*linkv1.CommandReply, error) {
	if command.GetId() == "" {
		command.Id = uuid.NewV7().String()
	}
	msg := &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Command{Command: command}}
	return exchange(ctx, c, msg, command.GetId(), c.pending)
}

func exchange[T any](ctx context.Context, c *serverConn, msg *linkv1.ConnectResponse, id string, pending map[string]chan *T) (*T, error) {
	reply := make(chan *T, 1)
	c.pendingMu.Lock()
	pending[id] = reply
	c.pendingMu.Unlock()
	defer func() { c.pendingMu.Lock(); delete(pending, id); c.pendingMu.Unlock() }()
	if c.closed() {
		return nil, errors.Join(errNotSent, errConnectionClosed)
	}
	// A daemon that does not read blocks the send, which must not hold the
	// caller past its deadline. The send then goes on until the connection
	// ends, and later calls wait for it instead of adding more.
	select {
	case c.calling <- struct{}{}:
	case <-ctx.Done():
		return nil, errors.Join(errNotSent, ctx.Err())
	case <-c.done:
		return nil, errors.Join(errNotSent, errConnectionClosed)
	}
	sent := make(chan error, 1)
	go func() {
		defer func() { <-c.calling }()
		sent <- c.send(ctx, msg)
	}()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.done:
			return nil, errConnectionClosed
		case err := <-sent:
			if err != nil {
				return nil, err
			}
			sent = nil
		case got := <-reply:
			return got, nil
		}
	}
}

func deliver[T any](c *serverConn, pending map[string]chan *T, id string, reply *T) {
	c.pendingMu.Lock()
	waiter := pending[id]
	c.pendingMu.Unlock()
	if waiter != nil {
		// The waiter has room for the first reply; a repeated one is dropped.
		select {
		case waiter <- reply:
		default:
		}
	}
}

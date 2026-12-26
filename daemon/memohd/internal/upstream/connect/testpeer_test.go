//go:build linux || darwin

package connect_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
	upstreamconnect "github.com/felinics/memoh/v2/daemon/memohd/internal/upstream/connect"
)

const testLinkProtocolVersion = linkv1.ProtocolVersion_PROTOCOL_VERSION_EXECUTION_TIMEOUT

type testWorkspace struct {
	WorkspaceID string
	Token       string
	server      *testLinkServer
}

type testBearerTransport struct {
	next  http.RoundTripper
	token string
}

type testStallableConn struct {
	net.Conn
	stalled, closed chan struct{}
	stall, close    func()
}

type peerConn struct {
	server      *testLinkServer
	stream      linkv1connect.LinkServiceConnectServerStream
	workspaceID string
	token       string
	instanceID  string
	startSeq    uint64
	epoch       uint64
	supportsPTY bool
	supportsFS  bool

	sendMu      sync.Mutex
	done        chan struct{}
	once        sync.Once
	closeReason linkv1.CloseReason

	pendingMu   sync.Mutex
	cmdPending  map[string]chan *linkv1.CommandReply
	filePending map[string]chan *linkv1.FileSystemReply
}

type outputKey struct {
	terminalID string
	channel    linkv1.Channel
}

type authTokenKey struct{}

// testLinkServer is a self-contained link.v1 WebSocket server for memohd connect tests.
type testLinkServer struct {
	testWorkspace
	InstallationID string
	TenantID       string
	URL            string

	httpServer *httptest.Server
	transport  *http.Transport

	mu             sync.Mutex
	offline        bool
	silenceLimit   time.Duration
	conns          []*testStallableConn
	tokens         map[string]string // token -> workspaceID
	revoked        map[string]bool   // token -> revoked
	instances      map[string]map[string]uint64
	nextStart      map[string]uint64
	nextEpoch      map[string]uint64
	active         map[string]*peerConn
	open           map[*peerConn]struct{}
	hellos         map[string][]*linkv1.Hello
	unresolved     []string
	events         map[string]*linkv1.FinalEvent
	eventCount     map[string]int
	output         map[outputKey][]byte
	onHello        func(wsID string, conn *peerConn, hello *linkv1.Hello)
	onEvent        func(ev *linkv1.FinalEvent) *linkv1.ConnectResponse
	onOutput       func(ch *linkv1.OutputChunk) *linkv1.ConnectResponse
	knownTerminals map[string]string // terminalID -> workspaceID
}

func TestMain(m *testing.M) {
	proctest.MainWith(m.Run)
}

func (t testBearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+t.token)
	return t.next.RoundTrip(req)
}

func (c *testStallableConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	select {
	case <-c.stalled:
		<-c.closed
		return 0, net.ErrClosed
	default:
		return n, err
	}
}

func (c *testStallableConn) Write(p []byte) (int, error) {
	select {
	case <-c.stalled:
		return len(p), nil
	default:
		return c.Conn.Write(p)
	}
}

func (c *testStallableConn) Close() error {
	c.close()
	return c.Conn.Close()
}

func (c *peerConn) closeWith(reason linkv1.CloseReason) {
	c.once.Do(func() {
		c.closeReason = reason
		close(c.done)
	})
}

func (c *peerConn) send(msg *linkv1.ConnectResponse) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	return c.stream.Send(msg)
}

func newTestLinkServer(t *testing.T) *testLinkServer {
	t.Helper()
	s := &testLinkServer{
		InstallationID: "inst_" + uuid.NewV7().String(),
		TenantID:       "tnt_" + uuid.NewV7().String(),
		tokens:         make(map[string]string),
		revoked:        make(map[string]bool),
		instances:      make(map[string]map[string]uint64),
		nextStart:      make(map[string]uint64),
		nextEpoch:      make(map[string]uint64),
		active:         make(map[string]*peerConn),
		open:           make(map[*peerConn]struct{}),
		hellos:         make(map[string][]*linkv1.Hello),
		events:         make(map[string]*linkv1.FinalEvent),
		eventCount:     make(map[string]int),
		output:         make(map[outputKey][]byte),
		knownTerminals: make(map[string]string),
	}
	rpc := connectrpc.NewServer()
	linkv1connect.RegisterLinkServiceHandler(rpc, s)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc, connecthttp.WithWebSocket())
	s.httpServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), authTokenKey{}, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		mux.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(s.httpServer.Close)
	s.URL = s.httpServer.URL
	s.transport = &http.Transport{DialContext: s.dial}
	t.Cleanup(s.transport.CloseIdleConnections)
	s.testWorkspace = s.NewWorkspace()
	return s
}

func (s *testLinkServer) NewWorkspace() testWorkspace {
	wsID := "wrk_" + uuid.NewV7().String()
	return s.IssueToken(wsID)
}

func (s *testLinkServer) IssueToken(wsID string) testWorkspace {
	s.mu.Lock()
	defer s.mu.Unlock()
	token := "mc_wk_" + uuid.NewV7().String()
	s.tokens[token] = wsID
	return testWorkspace{WorkspaceID: wsID, Token: token, server: s}
}

func (w testWorkspace) HTTPClient() *http.Client {
	return &http.Client{Transport: testBearerTransport{next: w.server.transport, token: w.Token}}
}

func (w testWorkspace) NewDialer() *upstreamconnect.Dialer {
	client := connectrpc.NewClient(connecthttp.NewTransport(w.HTTPClient(), w.server.URL, connecthttp.WithWebSocket()))
	return upstreamconnect.NewDialer(client, w.WorkspaceID)
}

func (s *testLinkServer) SetOffline(offline bool) {
	s.mu.Lock()
	s.offline = offline
	var open []*peerConn
	if offline {
		for _, c := range s.conns {
			_ = c.Close()
		}
		s.conns = nil
		for c := range s.open {
			open = append(open, c)
		}
		clear(s.active)
	}
	s.mu.Unlock()
	for _, c := range open {
		c.closeWith(linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
	}
}

func (s *testLinkServer) StallConnections() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.conns {
		c.stall()
	}
}

func (s *testLinkServer) SetSilenceLimit(limit time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.silenceLimit = limit
}

func (s *testLinkServer) DropConnections() {
	s.SetOffline(true)
	s.SetOffline(false)
}

func (s *testLinkServer) Revoke(w testWorkspace) {
	s.mu.Lock()
	s.revoked[w.Token] = true
	var victims []*peerConn
	for c := range s.open {
		if c.token == w.Token {
			victims = append(victims, c)
		}
	}
	if cur := s.active[w.WorkspaceID]; cur != nil && cur.token == w.Token {
		delete(s.active, w.WorkspaceID)
	}
	s.mu.Unlock()
	for _, c := range victims {
		c.closeWith(linkv1.CloseReason_CLOSE_REASON_REVOKED)
	}
}

func newErrorWithCode(code connectrpc.Code, errCode, msg string) error {
	err := connectrpc.NewError(code, msg)
	if detail, detErr := connectproto.NewErrorDetail(&commonv1.ErrorDetail{Code: errCode}); detErr == nil {
		err = err.WithDetail(detail)
	}
	return err
}

func (s *testLinkServer) GetIdentity(ctx context.Context, req *linkv1.GetIdentityRequest) (*linkv1.GetIdentityResponse, error) {
	wsID, _, err := s.authenticate(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetProtocolVersion() != testLinkProtocolVersion {
		return nil, newErrorWithCode(connectrpc.CodeFailedPrecondition, "workspace.protocol_unsupported", "unsupported version")
	}
	return &linkv1.GetIdentityResponse{
		ProtocolVersion: testLinkProtocolVersion,
		Identity:        &linkv1.Identity{InstallationId: s.InstallationID, TenantId: s.TenantID, WorkspaceId: wsID},
	}, nil
}

func (s *testLinkServer) Connect(ctx context.Context, stream linkv1connect.LinkServiceConnectServerStream) error {
	wsID, token, err := s.authenticate(ctx)
	if err != nil {
		return err
	}
	c := &peerConn{
		server:      s,
		stream:      stream,
		workspaceID: wsID,
		token:       token,
		done:        make(chan struct{}),
		cmdPending:  make(map[string]chan *linkv1.CommandReply),
		filePending: make(map[string]chan *linkv1.FileSystemReply),
	}
	s.mu.Lock()
	s.open[c] = struct{}{}
	silenceLimit := s.silenceLimit
	s.mu.Unlock()
	defer func() {
		c.closeWith(linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
		s.mu.Lock()
		delete(s.open, c)
		if s.active[wsID] == c {
			delete(s.active, wsID)
		}
		s.mu.Unlock()
	}()

	var silence *time.Timer
	if silenceLimit > 0 {
		silence = time.AfterFunc(silenceLimit, func() { c.closeWith(linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED) })
		defer silence.Stop()
	}

	ended := make(chan error, 1)
	go func() { ended <- s.runPeerConn(ctx, c, silence, silenceLimit) }()

	select {
	case err = <-ended:
		return err
	case <-c.done:
		_ = c.send(&linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Close{Close: &linkv1.Close{Reason: c.closeReason}}})
		if c.closeReason == linkv1.CloseReason_CLOSE_REASON_REVOKED {
			return newErrorWithCode(connectrpc.CodeUnauthenticated, "workspace.credential_revoked", "credential revoked")
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *testLinkServer) CurrentRoute(wsID string) (*peerConn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.active[wsID]
	return c, c != nil
}

func (s *testLinkServer) CurrentBoot(wsID string) (uint64, uint64, bool) {
	c, ok := s.CurrentRoute(wsID)
	if !ok {
		return 0, 0, false
	}
	return c.startSeq, c.epoch, true
}

func (s *testLinkServer) AwaitRoute(t *testing.T, wsID string) *peerConn {
	t.Helper()
	var c *peerConn
	eventually(t, "the daemon route", func() bool {
		var ok bool
		c, ok = s.CurrentRoute(wsID)
		return ok
	})
	return c
}

func (s *testLinkServer) CallCommand(ctx context.Context, wsID string, cmd *linkv1.Command) (*linkv1.CommandReply, error) {
	c, ok := s.CurrentRoute(wsID)
	if !ok {
		return nil, errors.New("no active route")
	}
	return c.callCommand(ctx, cmd)
}

func (c *peerConn) callCommand(ctx context.Context, cmd *linkv1.Command) (*linkv1.CommandReply, error) {
	req := proto.CloneOf(cmd)
	if req.GetId() == "" {
		req.Id = uuid.NewV7().String()
	}
	if req.GetStartSequence() == 0 {
		req.StartSequence = c.startSeq
	}
	if req.GetTerminalId() != "" {
		c.server.mu.Lock()
		c.server.knownTerminals[req.GetTerminalId()] = c.workspaceID
		c.server.mu.Unlock()
	}
	replyCh := make(chan *linkv1.CommandReply, 1)
	c.pendingMu.Lock()
	c.cmdPending[req.GetId()] = replyCh
	c.pendingMu.Unlock()
	defer func() {
		c.pendingMu.Lock()
		delete(c.cmdPending, req.GetId())
		c.pendingMu.Unlock()
	}()
	if err := c.send(&linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Command{Command: req}}); err != nil {
		return nil, err
	}
	select {
	case reply := <-replyCh:
		return reply, nil
	case <-c.done:
		return nil, errors.New("connection closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *testLinkServer) CallFile(ctx context.Context, wsID string, req *linkv1.FileSystemRequest) (*linkv1.FileSystemReply, error) {
	c, ok := s.CurrentRoute(wsID)
	if !ok {
		return nil, errors.New("no active route")
	}
	copied := proto.CloneOf(req)
	if copied.GetId() == "" {
		copied.Id = uuid.NewV7().String()
	}
	replyCh := make(chan *linkv1.FileSystemReply, 1)
	c.pendingMu.Lock()
	c.filePending[copied.GetId()] = replyCh
	c.pendingMu.Unlock()
	defer func() {
		c.pendingMu.Lock()
		delete(c.filePending, copied.GetId())
		c.pendingMu.Unlock()
	}()
	if err := c.send(&linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_FileRequest{FileRequest: copied}}); err != nil {
		return nil, err
	}
	select {
	case reply := <-replyCh:
		return reply, nil
	case <-c.done:
		return nil, errors.New("connection closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *testLinkServer) FinalEvent(terminalID string) (*linkv1.FinalEvent, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ev, ok := s.events[terminalID]
	if !ok {
		return nil, false
	}
	return proto.CloneOf(ev), true
}

func (s *testLinkServer) EventCount(terminalID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.eventCount[terminalID]
}

func (s *testLinkServer) Output(terminalID string, ch linkv1.Channel) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.output[outputKey{terminalID: terminalID, channel: ch}])
}

func (s *testLinkServer) LastHello(wsID string) (*linkv1.Hello, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.hellos[wsID]
	if len(list) == 0 {
		return nil, false
	}
	return proto.CloneOf(list[len(list)-1]), true
}

func (s *testLinkServer) Unresolved() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.unresolved)
}

func (s *testLinkServer) Spawn(t *testing.T, cmd *linkv1.Command) string {
	t.Helper()
	if cmd.GetTerminalId() == "" {
		cmd = proto.CloneOf(cmd)
		cmd.TerminalId = "trm_" + uuid.NewV7().String()
	}
	if cmd.GetKind() == linkv1.CommandKind_COMMAND_KIND_UNSPECIFIED {
		cmd.Kind = linkv1.CommandKind_COMMAND_KIND_SPAWN
	}
	s.AwaitRoute(t, s.WorkspaceID)
	reply, err := s.CallCommand(t.Context(), s.WorkspaceID, cmd)
	if err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
		t.Fatalf("spawn %s = (%v, %v), want OK", cmd.GetTerminalId(), reply, err)
	}
	return cmd.GetTerminalId()
}

func (s *testLinkServer) WaitResult(t *testing.T, terminalID string) *linkv1.FinalEvent {
	t.Helper()
	var ev *linkv1.FinalEvent
	eventually(t, "final event for "+terminalID, func() bool {
		var ok bool
		ev, ok = s.FinalEvent(terminalID)
		return ok
	})
	return ev
}

func (s *testLinkServer) dial(ctx context.Context, network, _ string) (net.Conn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.offline {
		return nil, errors.New("test link server is offline")
	}
	var d net.Dialer
	raw, err := d.DialContext(ctx, network, strings.TrimPrefix(s.URL, "http://"))
	if err != nil {
		return nil, err
	}
	conn := &testStallableConn{Conn: raw, stalled: make(chan struct{}), closed: make(chan struct{})}
	conn.stall = sync.OnceFunc(func() { close(conn.stalled) })
	conn.close = sync.OnceFunc(func() { close(conn.closed) })
	s.conns = append(s.conns, conn)
	return conn, nil
}

func (s *testLinkServer) authenticate(ctx context.Context) (string, string, error) {
	token, _ := ctx.Value(authTokenKey{}).(string)
	s.mu.Lock()
	defer s.mu.Unlock()
	wsID, ok := s.tokens[token]
	if !ok {
		return "", "", connectrpc.NewError(connectrpc.CodeUnauthenticated, "unknown credential")
	}
	if s.revoked[token] {
		return "", "", newErrorWithCode(connectrpc.CodeUnauthenticated, "workspace.credential_revoked", "credential revoked")
	}
	return wsID, token, nil
}

func (s *testLinkServer) runPeerConn(_ context.Context, c *peerConn, silence *time.Timer, silenceLimit time.Duration) error {
	recv := func() (*linkv1.ConnectRequest, error) {
		if silence != nil {
			silence.Reset(silenceLimit)
		}
		return c.stream.Receive()
	}

	first, err := recv()
	if err != nil {
		return err
	}
	hs := first.GetHandshake()
	if hs == nil || hs.GetWorkspaceId() != c.workspaceID {
		return connectrpc.NewError(connectrpc.CodePermissionDenied, "workspace mismatch")
	}
	if hs.GetProtocolVersion() != testLinkProtocolVersion {
		return newErrorWithCode(connectrpc.CodeFailedPrecondition, "workspace.protocol_unsupported", "unsupported version")
	}

	s.mu.Lock()
	if s.instances[c.workspaceID] == nil {
		s.instances[c.workspaceID] = make(map[string]uint64)
	}
	seq, exists := s.instances[c.workspaceID][hs.GetInstanceId()]
	if !exists {
		s.nextStart[c.workspaceID]++
		seq = s.nextStart[c.workspaceID]
		s.instances[c.workspaceID][hs.GetInstanceId()] = seq
	} else if seq < s.nextStart[c.workspaceID] {
		s.mu.Unlock()
		return newErrorWithCode(connectrpc.CodeFailedPrecondition, "workspace.superseded", "superseded instance")
	}
	s.nextEpoch[c.workspaceID]++
	epoch := s.nextEpoch[c.workspaceID]
	c.instanceID = hs.GetInstanceId()
	c.startSeq = seq
	c.epoch = epoch
	c.supportsPTY = hs.GetSupportsPty()
	c.supportsFS = hs.GetSupportsFiles()

	var superseded []*peerConn
	for other := range s.open {
		if other != c && other.workspaceID == c.workspaceID && other.startSeq > 0 && other.startSeq < seq {
			superseded = append(superseded, other)
		}
	}
	s.mu.Unlock()
	for _, old := range superseded {
		old.closeWith(linkv1.CloseReason_CLOSE_REASON_SUPERSEDED)
	}

	welcome := &linkv1.Welcome{
		StartSequence:   seq,
		Epoch:           epoch,
		ProtocolVersion: testLinkProtocolVersion,
		Identity:        &linkv1.Identity{InstallationId: s.InstallationID, TenantId: s.TenantID, WorkspaceId: c.workspaceID},
	}
	if err = c.send(&linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Welcome{Welcome: welcome}}); err != nil {
		return err
	}

	second, err := recv()
	if err != nil {
		return err
	}
	hello := second.GetHello()
	if hello == nil || hello.GetStartSequence() != seq {
		return errors.New("missing or mismatched Hello")
	}

	s.mu.Lock()
	if s.offline {
		s.mu.Unlock()
		return errors.New("test link server is offline")
	}
	select {
	case <-c.done:
		s.mu.Unlock()
		return errors.New("connection closed")
	default:
	}
	if s.revoked[c.token] {
		s.mu.Unlock()
		c.closeWith(linkv1.CloseReason_CLOSE_REASON_REVOKED)
		return nil
	}
	prev := s.active[c.workspaceID]
	if prev != nil && (prev.startSeq > c.startSeq || (prev.startSeq == c.startSeq && prev.epoch > c.epoch)) {
		s.mu.Unlock()
		return errors.New("stale epoch")
	}
	s.active[c.workspaceID] = c
	s.hellos[c.workspaceID] = append(s.hellos[c.workspaceID], proto.CloneOf(hello))
	onHello := s.onHello
	s.mu.Unlock()

	if prev != nil && prev != c {
		prev.closeWith(linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
	}
	if onHello != nil {
		go onHello(c.workspaceID, c, proto.CloneOf(hello))
	}

	for {
		msg, err := recv()
		if err != nil {
			return err
		}
		switch body := msg.GetBody().(type) {
		case *linkv1.ConnectRequest_Heartbeat:
			if err = c.send(&linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}}); err != nil {
				return err
			}
		case *linkv1.ConnectRequest_Reply:
			c.pendingMu.Lock()
			ch := c.cmdPending[body.Reply.GetCommandId()]
			c.pendingMu.Unlock()
			if ch != nil {
				select {
				case ch <- body.Reply:
				default:
				}
			}
		case *linkv1.ConnectRequest_FileReply:
			c.pendingMu.Lock()
			ch := c.filePending[body.FileReply.GetId()]
			c.pendingMu.Unlock()
			if ch != nil {
				select {
				case ch <- body.FileReply:
				default:
				}
			}
		case *linkv1.ConnectRequest_Unresolved:
			s.mu.Lock()
			s.unresolved = append(s.unresolved, body.Unresolved.GetTerminalIds()...)
			s.mu.Unlock()
		case *linkv1.ConnectRequest_Event:
			resp := s.handleEvent(c.workspaceID, body.Event)
			if err = c.send(resp); err != nil {
				return err
			}
		case *linkv1.ConnectRequest_Output:
			resp := s.handleOutput(c.workspaceID, body.Output)
			if err = c.send(resp); err != nil {
				return err
			}
		}
	}
}

func (s *testLinkServer) handleEvent(wsID string, ev *linkv1.FinalEvent) *linkv1.ConnectResponse {
	s.mu.Lock()
	onEvent := s.onEvent
	s.mu.Unlock()
	if onEvent != nil {
		if custom := onEvent(ev); custom != nil {
			return custom
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.eventCount[ev.GetTerminalId()]++
	if owner, known := s.knownTerminals[ev.GetTerminalId()]; known && owner != wsID {
		return &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_EventReject{
			EventReject: &linkv1.EventReject{EventId: ev.GetEventId(), Reason: linkv1.EventRejectReason_EVENT_REJECT_REASON_TERMINAL_UNAVAILABLE},
		}}
	}
	if prev, ok := s.events[ev.GetTerminalId()]; ok {
		if prev.GetEventId() != ev.GetEventId() {
			return &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_EventReject{
				EventReject: &linkv1.EventReject{EventId: ev.GetEventId(), Reason: linkv1.EventRejectReason_EVENT_REJECT_REASON_RESULT_CONFLICT},
			}}
		}
		return &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_EventAck{
			EventAck: &linkv1.EventAck{EventId: ev.GetEventId(), TerminalId: ev.GetTerminalId()},
		}}
	}
	s.events[ev.GetTerminalId()] = proto.CloneOf(ev)
	return &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_EventAck{
		EventAck: &linkv1.EventAck{EventId: ev.GetEventId(), TerminalId: ev.GetTerminalId()},
	}}
}

func (s *testLinkServer) handleOutput(wsID string, ch *linkv1.OutputChunk) *linkv1.ConnectResponse {
	s.mu.Lock()
	onOutput := s.onOutput
	s.mu.Unlock()
	if onOutput != nil {
		if custom := onOutput(ch); custom != nil {
			return custom
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if owner, known := s.knownTerminals[ch.GetTerminalId()]; known && owner != wsID {
		return &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_OutputReject{
			OutputReject: &linkv1.OutputReject{RequestId: ch.GetRequestId(), Reason: linkv1.OutputRejectReason_OUTPUT_REJECT_REASON_TERMINAL_UNAVAILABLE},
		}}
	}
	key := outputKey{terminalID: ch.GetTerminalId(), channel: ch.GetChannel()}
	cur := s.output[key]
	accepted := false
	if ch.GetOffset() == int64(len(cur)) && len(ch.GetData()) > 0 && len(cur)+len(ch.GetData()) <= 1<<20 {
		cur = append(cur, ch.GetData()...)
		s.output[key] = cur
		accepted = true
	}
	return &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_OutputAck{
		OutputAck: &linkv1.OutputAck{
			TerminalId: ch.GetTerminalId(), Channel: ch.GetChannel(),
			Accepted: accepted, Length: int64(len(cur)), RequestId: ch.GetRequestId(),
		},
	}}
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func runDaemonContext(ctx context.Context, t *testing.T, w testWorkspace, stateDir string, dialer upstream.Dialer, fileRoot string) <-chan error {
	t.Helper()
	st, err := store.Open(ctx, filepath.Join(stateDir, daemon.StateFile))
	if err != nil {
		t.Fatalf("open daemon store: %v", err)
	}
	if dialer == nil {
		d := w.NewDialer()
		d.SupportsFiles = fileRoot != ""
		d.SetHeartbeat(100*time.Millisecond, time.Second)
		dialer = d
	}
	d := daemon.New(daemon.Config{
		Store: st, Dialer: dialer, FileRoot: fileRoot,
		OutputDir: filepath.Join(stateDir, daemon.OutputDir), WorkspaceID: w.WorkspaceID,
		RedialDelay: 20 * time.Millisecond, OutputPollInterval: 20 * time.Millisecond,
	})
	done := make(chan error, 1)
	go func() {
		err := d.Run(ctx)
		done <- errors.Join(err, st.Close())
	}()
	return done
}

func runDaemon(t *testing.T, srv *testLinkServer, stateDir string) <-chan error {
	t.Helper()
	return runDaemonContext(t.Context(), t, srv.testWorkspace, stateDir, nil, "")
}

func runDaemonUntil(t *testing.T, w testWorkspace, stateDir string) func() {
	t.Helper()
	return runWithDialer(t, w, stateDir, nil)
}

func runWithDialer(t *testing.T, w testWorkspace, stateDir string, dialer upstream.Dialer) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := runDaemonContext(ctx, t, w, stateDir, dialer, "")
	return func() {
		t.Helper()
		cancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, upstream.ErrRevoked) && !errors.Is(err, upstream.ErrSuperseded) {
				t.Errorf("daemon Run: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("daemon did not stop")
		}
	}
}

func startLoopCommand(t *testing.T, srv *testLinkServer, pidFile string) string {
	t.Helper()
	return srv.Spawn(t, &linkv1.Command{
		Kind: linkv1.CommandKind_COMMAND_KIND_SPAWN,
		Argv: []string{"/bin/sh", "-c", `echo $$ > "$0.tmp"; /bin/mv "$0.tmp" "$0"; while [ -e "$0" ]; do /bin/sleep 0.1; done`, pidFile},
	})
}

func stopLoopCommand(t *testing.T, srv *testLinkServer, id string, pid int) {
	t.Helper()
	reply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, &linkv1.Command{
		Kind: linkv1.CommandKind_COMMAND_KIND_KILL, TerminalId: id,
	})
	if err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
		t.Fatalf("kill %s = (%v, %v)", id, reply, err)
	}
	ev := srv.WaitResult(t, id)
	if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_KILL || proctest.Running(t, pid) {
		t.Fatalf("test command %s still running or missing kill result: %v", id, ev)
	}
}

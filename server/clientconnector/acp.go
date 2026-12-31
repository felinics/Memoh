package clientconnector

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	operationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1/operationsv1connect"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

type (
	openACPReadDeadlineKey struct{}

	remoteACPSession struct {
		stream      operationsv1connect.WorkspaceOperationsServiceOpenACPClientStream
		cancel      context.CancelFunc
		sendMu      sync.Mutex
		lines       chan string
		closed      chan struct{}
		failOnce    sync.Once
		closeMu     sync.Mutex
		sendActive  bool
		closeWanted bool
		streamDone  bool
		closeErr    error
		errMu       sync.Mutex
		exitErr     error
	}

	openACPStream struct {
		ctx             context.Context
		sessCtx         context.Context
		cancelSess      context.CancelFunc
		stream          operationsv1connect.WorkspaceOperationsServiceOpenACPServerStream
		sess            sessionpub.ACPSession
		stopCancel      func() bool
		closeOnce       sync.Once
		expireOnce      sync.Once
		readDeadlineHit bool
		inDone          chan struct{}
		inStarted       bool
		outCh           chan string
		inTerm          chan error
		outTerm         chan error
	}
)

// WithOpenACPReadDeadline attaches a per-stream read-deadline setter backed by http.ResponseController.
// The server clears the deadline only after auth and init validation pass, and expires it before returning.
func WithOpenACPReadDeadline(ctx context.Context, set func(time.Time) error) context.Context {
	if set == nil {
		return ctx
	}
	return context.WithValue(ctx, openACPReadDeadlineKey{}, set)
}

func (c client) OpenACP(ctx context.Context, req sessionpub.ACPOpenRequest) (sessionpub.ACPSession, error) {
	initMsg, ok := encodeOpenACPInit(req)
	if !ok {
		return nil, invalidACPRequest()
	}
	if c.streamRPC == nil {
		return nil, unavailable()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	openCtx, cancelOpen := withOpenTimeout(ctx, acpOpenTimeout)
	defer cancelOpen()

	sess, streamCtx, err := c.openACPStream(ctx, openCtx, initMsg)
	if err != nil {
		return nil, err
	}
	go sess.readLoop(streamCtx)
	return sess, nil
}

func (c client) openACPStream(ctx, openCtx context.Context, initMsg *operationsv1.OpenACPInit) (*remoteACPSession, context.Context, error) {
	// Detach from caller cancellation after handshake so prompt cancellation can send
	// session/cancel and wait for its acknowledgement before Close tears down the stream.
	streamCtx, cancelStream := context.WithTimeout(outbound(context.WithoutCancel(ctx)), acpStreamMaxLifetime)
	stream, err := c.streamRPC.OpenACP(streamCtx)
	if err != nil {
		cancelStream()
		return nil, nil, acpRPCFailure(openCtx, err)
	}

	stopHandshake := context.AfterFunc(openCtx, cancelStream)
	abort := func(retErr error) (*remoteACPSession, context.Context, error) {
		stopHandshake()
		cancelStream()
		_ = stream.Close()
		return nil, nil, retErr
	}

	if sendErr := sendOpenACPInit(openCtx, stream, initMsg); sendErr != nil {
		return abort(sendErr)
	}
	readyErr := recvOpenACPReady(openCtx, stream, initMsg)
	stopHandshake()
	if readyErr != nil {
		return abort(readyErr)
	}
	return newRemoteACPSession(stream, cancelStream), streamCtx, nil
}

func (h handler) OpenACP(ctx context.Context, stream operationsv1connect.WorkspaceOperationsServiceOpenACPServerStream) error {
	if h.acpBridge == nil {
		return unavailable()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	initMsg, target, err := receiveOpenACPInit(stream)
	if err != nil {
		return err
	}
	// Only clear the server read deadline after auth and init validation succeed.
	if _, dlErr := setOpenACPReadDeadline(ctx, time.Time{}); dlErr != nil {
		return unavailable()
	}

	relay, err := newOpenACPStream(ctx, stream, h.acpBridge, target)
	if err != nil {
		return err
	}
	defer relay.cleanup(ctx)
	return relay.run(initMsg)
}

func newRemoteACPSession(stream operationsv1connect.WorkspaceOperationsServiceOpenACPClientStream, cancel context.CancelFunc) *remoteACPSession {
	return &remoteACPSession{
		stream: stream,
		cancel: cancel,
		lines:  make(chan string), // unbuffered single-item backpressure
		closed: make(chan struct{}),
	}
}

func (s *remoteACPSession) SendLine(ctx context.Context, line string) error {
	if !validACPLine(line) {
		return invalidACPRequest()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.isClosed() {
		return s.err()
	}

	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if err := s.beginSend(ctx); err != nil {
		return err
	}

	// Cancel I/O without closing the stream concurrently with Send.
	stopWatch := context.AfterFunc(ctx, func() {
		s.fail(ctx.Err())
		s.cancel()
	})
	sendErr := s.stream.Send(&operationsv1.OpenACPRequest{
		Body: &operationsv1.OpenACPRequest_Line{Line: &operationsv1.OpenACPLine{Line: line}},
	})
	stopWatch()
	_ = s.closeStreamIfReady(true)

	if sendErr != nil {
		return s.handleSendError(ctx, sendErr)
	}
	return nil
}

func (s *remoteACPSession) RecvLine(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if s.isClosed() {
		return "", s.err()
	}
	select {
	case <-s.closed:
		return "", s.err()
	case line := <-s.lines:
		// Unbuffered handoff preserves order with a trailing EOF; never drop a delivered frame.
		return line, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (s *remoteACPSession) Close(_ context.Context) error {
	// Cancel I/O first and defer stream.Close if Send is active, never blocking on readLoop or sendMu.
	return s.abort(io.EOF)
}

func (s *remoteACPSession) readLoop(streamCtx context.Context) {
	for {
		msg, err := s.stream.Receive()
		if err != nil {
			if errors.Is(err, io.EOF) {
				_ = s.abort(io.EOF)
			} else {
				_ = s.abort(acpRPCFailure(streamCtx, err))
			}
			return
		}
		line, ok := decodeOpenACPLineResp(msg)
		if !ok {
			_ = s.abort(unavailable())
			return
		}
		if s.isClosed() {
			return
		}
		select {
		case s.lines <- line:
		case <-s.closed:
			return
		}
	}
}

func (s *remoteACPSession) beginSend(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closeWanted || s.streamDone || s.isClosed() {
		return s.err()
	}
	s.sendActive = true
	return nil
}

func (s *remoteACPSession) handleSendError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		_ = s.abort(ctx.Err())
		return ctx.Err()
	}
	if s.isClosed() {
		return s.err()
	}
	mapped := acpRPCFailure(ctx, err)
	_ = s.abort(mapped)
	return mapped
}

func (s *remoteACPSession) abort(err error) error {
	s.fail(err)
	s.cancel()
	return s.closeStreamIfReady(false)
}

func (s *remoteACPSession) closeStreamIfReady(clearSend bool) error {
	s.closeMu.Lock()
	if clearSend {
		s.sendActive = false
	} else {
		s.closeWanted = true
	}
	canClose := s.closeWanted && !s.sendActive && !s.streamDone
	if canClose {
		s.streamDone = true
	}
	err := s.closeErr
	s.closeMu.Unlock()
	if canClose {
		err = s.stream.Close()
		s.closeMu.Lock()
		s.closeErr = err
		s.closeMu.Unlock()
	}
	return err
}

func (s *remoteACPSession) fail(err error) {
	s.errMu.Lock()
	if s.exitErr == nil {
		s.exitErr = err
	}
	s.errMu.Unlock()
	s.failOnce.Do(func() {
		close(s.closed)
	})
}

func (s *remoteACPSession) isClosed() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

func (s *remoteACPSession) err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	if s.exitErr != nil {
		return s.exitErr
	}
	return io.EOF
}

func newOpenACPStream(
	ctx context.Context,
	stream operationsv1connect.WorkspaceOperationsServiceOpenACPServerStream,
	bridge sessionpub.ACPBridge,
	target sessionpub.ACPOpenRequest,
) (*openACPStream, error) {
	sessCtx, cancelSess := context.WithCancel(ctx)
	sess, err := bridge.OpenACP(sessCtx, target)
	if err != nil {
		cancelSess()
		return nil, acpServiceFailure(err)
	}
	relay := &openACPStream{
		ctx:        ctx,
		sessCtx:    sessCtx,
		cancelSess: cancelSess,
		stream:     stream,
		sess:       sess,
		inDone:     make(chan struct{}),
		outCh:      make(chan string),
		inTerm:     make(chan error, 1),
		outTerm:    make(chan error, 1),
	}
	relay.stopCancel = context.AfterFunc(sessCtx, func() {
		relay.cancelIO(sessCtx)
	})
	return relay, nil
}

func (s *openACPStream) run(initMsg *operationsv1.OpenACPInit) error {
	// The handler goroutine is the sole caller of stream.Send so no background
	// goroutine can write after the handler returns.
	if err := s.stream.Send(&operationsv1.OpenACPResponse{
		Body: &operationsv1.OpenACPResponse_Ready{
			Ready: &operationsv1.OpenACPReady{Init: initMsg},
		},
	}); err != nil {
		return unavailable()
	}

	s.inStarted = true
	go s.readLoop()
	go s.pipeOutput()

	for {
		select {
		case line := <-s.outCh:
			if sendErr := s.sendLine(line); sendErr != nil {
				return unavailable()
			}
		case termErr := <-s.inTerm:
			return normalizeACPTermError(termErr)
		case termErr := <-s.outTerm:
			return normalizeACPTermError(termErr)
		case <-s.sessCtx.Done():
			return s.ctx.Err()
		}
	}
}

func (s *openACPStream) sendLine(line string) error {
	return s.stream.Send(&operationsv1.OpenACPResponse{
		Body: &operationsv1.OpenACPResponse_Line{
			Line: &operationsv1.OpenACPLine{Line: line},
		},
	})
}

func (s *openACPStream) readLoop() {
	defer close(s.inDone)
	for {
		req, err := s.stream.Receive()
		if err != nil {
			s.inTerm <- s.clientReceiveTerm(err)
			return
		}
		done, termErr := s.handleClientFrame(req)
		if done {
			s.inTerm <- termErr
			return
		}
	}
}

func (s *openACPStream) clientReceiveTerm(err error) error {
	if ctxErr := s.sessCtx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, io.EOF) {
		return io.EOF
	}
	return acpServerReceiveError(err)
}

func (s *openACPStream) handleClientFrame(req *operationsv1.OpenACPRequest) (bool, error) {
	if !clean(req) {
		return true, invalidACPRequest()
	}
	switch body := req.GetBody().(type) {
	case *operationsv1.OpenACPRequest_Line:
		return s.forwardClientLine(body.Line)
	case *operationsv1.OpenACPRequest_Close:
		if body == nil || body.Close == nil || !clean(body.Close) {
			return true, invalidACPRequest()
		}
		return true, io.EOF
	default:
		// Reject duplicate init and empty frames.
		return true, invalidACPRequest()
	}
}

func (s *openACPStream) forwardClientLine(lineMsg *operationsv1.OpenACPLine) (bool, error) {
	if lineMsg == nil || !clean(lineMsg) || !validACPLine(lineMsg.GetLine()) {
		return true, invalidACPRequest()
	}
	if ctxErr := s.sessCtx.Err(); ctxErr != nil {
		return true, ctxErr
	}
	if err := s.sess.SendLine(s.sessCtx, lineMsg.GetLine()); err != nil {
		return true, s.forwardErrorTerm(err)
	}
	return false, nil
}

func (s *openACPStream) forwardErrorTerm(err error) error {
	if ctxErr := s.sessCtx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, io.EOF) {
		return io.EOF
	}
	return acpServiceFailure(err)
}

func (s *openACPStream) pipeOutput() {
	for {
		line, err := s.sess.RecvLine(s.sessCtx)
		if err != nil {
			s.outTerm <- s.outputErrorTerm(err)
			return
		}
		if !validACPLine(line) {
			s.outTerm <- acpSessionFailed()
			return
		}
		if ctxErr := s.sessCtx.Err(); ctxErr != nil {
			s.outTerm <- ctxErr
			return
		}
		select {
		case s.outCh <- line:
		case <-s.sessCtx.Done():
			return
		}
	}
}

func (s *openACPStream) outputErrorTerm(err error) error {
	if errors.Is(err, io.EOF) {
		return io.EOF
	}
	if ctxErr := s.ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if ctxErr := s.sessCtx.Err(); ctxErr != nil {
		return ctxErr
	}
	return acpServiceFailure(err)
}

func (s *openACPStream) cancelIO(ctx context.Context) {
	s.closeSession(ctx)
	_ = s.expireRead(ctx)
}

func (s *openACPStream) closeSession(ctx context.Context) {
	s.closeOnce.Do(func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), acpCloseTimeout)
		defer cancel()
		_ = s.sess.Close(closeCtx)
	})
}

func (s *openACPStream) expireRead(ctx context.Context) bool {
	s.expireOnce.Do(func() {
		supported, _ := setOpenACPReadDeadline(ctx, time.Now().Add(-time.Second))
		s.readDeadlineHit = supported
	})
	return s.readDeadlineHit
}

func (s *openACPStream) cleanup(ctx context.Context) {
	s.cancelSess()
	s.stopCancel()
	s.closeSession(ctx)
	// Expiring the HTTP/2 request read deadline closes st.body without resetting
	// the response writer, allowing clean end-of-stream trailer delivery after readLoop exits.
	if s.expireRead(ctx) && s.inStarted {
		<-s.inDone
	}
}

func normalizeACPTermError(err error) error {
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func setOpenACPReadDeadline(ctx context.Context, deadline time.Time) (bool, error) {
	set, ok := ctx.Value(openACPReadDeadlineKey{}).(func(time.Time) error)
	if !ok || set == nil {
		return false, nil
	}
	if err := set(deadline); err != nil {
		if errors.Is(err, http.ErrNotSupported) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// sendOpenACPInit ignores io.EOF: the call has already ended, either by the server or because the
// request failed in transit, and recvOpenACPReady reads the actual error.
func sendOpenACPInit(openCtx context.Context, stream operationsv1connect.WorkspaceOperationsServiceOpenACPClientStream, initMsg *operationsv1.OpenACPInit) error {
	if err := stream.Send(&operationsv1.OpenACPRequest{
		Body: &operationsv1.OpenACPRequest_Init{Init: initMsg},
	}); err != nil && !errors.Is(err, io.EOF) {
		if openCtx.Err() != nil {
			return openCtx.Err()
		}
		return acpRPCFailure(openCtx, err)
	}
	return nil
}

func recvOpenACPReady(openCtx context.Context, stream operationsv1connect.WorkspaceOperationsServiceOpenACPClientStream, initMsg *operationsv1.OpenACPInit) error {
	firstResp, err := stream.Receive()
	if err != nil {
		if openCtx.Err() != nil {
			return openCtx.Err()
		}
		return acpRPCFailure(openCtx, err)
	}
	if ctxErr := openCtx.Err(); ctxErr != nil {
		return ctxErr
	}
	if !validOpenACPReady(firstResp, initMsg) {
		return unavailable()
	}
	return nil
}

func validOpenACPReady(resp *operationsv1.OpenACPResponse, initMsg *operationsv1.OpenACPInit) bool {
	ready := resp.GetReady()
	return clean(resp) && ready != nil && clean(ready) && clean(ready.GetInit()) &&
		clean(ready.GetInit().GetBinding()) && proto.Equal(initMsg, ready.GetInit())
}

func receiveOpenACPInit(stream operationsv1connect.WorkspaceOperationsServiceOpenACPServerStream) (*operationsv1.OpenACPInit, sessionpub.ACPOpenRequest, error) {
	first, err := stream.Receive()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, sessionpub.ACPOpenRequest{}, invalidACPRequest()
		}
		return nil, sessionpub.ACPOpenRequest{}, acpServerReceiveError(err)
	}
	initMsg := first.GetInit()
	if !clean(first) || initMsg == nil {
		return nil, sessionpub.ACPOpenRequest{}, invalidACPRequest()
	}
	target, ok := decodeOpenACPInit(initMsg)
	if !ok {
		return nil, sessionpub.ACPOpenRequest{}, invalidACPRequest()
	}
	return initMsg, target, nil
}

func decodeOpenACPLineResp(msg *operationsv1.OpenACPResponse) (string, bool) {
	lineMsg := msg.GetLine()
	if !clean(msg) || lineMsg == nil || !clean(lineMsg) || !validACPLine(lineMsg.GetLine()) {
		return "", false
	}
	return lineMsg.GetLine(), true
}

func encodeOpenACPInit(req sessionpub.ACPOpenRequest) (*operationsv1.OpenACPInit, bool) {
	binding := sessionpub.BindingRequest{
		TenantID:    req.TenantID,
		SessionID:   req.SessionID,
		WorkspaceID: req.WorkspaceID,
		WorkerFence: req.WorkerFence,
	}
	if !binding.Valid() || req.ExpectedTurnClock < 0 || req.ExpectedRevertClock < 0 {
		return nil, false
	}
	providerID, err := llm.ParseProviderID(req.ExpectedProviderID)
	if err != nil {
		return nil, false
	}
	// Never transmit actor identity, directory, command, args, env, or raw lease tokens.
	return &operationsv1.OpenACPInit{
		Binding:             encodeBinding(binding),
		ExpectedProviderId:  providerID.String(),
		ExpectedTurnClock:   req.ExpectedTurnClock,
		ExpectedRevertClock: req.ExpectedRevertClock,
	}, true
}

func decodeOpenACPInit(initMsg *operationsv1.OpenACPInit) (sessionpub.ACPOpenRequest, bool) {
	if !clean(initMsg) || initMsg.GetExpectedTurnClock() < 0 || initMsg.GetExpectedRevertClock() < 0 {
		return sessionpub.ACPOpenRequest{}, false
	}
	binding, ok := decodeBinding(initMsg.GetBinding())
	if !ok {
		return sessionpub.ACPOpenRequest{}, false
	}
	providerID, err := llm.ParseProviderID(initMsg.GetExpectedProviderId())
	if err != nil {
		return sessionpub.ACPOpenRequest{}, false
	}
	return sessionpub.ACPOpenRequest{
		TenantID:            binding.TenantID,
		SessionID:           binding.SessionID,
		WorkspaceID:         binding.WorkspaceID,
		WorkerFence:         binding.WorkerFence,
		ExpectedProviderID:  providerID.String(),
		ExpectedTurnClock:   initMsg.GetExpectedTurnClock(),
		ExpectedRevertClock: initMsg.GetExpectedRevertClock(),
	}, true
}

func validACPLine(line string) bool {
	if len(line) == 0 || len(line) > acpMaxLineBytes || strings.ContainsAny(line, "\r\n\x00") || !utf8.ValidString(line) {
		return false
	}
	var env struct {
		JSONRPC string `json:"jsonrpc"`
	}
	// encoding/json/v2 enforces a single UTF-8 JSON value without trailing data,
	// rejects duplicate object names, and leaves JSONRPC empty for JSON null.
	return json.Unmarshal([]byte(line), &env) == nil && env.JSONRPC == "2.0"
}

func withOpenTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= d {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

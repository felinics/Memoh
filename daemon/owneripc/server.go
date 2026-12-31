package owneripc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

const (
	serverReadHeaderTimeout = 5 * time.Second
	serverReadTimeout       = 10 * time.Second
	serverIdleTimeout       = 30 * time.Second
	serverStatusWriteBuffer = 15 * time.Second
	handlerStatusBuffer     = 5 * time.Second
	instanceIDRandomBytes   = 16
)

// ServerConfig configures a local owner IPC server bound to a daemon service directory.
type ServerConfig struct {
	ServiceDir    string
	InstanceID    string
	Handler       Handler
	StartedAt     time.Time
	PeerValidator func(Peer) error
}

// Server hosts the bounded local owner IPC endpoints over the platform transport
// and manages the lifecycle of <ServiceDir>/runtime/owner-endpoint.json.
type Server struct {
	serviceDir string
	record     EndpointRecord
	httpServer *http.Server
	listener   *platformListener
	serveDone  chan struct{}

	closeOnce sync.Once
	closeErr  error
}

type platformListener struct {
	listener  net.Listener
	transport string
	address   string
	cleanup   func() error
}

type peerConn struct {
	net.Conn
	peer Peer
}

type httpHandler struct {
	handler     Handler
	requirePeer bool
}

// StartServer binds the local owner IPC transport, publishes owner-endpoint.json,
// and begins serving bounded HTTP/JSON control requests.
func StartServer(cfg ServerConfig) (*Server, error) {
	if cfg.Handler == nil {
		return nil, errors.New("owneripc: handler is required")
	}
	if cfg.ServiceDir == "" {
		return nil, errors.New("owneripc: service directory is required")
	}
	instanceID, err := resolveInstanceID(cfg.InstanceID)
	if err != nil {
		return nil, err
	}
	startedAt := cfg.StartedAt.UTC()
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	}
	pl, err := listenPlatform(cfg)
	if err != nil {
		return nil, err
	}
	rec := EndpointRecord{
		Schema:     EndpointRecordSchema,
		Transport:  pl.transport,
		Address:    pl.address,
		PID:        os.Getpid(),
		InstanceID: instanceID,
		StartedAt:  startedAt,
	}
	if writeErr := WriteEndpointRecord(cfg.ServiceDir, rec); writeErr != nil {
		_ = pl.listener.Close()
		if pl.cleanup != nil {
			_ = pl.cleanup()
		}
		return nil, writeErr
	}
	return startHTTPServer(cfg.ServiceDir, rec, pl, cfg.Handler), nil
}

// NewHTTPHandler builds the bounded HTTP handler for the owner IPC control endpoints.
func NewHTTPHandler(handler Handler) http.Handler {
	return &httpHandler{
		handler:     handler,
		requirePeer: false,
	}
}

// Record returns the active EndpointRecord published by the server.
func (s *Server) Record() EndpointRecord {
	return s.record
}

// Close gracefully shuts down the IPC server, removes its local socket or pipe
// resources, and deletes owner-endpoint.json if still owned by this instance.
func (s *Server) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		var shutdownErr error
		if ctx == nil {
			shutdownErr = s.httpServer.Close()
		} else {
			shutdownErr = s.httpServer.Shutdown(ctx)
		}
		<-s.serveDone
		var cleanupErr error
		if s.listener != nil && s.listener.cleanup != nil {
			cleanupErr = s.listener.cleanup()
		}
		rmErr := RemoveEndpointRecordIfMatch(s.serviceDir, s.record.InstanceID, s.record.PID)
		s.closeErr = errors.Join(shutdownErr, cleanupErr, rmErr)
	})
	return s.closeErr
}

func (h *httpHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.requirePeer {
		if _, ok := PeerFromContext(r.Context()); !ok {
			writeError(w, ErrPeerRejected)
			return
		}
	}
	switch r.URL.Path {
	case PathLogin:
		h.handleLogin(w, r)
	case PathAccess:
		h.handleAccess(w, r)
	case PathTeam:
		h.handleTeam(w, r)
	case PathStatus:
		h.handleStatus(w, r)
	case PathWorkspaceStatus:
		h.handleWorkspaceStatus(w, r)
	case PathLogout:
		h.handleLogout(w, r)
	case PathLinkBinding:
		h.handleLinkBinding(w, r)
	case PathHandoff:
		h.handleHandoff(w, r)
	default:
		writeError(w, ErrInvalidRequest)
	}
}

func (h *httpHandler) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req LoginRequest
	if err := decodePOSTRequest(r, &req); err != nil {
		writeError(w, err)
		return
	}
	if err := validateLoginRequest(req); err != nil {
		writeError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), DefaultRequestTimeout)
	defer cancel()
	resp, err := h.handler.Login(ctx, req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *httpHandler) handleAccess(w http.ResponseWriter, r *http.Request) {
	var req AccessRequest
	if err := decodePOSTRequest(r, &req); err != nil {
		writeError(w, err)
		return
	}
	if err := validateAccessRequest(req); err != nil {
		writeError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), DefaultRequestTimeout)
	defer cancel()
	resp, err := h.handler.Access(ctx, req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *httpHandler) handleTeam(w http.ResponseWriter, r *http.Request) {
	var req TeamRequest
	if err := decodePOSTRequest(r, &req); err != nil {
		writeError(w, err)
		return
	}
	if err := validateTeamRequest(req); err != nil {
		writeError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), DefaultRequestTimeout)
	defer cancel()
	resp, err := h.handler.Team(ctx, req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *httpHandler) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, ErrInvalidRequest)
		return
	}
	if err := rejectNonEmptyBody(r); err != nil {
		writeError(w, err)
		return
	}
	req, err := parseStatusQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, err)
		return
	}
	timeout := DefaultRequestTimeout
	if req.WaitAfterRevision != nil {
		timeout = req.Timeout + handlerStatusBuffer
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	resp, err := h.handler.Status(ctx, req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *httpHandler) handleWorkspaceStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.RawQuery != "" {
		writeError(w, ErrInvalidRequest)
		return
	}
	if err := rejectNonEmptyBody(r); err != nil {
		writeError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), DefaultRequestTimeout)
	defer cancel()
	resp, err := h.handler.WorkspaceStatus(ctx)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *httpHandler) handleLogout(w http.ResponseWriter, r *http.Request) {
	var req LogoutRequest
	if err := decodePOSTRequest(r, &req); err != nil {
		writeError(w, err)
		return
	}
	if err := validateLogoutRequest(req); err != nil {
		writeError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), DefaultRequestTimeout)
	defer cancel()
	resp, err := h.handler.Logout(ctx, req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *httpHandler) handleLinkBinding(w http.ResponseWriter, r *http.Request) {
	var req LinkBindingRequest
	if err := decodePOSTRequest(r, &req); err != nil {
		writeError(w, err)
		return
	}
	if err := validateLinkBindingRequest(req); err != nil {
		writeError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), DefaultRequestTimeout)
	defer cancel()
	resp, err := h.handler.BindLink(ctx, req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *httpHandler) handleHandoff(w http.ResponseWriter, r *http.Request) {
	var req HandoffRequest
	if err := decodePOSTRequest(r, &req); err != nil {
		writeError(w, err)
		return
	}
	hh, ok := h.handler.(HandoffHandler)
	if !ok {
		writeError(w, ErrConflict)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), DefaultRequestTimeout)
	defer cancel()
	if err := hh.Handoff(ctx); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, HandoffResponse{Accepted: true})
}

func startHTTPServer(serviceDir string, rec EndpointRecord, pl *platformListener, handler Handler) *Server {
	srv := &http.Server{
		Handler:           &httpHandler{handler: handler, requirePeer: true},
		ReadHeaderTimeout: serverReadHeaderTimeout,
		ReadTimeout:       serverReadTimeout,
		WriteTimeout:      MaxStatusWaitTimeout + serverStatusWriteBuffer,
		IdleTimeout:       serverIdleTimeout,
		MaxHeaderBytes:    MaxHeaderBytes,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if pc, ok := c.(*peerConn); ok {
				return withPeer(ctx, pc.peer)
			}
			return ctx
		},
	}
	s := &Server{
		serviceDir: serviceDir,
		record:     rec,
		httpServer: srv,
		listener:   pl,
		serveDone:  make(chan struct{}),
	}
	go func() {
		defer close(s.serveDone)
		_ = srv.Serve(pl.listener)
	}()
	return s
}

func resolveInstanceID(raw string) (string, error) {
	if raw == "" {
		buf := make([]byte, instanceIDRandomBytes)
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("generate instance id: %w", err)
		}
		return hex.EncodeToString(buf), nil
	}
	if !validInstanceID(raw) {
		return "", errors.New("owneripc: invalid instance id")
	}
	return raw, nil
}

func decodePOSTRequest(r *http.Request, dst any) error {
	if r.Method != http.MethodPost || r.URL.RawQuery != "" {
		return ErrInvalidRequest
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return ErrInvalidRequest
	}
	if r.Body == nil {
		return ErrInvalidRequest
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, MaxRequestBodyBytes+1))
	if err != nil {
		return ErrInvalidRequest
	}
	if len(raw) > MaxRequestBodyBytes {
		return ErrBodyTooLarge
	}
	if len(raw) == 0 {
		return ErrInvalidRequest
	}
	if unmarshalErr := json.Unmarshal(raw, dst, json.RejectUnknownMembers(true)); unmarshalErr != nil {
		return ErrInvalidRequest
	}
	return nil
}

func rejectNonEmptyBody(r *http.Request) error {
	if r.Body == nil {
		return nil
	}
	var probe [1]byte
	n, err := r.Body.Read(probe[:])
	if n > 0 || (err != nil && !errors.Is(err, io.EOF)) {
		return ErrInvalidRequest
	}
	return nil
}

func writeError(w http.ResponseWriter, err error) {
	status, pe := sanitizeError(err)
	writeJSON(w, status, errorEnvelope{Error: pe})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		status = http.StatusInternalServerError
		raw = []byte(`{"error":{"code":"internal_error","message":"internal daemon error"}}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

package owneripc

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	ipcLocalAuthority  = "http://owneripc.local"
	clientStatusBuffer = 5 * time.Second
)

// ClientConfig configures a local owner IPC client.
type ClientConfig struct {
	ServiceDir     string
	RequestTimeout time.Duration
	DialTimeout    time.Duration
}

// Client invokes the bounded owner IPC control endpoints on the local daemon.
type Client struct {
	serviceDir     string
	pinnedRecord   *EndpointRecord
	requestTimeout time.Duration
	dialTimeout    time.Duration
	httpClient     *http.Client
}

// NewClient creates a client that discovers and verifies owner-endpoint.json
// under cfg.ServiceDir before every call.
func NewClient(cfg ClientConfig) *Client {
	return newClient(cfg, nil)
}

// NewClientForRecord creates a client pinned to a specific EndpointRecord while
// still enforcing transport permission and OS peer PID verification on every dial.
func NewClientForRecord(rec EndpointRecord, cfg ClientConfig) (*Client, error) {
	if err := rec.Validate(); err != nil {
		return nil, err
	}
	copied := rec
	return newClient(cfg, &copied), nil
}

// Login calls POST /v1/login to begin, poll, or cancel an owner login transaction.
func (c *Client) Login(ctx context.Context, req LoginRequest) (LoginResponse, error) {
	if err := validateLoginRequest(req); err != nil {
		return LoginResponse{}, err
	}
	var resp LoginResponse
	if err := c.doPOST(ctx, PathLogin, req, &resp); err != nil {
		return LoginResponse{}, err
	}
	return resp, nil
}

// Access calls POST /v1/access to obtain a short-lived api or connector access lease.
func (c *Client) Access(ctx context.Context, req AccessRequest) (AccessResponse, error) {
	if err := validateAccessRequest(req); err != nil {
		return AccessResponse{}, err
	}
	var resp AccessResponse
	if err := c.doPOST(ctx, PathAccess, req, &resp); err != nil {
		return AccessResponse{}, err
	}
	return resp, nil
}

// Team calls POST /v1/team to switch the active team context.
func (c *Client) Team(ctx context.Context, req TeamRequest) (TeamResponse, error) {
	if err := validateTeamRequest(req); err != nil {
		return TeamResponse{}, err
	}
	var resp TeamResponse
	if err := c.doPOST(ctx, PathTeam, req, &resp); err != nil {
		return TeamResponse{}, err
	}
	return resp, nil
}

// Status calls GET /v1/status, optionally long-polling until auth revision advances.
func (c *Client) Status(ctx context.Context, req StatusRequest) (StatusResponse, error) {
	target, timeout, err := buildStatusTarget(req, c.requestTimeout)
	if err != nil {
		return StatusResponse{}, err
	}
	callCtx, cancel := withBoundedTimeout(ctx, timeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodGet, target, nil)
	if err != nil {
		return StatusResponse{}, ErrInvalidRequest
	}
	var resp StatusResponse
	if doErr := c.do(callCtx, httpReq, &resp); doErr != nil {
		return StatusResponse{}, doErr
	}
	return resp, nil
}

// WorkspaceStatus calls GET /v1/workspace-status to read the local workspace
// registration, binding, and in-memory link readiness state.
func (c *Client) WorkspaceStatus(ctx context.Context) (WorkspaceStatusResponse, error) {
	callCtx, cancel := withBoundedTimeout(ctx, c.requestTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodGet, ipcLocalAuthority+PathWorkspaceStatus, nil)
	if err != nil {
		return WorkspaceStatusResponse{}, ErrInvalidRequest
	}
	var resp WorkspaceStatusResponse
	if doErr := c.do(callCtx, httpReq, &resp); doErr != nil {
		if errors.Is(doErr, ErrInvalidRequest) {
			return WorkspaceStatusResponse{}, NewProtocolError(CodeDaemonUpgradeRequired)
		}
		return WorkspaceStatusResponse{}, doErr
	}
	return resp, nil
}

// Logout calls POST /v1/logout to clear local auth state and revoke the active session.
func (c *Client) Logout(ctx context.Context, req LogoutRequest) (LogoutResponse, error) {
	if err := validateLogoutRequest(req); err != nil {
		return LogoutResponse{}, err
	}
	var resp LogoutResponse
	if err := c.doPOST(ctx, PathLogout, req, &resp); err != nil {
		return LogoutResponse{}, err
	}
	return resp, nil
}

// BindLink calls POST /v1/link-binding to record an explicit local workspace link binding.
func (c *Client) BindLink(ctx context.Context, req LinkBindingRequest) (LinkBindingResponse, error) {
	if err := validateLinkBindingRequest(req); err != nil {
		return LinkBindingResponse{}, err
	}
	var resp LinkBindingResponse
	if err := c.doPOST(ctx, PathLinkBinding, req, &resp); err != nil {
		return LinkBindingResponse{}, err
	}
	return resp, nil
}

// Handoff requests a running owner-only daemon to release owner.lock cleanly
// so a newly registered workspace daemon can take over.
func (c *Client) Handoff(ctx context.Context) error {
	var resp HandoffResponse
	if err := c.doPOST(ctx, PathHandoff, HandoffRequest{}, &resp); err != nil {
		return err
	}
	if !resp.Accepted {
		return ErrConflict
	}
	return nil
}

func (c *Client) doPOST(ctx context.Context, path string, reqBody, out any) error {
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return ErrInvalidRequest
	}
	if len(raw) > MaxRequestBodyBytes {
		return ErrBodyTooLarge
	}
	callCtx, cancel := withBoundedTimeout(ctx, c.requestTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, ipcLocalAuthority+path, bytes.NewReader(raw))
	if err != nil {
		return ErrInvalidRequest
	}
	httpReq.Header.Set("Content-Type", "application/json")
	return c.do(callCtx, httpReq, out)
}

func (c *Client) do(ctx context.Context, req *http.Request, out any) error {
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return classifyTransportError(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBodyBytes+1))
	if readErr != nil {
		return classifyTransportError(ctx, readErr)
	}
	if len(raw) > MaxResponseBodyBytes {
		return NewProtocolError(CodeInternal)
	}
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusNotFound {
			return NewProtocolError(CodeDaemonUpgradeRequired)
		}
		return decodeWireError(raw)
	}
	if unmarshalErr := json.Unmarshal(raw, out, json.RejectUnknownMembers(true)); unmarshalErr != nil {
		if errors.Is(unmarshalErr, json.ErrUnknownName) {
			return NewProtocolError(CodeDaemonUpgradeRequired)
		}
		return NewProtocolError(CodeInternal)
	}
	return nil
}

func (c *Client) dial(ctx context.Context) (net.Conn, error) {
	var rec EndpointRecord
	if c.pinnedRecord != nil {
		rec = *c.pinnedRecord
	} else {
		var err error
		rec, err = ReadEndpointRecord(c.serviceDir)
		if err != nil {
			return nil, err
		}
	}
	return dialEndpoint(ctx, rec, c.dialTimeout)
}

func newClient(cfg ClientConfig, pinned *EndpointRecord) *Client {
	reqTimeout := cfg.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = DefaultRequestTimeout
	}
	dialTimeout := cfg.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = DefaultDialTimeout
	}
	c := &Client{
		serviceDir:     cfg.ServiceDir,
		pinnedRecord:   pinned,
		requestTimeout: reqTimeout,
		dialTimeout:    dialTimeout,
	}
	transport := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return c.dial(ctx)
		},
	}
	c.httpClient = &http.Client{Transport: transport}
	return c
}

func buildStatusTarget(req StatusRequest, baseTimeout time.Duration) (string, time.Duration, error) {
	if req.Timeout < 0 {
		return "", 0, ErrInvalidRequest
	}
	target := ipcLocalAuthority + PathStatus
	if req.WaitAfterRevision == nil && req.Timeout == 0 {
		return target, baseTimeout, nil
	}
	q := url.Values{}
	if req.WaitAfterRevision != nil {
		q.Set("wait_after_revision", strconv.FormatUint(*req.WaitAfterRevision, 10))
	}
	wait := min(req.Timeout, MaxStatusWaitTimeout)
	timeout := baseTimeout
	if wait > 0 {
		q.Set("timeout_ms", strconv.FormatInt(wait.Milliseconds(), 10))
		timeout = wait + clientStatusBuffer
	} else if req.WaitAfterRevision != nil {
		timeout = DefaultStatusWaitTimeout + clientStatusBuffer
	}
	return target + "?" + q.Encode(), timeout, nil
}

func withBoundedTimeout(ctx context.Context, maxWait time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, maxWait)
}

func classifyTransportError(ctx context.Context, err error) error {
	if errors.Is(err, ErrPeerRejected) {
		return NewProtocolError(CodePeerRejected)
	}
	if errors.Is(err, ErrDaemonUnavailable) {
		return NewProtocolError(CodeDaemonUnavailable)
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return NewProtocolError(CodeDaemonUnavailable)
}

func decodeWireError(raw []byte) error {
	var env errorEnvelope
	if err := json.Unmarshal(raw, &env, json.RejectUnknownMembers(true)); err != nil {
		if errors.Is(err, json.ErrUnknownName) {
			return NewProtocolError(CodeDaemonUpgradeRequired)
		}
		return NewProtocolError(CodeInternal)
	}
	if env.Error.Code == "" {
		return NewProtocolError(CodeInternal)
	}
	spec := specForCode(env.Error.Code)
	out := &ProtocolError{
		Code:    spec.code,
		Message: spec.message,
	}
	if spec.code == CodeRevisionMismatch && env.Error.CurrentRevision != nil {
		rev := *env.Error.CurrentRevision
		out.CurrentRevision = &rev
	}
	return out
}

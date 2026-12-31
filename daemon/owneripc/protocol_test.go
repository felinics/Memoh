package owneripc

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type stubHandler struct {
	mu                sync.Mutex
	calls             int
	lastPeer          Peer
	hasPeer           bool
	loginFn           func(context.Context, LoginRequest) (LoginResponse, error)
	accessFn          func(context.Context, AccessRequest) (AccessResponse, error)
	teamFn            func(context.Context, TeamRequest) (TeamResponse, error)
	statusFn          func(context.Context, StatusRequest) (StatusResponse, error)
	workspaceStatusFn func(context.Context) (WorkspaceStatusResponse, error)
	logoutFn          func(context.Context, LogoutRequest) (LogoutResponse, error)
	bindLinkFn        func(context.Context, LinkBindingRequest) (LinkBindingResponse, error)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func (s *stubHandler) Login(ctx context.Context, req LoginRequest) (LoginResponse, error) {
	s.record(ctx)
	if s.loginFn != nil {
		return s.loginFn(ctx, req)
	}
	return LoginResponse{}, ErrSignedOut
}

func (s *stubHandler) Access(ctx context.Context, req AccessRequest) (AccessResponse, error) {
	s.record(ctx)
	if s.accessFn != nil {
		return s.accessFn(ctx, req)
	}
	return AccessResponse{}, ErrSignedOut
}

func (s *stubHandler) Team(ctx context.Context, req TeamRequest) (TeamResponse, error) {
	s.record(ctx)
	if s.teamFn != nil {
		return s.teamFn(ctx, req)
	}
	return TeamResponse{}, ErrSignedOut
}

func (s *stubHandler) Status(ctx context.Context, req StatusRequest) (StatusResponse, error) {
	s.record(ctx)
	if s.statusFn != nil {
		return s.statusFn(ctx, req)
	}
	return StatusResponse{Mode: ModeSignedOut}, nil
}

func (s *stubHandler) WorkspaceStatus(ctx context.Context) (WorkspaceStatusResponse, error) {
	s.record(ctx)
	if s.workspaceStatusFn != nil {
		return s.workspaceStatusFn(ctx)
	}
	return WorkspaceStatusResponse{
		RegistrationState: RegistrationStateNone,
		LinkState:         LinkStateStandby,
	}, nil
}

func (s *stubHandler) Logout(ctx context.Context, req LogoutRequest) (LogoutResponse, error) {
	s.record(ctx)
	if s.logoutFn != nil {
		return s.logoutFn(ctx, req)
	}
	return LogoutResponse{LocalCleared: true, RemoteRevocation: RemoteRevocationNotApplicable}, nil
}

func (s *stubHandler) BindLink(ctx context.Context, req LinkBindingRequest) (LinkBindingResponse, error) {
	s.record(ctx)
	if s.bindLinkFn != nil {
		return s.bindLinkFn(ctx, req)
	}
	return LinkBindingResponse{}, ErrSignedOut
}

func (s *stubHandler) record(ctx context.Context) {
	s.mu.Lock()
	s.calls++
	s.lastPeer, s.hasPeer = PeerFromContext(ctx)
	s.mu.Unlock()
}

func (s *stubHandler) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *stubHandler) peer() (Peer, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastPeer, s.hasPeer
}

func TestEndpointsDTOAndExactWireSchema(t *testing.T) {
	expires := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	h := &stubHandler{
		loginFn: func(_ context.Context, req LoginRequest) (LoginResponse, error) {
			if req.Action != LoginActionBegin || req.Server != "https://api.example.com" || req.ClientName != "memoh-cli" {
				t.Fatalf("unexpected login request: %+v", req)
			}
			return LoginResponse{
				Status:                  "pending",
				TransactionID:           "tx-1",
				UserCode:                "ABCD-EFGH",
				VerificationURI:         "https://api.example.com/device",
				VerificationURIComplete: "https://api.example.com/device?code=ABCD-EFGH",
				IntervalSeconds:         5,
				ExpiresAt:               &expires,
				Context: &AuthContext{
					Server:            "https://api.example.com",
					Connector:         "https://conn.example.com",
					UserID:            "usr_1",
					TeamID:            "team_1",
					SessionID:         "sess_1",
					Revision:          3,
					ContextGeneration: 2,
				},
			}, nil
		},
		accessFn: func(_ context.Context, req AccessRequest) (AccessResponse, error) {
			if req.Audience != AudienceConnector || req.ExpectedRevision == nil || *req.ExpectedRevision != 3 || req.RejectedLeaseID != "lease_old" || req.TeamID != "team_1" {
				t.Fatalf("unexpected access request: %+v", req)
			}
			return AccessResponse{
				BaseURL:          "https://api.example.com",
				ConnectorBaseURL: "https://conn.example.com",
				UserID:           "usr_1",
				TeamID:           "team_1",
				SessionID:        "sess_1",
				Revision:         3,
				LeaseID:          "lease_2",
				AccessToken:      "short_lived_token",
				ExpiresAt:        expires,
			}, nil
		},
		teamFn: func(_ context.Context, req TeamRequest) (TeamResponse, error) {
			if req.TargetTeamID != "team_2" || req.ExpectedRevision != 3 {
				t.Fatalf("unexpected team request: %+v", req)
			}
			return TeamResponse{
				UserID:            "usr_1",
				TeamID:            "team_2",
				SessionID:         "sess_1",
				Revision:          4,
				ContextGeneration: 3,
			}, nil
		},
		statusFn: func(_ context.Context, req StatusRequest) (StatusResponse, error) {
			if req.WaitAfterRevision == nil || *req.WaitAfterRevision != 4 || req.Timeout != 2500*time.Millisecond {
				t.Fatalf("unexpected status request: %+v", req)
			}
			return StatusResponse{
				Mode:              ModeActive,
				Server:            "https://api.example.com",
				Connector:         "https://conn.example.com",
				SessionID:         "sess_1",
				UserID:            "usr_1",
				TeamID:            "team_2",
				Revision:          5,
				ContextGeneration: 3,
				ExpiresAt:         &expires,
				LinkBound:         true,
				LocalWorkspace: &LocalWorkspaceInfo{
					WorkspaceID:   "wks_1",
					APIBase:       "https://api.example.com",
					ConnectorBase: "https://conn.example.com",
					Bound:         true,
					CredentialID:  "wcr_1",
				},
			}, nil
		},
		workspaceStatusFn: func(_ context.Context) (WorkspaceStatusResponse, error) {
			return WorkspaceStatusResponse{
				WorkspaceID:          "wks_1",
				TenantID:             "tnt_1",
				OwnerScope:           "tenant",
				ServerOrigin:         "https://api.example.com",
				ConnectorOrigin:      "https://conn.example.com",
				RegistrationState:    RegistrationStateRegistered,
				Bound:                true,
				CredentialID:         "wcr_1",
				LinkTenantID:         "tnt_1",
				LinkState:            LinkStateReady,
				ConnectionGeneration: 4,
				Ready:                true,
				SessionID:            "sess_1",
				Revision:             5,
			}, nil
		},
		logoutFn: func(_ context.Context, req LogoutRequest) (LogoutResponse, error) {
			if req.ExpectedRevision != 5 {
				t.Fatalf("unexpected logout request: %+v", req)
			}
			return LogoutResponse{
				LocalCleared:     true,
				RemoteRevocation: RemoteRevocationConfirmed,
				LinkClosed:       true,
				SessionID:        "sess_1",
			}, nil
		},
		bindLinkFn: func(_ context.Context, req LinkBindingRequest) (LinkBindingResponse, error) {
			if req.WorkspaceID != "wks_1" || req.CredentialID != "wcr_1" || req.APIBase != "https://api.example.com" || req.ConnectorBase != "https://conn.example.com" || req.ExpectedRevision != 5 || req.LinkTenantID != "tnt_1" || !req.ForceVerify {
				t.Fatalf("unexpected bind link request: %+v", req)
			}
			return LinkBindingResponse{
				Bound:        true,
				WorkspaceID:  req.WorkspaceID,
				CredentialID: req.CredentialID,
				Revision:     6,
			}, nil
		},
	}

	handler := NewHTTPHandler(h)

	cases := []struct {
		name       string
		method     string
		target     string
		body       string
		wantFields []string
	}{
		{
			name:       "login",
			method:     http.MethodPost,
			target:     PathLogin,
			body:       `{"action":"begin","server":"https://api.example.com","client_name":"memoh-cli"}`,
			wantFields: []string{"status", "transaction_id", "user_code", "verification_uri", "verification_uri_complete", "interval_seconds", "expires_at", "context"},
		},
		{
			name:       "access",
			method:     http.MethodPost,
			target:     PathAccess,
			body:       `{"audience":"connector","expected_revision":3,"rejected_lease_id":"lease_old","team_id":"team_1"}`,
			wantFields: []string{"base_url", "connector_base_url", "user_id", "team_id", "session_id", "revision", "lease_id", "access_token", "expires_at"},
		},
		{
			name:       "team",
			method:     http.MethodPost,
			target:     PathTeam,
			body:       `{"target_team_id":"team_2","expected_revision":3}`,
			wantFields: []string{"user_id", "team_id", "session_id", "revision", "context_generation"},
		},
		{
			name:       "status",
			method:     http.MethodGet,
			target:     PathStatus + "?wait_after_revision=4&timeout_ms=2500",
			wantFields: []string{"mode", "server", "connector", "session_id", "user_id", "team_id", "revision", "context_generation", "expires_at", "link_bound", "local_workspace"},
		},
		{
			name:       "workspace_status",
			method:     http.MethodGet,
			target:     PathWorkspaceStatus,
			wantFields: []string{"workspace_id", "tenant_id", "owner_scope", "server_origin", "connector_origin", "registration_state", "bound", "credential_id", "link_tenant_id", "link_state", "connection_generation", "ready", "session_id", "revision"},
		},
		{
			name:       "logout",
			method:     http.MethodPost,
			target:     PathLogout,
			body:       `{"expected_revision":5}`,
			wantFields: []string{"local_cleared", "remote_revocation", "link_closed", "session_id"},
		},
		{
			name:       "link_binding",
			method:     http.MethodPost,
			target:     PathLinkBinding,
			body:       `{"workspace_id":"wks_1","credential_id":"wcr_1","api_base":"https://api.example.com","connector_base":"https://conn.example.com","expected_revision":5,"link_tenant_id":"tnt_1","force_verify":true}`,
			wantFields: []string{"bound", "workspace_id", "credential_id", "revision"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var bodyReader *bytes.Reader
			if tc.body != "" {
				bodyReader = bytes.NewReader([]byte(tc.body))
			} else {
				bodyReader = bytes.NewReader(nil)
			}
			req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.target, bodyReader)
			if tc.method == http.MethodPost {
				req.Header.Set("Content-Type", "application/json; charset=utf-8")
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", got)
			}
			var wire map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}
			for _, field := range tc.wantFields {
				if _, ok := wire[field]; !ok {
					t.Fatalf("missing JSON field %q in %s", field, rec.Body.String())
				}
			}
		})
	}
}

func TestDisallowUnknownFieldsAndStrictBounds(t *testing.T) {
	h := &stubHandler{}
	handler := NewHTTPHandler(h)

	cases := []struct {
		name        string
		method      string
		target      string
		contentType string
		body        string
		wantStatus  int
		wantCode    ErrorCode
	}{
		{
			name:        "unknown field on login",
			method:      http.MethodPost,
			target:      PathLogin,
			contentType: "application/json",
			body:        `{"action":"begin","extra":true}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeInvalidRequest,
		},
		{
			name:        "unknown field on access",
			method:      http.MethodPost,
			target:      PathAccess,
			contentType: "application/json",
			body:        `{"audience":"api","proxy_url":"https://evil.example"}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeInvalidRequest,
		},
		{
			name:        "unknown field on team",
			method:      http.MethodPost,
			target:      PathTeam,
			contentType: "application/json",
			body:        `{"target_team_id":"team_1","expected_revision":1,"force":true}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeInvalidRequest,
		},
		{
			name:        "unknown field on logout",
			method:      http.MethodPost,
			target:      PathLogout,
			contentType: "application/json",
			body:        `{"expected_revision":1,"all":true}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeInvalidRequest,
		},
		{
			name:        "unknown field on link binding",
			method:      http.MethodPost,
			target:      PathLinkBinding,
			contentType: "application/json",
			body:        `{"workspace_id":"wks_1","credential_id":"wcr_1","api_base":"https://api.example.com","connector_base":"https://conn.example.com","expected_revision":1,"extra":true}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeInvalidRequest,
		},
		{
			name:        "missing workspace_id on link binding",
			method:      http.MethodPost,
			target:      PathLinkBinding,
			contentType: "application/json",
			body:        `{"credential_id":"wcr_1","api_base":"https://api.example.com","connector_base":"https://conn.example.com","expected_revision":1}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeInvalidRequest,
		},
		{
			name:        "blank link_tenant_id on link binding",
			method:      http.MethodPost,
			target:      PathLinkBinding,
			contentType: "application/json",
			body:        `{"workspace_id":"wks_1","credential_id":"wcr_1","api_base":"https://api.example.com","connector_base":"https://conn.example.com","expected_revision":1,"link_tenant_id":"   "}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeInvalidRequest,
		},
		{
			name:        "wrong method on workspace status",
			method:      http.MethodPost,
			target:      PathWorkspaceStatus,
			contentType: "application/json",
			body:        `{}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeInvalidRequest,
		},
		{
			name:       "query string rejected on workspace status",
			method:     http.MethodGet,
			target:     PathWorkspaceStatus + "?foo=bar",
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidRequest,
		},
		{
			name:       "non-empty body rejected on workspace status",
			method:     http.MethodGet,
			target:     PathWorkspaceStatus,
			body:       `{}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidRequest,
		},
		{
			name:       "unknown query on status",
			method:     http.MethodGet,
			target:     PathStatus + "?wait_after_revision=1&unknown=1",
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidRequest,
		},
		{
			name:       "negative timeout on status",
			method:     http.MethodGet,
			target:     PathStatus + "?timeout_ms=-1",
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidRequest,
		},
		{
			name:       "non-empty body on status",
			method:     http.MethodGet,
			target:     PathStatus,
			body:       `{}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidRequest,
		},
		{
			name:        "query string rejected on POST",
			method:      http.MethodPost,
			target:      PathLogout + "?foo=bar",
			contentType: "application/json",
			body:        `{"expected_revision":1}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeInvalidRequest,
		},
		{
			name:        "wrong content type rejected",
			method:      http.MethodPost,
			target:      PathLogout,
			contentType: "text/plain",
			body:        `{"expected_revision":1}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeInvalidRequest,
		},
		{
			name:       "wrong method on login",
			method:     http.MethodGet,
			target:     PathLogin,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidRequest,
		},
		{
			name:        "arbitrary cli proxy path rejected",
			method:      http.MethodPost,
			target:      "/cli/v1/proxy",
			contentType: "application/json",
			body:        `{}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeInvalidRequest,
		},
		{
			name:        "poll requires transaction id",
			method:      http.MethodPost,
			target:      PathLogin,
			contentType: "application/json",
			body:        `{"action":"poll"}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeInvalidRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.target, strings.NewReader(tc.body))
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			err := decodeWireError(rec.Body.Bytes())
			pe, ok := errors.AsType[*ProtocolError](err)
			if !ok || pe.Code != tc.wantCode {
				t.Fatalf("decoded error = %v, want code %q", err, tc.wantCode)
			}
		})
	}
	if h.callCount() != 0 {
		t.Fatalf("handler was invoked %d times for invalid requests, want 0", h.callCount())
	}
}

func TestLinkAudienceStrictlyForbidden(t *testing.T) {
	h := &stubHandler{}
	handler := NewHTTPHandler(h)

	for _, audience := range []string{"link", "daemon_link", "admin"} {
		req := httptest.NewRequestWithContext(
			t.Context(),
			http.MethodPost,
			PathAccess,
			strings.NewReader(fmt.Sprintf(`{"audience":%q}`, audience)),
		)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("audience %q: status = %d, want 403", audience, rec.Code)
		}
		err := decodeWireError(rec.Body.Bytes())
		if !errors.Is(err, ErrAudienceForbidden) {
			t.Fatalf("audience %q: err = %v, want ErrAudienceForbidden", audience, err)
		}
	}

	client := NewClient(ClientConfig{ServiceDir: t.TempDir()})
	_, err := client.Access(t.Context(), AccessRequest{Audience: Audience("link")})
	if !errors.Is(err, ErrAudienceForbidden) {
		t.Fatalf("client link audience err = %v, want ErrAudienceForbidden", err)
	}
	if h.callCount() != 0 {
		t.Fatalf("handler invoked %d times for forbidden audience, want 0", h.callCount())
	}
}

func TestBodySizeLimitEnforced(t *testing.T) {
	h := &stubHandler{}
	handler := NewHTTPHandler(h)

	oversized := `{"action":"begin","client_name":"` + strings.Repeat("a", MaxRequestBodyBytes+32) + `"}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, PathLogin, strings.NewReader(oversized))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
	err := decodeWireError(rec.Body.Bytes())
	if !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("err = %v, want ErrBodyTooLarge", err)
	}
	if h.callCount() != 0 {
		t.Fatalf("handler invoked %d times for oversized body, want 0", h.callCount())
	}
}

func TestStructuredErrorsNeverLeakSecrets(t *testing.T) {
	const secretToken = "memoh_secret_grant_DO_NOT_LEAK_987654321"

	cases := []struct {
		name         string
		handlerErr   error
		wantStatus   int
		wantSentinel error
		wantRev      *uint64
	}{
		{
			name:         "signed out wrapped with secret",
			handlerErr:   fmt.Errorf("%w: token=%s", ErrSignedOut, secretToken),
			wantStatus:   http.StatusUnauthorized,
			wantSentinel: ErrSignedOut,
		},
		{
			name:         "expired wrapped with secret",
			handlerErr:   fmt.Errorf("%w: bearer %s", ErrExpired, secretToken),
			wantStatus:   http.StatusUnauthorized,
			wantSentinel: ErrExpired,
		},
		{
			name:         "revoked wrapped with secret",
			handlerErr:   fmt.Errorf("%w: grant=%s", ErrRevoked, secretToken),
			wantStatus:   http.StatusUnauthorized,
			wantSentinel: ErrRevoked,
		},
		{
			name:         "revision mismatch preserves current revision",
			handlerErr:   NewRevisionMismatchError(42),
			wantStatus:   http.StatusConflict,
			wantSentinel: ErrRevisionMismatch,
			wantRev:      new(uint64(42)),
		},
		{
			name:         "team forbidden wrapped with secret",
			handlerErr:   fmt.Errorf("%w: secret=%s", ErrTeamForbidden, secretToken),
			wantStatus:   http.StatusForbidden,
			wantSentinel: ErrTeamForbidden,
		},
		{
			name:         "peer rejected",
			handlerErr:   fmt.Errorf("%w: %s", ErrPeerRejected, secretToken),
			wantStatus:   http.StatusForbidden,
			wantSentinel: ErrPeerRejected,
		},
		{
			name:         "daemon unavailable",
			handlerErr:   fmt.Errorf("%w: %s", ErrDaemonUnavailable, secretToken),
			wantStatus:   http.StatusServiceUnavailable,
			wantSentinel: ErrDaemonUnavailable,
		},
		{
			name:         "arbitrary internal error strips secret",
			handlerErr:   errors.New("upstream rejected Authorization: Bearer " + secretToken),
			wantStatus:   http.StatusInternalServerError,
			wantSentinel: ErrInternal,
		},
		{
			name:         "custom protocol error message is replaced by canonical message",
			handlerErr:   &ProtocolError{Code: CodeRevoked, Message: "leaked " + secretToken},
			wantStatus:   http.StatusUnauthorized,
			wantSentinel: ErrRevoked,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &stubHandler{
				teamFn: func(_ context.Context, _ TeamRequest) (TeamResponse, error) {
					return TeamResponse{}, tc.handlerErr
				},
			}
			req := httptest.NewRequestWithContext(
				t.Context(),
				http.MethodPost,
				PathTeam,
				strings.NewReader(`{"target_team_id":"team_9","expected_revision":1}`),
			)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			NewHTTPHandler(h).ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			raw := rec.Body.String()
			if strings.Contains(raw, secretToken) {
				t.Fatalf("wire response leaked secret: %s", raw)
			}
			decoded := decodeWireError(rec.Body.Bytes())
			if !errors.Is(decoded, tc.wantSentinel) {
				t.Fatalf("decoded err = %v, want sentinel %v", decoded, tc.wantSentinel)
			}
			if strings.Contains(decoded.Error(), secretToken) {
				t.Fatalf("decoded err string leaked secret: %s", decoded.Error())
			}
			if tc.wantRev != nil {
				pe, ok := errors.AsType[*ProtocolError](decoded)
				if !ok || pe.CurrentRevision == nil || *pe.CurrentRevision != *tc.wantRev {
					t.Fatalf("current_revision = %+v, want %d", pe, *tc.wantRev)
				}
			}
		})
	}

	// Malformed payload containing secret must not echo input in error response.
	badReq := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		PathLogin,
		strings.NewReader(`{"action":"begin","`+secretToken+`":"value"}`),
	)
	badReq.Header.Set("Content-Type", "application/json")
	badRec := httptest.NewRecorder()
	NewHTTPHandler(&stubHandler{}).ServeHTTP(badRec, badReq)
	if strings.Contains(badRec.Body.String(), secretToken) {
		t.Fatalf("malformed request error leaked secret: %s", badRec.Body.String())
	}
}

func TestEndpointRecordValidation(t *testing.T) {
	now := time.Now().UTC()
	validUnix := EndpointRecord{
		Schema:     EndpointRecordSchema,
		Transport:  TransportUnix,
		Address:    "/tmp/mo-12345678/o.sock",
		PID:        1234,
		InstanceID: "inst-1234",
		StartedAt:  now,
	}
	if err := validUnix.Validate(); err != nil {
		t.Fatalf("valid unix record rejected: %v", err)
	}
	validWin := EndpointRecord{
		Schema:     EndpointRecordSchema,
		Transport:  TransportNamedPipe,
		Address:    DefaultWindowsPipeName("S-1-5-21-1000-1001"),
		PID:        4321,
		InstanceID: "inst_win.1",
		StartedAt:  now,
	}
	if err := validWin.Validate(); err != nil {
		t.Fatalf("valid windows record rejected: %v", err)
	}

	invalid := []EndpointRecord{
		{Schema: 2, Transport: TransportUnix, Address: "/tmp/o.sock", PID: 1, InstanceID: "a", StartedAt: now},
		{Schema: 1, Transport: "tcp", Address: "127.0.0.1:8080", PID: 1, InstanceID: "a", StartedAt: now},
		{Schema: 1, Transport: TransportUnix, Address: "relative/o.sock", PID: 1, InstanceID: "a", StartedAt: now},
		{Schema: 1, Transport: TransportUnix, Address: "/tmp/../o.sock", PID: 1, InstanceID: "a", StartedAt: now},
		{Schema: 1, Transport: TransportNamedPipe, Address: `\\.\pipe\foreign-pipe`, PID: 1, InstanceID: "a", StartedAt: now},
		{Schema: 1, Transport: TransportUnix, Address: "/tmp/o.sock", PID: 0, InstanceID: "a", StartedAt: now},
		{Schema: 1, Transport: TransportUnix, Address: "/tmp/o.sock", PID: 1, InstanceID: "../bad", StartedAt: now},
		{Schema: 1, Transport: TransportUnix, Address: "/tmp/o.sock", PID: 1, InstanceID: "a"},
	}
	for i, rec := range invalid {
		if err := rec.Validate(); !errors.Is(err, ErrPeerRejected) {
			t.Fatalf("case %d (%+v): err = %v, want ErrPeerRejected", i, rec, err)
		}
	}

	h := &stubHandler{}
	ctx := withPeer(t.Context(), Peer{UID: 1000, PID: 42, SID: "S-1-5-21-1"})
	_, _ = h.Status(ctx, StatusRequest{})
	gotPeer, ok := h.peer()
	if !ok || gotPeer.PID != 42 || gotPeer.UID != 1000 || gotPeer.SID != "S-1-5-21-1" {
		t.Fatalf("peer() = %+v (ok=%v)", gotPeer, ok)
	}
}

func TestClientWorkspaceStatusUpgradeDetectionAndStrictDecode(t *testing.T) {
	makeClient := func(status int, body string) *Client {
		return &Client{
			requestTimeout: DefaultRequestTimeout,
			httpClient: &http.Client{
				Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: status,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				}),
			},
		}
	}

	t.Run("404 from old daemon maps to ErrDaemonUpgradeRequired", func(t *testing.T) {
		cli := makeClient(http.StatusNotFound, "404 page not found\n")
		_, err := cli.WorkspaceStatus(t.Context())
		if !errors.Is(err, ErrDaemonUpgradeRequired) {
			t.Fatalf("WorkspaceStatus(404) = %v, want ErrDaemonUpgradeRequired", err)
		}
		pe, ok := errors.AsType[*ProtocolError](err)
		if !ok || pe.Code != CodeDaemonUpgradeRequired {
			t.Fatalf("WorkspaceStatus(404) protocol error = %#v", err)
		}
	})

	t.Run("400 invalid_request from legacy daemon maps to ErrDaemonUpgradeRequired", func(t *testing.T) {
		cli := makeClient(http.StatusBadRequest, `{"error":{"code":"invalid_request","message":"invalid request"}}`)
		_, err := cli.WorkspaceStatus(t.Context())
		if !errors.Is(err, ErrDaemonUpgradeRequired) {
			t.Fatalf("WorkspaceStatus(400 invalid_request) = %v, want ErrDaemonUpgradeRequired", err)
		}
	})

	t.Run("200 with unknown JSON field maps to ErrDaemonUpgradeRequired", func(t *testing.T) {
		cli := makeClient(http.StatusOK, `{"registration_state":"registered","bound":true,"link_state":"ready","connection_generation":1,"ready":true,"revision":2,"future_field":"x"}`)
		_, err := cli.WorkspaceStatus(t.Context())
		if !errors.Is(err, ErrDaemonUpgradeRequired) {
			t.Fatalf("WorkspaceStatus(unknown field) = %v, want ErrDaemonUpgradeRequired", err)
		}
	})

	t.Run("status with unknown JSON field maps to ErrDaemonUpgradeRequired", func(t *testing.T) {
		cli := makeClient(http.StatusOK, `{"mode":"active","revision":1,"context_generation":1,"link_bound":false,"extra":true}`)
		_, err := cli.Status(t.Context(), StatusRequest{})
		if !errors.Is(err, ErrDaemonUpgradeRequired) {
			t.Fatalf("Status(unknown field) = %v, want ErrDaemonUpgradeRequired", err)
		}
	})

	t.Run("error envelope with unknown JSON field maps to ErrDaemonUpgradeRequired", func(t *testing.T) {
		cli := makeClient(http.StatusConflict, `{"error":{"code":"conflict","message":"conflict","extra":"v"}}`)
		_, err := cli.WorkspaceStatus(t.Context())
		if !errors.Is(err, ErrDaemonUpgradeRequired) {
			t.Fatalf("WorkspaceStatus(unknown error field) = %v, want ErrDaemonUpgradeRequired", err)
		}
	})

	t.Run("200 malformed JSON remains ErrInternal", func(t *testing.T) {
		cli := makeClient(http.StatusOK, `{not-json`)
		_, err := cli.WorkspaceStatus(t.Context())
		if !errors.Is(err, ErrInternal) {
			t.Fatalf("WorkspaceStatus(malformed json) = %v, want ErrInternal", err)
		}
	})

	t.Run("503 daemon_unavailable is not misclassified", func(t *testing.T) {
		cli := makeClient(http.StatusServiceUnavailable, `{"error":{"code":"daemon_unavailable","message":"daemon is unavailable"}}`)
		_, err := cli.WorkspaceStatus(t.Context())
		if !errors.Is(err, ErrDaemonUnavailable) {
			t.Fatalf("WorkspaceStatus(503) = %v, want ErrDaemonUnavailable", err)
		}
	})
}

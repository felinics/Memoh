//go:build linux || darwin

package owneripc

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func privateTestServiceDir(t *testing.T, relParts ...string) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir symlinks: %v", err)
	}
	parts := append([]string{base}, relParts...)
	dir := filepath.Join(parts...)
	if err := ensurePrivateDir(dir); err != nil {
		t.Fatalf("ensure private dir %q: %v", dir, err)
	}
	return dir
}

func TestUnixRoundTripAllEndpointsAndPeerVerification(t *testing.T) {
	serviceDir := privateTestServiceDir(t, "svc")
	expires := time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC)

	h := &stubHandler{
		loginFn: func(_ context.Context, req LoginRequest) (LoginResponse, error) {
			return LoginResponse{
				Status:          "pending",
				TransactionID:   "tx_unix_1",
				UserCode:        "WXYZ-1234",
				VerificationURI: req.Server + "/device",
				IntervalSeconds: 5,
				ExpiresAt:       &expires,
			}, nil
		},
		accessFn: func(_ context.Context, req AccessRequest) (AccessResponse, error) {
			return AccessResponse{
				BaseURL:          "https://api.example.com",
				ConnectorBaseURL: "https://conn.example.com",
				UserID:           "usr_1",
				TeamID:           "team_1",
				SessionID:        "sess_1",
				Revision:         7,
				LeaseID:          "lease_" + string(req.Audience),
				AccessToken:      "tok_" + string(req.Audience),
				ExpiresAt:        expires,
			}, nil
		},
		teamFn: func(_ context.Context, req TeamRequest) (TeamResponse, error) {
			return TeamResponse{
				UserID:            "usr_1",
				TeamID:            req.TargetTeamID,
				SessionID:         "sess_1",
				Revision:          req.ExpectedRevision + 1,
				ContextGeneration: 2,
			}, nil
		},
		statusFn: func(_ context.Context, _ StatusRequest) (StatusResponse, error) {
			return StatusResponse{
				Mode:              ModeActive,
				Server:            "https://api.example.com",
				Connector:         "https://conn.example.com",
				SessionID:         "sess_1",
				UserID:            "usr_1",
				TeamID:            "team_2",
				Revision:          8,
				ContextGeneration: 2,
				ExpiresAt:         &expires,
				LinkBound:         true,
			}, nil
		},
		logoutFn: func(_ context.Context, _ LogoutRequest) (LogoutResponse, error) {
			return LogoutResponse{
				LocalCleared:     true,
				RemoteRevocation: RemoteRevocationConfirmed,
				LinkClosed:       true,
				SessionID:        "sess_1",
			}, nil
		},
		bindLinkFn: func(_ context.Context, req LinkBindingRequest) (LinkBindingResponse, error) {
			return LinkBindingResponse{
				Bound:        true,
				WorkspaceID:  req.WorkspaceID,
				CredentialID: req.CredentialID,
				Revision:     req.ExpectedRevision + 1,
			}, nil
		},
	}

	srv, err := StartServer(ServerConfig{
		ServiceDir: serviceDir,
		InstanceID: "inst-roundtrip",
		Handler:    h,
	})
	if err != nil {
		t.Fatalf("StartServer: %v", err)
	}

	rec := srv.Record()
	if rec.Transport != TransportUnix || rec.PID != os.Getpid() || rec.InstanceID != "inst-roundtrip" {
		t.Fatalf("unexpected record: %+v", rec)
	}

	// Verify private permissions on runtime dir, socket, and owner-endpoint.json.
	runtimeInfo, err := os.Lstat(filepath.Join(serviceDir, RuntimeDirName))
	if err != nil || runtimeInfo.Mode().Perm() != 0o700 {
		t.Fatalf("runtime dir mode = %v, err = %v; want 0700", runtimeInfo.Mode().Perm(), err)
	}
	sockInfo, err := os.Lstat(rec.Address)
	if err != nil || sockInfo.Mode()&os.ModeSocket == 0 || sockInfo.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode = %v, err = %v; want socket 0600", sockInfo.Mode(), err)
	}
	epPath := EndpointRecordPath(serviceDir)
	epInfo, err := os.Lstat(epPath)
	if err != nil || epInfo.Mode().Perm() != 0o600 {
		t.Fatalf("endpoint record mode = %v, err = %v; want 0600", epInfo.Mode().Perm(), err)
	}
	rawEP, err := os.ReadFile(epPath)
	if err != nil {
		t.Fatalf("read endpoint record: %v", err)
	}
	if strings.Contains(string(rawEP), "token") || strings.Contains(string(rawEP), "secret") {
		t.Fatalf("endpoint record must be non-secret JSON: %s", string(rawEP))
	}

	client := NewClient(ClientConfig{ServiceDir: serviceDir})

	loginResp, err := client.Login(t.Context(), LoginRequest{Action: LoginActionBegin, Server: "https://api.example.com"})
	if err != nil || loginResp.TransactionID != "tx_unix_1" {
		t.Fatalf("Login = %+v, err = %v", loginResp, err)
	}

	// Verify peer identity captured on the server matches current OS UID and PID.
	peer, ok := h.peer()
	if !ok || peer.UID != os.Geteuid() || peer.PID != os.Getpid() {
		t.Fatalf("captured peer = %+v (ok=%v), want UID=%d PID=%d", peer, ok, os.Geteuid(), os.Getpid())
	}

	apiAccess, err := client.Access(t.Context(), AccessRequest{Audience: AudienceAPI})
	if err != nil || apiAccess.LeaseID != "lease_api" || apiAccess.AccessToken != "tok_api" {
		t.Fatalf("Access(api) = %+v, err = %v", apiAccess, err)
	}
	connAccess, err := client.Access(t.Context(), AccessRequest{Audience: AudienceConnector})
	if err != nil || connAccess.LeaseID != "lease_connector" {
		t.Fatalf("Access(connector) = %+v, err = %v", connAccess, err)
	}

	// Send raw POST /v1/access with audience=link over live UDS to verify server-side rejection.
	rawClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", rec.Address)
			},
		},
	}
	linkReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ipcLocalAuthority+PathAccess, bytes.NewBufferString(`{"audience":"link"}`))
	if err != nil {
		t.Fatalf("new raw link request: %v", err)
	}
	linkReq.Header.Set("Content-Type", "application/json")
	linkResp, err := rawClient.Do(linkReq)
	if err != nil {
		t.Fatalf("raw link request failed: %v", err)
	}
	_ = linkResp.Body.Close()
	if linkResp.StatusCode != http.StatusForbidden {
		t.Fatalf("raw link status = %d, want 403", linkResp.StatusCode)
	}

	teamResp, err := client.Team(t.Context(), TeamRequest{TargetTeamID: "team_2", ExpectedRevision: 7})
	if err != nil || teamResp.TeamID != "team_2" || teamResp.Revision != 8 {
		t.Fatalf("Team = %+v, err = %v", teamResp, err)
	}
	statusResp, err := client.Status(t.Context(), StatusRequest{})
	if err != nil || statusResp.Mode != ModeActive || !statusResp.LinkBound {
		t.Fatalf("Status = %+v, err = %v", statusResp, err)
	}
	bindResp, err := client.BindLink(t.Context(), LinkBindingRequest{
		WorkspaceID:      "wks_1",
		CredentialID:     "wcr_1",
		APIBase:          "https://api.example.com",
		ConnectorBase:    "https://conn.example.com",
		ExpectedRevision: 8,
	})
	if err != nil || !bindResp.Bound || bindResp.WorkspaceID != "wks_1" || bindResp.CredentialID != "wcr_1" || bindResp.Revision != 9 {
		t.Fatalf("BindLink = %+v, err = %v", bindResp, err)
	}
	logoutResp, err := client.Logout(t.Context(), LogoutRequest{ExpectedRevision: 8})
	if err != nil || !logoutResp.LocalCleared || logoutResp.RemoteRevocation != RemoteRevocationConfirmed || !logoutResp.LinkClosed {
		t.Fatalf("Logout = %+v, err = %v", logoutResp, err)
	}

	if closeErr := srv.Close(t.Context()); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	if _, statErr := os.Lstat(rec.Address); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("socket still exists after Close: %v", statErr)
	}
	if _, statErr := os.Lstat(epPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("owner-endpoint.json still exists after Close: %v", statErr)
	}
	if _, statusErr := client.Status(t.Context(), StatusRequest{}); !errors.Is(statusErr, ErrDaemonUnavailable) {
		t.Fatalf("Status after Close err = %v, want ErrDaemonUnavailable", statusErr)
	}
}

func TestUnixPeerMismatchAndPermissionTamperingRejected(t *testing.T) {
	serviceDir := privateTestServiceDir(t, "svc-sec")
	h := &stubHandler{}
	srv, err := StartServer(ServerConfig{
		ServiceDir: serviceDir,
		InstanceID: "inst-sec",
		Handler:    h,
	})
	if err != nil {
		t.Fatalf("StartServer: %v", err)
	}
	defer func() { _ = srv.Close(t.Context()) }()

	// 1. Client rejects server whose peer PID does not match EndpointRecord.PID.
	wrongPIDRec := srv.Record()
	wrongPIDRec.PID = os.Getpid() + 10000
	wrongPIDClient, err := NewClientForRecord(wrongPIDRec, ClientConfig{})
	if err != nil {
		t.Fatalf("NewClientForRecord: %v", err)
	}
	if _, statusErr := wrongPIDClient.Status(t.Context(), StatusRequest{}); !errors.Is(statusErr, ErrPeerRejected) {
		t.Fatalf("wrong PID err = %v, want ErrPeerRejected", statusErr)
	}

	// 2. Client rejects loose permissions on owner-endpoint.json (0644).
	epPath := EndpointRecordPath(serviceDir)
	if err = os.Chmod(epPath, 0o644); err != nil { //nolint:gosec // G302: verify loose permission rejection.
		t.Fatalf("chmod endpoint: %v", err)
	}
	client := NewClient(ClientConfig{ServiceDir: serviceDir})
	if _, statusErr := client.Status(t.Context(), StatusRequest{}); !errors.Is(statusErr, ErrPeerRejected) {
		t.Fatalf("loose endpoint file err = %v, want ErrPeerRejected", statusErr)
	}
	if err = os.Chmod(epPath, 0o600); err != nil {
		t.Fatalf("restore endpoint perm: %v", err)
	}

	// 3. Client rejects loose permissions on socket (0666).
	if err = os.Chmod(srv.Record().Address, 0o666); err != nil { //nolint:gosec // G302: verify loose socket permission rejection.
		t.Fatalf("chmod socket: %v", err)
	}
	if _, statusErr := client.Status(t.Context(), StatusRequest{}); !errors.Is(statusErr, ErrPeerRejected) {
		t.Fatalf("loose socket err = %v, want ErrPeerRejected", statusErr)
	}
	if err = os.Chmod(srv.Record().Address, 0o600); err != nil {
		t.Fatalf("restore socket perm: %v", err)
	}

	// 4. Client rejects symlink replacing owner-endpoint.json.
	targetCopy := filepath.Join(serviceDir, "copy.json")
	rawEP, err := os.ReadFile(epPath)
	if err != nil {
		t.Fatalf("read endpoint: %v", err)
	}
	svcRoot, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatalf("open service root: %v", err)
	}
	defer func() { _ = svcRoot.Close() }()
	if err = svcRoot.WriteFile("copy.json", rawEP, 0o600); err != nil {
		t.Fatalf("write copy: %v", err)
	}
	if err = os.Remove(epPath); err != nil {
		t.Fatalf("remove endpoint: %v", err)
	}
	if err = os.Symlink(targetCopy, epPath); err != nil {
		t.Fatalf("symlink endpoint: %v", err)
	}
	if _, statusErr := client.Status(t.Context(), StatusRequest{}); !errors.Is(statusErr, ErrPeerRejected) {
		t.Fatalf("symlink endpoint err = %v, want ErrPeerRejected", statusErr)
	}
	_ = os.Remove(epPath)

	// 5. Server PeerValidator rejects unauthorized peer before handler is invoked.
	rejectDir := privateTestServiceDir(t, "svc-reject")
	rejectHandler := &stubHandler{}
	rejectSrv, err := StartServer(ServerConfig{
		ServiceDir: rejectDir,
		InstanceID: "inst-reject",
		Handler:    rejectHandler,
		PeerValidator: func(_ Peer) error {
			return ErrPeerRejected
		},
	})
	if err != nil {
		t.Fatalf("StartServer reject: %v", err)
	}
	defer func() { _ = rejectSrv.Close(t.Context()) }()

	rejectClient := NewClient(ClientConfig{ServiceDir: rejectDir})
	if _, statusErr := rejectClient.Status(t.Context(), StatusRequest{}); statusErr == nil {
		t.Fatal("expected error when server peer validator rejects peer")
	}
	if rejectHandler.callCount() != 0 {
		t.Fatalf("rejected peer reached handler %d times, want 0", rejectHandler.callCount())
	}
}

func TestUnixLongPathFallbackAndCleanup(t *testing.T) {
	// Build a service directory deep enough that <serviceDir>/runtime/owner.sock > 96 bytes.
	longSeg := strings.Repeat("long-segment-", 5)
	serviceDir := privateTestServiceDir(t, longSeg, longSeg)
	preferred := filepath.Join(serviceDir, RuntimeDirName, unixSocketFileName)
	if len(preferred) <= maxUnixSocketPathBytes {
		t.Fatalf("expected preferred path > %d bytes, got %d (%s)", maxUnixSocketPathBytes, len(preferred), preferred)
	}

	srv, err := StartServer(ServerConfig{
		ServiceDir: serviceDir,
		InstanceID: "inst-longpath",
		Handler:    &stubHandler{},
	})
	if err != nil {
		t.Fatalf("StartServer long path: %v", err)
	}

	rec := srv.Record()
	if len(rec.Address) > maxUnixSocketPathBytes {
		t.Fatalf("fallback socket path %q exceeds %d bytes (%d)", rec.Address, maxUnixSocketPathBytes, len(rec.Address))
	}
	fallbackDir := filepath.Dir(rec.Address)
	if fallbackDir == filepath.Join(serviceDir, RuntimeDirName) {
		t.Fatalf("expected fallback socket directory different from runtime dir %q", fallbackDir)
	}
	fallbackInfo, err := os.Lstat(fallbackDir)
	if err != nil || fallbackInfo.Mode().Perm() != 0o700 {
		t.Fatalf("fallback dir mode = %v, err = %v; want 0700", fallbackInfo.Mode().Perm(), err)
	}

	diskRec, err := ReadEndpointRecord(serviceDir)
	if err != nil || diskRec.Address != rec.Address {
		t.Fatalf("ReadEndpointRecord = %+v, err = %v; want address %q", diskRec, err, rec.Address)
	}

	client := NewClient(ClientConfig{ServiceDir: serviceDir})
	resp, err := client.Status(t.Context(), StatusRequest{})
	if err != nil || resp.Mode != ModeSignedOut {
		t.Fatalf("Status over fallback socket = %+v, err = %v", resp, err)
	}

	if err = srv.Close(t.Context()); err != nil {
		t.Fatalf("Close fallback server: %v", err)
	}
	if _, statErr := os.Lstat(rec.Address); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("fallback socket still exists after Close: %v", statErr)
	}
	if _, statErr := os.Lstat(fallbackDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("fallback dir still exists after Close: %v", statErr)
	}
	if _, statErr := os.Lstat(EndpointRecordPath(serviceDir)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("owner-endpoint.json still exists after Close: %v", statErr)
	}
}

func TestStatusLongPollWakeupOnRevisionChange(t *testing.T) {
	serviceDir := privateTestServiceDir(t, "svc-watch")

	var (
		mu      sync.Mutex
		current = StatusResponse{
			Mode:              ModeActive,
			SessionID:         "sess_1",
			UserID:            "usr_1",
			TeamID:            "team_1",
			Revision:          1,
			ContextGeneration: 1,
			LinkBound:         true,
		}
		changed = make(chan struct{})
	)

	h := &stubHandler{
		statusFn: func(ctx context.Context, req StatusRequest) (StatusResponse, error) {
			if req.WaitAfterRevision == nil {
				mu.Lock()
				defer mu.Unlock()
				return current, nil
			}
			timer := time.NewTimer(req.Timeout)
			defer timer.Stop()
			for {
				mu.Lock()
				snap := current
				ch := changed
				mu.Unlock()
				if snap.Revision > *req.WaitAfterRevision {
					return snap, nil
				}
				select {
				case <-ch:
				case <-timer.C:
					mu.Lock()
					defer mu.Unlock()
					return current, nil
				case <-ctx.Done():
					return StatusResponse{}, ctx.Err()
				}
			}
		},
	}

	srv, err := StartServer(ServerConfig{
		ServiceDir: serviceDir,
		InstanceID: "inst-watch",
		Handler:    h,
	})
	if err != nil {
		t.Fatalf("StartServer: %v", err)
	}
	defer func() { _ = srv.Close(t.Context()) }()

	client := NewClient(ClientConfig{ServiceDir: serviceDir})

	// 1. Wake up when revision advances from 1 to 2.
	waitRev := uint64(1)
	resultCh := make(chan StatusResponse, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, callErr := client.Status(t.Context(), StatusRequest{
			WaitAfterRevision: &waitRev,
			Timeout:           5 * time.Second,
		})
		if callErr != nil {
			errCh <- callErr
			return
		}
		resultCh <- resp
	}()

	time.Sleep(60 * time.Millisecond)
	mu.Lock()
	current.Mode = ModeRevoked
	current.TeamID = "team_1"
	current.Revision = 2
	current.LinkBound = false
	close(changed)
	changed = make(chan struct{})
	mu.Unlock()

	select {
	case callErr := <-errCh:
		t.Fatalf("Status long-poll returned error: %v", callErr)
	case resp := <-resultCh:
		if resp.Revision != 2 || resp.Mode != ModeRevoked || resp.LinkBound {
			t.Fatalf("unexpected woken status: %+v", resp)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Status revision wakeup")
	}

	// 2. Returns cleanly at timeout when revision does not advance.
	waitRev2 := uint64(2)
	resp, err := client.Status(t.Context(), StatusRequest{
		WaitAfterRevision: &waitRev2,
		Timeout:           80 * time.Millisecond,
	})
	if err != nil || resp.Revision != 2 {
		t.Fatalf("Status timeout return = %+v, err = %v", resp, err)
	}
}

func TestClosePreservesNewerEndpointRecord(t *testing.T) {
	serviceDir := privateTestServiceDir(t, "svc-replace")
	srv, err := StartServer(ServerConfig{
		ServiceDir: serviceDir,
		InstanceID: "inst-old",
		Handler:    &stubHandler{},
	})
	if err != nil {
		t.Fatalf("StartServer: %v", err)
	}

	newer := srv.Record()
	newer.InstanceID = "inst-new"
	if err = WriteEndpointRecord(serviceDir, newer); err != nil {
		t.Fatalf("WriteEndpointRecord newer: %v", err)
	}
	if err = srv.Close(t.Context()); err != nil {
		t.Fatalf("Close old server: %v", err)
	}
	got, err := ReadEndpointRecord(serviceDir)
	if err != nil || got.InstanceID != "inst-new" {
		t.Fatalf("expected newer endpoint record preserved, got %+v, err = %v", got, err)
	}
}

func TestUnixTransportWorkspaceStatusAndBindLinkRoundTrip(t *testing.T) {
	serviceDir := privateTestServiceDir(t, "svc-ws-status")

	var (
		mu   sync.Mutex
		snap = WorkspaceStatusResponse{
			WorkspaceID:          "wks_01j9bjq7rkf0tbgt3a5c7w2ncd",
			TenantID:             "tnt_01j9bjq7rkf0tbgt3a5c7w2nce",
			OwnerScope:           "tenant",
			ServerOrigin:         "https://api.example.com",
			ConnectorOrigin:      "https://conn.example.com",
			RegistrationState:    RegistrationStateRegistered,
			Bound:                false,
			LinkState:            LinkStateStandby,
			ConnectionGeneration: 0,
			Ready:                false,
			SessionID:            "sess_1",
			Revision:             2,
		}
		gotBindReq LinkBindingRequest
	)

	h := &stubHandler{
		workspaceStatusFn: func(_ context.Context) (WorkspaceStatusResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			return snap, nil
		},
		bindLinkFn: func(_ context.Context, req LinkBindingRequest) (LinkBindingResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			gotBindReq = req
			snap.Bound = true
			snap.CredentialID = req.CredentialID
			snap.LinkTenantID = req.LinkTenantID
			snap.LinkState = LinkStateReady
			snap.ConnectionGeneration = 1
			snap.Ready = true
			snap.Revision = 3
			return LinkBindingResponse{
				Bound:        true,
				WorkspaceID:  req.WorkspaceID,
				CredentialID: req.CredentialID,
				Revision:     3,
			}, nil
		},
	}

	srv, err := StartServer(ServerConfig{
		ServiceDir: serviceDir,
		InstanceID: "inst-ws",
		Handler:    h,
	})
	if err != nil {
		t.Fatalf("StartServer: %v", err)
	}
	defer func() { _ = srv.Close(t.Context()) }()

	client := NewClient(ClientConfig{ServiceDir: serviceDir})

	before, err := client.WorkspaceStatus(t.Context())
	if err != nil {
		t.Fatalf("WorkspaceStatus before bind: %v", err)
	}
	if before.Bound || before.Ready || before.RegistrationState != RegistrationStateRegistered || before.LinkState != LinkStateStandby {
		t.Fatalf("unexpected status before bind: %+v", before)
	}

	bindReq := LinkBindingRequest{
		WorkspaceID:      "wks_01j9bjq7rkf0tbgt3a5c7w2ncd",
		CredentialID:     "wcr_01j9bjq7rkf0tbgt3a5c7w2ncf",
		APIBase:          "https://api.example.com",
		ConnectorBase:    "https://conn.example.com",
		ExpectedRevision: 2,
		LinkTenantID:     "tnt_01j9bjq7rkf0tbgt3a5c7w2nce",
		ForceVerify:      true,
	}
	bindResp, err := client.BindLink(t.Context(), bindReq)
	if err != nil || !bindResp.Bound || bindResp.Revision != 3 {
		t.Fatalf("BindLink = (%+v, %v)", bindResp, err)
	}

	mu.Lock()
	recorded := gotBindReq
	mu.Unlock()
	if recorded != bindReq {
		t.Fatalf("handler received bindReq = %+v, want %+v", recorded, bindReq)
	}

	after, err := client.WorkspaceStatus(t.Context())
	if err != nil {
		t.Fatalf("WorkspaceStatus after bind: %v", err)
	}
	if !after.Bound || !after.Ready || after.LinkTenantID != bindReq.LinkTenantID || after.ConnectionGeneration != 1 || after.Revision != 3 {
		t.Fatalf("unexpected status after bind: %+v", after)
	}
}

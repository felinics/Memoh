package memohcli_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/cli/memohcli/ownercontract"
)

const (
	testSetupWorkspaceID = "wks_setup_01"
	testSetupTenantID    = "tnt_setup_01"
	testSetupUserID      = "usr_setup_01"
	testSetupSessionID   = "ses_setup_01"
	testSetupBoundID     = "wcr_native_01"
)

func newStaticCredBackend(
	onBind func(context.Context, *workspacev1.BindWorkspaceNativeSessionRequest) (*workspacev1.BindWorkspaceNativeSessionResponse, error),
) *unifiedBackend {
	return &unifiedBackend{
		onGetBinding: func(_ context.Context, req *workspacev1.GetWorkspaceNativeBindingRequest) (*workspacev1.GetWorkspaceNativeBindingResponse, error) {
			return &workspacev1.GetWorkspaceNativeBindingResponse{
				Bound:          false,
				WorkspaceId:    req.GetWorkspaceId(),
				OwnerScope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
				AccessRevision: 0,
			}, nil
		},
		onBindSession: onBind,
	}
}

func newSetupTarget(serverURL string) memohcli.SetupOwnerTarget {
	return memohcli.SetupOwnerTarget{
		ExpectedSessionID: testSetupSessionID,
		Server:            serverURL,
		Connector:         serverURL,
		WorkspaceID:       testSetupWorkspaceID,
		TenantID:          testSetupTenantID,
	}
}

func newLocalWorkspaceInfo(serverURL string, bound bool, credID string) *ownercontract.LocalWorkspaceInfo {
	return &ownercontract.LocalWorkspaceInfo{
		WorkspaceID:   testSetupWorkspaceID,
		APIBase:       serverURL,
		ConnectorBase: serverURL,
		Bound:         bound,
		CredentialID:  credID,
	}
}

func TestSetupRequiresConfirmedActiveSession(t *testing.T) {
	t.Parallel()
	const server = "https://api.example.test"
	for _, mode := range []ownercontract.Mode{ownercontract.ModeSignedOut, ownercontract.ModeRevoked, ownercontract.ModeExpired, ownercontract.ModeActive} {
		t.Run(string(mode), func(t *testing.T) {
			owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
				Mode: mode, SessionID: "ses_changed", UserID: testSetupUserID, TeamID: testSetupTenantID,
				Server: server, Connector: server, LocalWorkspace: newLocalWorkspaceInfo(server, true, testSetupBoundID),
			})
			res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{Provider: owner, Target: newSetupTarget(server)})
			if err == nil || res.BindingStatus != memohcli.BindingStatusNotBound || res.CredentialID != "" {
				t.Fatalf("unexpected result: %+v err=%v", res, err)
			}
			if calls := owner.counts(); calls.login != 0 || calls.bindLink != 0 || calls.access != 0 || calls.team != 0 || calls.logout != 0 {
				t.Fatalf("unexpected owner calls: %+v", calls)
			}
		})
	}
}

func TestSetupRejectsMissingSessionAndSecretIdentifiers(t *testing.T) {
	t.Parallel()
	const server = "https://api.example.test"
	for _, id := range []string{"", "mc_penr_live_hidden", "MC_NG_secret", "mc_pat_secret", "mc_enr_secret", "mc_ntl_secret"} {
		target := newSetupTarget(server)
		target.ExpectedSessionID = id
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{})
		res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{Provider: owner, Target: target})
		if err == nil || res.Reason != memohcli.SetupOwnerReasonTargetMismatch || res.SessionID != "" ||
			(id != "" && strings.Contains(err.Error(), id)) {
			t.Fatalf("unsafe target: result=%+v err=%v", res, err)
		}
	}
}

func TestRunSetupOwnerGuidance_TeamMismatchPermissionDeniedCASAndRevisionDrift(t *testing.T) {
	t.Parallel()

	t.Run("bind_permission_denied_not_found_and_cas_conflict", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			code       connect.Code
			wantReason string
		}{
			{name: "permission_denied", code: connect.CodePermissionDenied, wantReason: memohcli.SetupOwnerReasonPermissionDenied},
			{name: "not_found", code: connect.CodeNotFound, wantReason: memohcli.SetupOwnerReasonPermissionDenied},
			{name: "cas_already_exists", code: connect.CodeAlreadyExists, wantReason: memohcli.SetupOwnerReasonCASConflict},
			{name: "cas_failed_precondition", code: connect.CodeFailedPrecondition, wantReason: memohcli.SetupOwnerReasonCASConflict},
			{name: "cas_aborted", code: connect.CodeAborted, wantReason: memohcli.SetupOwnerReasonCASConflict},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				backend := newStaticCredBackend(func(_ context.Context, _ *workspacev1.BindWorkspaceNativeSessionRequest) (*workspacev1.BindWorkspaceNativeSessionResponse, error) {
					return nil, connect.NewError(tc.code, "rejected")
				})
				srv := newUnifiedTestServer(t, backend, nil)
				owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
					Mode:           ownercontract.ModeActive,
					Server:         srv.URL,
					Connector:      srv.URL,
					UserID:         testSetupUserID,
					TeamID:         testSetupTenantID,
					SessionID:      testSetupSessionID,
					Revision:       5,
					LocalWorkspace: newLocalWorkspaceInfo(srv.URL, false, ""),
				})

				res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
					Provider: owner,
					Target:   newSetupTarget(srv.URL),
				})
				if err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
				if res.OwnerStatus != memohcli.OwnerStatusSignedIn ||
					res.BindingStatus != memohcli.BindingStatusFailed ||
					res.Reason != tc.wantReason ||
					res.CredentialID != "" {
					t.Fatalf("unexpected result for %s: %+v", tc.name, res)
				}
				if owner.counts().bindLink != 0 || owner.counts().logout != 0 {
					t.Fatalf("failed remote bind must not call BindLink or Logout: %+v", owner.counts())
				}
			})
		}
	})

	t.Run("access_revision_drift_aborts_before_get_credential", func(t *testing.T) {
		t.Parallel()
		backend := newStaticCredBackend(nil)
		srv := newUnifiedTestServer(t, backend, nil)
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:           ownercontract.ModeActive,
			Server:         srv.URL,
			Connector:      srv.URL,
			UserID:         testSetupUserID,
			TeamID:         testSetupTenantID,
			SessionID:      testSetupSessionID,
			Revision:       4,
			LocalWorkspace: newLocalWorkspaceInfo(srv.URL, false, ""),
		})
		owner.accessFn = func(_ context.Context, _ ownercontract.AccessRequest) (ownercontract.AccessResponse, error) {
			return ownercontract.AccessResponse{
				BaseURL:     srv.URL,
				UserID:      testSetupUserID,
				TeamID:      testSetupTenantID,
				SessionID:   testSetupSessionID,
				Revision:    5,
				LeaseID:     "lease_drifted",
				AccessToken: "mc_tk_drifted_token",
				ExpiresAt:   time.Now().Add(time.Minute),
			}, nil
		}

		res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
			Provider: owner,
			Target:   newSetupTarget(srv.URL),
		})
		if err == nil {
			t.Fatal("expected revision drift error")
		}
		if res.OwnerStatus != memohcli.OwnerStatusSignedIn ||
			res.BindingStatus != memohcli.BindingStatusFailed ||
			res.Reason != memohcli.SetupOwnerReasonRevisionMismatch {
			t.Fatalf("unexpected revision drift result: %+v", res)
		}
		if backend.getBindCalls.Load() != 0 || backend.bindCalls.Load() != 0 || owner.counts().bindLink != 0 {
			t.Fatalf("access drift must abort before GetWorkspaceNativeBinding: getBind=%d bind=%d ipc=%d",
				backend.getBindCalls.Load(), backend.bindCalls.Load(), owner.counts().bindLink)
		}
	})

	t.Run("verify_revision_drift_after_get_credential_aborts_before_bind", func(t *testing.T) {
		t.Parallel()
		var owner *fakeOwnerDaemon
		backend := newStaticCredBackend(nil)
		srv := newUnifiedTestServer(t, backend, nil)
		owner = newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:           ownercontract.ModeActive,
			Server:         srv.URL,
			Connector:      srv.URL,
			UserID:         testSetupUserID,
			TeamID:         testSetupTenantID,
			SessionID:      testSetupSessionID,
			Revision:       4,
			LocalWorkspace: newLocalWorkspaceInfo(srv.URL, false, ""),
		})
		backend.onGetBinding = func(_ context.Context, req *workspacev1.GetWorkspaceNativeBindingRequest) (*workspacev1.GetWorkspaceNativeBindingResponse, error) {
			owner.setStatus(ownercontract.StatusResponse{
				Mode:           ownercontract.ModeActive,
				Server:         srv.URL,
				Connector:      srv.URL,
				UserID:         testSetupUserID,
				TeamID:         testSetupTenantID,
				SessionID:      testSetupSessionID,
				Revision:       5,
				LocalWorkspace: newLocalWorkspaceInfo(srv.URL, false, ""),
			})
			return &workspacev1.GetWorkspaceNativeBindingResponse{
				Bound:          false,
				WorkspaceId:    req.GetWorkspaceId(),
				OwnerScope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
				AccessRevision: 0,
			}, nil
		}

		res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
			Provider: owner,
			Target:   newSetupTarget(srv.URL),
		})
		if err == nil {
			t.Fatal("expected VerifyRevision drift error")
		}
		if res.OwnerStatus != memohcli.OwnerStatusSignedIn ||
			res.BindingStatus != memohcli.BindingStatusFailed ||
			res.Reason != memohcli.SetupOwnerReasonRevisionMismatch {
			t.Fatalf("unexpected VerifyRevision drift result: %+v", res)
		}
		if backend.getBindCalls.Load() != 1 || backend.bindCalls.Load() != 0 || owner.counts().bindLink != 0 {
			t.Fatalf("VerifyRevision drift must abort before BindWorkspaceNativeSession: getBind=%d bind=%d ipc=%d",
				backend.getBindCalls.Load(), backend.bindCalls.Load(), owner.counts().bindLink)
		}
	})

	t.Run("unavailable_status", func(t *testing.T) {
		const server = "https://api.example.test"
		unavailOwner := newFakeOwnerDaemon(ownercontract.StatusResponse{})
		unavailOwner.statusErr = ownercontract.ErrDaemonUnavailable
		unavailRes, unavailErr := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
			Provider: unavailOwner,
			Target:   newSetupTarget(server),
		})
		if unavailErr == nil || unavailRes.OwnerStatus != memohcli.OwnerStatusUnavailable ||
			unavailRes.BindingStatus != memohcli.BindingStatusNotBound ||
			unavailRes.Reason != memohcli.SetupOwnerReasonDaemonUnavailable {
			t.Fatalf("unexpected unavailable status result: res=%+v err=%v", unavailRes, unavailErr)
		}
	})
}

func TestRunSetupOwnerGuidance_ExistingSessionStatesAndTargetMismatch(t *testing.T) {
	t.Parallel()
	const server = "https://api.example.test"

	t.Run("target_mismatch_refuses_immediately", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name  string
			local *ownercontract.LocalWorkspaceInfo
		}{
			{name: "nil_local_workspace", local: nil},
			{name: "wrong_workspace_id", local: &ownercontract.LocalWorkspaceInfo{WorkspaceID: "wks_other", APIBase: server, ConnectorBase: server}},
			{name: "wrong_api_base", local: &ownercontract.LocalWorkspaceInfo{WorkspaceID: testSetupWorkspaceID, APIBase: "https://other.example.test", ConnectorBase: server}},
			{name: "wrong_connector_base", local: &ownercontract.LocalWorkspaceInfo{WorkspaceID: testSetupWorkspaceID, APIBase: server, ConnectorBase: "https://other-conn.example.test"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
					Mode:           ownercontract.ModeSignedOut,
					LocalWorkspace: tc.local,
				})
				res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
					Provider: owner,
					Target:   newSetupTarget(server),
				})
				if err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
				if res.BindingStatus != memohcli.BindingStatusNotBound || res.Reason != memohcli.SetupOwnerReasonTargetMismatch {
					t.Fatalf("unexpected result for %s: %+v", tc.name, res)
				}
				if owner.counts().login != 0 || owner.counts().bindLink != 0 {
					t.Fatalf("target mismatch must stop immediately: counts=%+v", owner.counts())
				}
			})
		}
	})

	t.Run("active_already_bound_is_read_only", func(t *testing.T) {
		t.Parallel()
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:           ownercontract.ModeActive,
			Server:         server + "/",
			Connector:      server,
			UserID:         testSetupUserID,
			TeamID:         testSetupTenantID,
			SessionID:      testSetupSessionID,
			Revision:       7,
			LinkBound:      true,
			LocalWorkspace: newLocalWorkspaceInfo(server, true, testSetupBoundID),
		})
		res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
			Provider: owner,
			Target:   newSetupTarget(server),
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.OwnerStatus != memohcli.OwnerStatusSignedIn ||
			res.BindingStatus != memohcli.BindingStatusAlreadyBound ||
			res.CredentialID != testSetupBoundID ||
			owner.counts().login != 0 || owner.counts().access != 0 || owner.counts().bindLink != 0 {
			t.Fatalf("already_bound must be read-only: res=%+v counts=%+v", res, owner.counts())
		}
	})

	t.Run("active_preconfirmed_session_binds_without_login", func(t *testing.T) {
		t.Parallel()
		backend := newStaticCredBackend(func(_ context.Context, req *workspacev1.BindWorkspaceNativeSessionRequest) (*workspacev1.BindWorkspaceNativeSessionResponse, error) {
			return &workspacev1.BindWorkspaceNativeSessionResponse{
				CredentialId: testSetupBoundID,
				WorkspaceId:  req.GetWorkspaceId(),
				Bound:        true,
			}, nil
		})
		srv := newUnifiedTestServer(t, backend, nil)
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:           ownercontract.ModeActive,
			Server:         srv.URL,
			Connector:      srv.URL,
			UserID:         testSetupUserID,
			TeamID:         testSetupTenantID,
			SessionID:      testSetupSessionID,
			Revision:       3,
			LocalWorkspace: newLocalWorkspaceInfo(srv.URL, false, ""),
		})

		boundRes, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
			Provider: owner,
			Target:   newSetupTarget(srv.URL),
		})
		if err != nil {
			t.Fatalf("bind_existing confirm error = %v", err)
		}
		if boundRes.OwnerStatus != memohcli.OwnerStatusSignedIn ||
			boundRes.BindingStatus != memohcli.BindingStatusBound ||
			boundRes.CredentialID != testSetupBoundID ||
			owner.counts().login != 0 ||
			owner.counts().bindLink != 1 {
			t.Fatalf("unexpected bind_existing result: %+v counts=%+v", boundRes, owner.counts())
		}
	})

	t.Run("conflicts_other_server_other_team_other_workspace_authorizing_revoking", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			status      ownercontract.StatusResponse
			wantOwner   string
			wantReason  string
			wantCmdPart string
		}{
			{
				name: "other_server",
				status: ownercontract.StatusResponse{
					Mode:           ownercontract.ModeActive,
					Server:         "https://other.example.test",
					UserID:         testSetupUserID,
					TeamID:         testSetupTenantID,
					SessionID:      testSetupSessionID,
					LocalWorkspace: newLocalWorkspaceInfo(server, false, ""),
				},
				wantOwner:   memohcli.OwnerStatusConflict,
				wantReason:  memohcli.SetupOwnerReasonOtherServer,
				wantCmdPart: "memoh config status",
			},
			{
				name: "other_connector",
				status: ownercontract.StatusResponse{
					Mode:           ownercontract.ModeActive,
					Server:         server,
					Connector:      "https://other-conn.example.test",
					UserID:         testSetupUserID,
					TeamID:         testSetupTenantID,
					SessionID:      testSetupSessionID,
					LocalWorkspace: newLocalWorkspaceInfo(server, false, ""),
				},
				wantOwner:   memohcli.OwnerStatusConflict,
				wantReason:  memohcli.SetupOwnerReasonOtherServer,
				wantCmdPart: "memoh config status",
			},
			{
				name: "other_team",
				status: ownercontract.StatusResponse{
					Mode:           ownercontract.ModeActive,
					Server:         server,
					UserID:         testSetupUserID,
					TeamID:         "tnt_different",
					SessionID:      testSetupSessionID,
					LocalWorkspace: newLocalWorkspaceInfo(server, false, ""),
				},
				wantOwner:   memohcli.OwnerStatusSignedIn,
				wantReason:  memohcli.SetupOwnerReasonTeamMismatch,
				wantCmdPart: "memoh config status",
			},
			{
				name: "other_workspace_bound",
				status: ownercontract.StatusResponse{
					Mode:           ownercontract.ModeActive,
					Server:         server,
					UserID:         testSetupUserID,
					TeamID:         testSetupTenantID,
					SessionID:      testSetupSessionID,
					LinkBound:      true,
					LocalWorkspace: newLocalWorkspaceInfo(server, false, ""),
				},
				wantOwner:   memohcli.OwnerStatusConflict,
				wantReason:  memohcli.SetupOwnerReasonOtherWorkspaceBound,
				wantCmdPart: "memoh config status",
			},
			{
				name: "authorizing",
				status: ownercontract.StatusResponse{
					Mode:           ownercontract.ModeAuthorizing,
					LocalWorkspace: newLocalWorkspaceInfo(server, false, ""),
				},
				wantOwner:   memohcli.OwnerStatusConflict,
				wantReason:  memohcli.SetupOwnerReasonAuthorizing,
				wantCmdPart: "memoh config status",
			},
			{
				name: "revoking",
				status: ownercontract.StatusResponse{
					Mode:           ownercontract.ModeRevoking,
					LocalWorkspace: newLocalWorkspaceInfo(server, false, ""),
				},
				wantOwner:   memohcli.OwnerStatusConflict,
				wantReason:  memohcli.SetupOwnerReasonRevoking,
				wantCmdPart: "memoh config status",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				owner := newFakeOwnerDaemon(tc.status)
				res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
					Provider: owner,
					Target:   newSetupTarget(server),
				})
				if err == nil {
					t.Fatalf("missing conflict error for %s", tc.name)
				}
				if res.OwnerStatus != tc.wantOwner ||
					res.BindingStatus != memohcli.BindingStatusNotBound ||
					res.Reason != tc.wantReason ||
					res.RecoveryCommand != tc.wantCmdPart {
					t.Fatalf("unexpected result for %s: %+v", tc.name, res)
				}
				if owner.counts().login != 0 || owner.counts().access != 0 ||
					owner.counts().team != 0 || owner.counts().logout != 0 || owner.counts().bindLink != 0 {
					t.Fatalf("conflict %s must not mutate or borrow tickets: counts=%+v", tc.name, owner.counts())
				}
			})
		}
	})
}

func TestRunSetupOwnerGuidance_NativeBindingConflictUpgradeAndReconcile(t *testing.T) {
	t.Parallel()

	t.Run("rejects_active_binding_owned_by_other_session", func(t *testing.T) {
		t.Parallel()
		backend := &unifiedBackend{
			onGetBinding: func(_ context.Context, req *workspacev1.GetWorkspaceNativeBindingRequest) (*workspacev1.GetWorkspaceNativeBindingResponse, error) {
				return &workspacev1.GetWorkspaceNativeBindingResponse{
					Bound:                true,
					CredentialId:         "wcr_other_session",
					WorkspaceId:          req.GetWorkspaceId(),
					BoundToCallerSession: false,
					OwnerScope:           workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
					AccessRevision:       1,
				}, nil
			},
		}
		srv := newUnifiedTestServer(t, backend, nil)
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:           ownercontract.ModeActive,
			Server:         srv.URL,
			Connector:      srv.URL,
			UserID:         testSetupUserID,
			TeamID:         testSetupTenantID,
			SessionID:      testSetupSessionID,
			Revision:       5,
			LocalWorkspace: newLocalWorkspaceInfo(srv.URL, false, ""),
		})

		res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
			Provider: owner,
			Target:   newSetupTarget(srv.URL),
		})
		if err == nil || res.Reason != memohcli.SetupOwnerReasonActiveBindingConflict {
			t.Fatalf("expected active_binding_conflict, got (%+v, %v)", res, err)
		}
		if backend.bindCalls.Load() != 0 || owner.counts().bindLink != 0 {
			t.Fatalf("active binding conflict must stop before remote bind: bind=%d ipc=%d",
				backend.bindCalls.Load(), owner.counts().bindLink)
		}
	})

	t.Run("daemon_upgrade_required_stops_before_remote_bind", func(t *testing.T) {
		t.Parallel()
		backend := newStaticCredBackend(nil)
		srv := newUnifiedTestServer(t, backend, nil)
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:           ownercontract.ModeActive,
			Server:         srv.URL,
			Connector:      srv.URL,
			UserID:         testSetupUserID,
			TeamID:         testSetupTenantID,
			SessionID:      testSetupSessionID,
			Revision:       5,
			LocalWorkspace: newLocalWorkspaceInfo(srv.URL, false, ""),
		})
		owner.wsStatusFn = func(context.Context) (ownercontract.WorkspaceStatusResponse, error) {
			return ownercontract.WorkspaceStatusResponse{}, ownercontract.ErrDaemonUpgradeRequired
		}

		res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
			Provider: owner,
			Target:   newSetupTarget(srv.URL),
		})
		if !errors.Is(err, ownercontract.ErrDaemonUpgradeRequired) || res.Reason != memohcli.SetupOwnerReasonDaemonUpgradeRequired {
			t.Fatalf("expected ErrDaemonUpgradeRequired, got (%+v, %v)", res, err)
		}
		if backend.bindCalls.Load() != 0 || owner.counts().bindLink != 0 {
			t.Fatalf("daemon upgrade required must abort before remote bind: bind=%d ipc=%d",
				backend.bindCalls.Load(), owner.counts().bindLink)
		}
	})

	t.Run("reconciles_caller_session_remote_binding_without_replaying_remote_bind", func(t *testing.T) {
		t.Parallel()
		backend := &unifiedBackend{
			onGetBinding: func(_ context.Context, req *workspacev1.GetWorkspaceNativeBindingRequest) (*workspacev1.GetWorkspaceNativeBindingResponse, error) {
				return &workspacev1.GetWorkspaceNativeBindingResponse{
					Bound:                true,
					CredentialId:         "wcr_already_caller",
					WorkspaceId:          req.GetWorkspaceId(),
					BoundToCallerSession: true,
					OwnerScope:           workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
					AccessRevision:       0,
				}, nil
			},
		}
		srv := newUnifiedTestServer(t, backend, nil)
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:           ownercontract.ModeActive,
			Server:         srv.URL,
			Connector:      srv.URL,
			UserID:         testSetupUserID,
			TeamID:         testSetupTenantID,
			SessionID:      testSetupSessionID,
			Revision:       6,
			LocalWorkspace: newLocalWorkspaceInfo(srv.URL, false, ""),
		})
		app := memohcli.NewApp(memohcli.WithOwnerProvider(owner))
		var stderrBuf bytes.Buffer
		app.Stdout, app.Stderr = &bytes.Buffer{}, &stderrBuf
		app.Getenv = func(string) string { return "" }
		if code := app.Run(t.Context(), []string{"workspace", "bind-session", "--yes"}); code != clikit.ExitOK {
			t.Fatalf("reconcile bind-session exit=%d stderr=%s", code, stderrBuf.String())
		}
		if backend.bindCalls.Load() != 0 || owner.counts().bindLink != 1 {
			t.Fatalf("expected 0 remote binds and 1 local BindLink reconcile, got remote=%d ipc=%d",
				backend.bindCalls.Load(), owner.counts().bindLink)
		}
	})

	t.Run("manual_bind_session_yes_never_overwrites_other_active_workspace_or_session", func(t *testing.T) {
		t.Parallel()
		backend := newStaticCredBackend(nil)
		srv := newUnifiedTestServer(t, backend, nil)
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:           ownercontract.ModeActive,
			Server:         srv.URL,
			Connector:      srv.URL,
			UserID:         testSetupUserID,
			TeamID:         testSetupTenantID,
			SessionID:      testSetupSessionID,
			Revision:       6,
			LinkBound:      true,
			LocalWorkspace: newLocalWorkspaceInfo(srv.URL, false, ""),
		})
		app := memohcli.NewApp(memohcli.WithOwnerProvider(owner))
		app.Stdout, app.Stderr = &bytes.Buffer{}, &bytes.Buffer{}
		app.Getenv = func(string) string { return "" }
		if code := app.Run(t.Context(), []string{"workspace", "bind-session", "--yes"}); code == clikit.ExitOK {
			t.Fatalf("--yes must not silently overwrite another workspace bound on this session")
		}
		if backend.bindCalls.Load() != 0 || owner.counts().bindLink != 0 {
			t.Fatalf("expected 0 mutations, got remote=%d ipc=%d", backend.bindCalls.Load(), owner.counts().bindLink)
		}
	})
}

func TestRunSetupOwnerGuidance_UnconfirmedAndNoReplayOrRedirect(t *testing.T) {
	t.Parallel()

	t.Run("remote_success_then_bind_link_failure_returns_unconfirmed_without_replay", func(t *testing.T) {
		t.Parallel()
		backend := newStaticCredBackend(func(_ context.Context, req *workspacev1.BindWorkspaceNativeSessionRequest) (*workspacev1.BindWorkspaceNativeSessionResponse, error) {
			return &workspacev1.BindWorkspaceNativeSessionResponse{
				CredentialId: testSetupBoundID,
				WorkspaceId:  req.GetWorkspaceId(),
				Bound:        true,
			}, nil
		})
		srv := newUnifiedTestServer(t, backend, nil)
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:           ownercontract.ModeActive,
			Server:         srv.URL,
			Connector:      srv.URL,
			UserID:         testSetupUserID,
			TeamID:         testSetupTenantID,
			SessionID:      testSetupSessionID,
			Revision:       8,
			LocalWorkspace: newLocalWorkspaceInfo(srv.URL, false, ""),
		})
		owner.bindLinkFn = func(context.Context, ownercontract.LinkBindingRequest) (ownercontract.LinkBindingResponse, error) {
			return ownercontract.LinkBindingResponse{}, ownercontract.ErrInternal
		}

		res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
			Provider: owner,
			Target:   newSetupTarget(srv.URL),
		})
		if err == nil {
			t.Fatal("expected unconfirmed error when BindLink fails")
		}
		if res.OwnerStatus != memohcli.OwnerStatusSignedIn ||
			res.BindingStatus != memohcli.BindingStatusUnconfirmed ||
			res.Reason != memohcli.SetupOwnerReasonIPCUnconfirmed ||
			res.RecoveryCommand != "memoh config status && memoh daemon status" {
			t.Fatalf("unexpected unconfirmed result: %+v", res)
		}
		if backend.bindCalls.Load() != 1 || owner.counts().bindLink != 1 {
			t.Fatalf("must never replay remote bind write: remote=%d ipc=%d", backend.bindCalls.Load(), owner.counts().bindLink)
		}
	})

	t.Run("redirect_3xx_rejected_and_not_followed", func(t *testing.T) {
		t.Parallel()
		var redirectTargetHits atomic.Int32
		evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			redirectTargetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(evil.Close)

		backend := newStaticCredBackend(nil)
		srv := newUnifiedTestServer(t, backend, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "BindWorkspaceNativeSession") {
					http.Redirect(w, r, evil.URL+"/steal", http.StatusFound)
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:           ownercontract.ModeActive,
			Server:         srv.URL,
			Connector:      srv.URL,
			UserID:         testSetupUserID,
			TeamID:         testSetupTenantID,
			SessionID:      testSetupSessionID,
			Revision:       4,
			LocalWorkspace: newLocalWorkspaceInfo(srv.URL, false, ""),
		})

		res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
			Provider: owner,
			Target:   newSetupTarget(srv.URL),
		})
		if err == nil {
			t.Fatal("expected error when server responds with 3xx redirect")
		}
		if redirectTargetHits.Load() != 0 {
			t.Fatalf("redirect target must never be contacted, got %d hits", redirectTargetHits.Load())
		}
		if res.BindingStatus != memohcli.BindingStatusUnconfirmed || owner.counts().bindLink != 0 {
			t.Fatalf("expected unconfirmed without BindLink on 3xx, got res=%+v ipc=%d", res, owner.counts().bindLink)
		}
	})

	t.Run("mismatched_workspace_id_in_bind_response_is_unconfirmed", func(t *testing.T) {
		t.Parallel()
		backend := newStaticCredBackend(func(_ context.Context, _ *workspacev1.BindWorkspaceNativeSessionRequest) (*workspacev1.BindWorkspaceNativeSessionResponse, error) {
			return &workspacev1.BindWorkspaceNativeSessionResponse{
				CredentialId: testSetupBoundID,
				WorkspaceId:  "wks_wrong_reply",
				Bound:        true,
			}, nil
		})
		srv := newUnifiedTestServer(t, backend, nil)
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:           ownercontract.ModeActive,
			Server:         srv.URL,
			Connector:      srv.URL,
			UserID:         testSetupUserID,
			TeamID:         testSetupTenantID,
			SessionID:      testSetupSessionID,
			Revision:       4,
			LocalWorkspace: newLocalWorkspaceInfo(srv.URL, false, ""),
		})

		res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
			Provider: owner,
			Target:   newSetupTarget(srv.URL),
		})
		if err == nil {
			t.Fatal("expected error for mismatched workspace_id in bind response")
		}
		if res.BindingStatus != memohcli.BindingStatusUnconfirmed || owner.counts().bindLink != 0 {
			t.Fatalf("expected unconfirmed without BindLink, got res=%+v ipc=%d", res, owner.counts().bindLink)
		}
	})
}

func TestRunSetupOwnerGuidance_RejectsPostConfirmationIdentityAndRemoteDrift(t *testing.T) {
	t.Parallel()

	t.Run("remote_access_revision_or_scope_drift_before_submission_aborts_before_bind", func(t *testing.T) {
		t.Parallel()
		var remoteAccessRev atomic.Int64
		remoteAccessRev.Store(1)
		backend := newStaticCredBackend(nil)
		backend.onGetBinding = func(_ context.Context, req *workspacev1.GetWorkspaceNativeBindingRequest) (*workspacev1.GetWorkspaceNativeBindingResponse, error) {
			return &workspacev1.GetWorkspaceNativeBindingResponse{
				Bound:          false,
				WorkspaceId:    req.GetWorkspaceId(),
				OwnerScope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
				AccessRevision: remoteAccessRev.Add(1),
			}, nil
		}
		srv := newUnifiedTestServer(t, backend, nil)
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:              ownercontract.ModeActive,
			Server:            srv.URL,
			Connector:         srv.URL,
			UserID:            testSetupUserID,
			TeamID:            testSetupTenantID,
			SessionID:         testSetupSessionID,
			Revision:          4,
			ContextGeneration: 2,
			LocalWorkspace:    newLocalWorkspaceInfo(srv.URL, false, ""),
		})
		res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
			Provider:   owner,
			Target:     newSetupTarget(srv.URL),
			HTTPClient: srv.Client(),
		})
		if err == nil {
			t.Fatal("expected drift error when remote access_revision changes before submission")
		}
		if res.Reason != memohcli.SetupOwnerReasonRevisionMismatch || res.BindingStatus == memohcli.BindingStatusBound {
			t.Fatalf("unexpected drift result: %+v (err=%v)", res, err)
		}
		if backend.bindCalls.Load() != 0 || owner.counts().bindLink != 0 {
			t.Fatalf("remote access_revision drift must abort before bind: bind=%d ipc=%d", backend.bindCalls.Load(), owner.counts().bindLink)
		}
	})
}

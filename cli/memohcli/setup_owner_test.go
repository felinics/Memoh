package memohcli_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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
	testSetupStaticID    = "wcr_static_01"
	testSetupBoundID     = "wcr_native_01"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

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
		Server:      serverURL,
		Connector:   serverURL,
		WorkspaceID: testSetupWorkspaceID,
		TenantID:    testSetupTenantID,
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

func assertNoSecretsLeaked(t *testing.T, secrets []string, res memohcli.SetupOwnerResult, err error, stdout, stderr string) {
	t.Helper()
	fields := []string{
		stdout, stderr,
		res.OwnerStatus, res.BindingStatus, res.Reason,
		res.UserID, res.TeamID, res.SessionID, res.CredentialID, res.RecoveryCommand,
	}
	if err != nil {
		fields = append(fields, err.Error())
	}
	for _, secret := range secrets {
		for _, hay := range fields {
			if strings.Contains(hay, secret) {
				t.Fatalf("secret %q leaked into output or result: %q", secret, hay)
			}
		}
	}
}

func TestRunSetupOwnerGuidance_FullSignedOutToBoundFlow(t *testing.T) {
	// Verify ambient env overrides cannot hijack the pinned Provider/Target.
	t.Setenv("MEMOH_TOKEN", "mc_pat_env_must_be_ignored")
	t.Setenv("MEMOH_PROFILE", "other-profile")
	t.Setenv("MEMOH_SERVER", "https://wrong.example.test")
	t.Setenv("MEMOH_TEAM", "tnt_wrong_env")

	const (
		secretAccessToken = "mc_tk_live_secret_access_9999"
		secretGrantLike   = "mc_enr_live_never_print_8888"
		secretMachineTok  = "mc_wk_live_secret_machine_7777"
	)

	for _, startMode := range []ownercontract.Mode{
		ownercontract.ModeSignedOut,
		ownercontract.ModeExpired,
		ownercontract.ModeRevoked,
	} {
		t.Run(string(startMode), func(t *testing.T) {
			var gotBindReq *workspacev1.BindWorkspaceNativeSessionRequest
			backend := newStaticCredBackend(func(_ context.Context, req *workspacev1.BindWorkspaceNativeSessionRequest) (*workspacev1.BindWorkspaceNativeSessionResponse, error) {
				gotBindReq = req
				return &workspacev1.BindWorkspaceNativeSessionResponse{
					CredentialId: testSetupBoundID,
					WorkspaceId:  req.GetWorkspaceId(),
					Bound:        true,
				}, nil
			})
			srv := newUnifiedTestServer(t, backend, nil)
			owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
				Mode:           startMode,
				LocalWorkspace: newLocalWorkspaceInfo(srv.URL, false, ""),
			})

			var (
				pollCount  atomic.Int32
				gotBegin   ownercontract.LoginRequest
				gotAccess  ownercontract.AccessRequest
				gotPrompt  memohcli.SetupOwnerPrompt
				customUsed atomic.Bool
			)
			owner.loginFn = func(_ context.Context, req ownercontract.LoginRequest) (ownercontract.LoginResponse, error) {
				switch req.Action {
				case ownercontract.LoginActionBegin:
					gotBegin = req
					return ownercontract.LoginResponse{
						Status:                  "pending",
						TransactionID:           "tx_setup_happy",
						UserCode:                "MEMO-1234",
						VerificationURI:         srv.URL + "/device?mode=native",
						VerificationURIComplete: srv.URL + "/device?mode=native&user_code=MEMO-1234",
						IntervalSeconds:         5,
						ExpiresAt:               new(time.Now().Add(time.Minute)),
					}, nil
				case ownercontract.LoginActionPoll:
					switch pollCount.Add(1) {
					case 1:
						return ownercontract.LoginResponse{Status: "pending", TransactionID: req.TransactionID}, nil
					case 2:
						return ownercontract.LoginResponse{Status: "slow_down", TransactionID: req.TransactionID}, nil
					default:
						owner.setStatus(ownercontract.StatusResponse{
							Mode:           ownercontract.ModeActive,
							Server:         srv.URL,
							Connector:      srv.URL,
							UserID:         testSetupUserID,
							TeamID:         testSetupTenantID,
							SessionID:      testSetupSessionID,
							Revision:       9,
							LocalWorkspace: newLocalWorkspaceInfo(srv.URL, false, ""),
						})
						return ownercontract.LoginResponse{
							Status:        "approved",
							TransactionID: req.TransactionID,
							Context: &ownercontract.AuthContext{
								Server:    srv.URL,
								Connector: srv.URL,
								UserID:    testSetupUserID,
								TeamID:    testSetupTenantID,
								SessionID: testSetupSessionID,
								Revision:  9,
							},
						}, nil
					}
				default:
					t.Fatalf("unexpected login action %q", req.Action)
					return ownercontract.LoginResponse{}, nil
				}
			}
			owner.accessFn = func(_ context.Context, req ownercontract.AccessRequest) (ownercontract.AccessResponse, error) {
				gotAccess = req
				return ownercontract.AccessResponse{
					BaseURL:          srv.URL,
					ConnectorBaseURL: srv.URL,
					UserID:           testSetupUserID,
					TeamID:           testSetupTenantID,
					SessionID:        testSetupSessionID,
					Revision:         9,
					LeaseID:          "lease_setup_1",
					AccessToken:      secretAccessToken,
					ExpiresAt:        time.Now().Add(time.Minute),
				}, nil
			}

			baseTransport := srv.Client().Transport
			customClient := &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					customUsed.Store(true)
					return baseTransport.RoundTrip(r)
				}),
			}

			var stdout, stderr bytes.Buffer
			res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
				Provider:   owner,
				Target:     newSetupTarget(srv.URL),
				HTTPClient: customClient,
				Stdout:     &stdout,
				Stderr:     &stderr,
				Confirm: func(p memohcli.SetupOwnerPrompt) (bool, error) {
					gotPrompt = p
					return true, nil
				},
				PollIntervalFloor: time.Millisecond,
			})
			if err != nil {
				t.Fatalf("RunSetupOwnerGuidance error = %v, res = %+v", err, res)
			}
			if res.OwnerStatus != memohcli.OwnerStatusSignedIn ||
				res.BindingStatus != memohcli.BindingStatusBound ||
				res.Reason != "" ||
				res.UserID != testSetupUserID ||
				res.TeamID != testSetupTenantID ||
				res.SessionID != testSetupSessionID ||
				res.CredentialID != testSetupBoundID ||
				res.Interrupted {
				t.Fatalf("unexpected SetupOwnerResult: %+v", res)
			}
			if gotPrompt.Kind != memohcli.PromptLoginAndBind ||
				gotPrompt.Server != srv.URL ||
				gotPrompt.WorkspaceID != testSetupWorkspaceID ||
				gotPrompt.TenantID != testSetupTenantID {
				t.Fatalf("unexpected Confirm prompt: %+v", gotPrompt)
			}
			wantClientName := "Memoh setup: bind " + testSetupWorkspaceID + " to " + testSetupTenantID
			if gotBegin.ClientName != wantClientName || len(gotBegin.ClientName) > 120 {
				t.Fatalf("ClientName = %q, want %q", gotBegin.ClientName, wantClientName)
			}
			if gotAccess.ExpectedRevision == nil || *gotAccess.ExpectedRevision != 9 {
				t.Fatalf("Access ExpectedRevision = %v, want 9", gotAccess.ExpectedRevision)
			}
			if gotBindReq == nil ||
				gotBindReq.GetWorkspaceId() != testSetupWorkspaceID ||
				gotBindReq.GetExpectedCredentialId() != "" ||
				gotBindReq.GetNativeSessionId() != testSetupSessionID ||
				gotBindReq.ExpectedAccessRevision == nil ||
				gotBindReq.GetExpectedAccessRevision() != 0 ||
				gotBindReq.GetExpectedOwnerScope() != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER {
				t.Fatalf("unexpected BindWorkspaceNativeSessionRequest: %+v", gotBindReq)
			}
			if !customUsed.Load() {
				t.Fatal("expected injected HTTPClient to be used for bind RPCs")
			}
			if backend.getBindCalls.Load() != 1 || backend.bindCalls.Load() != 1 || owner.counts().bindLink != 1 {
				t.Fatalf("unexpected call counts: getBind=%d bind=%d bindLink=%d",
					backend.getBindCalls.Load(), backend.bindCalls.Load(), owner.counts().bindLink)
			}
			reqs := backend.recorded()
			if len(reqs) != 3 || reqs[0].Auth != "Bearer "+secretAccessToken || reqs[2].Tenant != testSetupTenantID {
				t.Fatalf("unexpected backend requests: %+v", reqs)
			}
			if !strings.Contains(stderr.String(), "MEMO-1234") ||
				!strings.Contains(stderr.String(), srv.URL+"/device?mode=native&user_code=MEMO-1234") {
				t.Fatalf("expected verification URL and user code in stderr, got: %q", stderr.String())
			}
			assertNoSecretsLeaked(t, []string{secretAccessToken, secretGrantLike, secretMachineTok, "mc_pat_env_must_be_ignored"}, res, err, stdout.String(), stderr.String())
		})
	}
}

func TestRunSetupOwnerGuidance_DeclineCancelDeniedAndTimeout(t *testing.T) {
	t.Parallel()

	t.Run("confirm_outcome_classification_strict_order", func(t *testing.T) {
		t.Parallel()
		const server = "https://api.example.test"
		const secretErrText = "mc_enr_secret_tty_error_must_not_leak"
		cases := []struct {
			name            string
			activeSession   bool
			ctxMutate       func(context.Context) (context.Context, context.CancelFunc)
			confirm         func(memohcli.SetupOwnerPrompt) (bool, error)
			wantReason      string
			wantErr         bool
			wantErrTarget   error
			wantInterrupted bool
		}{
			{
				name:       "signed_out_declined",
				confirm:    func(memohcli.SetupOwnerPrompt) (bool, error) { return false, nil },
				wantReason: memohcli.SetupOwnerReasonDeclined,
			},
			{
				name:       "signed_out_nil_confirm_is_tty_error",
				confirm:    nil,
				wantReason: memohcli.SetupOwnerReasonTTYError,
				wantErr:    true,
			},
			{
				name:            "signed_out_canceled",
				confirm:         func(memohcli.SetupOwnerPrompt) (bool, error) { return false, context.Canceled },
				wantReason:      memohcli.SetupOwnerReasonCanceled,
				wantErr:         true,
				wantErrTarget:   context.Canceled,
				wantInterrupted: true,
			},
			{
				name:          "signed_out_deadline_exceeded",
				confirm:       func(memohcli.SetupOwnerPrompt) (bool, error) { return false, context.DeadlineExceeded },
				wantReason:    memohcli.SetupOwnerReasonTimeout,
				wantErr:       true,
				wantErrTarget: context.DeadlineExceeded,
			},
			{
				name:          "signed_out_eof",
				confirm:       func(memohcli.SetupOwnerPrompt) (bool, error) { return false, io.EOF },
				wantReason:    memohcli.SetupOwnerReasonEOF,
				wantErr:       true,
				wantErrTarget: io.EOF,
			},
			{
				name: "signed_out_invalid_input",
				confirm: func(memohcli.SetupOwnerPrompt) (bool, error) {
					return false, fmt.Errorf("wrapped: %w", memohcli.ErrConfirmationInvalidInput)
				},
				wantReason:    memohcli.SetupOwnerReasonInvalidInput,
				wantErr:       true,
				wantErrTarget: memohcli.ErrConfirmationInvalidInput,
			},
			{
				name:       "signed_out_other_err_is_secret_free_tty_error",
				confirm:    func(memohcli.SetupOwnerPrompt) (bool, error) { return false, errors.New(secretErrText) },
				wantReason: memohcli.SetupOwnerReasonTTYError,
				wantErr:    true,
			},
			{
				name:          "signed_in_nil_confirm_preserves_signed_in_recovery",
				activeSession: true,
				confirm:       nil,
				wantReason:    memohcli.SetupOwnerReasonTTYError,
				wantErr:       true,
			},
			{
				name:          "signed_in_eof_preserves_signed_in_recovery",
				activeSession: true,
				confirm:       func(memohcli.SetupOwnerPrompt) (bool, error) { return false, io.EOF },
				wantReason:    memohcli.SetupOwnerReasonEOF,
				wantErr:       true,
				wantErrTarget: io.EOF,
			},
			{
				name:          "signed_in_invalid_input_preserves_signed_in_recovery",
				activeSession: true,
				confirm:       func(memohcli.SetupOwnerPrompt) (bool, error) { return false, memohcli.ErrConfirmationInvalidInput },
				wantReason:    memohcli.SetupOwnerReasonInvalidInput,
				wantErr:       true,
				wantErrTarget: memohcli.ErrConfirmationInvalidInput,
			},
			{
				name:          "signed_in_tty_error_preserves_signed_in_recovery",
				activeSession: true,
				confirm:       func(memohcli.SetupOwnerPrompt) (bool, error) { return false, errors.New(secretErrText) },
				wantReason:    memohcli.SetupOwnerReasonTTYError,
				wantErr:       true,
			},
			{
				name:            "signed_in_ctx_canceled_takes_precedence_over_other_err",
				activeSession:   true,
				ctxMutate:       context.WithCancel,
				confirm:         func(memohcli.SetupOwnerPrompt) (bool, error) { return false, io.EOF },
				wantReason:      memohcli.SetupOwnerReasonCanceled,
				wantErr:         true,
				wantErrTarget:   context.Canceled,
				wantInterrupted: true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				targetServer := server
				var httpCli *http.Client
				var backend *unifiedBackend
				statusResp := ownercontract.StatusResponse{
					Mode:           ownercontract.ModeSignedOut,
					LocalWorkspace: newLocalWorkspaceInfo(server, false, ""),
				}
				wantOwnerStatus := memohcli.OwnerStatusNotSignedIn
				wantRecovery := "memoh config login --bind-workspace"
				if tc.activeSession {
					backend = newStaticCredBackend(nil)
					srv := newUnifiedTestServer(t, backend, nil)
					targetServer = srv.URL
					httpCli = srv.Client()
					statusResp = ownercontract.StatusResponse{
						Mode:           ownercontract.ModeActive,
						Server:         targetServer,
						Connector:      targetServer,
						UserID:         testSetupUserID,
						TeamID:         testSetupTenantID,
						SessionID:      testSetupSessionID,
						Revision:       4,
						LocalWorkspace: newLocalWorkspaceInfo(targetServer, false, ""),
					}
					wantOwnerStatus = memohcli.OwnerStatusSignedIn
					wantRecovery = "memoh workspace bind-session"
				}
				owner := newFakeOwnerDaemon(statusResp)
				runCtx := t.Context()
				confirmFn := tc.confirm
				if tc.ctxMutate != nil {
					var cancel context.CancelFunc
					runCtx, cancel = tc.ctxMutate(runCtx)
					defer cancel()
					origConfirm := confirmFn
					confirmFn = func(p memohcli.SetupOwnerPrompt) (bool, error) {
						cancel()
						return origConfirm(p)
					}
				}
				res, err := memohcli.RunSetupOwnerGuidance(runCtx, memohcli.SetupOwnerOptions{
					Provider:   owner,
					Target:     newSetupTarget(targetServer),
					Confirm:    confirmFn,
					HTTPClient: httpCli,
				})
				if tc.wantErr {
					if err == nil {
						t.Fatalf("expected non-nil error on %s", tc.name)
					}
					if tc.wantErrTarget != nil && !errors.Is(err, tc.wantErrTarget) {
						t.Fatalf("expected errors.Is(%v, %v) on %s", err, tc.wantErrTarget, tc.name)
					}
				} else if err != nil {
					t.Fatalf("expected nil error on %s, got %v", tc.name, err)
				}
				if res.OwnerStatus != wantOwnerStatus ||
					res.BindingStatus != memohcli.BindingStatusNotBound ||
					res.Reason != tc.wantReason ||
					res.RecoveryCommand != wantRecovery ||
					res.Interrupted != tc.wantInterrupted {
					t.Fatalf("unexpected result for %s: %+v (err=%v)", tc.name, res, err)
				}
				if owner.counts().login != 0 || owner.counts().bindLink != 0 || (backend != nil && backend.bindCalls.Load() != 0) {
					t.Fatalf("decline must not start login or bind: %+v", owner.counts())
				}
				assertNoSecretsLeaked(t, []string{secretErrText}, res, err, "", "")
			})
		}
	})

	t.Run("ctrl_c_cancels_only_own_transaction_with_detached_ctx", func(t *testing.T) {
		t.Parallel()
		const server = "https://api.example.test"
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:           ownercontract.ModeSignedOut,
			LocalWorkspace: newLocalWorkspaceInfo(server, false, ""),
		})
		var (
			mu              sync.Mutex
			canceledTxID    string
			cancelCtxActive bool
		)
		owner.loginFn = func(callCtx context.Context, req ownercontract.LoginRequest) (ownercontract.LoginResponse, error) {
			switch req.Action {
			case ownercontract.LoginActionBegin:
				return ownercontract.LoginResponse{
					Status:                  "pending",
					TransactionID:           "tx_own_cancel_1",
					UserCode:                "CANC-1111",
					VerificationURI:         "https://app.example.test/device?mode=native",
					VerificationURIComplete: "https://app.example.test/device?mode=native&user_code=CANC-1111",
					IntervalSeconds:         1,
					ExpiresAt:               new(time.Now().Add(time.Minute)),
				}, nil
			case ownercontract.LoginActionPoll:
				cancel()
				return ownercontract.LoginResponse{Status: "pending", TransactionID: req.TransactionID}, nil
			case ownercontract.LoginActionCancel:
				mu.Lock()
				canceledTxID = req.TransactionID
				cancelCtxActive = callCtx.Err() == nil
				mu.Unlock()
				return ownercontract.LoginResponse{Status: "canceled", TransactionID: req.TransactionID}, nil
			default:
				return ownercontract.LoginResponse{}, nil
			}
		}

		res, err := memohcli.RunSetupOwnerGuidance(ctx, memohcli.SetupOwnerOptions{
			Provider:          owner,
			Target:            newSetupTarget(server),
			Confirm:           func(memohcli.SetupOwnerPrompt) (bool, error) { return true, nil },
			PollIntervalFloor: time.Millisecond,
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if res.OwnerStatus != memohcli.OwnerStatusNotSignedIn ||
			res.BindingStatus != memohcli.BindingStatusNotBound ||
			res.Reason != memohcli.SetupOwnerReasonCanceled ||
			!res.Interrupted {
			t.Fatalf("unexpected canceled result: %+v", res)
		}
		mu.Lock()
		defer mu.Unlock()
		if canceledTxID != "tx_own_cancel_1" || !cancelCtxActive {
			t.Fatalf("expected detached cancel for tx_own_cancel_1, got tx=%q ctxActive=%v", canceledTxID, cancelCtxActive)
		}
		if owner.counts().logout != 0 || owner.counts().bindLink != 0 {
			t.Fatalf("must not logout or bind on cancel: %+v", owner.counts())
		}
	})

	t.Run("local_poll_timeout_distinguished_from_canceled_and_cancels_own_tx", func(t *testing.T) {
		t.Parallel()
		const server = "https://api.example.test"
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:           ownercontract.ModeSignedOut,
			LocalWorkspace: newLocalWorkspaceInfo(server, false, ""),
		})
		var (
			mu           sync.Mutex
			canceledTxID string
		)
		owner.loginFn = func(_ context.Context, req ownercontract.LoginRequest) (ownercontract.LoginResponse, error) {
			switch req.Action {
			case ownercontract.LoginActionBegin:
				return ownercontract.LoginResponse{
					Status:                  "pending",
					TransactionID:           "tx_own_timeout_1",
					UserCode:                "TIME-2222",
					VerificationURI:         "https://app.example.test/device?mode=native",
					VerificationURIComplete: "https://app.example.test/device?mode=native&user_code=TIME-2222",
					IntervalSeconds:         1,
					ExpiresAt:               new(time.Now().Add(20 * time.Millisecond)),
				}, nil
			case ownercontract.LoginActionPoll:
				return ownercontract.LoginResponse{Status: "pending", TransactionID: req.TransactionID}, nil
			case ownercontract.LoginActionCancel:
				mu.Lock()
				canceledTxID = req.TransactionID
				mu.Unlock()
				return ownercontract.LoginResponse{Status: "canceled", TransactionID: req.TransactionID}, nil
			default:
				return ownercontract.LoginResponse{}, nil
			}
		}

		res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
			Provider:          owner,
			Target:            newSetupTarget(server),
			Confirm:           func(memohcli.SetupOwnerPrompt) (bool, error) { return true, nil },
			PollIntervalFloor: 5 * time.Millisecond,
		})
		if !errors.Is(err, clikit.ErrDevicePollTimeout) || clikit.ExitCode(err) != clikit.ExitConfig {
			t.Fatalf("expected clikit.ErrDevicePollTimeout with ExitConfig, got %v (exit=%d)", err, clikit.ExitCode(err))
		}
		if res.OwnerStatus != memohcli.OwnerStatusNotSignedIn ||
			res.BindingStatus != memohcli.BindingStatusNotBound ||
			res.Reason != memohcli.SetupOwnerReasonTimeout ||
			res.Interrupted {
			t.Fatalf("unexpected timeout result: %+v", res)
		}
		mu.Lock()
		defer mu.Unlock()
		if canceledTxID != "tx_own_timeout_1" {
			t.Fatalf("expected cancel for tx_own_timeout_1, got %q", canceledTxID)
		}
	})

	t.Run("server_denied_expired_and_canceled_do_not_double_cancel", func(t *testing.T) {
		t.Parallel()
		const server = "https://api.example.test"
		for _, tc := range []struct {
			pollStatus string
			wantReason string
		}{
			{pollStatus: "denied", wantReason: memohcli.SetupOwnerReasonDenied},
			{pollStatus: "expired", wantReason: memohcli.SetupOwnerReasonExpired},
			{pollStatus: "canceled", wantReason: memohcli.SetupOwnerReasonCanceled},
		} {
			t.Run(tc.pollStatus, func(t *testing.T) {
				t.Parallel()
				owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
					Mode:           ownercontract.ModeSignedOut,
					LocalWorkspace: newLocalWorkspaceInfo(server, false, ""),
				})
				var cancelCalls atomic.Int32
				owner.loginFn = func(_ context.Context, req ownercontract.LoginRequest) (ownercontract.LoginResponse, error) {
					switch req.Action {
					case ownercontract.LoginActionBegin:
						return ownercontract.LoginResponse{
							Status:                  "pending",
							TransactionID:           "tx_srv_term",
							UserCode:                "TERM-3333",
							VerificationURI:         "https://app.example.test/device?mode=native",
							VerificationURIComplete: "https://app.example.test/device?mode=native&user_code=TERM-3333",
							ExpiresAt:               new(time.Now().Add(time.Minute)),
						}, nil
					case ownercontract.LoginActionPoll:
						return ownercontract.LoginResponse{Status: tc.pollStatus, TransactionID: req.TransactionID}, nil
					case ownercontract.LoginActionCancel:
						cancelCalls.Add(1)
						return ownercontract.LoginResponse{Status: "canceled"}, nil
					default:
						return ownercontract.LoginResponse{}, nil
					}
				}

				res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
					Provider:          owner,
					Target:            newSetupTarget(server),
					Confirm:           func(memohcli.SetupOwnerPrompt) (bool, error) { return true, nil },
					PollIntervalFloor: time.Millisecond,
				})
				if err == nil {
					t.Fatalf("expected error for server %s", tc.pollStatus)
				}
				if res.OwnerStatus != memohcli.OwnerStatusNotSignedIn ||
					res.BindingStatus != memohcli.BindingStatusNotBound ||
					res.Reason != tc.wantReason ||
					res.Interrupted {
					t.Fatalf("unexpected result for %s: %+v", tc.pollStatus, res)
				}
				if cancelCalls.Load() != 0 {
					t.Fatalf("expected zero cancel calls for server-terminated %s, got %d", tc.pollStatus, cancelCalls.Load())
				}
			})
		}
	})
}

func TestRunSetupOwnerGuidance_TeamMismatchPermissionDeniedCASAndRevisionDrift(t *testing.T) {
	t.Parallel()

	t.Run("approved_wrong_team_keeps_login_and_stops_binding", func(t *testing.T) {
		t.Parallel()
		backend := newStaticCredBackend(nil)
		srv := newUnifiedTestServer(t, backend, nil)
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:           ownercontract.ModeSignedOut,
			LocalWorkspace: newLocalWorkspaceInfo(srv.URL, false, ""),
		})
		owner.loginFn = func(_ context.Context, req ownercontract.LoginRequest) (ownercontract.LoginResponse, error) {
			if req.Action == ownercontract.LoginActionBegin {
				return ownercontract.LoginResponse{
					Status:                  "pending",
					TransactionID:           "tx_team_mismatch",
					UserCode:                "TEAM-4444",
					VerificationURI:         srv.URL + "/device?mode=native",
					VerificationURIComplete: srv.URL + "/device?mode=native&user_code=TEAM-4444",
					ExpiresAt:               new(time.Now().Add(time.Minute)),
				}, nil
			}
			owner.setStatus(ownercontract.StatusResponse{
				Mode:           ownercontract.ModeActive,
				Server:         srv.URL,
				Connector:      srv.URL,
				UserID:         testSetupUserID,
				TeamID:         "tnt_other_99",
				SessionID:      testSetupSessionID,
				Revision:       2,
				LocalWorkspace: newLocalWorkspaceInfo(srv.URL, false, ""),
			})
			return ownercontract.LoginResponse{
				Status:        "approved",
				TransactionID: req.TransactionID,
				Context: &ownercontract.AuthContext{
					Server:    srv.URL,
					Connector: srv.URL,
					UserID:    testSetupUserID,
					TeamID:    "tnt_other_99",
					SessionID: testSetupSessionID,
					Revision:  2,
				},
			}, nil
		}

		res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
			Provider:          owner,
			Target:            newSetupTarget(srv.URL),
			Confirm:           func(memohcli.SetupOwnerPrompt) (bool, error) { return true, nil },
			PollIntervalFloor: time.Millisecond,
		})
		if err != nil {
			t.Fatalf("expected nil error on post-login team mismatch, got %v", err)
		}
		wantCmd := "memoh team switch " + testSetupTenantID + " && memoh workspace bind-session"
		if res.OwnerStatus != memohcli.OwnerStatusSignedIn ||
			res.BindingStatus != memohcli.BindingStatusNotBound ||
			res.Reason != memohcli.SetupOwnerReasonTeamMismatch ||
			res.UserID != testSetupUserID ||
			res.TeamID != "tnt_other_99" ||
			res.SessionID != testSetupSessionID ||
			res.RecoveryCommand != wantCmd {
			t.Fatalf("unexpected team_mismatch result: %+v", res)
		}
		if owner.counts().logout != 0 || owner.counts().team != 0 || owner.counts().bindLink != 0 ||
			backend.getBindCalls.Load() != 0 || backend.bindCalls.Load() != 0 {
			t.Fatalf("team mismatch must preserve login with zero team switch/bind/logout: owner=%+v getBind=%d bind=%d",
				owner.counts(), backend.getBindCalls.Load(), backend.bindCalls.Load())
		}
	})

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
					Confirm:  func(memohcli.SetupOwnerPrompt) (bool, error) { return true, nil },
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
			Confirm:  func(memohcli.SetupOwnerPrompt) (bool, error) { return true, nil },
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
			Confirm:  func(memohcli.SetupOwnerPrompt) (bool, error) { return true, nil },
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

	t.Run("begin_conflict_never_cancels_foreign_transaction_and_unavailable_status", func(t *testing.T) {
		t.Parallel()
		const server = "https://api.example.test"
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:           ownercontract.ModeSignedOut,
			LocalWorkspace: newLocalWorkspaceInfo(server, false, ""),
		})
		var cancelCalls atomic.Int32
		owner.loginFn = func(_ context.Context, req ownercontract.LoginRequest) (ownercontract.LoginResponse, error) {
			if req.Action == ownercontract.LoginActionCancel {
				cancelCalls.Add(1)
			}
			return ownercontract.LoginResponse{}, ownercontract.ErrConflict
		}
		res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
			Provider: owner,
			Target:   newSetupTarget(server),
			Confirm:  func(memohcli.SetupOwnerPrompt) (bool, error) { return true, nil },
		})
		if err == nil || res.OwnerStatus != memohcli.OwnerStatusConflict ||
			res.BindingStatus != memohcli.BindingStatusNotBound ||
			res.Reason != memohcli.SetupOwnerReasonAuthorizing ||
			cancelCalls.Load() != 0 {
			t.Fatalf("unexpected begin conflict result: res=%+v err=%v cancelCalls=%d", res, err, cancelCalls.Load())
		}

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
				confirmCalled := false
				res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
					Provider: owner,
					Target:   newSetupTarget(server),
					Confirm: func(memohcli.SetupOwnerPrompt) (bool, error) {
						confirmCalled = true
						return true, nil
					},
				})
				if err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
				if res.BindingStatus != memohcli.BindingStatusNotBound || res.Reason != memohcli.SetupOwnerReasonTargetMismatch {
					t.Fatalf("unexpected result for %s: %+v", tc.name, res)
				}
				if confirmCalled || owner.counts().login != 0 || owner.counts().bindLink != 0 {
					t.Fatalf("target mismatch must stop immediately: confirm=%v counts=%+v", confirmCalled, owner.counts())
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
		confirmCalled := false
		res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
			Provider: owner,
			Target:   newSetupTarget(server),
			Confirm: func(memohcli.SetupOwnerPrompt) (bool, error) {
				confirmCalled = true
				return true, nil
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.OwnerStatus != memohcli.OwnerStatusSignedIn ||
			res.BindingStatus != memohcli.BindingStatusAlreadyBound ||
			res.CredentialID != testSetupBoundID ||
			confirmCalled || owner.counts().login != 0 || owner.counts().access != 0 || owner.counts().bindLink != 0 {
			t.Fatalf("already_bound must be read-only: res=%+v confirm=%v counts=%+v", res, confirmCalled, owner.counts())
		}
	})

	t.Run("active_unbound_requires_confirm_then_binds", func(t *testing.T) {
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

		// Decline leaves existing session intact and executes zero RPCs.
		var gotPrompt memohcli.SetupOwnerPrompt
		declinedRes, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
			Provider: owner,
			Target:   newSetupTarget(srv.URL),
			Confirm: func(p memohcli.SetupOwnerPrompt) (bool, error) {
				gotPrompt = p
				return false, nil
			},
		})
		if err != nil {
			t.Fatalf("expected nil error on bind_existing decline, got %v", err)
		}
		if gotPrompt.Kind != memohcli.PromptBindExisting ||
			gotPrompt.CurrentUserID != testSetupUserID ||
			gotPrompt.CurrentTeamID != testSetupTenantID {
			t.Fatalf("unexpected bind_existing prompt: %+v", gotPrompt)
		}
		if declinedRes.OwnerStatus != memohcli.OwnerStatusSignedIn ||
			declinedRes.BindingStatus != memohcli.BindingStatusNotBound ||
			declinedRes.Reason != memohcli.SetupOwnerReasonDeclined ||
			declinedRes.RecoveryCommand != "memoh workspace bind-session" ||
			backend.bindCalls.Load() != 0 {
			t.Fatalf("unexpected decline result: %+v", declinedRes)
		}

		// Confirm binds cleanly without re-logging in.
		boundRes, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
			Provider: owner,
			Target:   newSetupTarget(srv.URL),
			Confirm:  func(memohcli.SetupOwnerPrompt) (bool, error) { return true, nil },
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
				wantCmdPart: "memoh team switch " + testSetupTenantID + " && memoh workspace bind-session",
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
				confirmCalled := false
				res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
					Provider: owner,
					Target:   newSetupTarget(server),
					Confirm: func(memohcli.SetupOwnerPrompt) (bool, error) {
						confirmCalled = true
						return true, nil
					},
				})
				if err != nil {
					t.Fatalf("unexpected error for %s: %v", tc.name, err)
				}
				if res.OwnerStatus != tc.wantOwner ||
					res.BindingStatus != memohcli.BindingStatusNotBound ||
					res.Reason != tc.wantReason ||
					res.RecoveryCommand != tc.wantCmdPart {
					t.Fatalf("unexpected result for %s: %+v", tc.name, res)
				}
				if confirmCalled || owner.counts().login != 0 || owner.counts().access != 0 ||
					owner.counts().team != 0 || owner.counts().logout != 0 || owner.counts().bindLink != 0 {
					t.Fatalf("conflict %s must not mutate or borrow tickets: confirm=%v counts=%+v", tc.name, confirmCalled, owner.counts())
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
			Confirm:  func(memohcli.SetupOwnerPrompt) (bool, error) { return true, nil },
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
			Confirm:  func(memohcli.SetupOwnerPrompt) (bool, error) { return true, nil },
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
			Confirm:  func(memohcli.SetupOwnerPrompt) (bool, error) { return true, nil },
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
			Confirm:  func(memohcli.SetupOwnerPrompt) (bool, error) { return true, nil },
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
			Confirm:  func(memohcli.SetupOwnerPrompt) (bool, error) { return true, nil },
		})
		if err == nil {
			t.Fatal("expected error for mismatched workspace_id in bind response")
		}
		if res.BindingStatus != memohcli.BindingStatusUnconfirmed || owner.counts().bindLink != 0 {
			t.Fatalf("expected unconfirmed without BindLink, got res=%+v ipc=%d", res, owner.counts().bindLink)
		}
	})
}

func TestRunSetupOwnerGuidance_VerificationURLSecurity(t *testing.T) {
	t.Parallel()

	const code = "SAFE-5678"
	cases := []struct {
		name           string
		targetServer   string
		userCode       string
		completeURL    string
		fallbackURL    string
		wantValid      bool
		wantPrintedURL string
		mustNotContain string
	}{
		{
			name:           "https_complete_valid",
			targetServer:   "https://api.example.test",
			userCode:       code,
			completeURL:    "https://app.example.test/device?mode=native&user_code=" + code,
			fallbackURL:    "https://app.example.test/device?mode=native",
			wantValid:      true,
			wantPrintedURL: "https://app.example.test/device?mode=native&user_code=" + code,
		},
		{
			name:           "loopback_http_allowed_when_target_is_loopback_http",
			targetServer:   "http://127.0.0.1:18080",
			userCode:       code,
			completeURL:    "http://localhost:3000/device?mode=native&user_code=" + code,
			fallbackURL:    "http://127.0.0.1:3000/device?mode=native",
			wantValid:      true,
			wantPrintedURL: "http://localhost:3000/device?mode=native&user_code=" + code,
		},
		{
			name:           "ipv6_loopback_http_allowed_when_target_is_loopback_http",
			targetServer:   "http://127.0.0.1:18080",
			userCode:       code,
			completeURL:    "http://[::1]:3000/device?mode=native&user_code=" + code,
			wantValid:      true,
			wantPrintedURL: "http://[::1]:3000/device?mode=native&user_code=" + code,
		},
		{
			name:           "loopback_http_rejected_when_target_is_https",
			targetServer:   "https://api.example.test",
			userCode:       code,
			completeURL:    "http://127.0.0.1:3000/device?mode=native&user_code=" + code,
			fallbackURL:    "http://localhost:3000/device?mode=native",
			wantValid:      false,
			mustNotContain: "127.0.0.1:3000",
		},
		{
			name:           "non_loopback_http_rejected_even_when_target_is_loopback_http",
			targetServer:   "http://127.0.0.1:18080",
			userCode:       code,
			completeURL:    "http://evil.example.test/device?mode=native&user_code=" + code,
			fallbackURL:    "http://evil.example.test/device?mode=native",
			wantValid:      false,
			mustNotContain: "evil.example.test",
		},
		{
			name:           "userinfo_rejected",
			targetServer:   "https://api.example.test",
			userCode:       code,
			completeURL:    "https://user:pass@app.example.test/device?mode=native&user_code=" + code,
			fallbackURL:    "https://user@app.example.test/device?mode=native",
			wantValid:      false,
			mustNotContain: "user:pass",
		},
		{
			name:           "control_chars_and_encoded_escape_rejected",
			targetServer:   "https://api.example.test",
			userCode:       code,
			completeURL:    "https://app.example.test/device?mode=native&user_code=" + code + "\r\nX-Injected",
			fallbackURL:    "https://app.example.test/device%1b%5b31m?mode=native",
			wantValid:      false,
			mustNotContain: "X-Injected",
		},
		{
			name:           "wrong_user_code_falls_back_to_safe_verification_uri",
			targetServer:   "https://api.example.test",
			userCode:       code,
			completeURL:    "https://app.example.test/device?mode=native&user_code=WRONG-9999",
			fallbackURL:    "https://app.example.test/device?mode=native",
			wantValid:      true,
			wantPrintedURL: "https://app.example.test/device?mode=native",
			mustNotContain: "WRONG-9999",
		},
		{
			name:           "missing_mode_native_rejected",
			targetServer:   "https://api.example.test",
			userCode:       code,
			completeURL:    "https://app.example.test/device?user_code=" + code,
			fallbackURL:    "https://app.example.test/device",
			wantValid:      false,
			mustNotContain: "app.example.test",
		},
		{
			name:           "secret_marker_in_user_code_rejected",
			targetServer:   "https://api.example.test",
			userCode:       "mc_wk_live_leaked",
			completeURL:    "https://app.example.test/device?mode=native&user_code=mc_wk_live_leaked",
			fallbackURL:    "https://app.example.test/device?mode=native",
			wantValid:      false,
			mustNotContain: "mc_wk_live_leaked",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
				Mode:           ownercontract.ModeSignedOut,
				LocalWorkspace: newLocalWorkspaceInfo(tc.targetServer, false, ""),
			})
			var (
				mu           sync.Mutex
				canceledTxID string
			)
			owner.loginFn = func(_ context.Context, req ownercontract.LoginRequest) (ownercontract.LoginResponse, error) {
				switch req.Action {
				case ownercontract.LoginActionBegin:
					return ownercontract.LoginResponse{
						Status:                  "pending",
						TransactionID:           "tx_verify_check",
						UserCode:                tc.userCode,
						VerificationURI:         tc.fallbackURL,
						VerificationURIComplete: tc.completeURL,
						ExpiresAt:               new(time.Now().Add(time.Minute)),
					}, nil
				case ownercontract.LoginActionPoll:
					return ownercontract.LoginResponse{Status: "denied", TransactionID: req.TransactionID}, nil
				case ownercontract.LoginActionCancel:
					mu.Lock()
					canceledTxID = req.TransactionID
					mu.Unlock()
					return ownercontract.LoginResponse{Status: "canceled", TransactionID: req.TransactionID}, nil
				default:
					return ownercontract.LoginResponse{}, nil
				}
			}

			var stdout, stderr bytes.Buffer
			res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
				Provider:          owner,
				Target:            newSetupTarget(tc.targetServer),
				Confirm:           func(memohcli.SetupOwnerPrompt) (bool, error) { return true, nil },
				Stdout:            &stdout,
				Stderr:            &stderr,
				PollIntervalFloor: time.Millisecond,
			})
			if err == nil {
				t.Fatal("expected terminal error from denied poll or invalid URL")
			}
			mu.Lock()
			gotCancel := canceledTxID
			mu.Unlock()
			if tc.wantValid {
				if res.Reason != memohcli.SetupOwnerReasonDenied {
					t.Fatalf("expected URL to pass and reach poll denied, got res=%+v err=%v", res, err)
				}
				if !strings.Contains(stderr.String(), tc.wantPrintedURL) || !strings.Contains(stderr.String(), tc.userCode) {
					t.Fatalf("expected printed URL %q and code %q in stderr=%q", tc.wantPrintedURL, tc.userCode, stderr.String())
				}
				if gotCancel != "" {
					t.Fatalf("valid URL must not trigger invalid-URL cancel, got %q", gotCancel)
				}
			} else {
				if res.OwnerStatus != memohcli.OwnerStatusNotSignedIn ||
					res.BindingStatus != memohcli.BindingStatusNotBound ||
					res.Reason != memohcli.SetupOwnerReasonInvalidVerificationURL {
					t.Fatalf("expected invalid_verification_url, got res=%+v err=%v", res, err)
				}
				if gotCancel != "tx_verify_check" {
					t.Fatalf("invalid URL must cancel tx_verify_check, got %q", gotCancel)
				}
			}
			if tc.mustNotContain != "" {
				if strings.Contains(stdout.String(), tc.mustNotContain) || strings.Contains(stderr.String(), tc.mustNotContain) {
					t.Fatalf("untrusted fragment %q leaked into output: stdout=%q stderr=%q",
						tc.mustNotContain, stdout.String(), stderr.String())
				}
			}
		})
	}
}

func TestRunSetupOwnerGuidance_RejectsPostConfirmationIdentityAndRemoteDrift(t *testing.T) {
	t.Parallel()

	t.Run("session_switch_during_confirmation_aborts_before_bind", func(t *testing.T) {
		t.Parallel()
		backend := newStaticCredBackend(nil)
		srv := newUnifiedTestServer(t, backend, nil)
		owner := newFakeOwnerDaemon(ownercontract.StatusResponse{
			Mode:              ownercontract.ModeActive,
			Server:            srv.URL,
			Connector:         srv.URL,
			UserID:            testSetupUserID,
			TeamID:            testSetupTenantID,
			SessionID:         "ses_before_confirm",
			Revision:          4,
			ContextGeneration: 2,
			LocalWorkspace:    newLocalWorkspaceInfo(srv.URL, false, ""),
		})
		res, err := memohcli.RunSetupOwnerGuidance(t.Context(), memohcli.SetupOwnerOptions{
			Provider:   owner,
			Target:     newSetupTarget(srv.URL),
			HTTPClient: srv.Client(),
			Confirm: func(memohcli.SetupOwnerPrompt) (bool, error) {
				// Simulate logout + re-login as a different user/session during confirmation.
				owner.setStatus(ownercontract.StatusResponse{
					Mode:              ownercontract.ModeActive,
					Server:            srv.URL,
					Connector:         srv.URL,
					UserID:            "usr_other_99",
					TeamID:            testSetupTenantID,
					SessionID:         "ses_after_confirm",
					Revision:          9,
					ContextGeneration: 5,
					LocalWorkspace:    newLocalWorkspaceInfo(srv.URL, false, ""),
				})
				return true, nil
			},
		})
		if err == nil {
			t.Fatal("expected drift error when session changes during confirmation")
		}
		if res.Reason != memohcli.SetupOwnerReasonRevisionMismatch || res.BindingStatus == memohcli.BindingStatusBound {
			t.Fatalf("unexpected drift result: %+v (err=%v)", res, err)
		}
		if backend.bindCalls.Load() != 0 || owner.counts().bindLink != 0 {
			t.Fatalf("session drift must abort before remote bind or local BindLink: bind=%d ipc=%d", backend.bindCalls.Load(), owner.counts().bindLink)
		}
	})

	t.Run("remote_access_revision_or_scope_drift_during_confirmation_aborts_before_bind", func(t *testing.T) {
		t.Parallel()
		var remoteAccessRev atomic.Int64
		remoteAccessRev.Store(1)
		backend := newStaticCredBackend(nil)
		backend.onGetBinding = func(_ context.Context, req *workspacev1.GetWorkspaceNativeBindingRequest) (*workspacev1.GetWorkspaceNativeBindingResponse, error) {
			return &workspacev1.GetWorkspaceNativeBindingResponse{
				Bound:          false,
				WorkspaceId:    req.GetWorkspaceId(),
				OwnerScope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
				AccessRevision: remoteAccessRev.Load(),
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
			Confirm: func(memohcli.SetupOwnerPrompt) (bool, error) {
				// Simulate remote authorization revision bumping while user reads prompt.
				remoteAccessRev.Store(2)
				return true, nil
			},
		})
		if err == nil {
			t.Fatal("expected drift error when remote access_revision changes during confirmation")
		}
		if res.Reason != memohcli.SetupOwnerReasonRevisionMismatch || res.BindingStatus == memohcli.BindingStatusBound {
			t.Fatalf("unexpected drift result: %+v (err=%v)", res, err)
		}
		if backend.bindCalls.Load() != 0 || owner.counts().bindLink != 0 {
			t.Fatalf("remote access_revision drift must abort before bind: bind=%d ipc=%d", backend.bindCalls.Load(), owner.counts().bindLink)
		}
	})
}

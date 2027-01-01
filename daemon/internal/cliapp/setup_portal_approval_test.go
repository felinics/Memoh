package cliapp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	connectrpc "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/cli/portalenrollment"
	"github.com/felinics/memoh/v2/daemon/internal/ownerauth"
	"github.com/felinics/memoh/v2/daemon/owneripc"
)

const approvalTestServer = "https://api.example.test"

// Only the listed RPCs are available. Calling a promoted method on the nil
// client fails the test rather than silently accepting a protocol fallback.
type approvalTestClient struct {
	workspacev1connect.WorkspacePairingServiceClient
	t         *testing.T
	calls     []string
	request   *workspacev1.RedeemPortalEnrollmentRequest
	proof     string
	receipt   *workspacev1.RedeemPortalEnrollmentResponse
	redeemErr error
	polls     []func() (*workspacev1.GetPortalEnrollmentProgressResponse, error)
}

type approvalBrokenOutput struct{}

// Machine-phase tests start after the operator confirmed the active session.
func withTestSession(p pairing) pairing {
	p.authorization = &setupAuthorization{sessionID: "ses_example", teamID: testTeamID}
	return p
}

func (i *installation) setup(ctx context.Context, p pairing, stdin *os.File, out, diagnostics io.Writer) error {
	_, err := i.setupMachine(ctx, p, stdin, out, diagnostics)
	return err
}

func (i *installation) setupMachine(ctx context.Context, p pairing, stdin *os.File, out, diagnostics io.Writer) (setupMachineOutcome, error) {
	active, outcome, err := i.setupMachineReopen(ctx, withTestSession(p), stdin, out, diagnostics)
	if active != nil && active != i {
		active.close()
	}
	return outcome, err
}

func TestCheckEnrollmentEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name string
		tty  bool
		env  map[string]string
		want string
	}{
		{"interactive", true, nil, ""},
		{"ssh with piped code", true, map[string]string{"SSH_TTY": "/dev/pts/1"}, ""},
		{"no controlling tty", false, nil, "interactive controlling terminal"},
		{"ci", true, map[string]string{"CI": "true"}, "interactive controlling terminal"},
		{"no input", true, map[string]string{"MEMOH_NO_INPUT": "1"}, "interactive controlling terminal"},
		{"no profile", true, map[string]string{"MEMOH_NO_PROFILE": "1"}, "interactive controlling terminal"},
		{"managed socket", true, map[string]string{toolipc.SocketEnv: ""}, "interactive controlling terminal"},
		{"managed execution", true, map[string]string{toolipc.ExecutionIDEnv: "execution"}, "interactive controlling terminal"},
		{"token", true, map[string]string{"MEMOH_TOKEN": "private-value"}, "MEMOH_TOKEN"},
		{"profile", true, map[string]string{"MEMOH_PROFILE": "private-value"}, "MEMOH_PROFILE"},
		{"team", true, map[string]string{"MEMOH_TEAM": "private-value"}, "MEMOH_TEAM"},
		{"other origin", true, map[string]string{"MEMOH_SERVER": "https://other.test"}, "MEMOH_SERVER"},
		{"invalid server", true, map[string]string{"MEMOH_SERVER": "not a URL"}, "MEMOH_SERVER"},
		{"same origin", true, map[string]string{"MEMOH_SERVER": approvalTestServer + "/"}, ""},
		{"inactive overrides", true, map[string]string{"CI": "false", "MEMOH_NO_INPUT": "0", "MEMOH_TOKEN": " ", "MEMOH_TEAM": "", "MEMOH_PROFILE": ""}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookup := func(k string) (string, bool) { v, ok := tc.env[k]; return v, ok }
			err := checkEnrollmentEnvironment(approvalTestServer, lookup, func() bool { return tc.tty })
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || clikit.ExitCode(err) != clikit.ExitConfig || !strings.Contains(err.Error(), tc.want) ||
				!strings.Contains(err.Error(), "code was not used") || strings.Contains(err.Error(), "private-value") {
				t.Fatalf("expected a safe pre-consumption refusal naming %q, got %v", tc.want, err)
			}
		})
	}
}

func TestAuthorizeSetup(t *testing.T) {
	r := registration{Server: approvalTestServer}
	summary := replacementSummary{
		NewScope: "personal", NewServer: r.Server, NewConnector: "https://connector.example.test",
		NewWorkdir: "/project", NewHosting: "systemd",
	}
	active := ownerBindingSnapshot{
		mode: owneripc.ModeActive, server: "https://API.example.test/", sessionID: "ses_example",
		userID: "usr_example", teamID: testTeamID, hasState: true,
	}
	for _, portal := range []bool{false, true} {
		for _, replace := range []bool{false, true} {
			t.Run(fmt.Sprintf("portal=%t/replace=%t", portal, replace), func(t *testing.T) {
				for _, mode := range []owneripc.Mode{"", owneripc.ModeSignedOut, owneripc.ModeExpired, owneripc.ModeRevoked, owneripc.ModeActive} {
					t.Run("mode="+string(mode), func(t *testing.T) {
						snap := active
						snap.mode = mode
						if mode == "" {
							snap = ownerBindingSnapshot{}
						}
						reuse := mode == owneripc.ModeActive
						calls := 0
						auth, err := authorizeSetup(t.Context(), portal, snap, r, summary, replace, func(_ context.Context, q confirmationPrompt) (bool, error) {
							calls++
							want := "Connect this workspace? [Y/n]: "
							if reuse {
								want = "Reuse this account and team? [y/N]: "
							}
							if q.questionLine() != want || q.DefaultYes == reuse || strings.Contains(q.Body, active.sessionID) {
								t.Fatalf("incorrect confirmation: %q", q.questionLine())
							}
							for _, field := range []string{"Account: " + active.userID, "Team: " + active.teamID} {
								if strings.Contains(q.Body, field) != reuse {
									t.Fatalf("incorrect account disclosure for %q", field)
								}
							}
							for _, field := range []string{"New registration target:", summary.NewServer, summary.NewConnector, summary.NewWorkdir, summary.NewHosting} {
								if strings.Contains(q.Body, field) == replace {
									t.Fatalf("incorrect target disclosure for %q", field)
								}
							}
							return true, nil
						})
						if !portal && !reuse {
							if auth != nil || calls != 0 || err == nil || clikit.ExitCode(err) != clikit.ExitConfig ||
								!strings.Contains(err.Error(), "code was not used") || !strings.Contains(err.Error(), "1.5 Web") ||
								!strings.Contains(err.Error(), "Settings > Workspaces") || strings.Contains(err.Error(), "config login") {
								t.Fatalf("legacy enrollment should stop before prompting: calls=%d err=%v", calls, err)
							}
							return
						}
						wantCalls, wantAuth := 1, setupAuthorization{}
						if reuse {
							wantAuth = setupAuthorization{sessionID: active.sessionID, teamID: active.teamID}
						} else if replace {
							wantCalls = 0
						}
						if err != nil || auth == nil || *auth != wantAuth || calls != wantCalls {
							t.Fatalf("unexpected authorization or prompt count: calls=%d want=%d err=%v", calls, wantCalls, err)
						}
					})
				}
				for name, change := range map[string]func(*ownerBindingSnapshot){
					"other origin":    func(s *ownerBindingSnapshot) { s.server = "https://other.test" },
					"missing session": func(s *ownerBindingSnapshot) { s.sessionID = "" },
					"missing account": func(s *ownerBindingSnapshot) { s.userID = "" },
					"missing team":    func(s *ownerBindingSnapshot) { s.teamID = "" },
					"authorizing":     func(s *ownerBindingSnapshot) { s.mode = owneripc.ModeAuthorizing },
					"revoking":        func(s *ownerBindingSnapshot) { s.mode = owneripc.ModeRevoking },
					"unknown":         func(s *ownerBindingSnapshot) { s.mode = "unknown" },
				} {
					t.Run(name, func(t *testing.T) {
						snap := active
						change(&snap)
						auth, err := authorizeSetup(t.Context(), portal, snap, r, summary, replace, func(context.Context, confirmationPrompt) (bool, error) {
							t.Fatal("prompted despite incompatible owner state")
							return false, nil
						})
						if auth != nil || err == nil || clikit.ExitCode(err) != clikit.ExitConfig || !strings.Contains(err.Error(), "code was not used") {
							t.Fatalf("expected pre-consumption refusal: %v", err)
						}
					})
				}
			})
		}
	}
}

func TestAuthorizeSetupPromptFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		wantCode int
	}{
		{"decline", nil, clikit.ExitConfig},
		{"lost terminal", errNoControllingTerminal, clikit.ExitConfig},
		{"ctrl-c", context.Canceled, exitCodeInterrupted},
		{"invalid", memohcli.ErrConfirmationInvalidInput, clikit.ExitDataErr},
		{"closed", io.EOF, 0},
		{"timeout", context.DeadlineExceeded, 0},
		{"terminal failure", errTTYIO, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, snap := range []ownerBindingSnapshot{
				{mode: owneripc.ModeSignedOut},
				{mode: owneripc.ModeActive, server: approvalTestServer, sessionID: "ses_example", userID: "usr_example", teamID: testTeamID},
			} {
				calls := 0
				auth, err := authorizeSetup(t.Context(), true, snap, registration{Server: approvalTestServer}, replacementSummary{}, false,
					func(context.Context, confirmationPrompt) (bool, error) { calls++; return false, tc.err })
				if auth != nil || err == nil || calls != 1 || (tc.wantCode != 0 && clikit.ExitCode(err) != tc.wantCode) {
					t.Fatalf("unexpected prompt failure for mode %s: calls=%d err=%v", snap.mode, calls, err)
				}
				if tc.err == nil && !strings.Contains(err.Error(), "declined; the code was not used") {
					t.Fatalf("missing decline reason: %v", err)
				}
				if tc.err != nil && !errors.Is(tc.err, errNoControllingTerminal) && !errors.Is(err, tc.err) {
					t.Fatalf("lost prompt error: %v", err)
				}
			}
		})
	}
}

func (c *approvalTestClient) RedeemPortalEnrollment(_ context.Context, req *workspacev1.RedeemPortalEnrollmentRequest) (*workspacev1.RedeemPortalEnrollmentResponse, error) {
	c.t.Helper()
	if len(c.calls) != 0 || !proto.Equal(req, c.request) {
		c.t.Fatal("replayed or modified portal redemption")
	}
	c.calls = append(c.calls, "redeem")
	return c.receipt, c.redeemErr
}

func (c *approvalTestClient) GetPortalEnrollmentProgress(_ context.Context, req *workspacev1.GetPortalEnrollmentProgressRequest) (*workspacev1.GetPortalEnrollmentProgressResponse, error) {
	c.t.Helper()
	if req.GetAttemptId() != c.request.GetAttemptId() || req.GetPollProof() != c.proof || len(c.polls) == 0 {
		c.t.Fatal("unexpected poll or wrong attempt/proof")
	}
	c.calls = append(c.calls, "progress")
	next := c.polls[0]
	c.polls = c.polls[1:]
	return next()
}

func (c *approvalTestClient) CancelPortalEnrollmentByProof(ctx context.Context, req *workspacev1.CancelPortalEnrollmentByProofRequest) (*workspacev1.CancelPortalEnrollmentByProofResponse, error) {
	c.t.Helper()
	if _, bounded := ctx.Deadline(); !bounded || ctx.Err() != nil || req.GetAttemptId() != c.request.GetAttemptId() || req.GetPollProof() != c.proof {
		c.t.Fatal("cancellation requires a live bounded context and the original attempt/proof")
	}
	c.calls = append(c.calls, "cancel")
	return &workspacev1.CancelPortalEnrollmentByProofResponse{}, nil
}

func TestSetupEnrollmentProtocolSelection(t *testing.T) {
	token, _, _, err := portalenrollment.GenerateToken(testPairEnv)
	if err != nil {
		t.Fatal(err)
	}
	portal, err := parseEnrollmentCode(token)
	if err != nil || !portal.portal || portal.environment != testPairEnv {
		t.Fatal("portal code did not select the portal protocol")
	}
	legacy, err := parseEnrollmentCode(enrollmentToken(t))
	if err != nil || legacy.portal || legacy.environment != testPairEnv {
		t.Fatal("legacy code did not select the ordinary protocol")
	}
	for _, raw := range []string{token + "x", "mc_penr_", strings.Replace(token, "mc_penr_", "mc_enr_", 1)} {
		if _, err := parseEnrollmentCode(raw); err == nil {
			t.Fatal("accepted malformed or relabeled portal code")
		}
	}
	scope := workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER
	attempt := newAttemptID()
	server := &fakePairingServer{onRedeem: func(req *workspacev1.RedeemWorkspaceEnrollmentRequest) (*workspacev1.RedeemWorkspaceEnrollmentResponse, error) {
		if req.GetExpectedTenantId() != testTeamID || req.GetToken() != legacy.raw || req.GetAttemptId() != attempt || req.GetOwnerScope() != scope {
			t.Fatal("ordinary redemption lost the confirmed team or attempt")
		}
		return &workspacev1.RedeemWorkspaceEnrollmentResponse{WorkspaceId: testWorkspace, TenantId: testTeamID, AttemptId: attempt, OwnerScope: scope}, nil
	}}
	if _, err := portal.redeem(t.Context(), server, "host", scope, attempt, testTeamID); err == nil || server.calls.Load() != 0 {
		t.Fatal("portal code reached ordinary redemption")
	}
	if _, err := legacy.redeem(t.Context(), server, "host", scope, attempt, ""); err == nil || server.calls.Load() != 0 {
		t.Fatal("ordinary code was consumed without a confirmed team")
	}
	if _, err := legacy.redeem(t.Context(), server, "host", scope, attempt, testTeamID); err != nil || server.calls.Load() != 1 {
		t.Fatalf("ordinary redemption: calls=%d err=%v", server.calls.Load(), err)
	}
}

func newApprovalTestAttempt(t *testing.T, reuse bool) (*portalSetup, *approvalTestClient, portalenrollment.SASInput) {
	t.Helper()
	mode, scope := portalNew, workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER
	wireMode := workspacev1.PortalSessionMode_PORTAL_SESSION_MODE_NEW_SESSION
	session := ""
	if reuse {
		mode, scope = portalReuse, workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT
		wireMode = workspacev1.PortalSessionMode_PORTAL_SESSION_MODE_REUSE_SESSION
		session = "ses_example"
	}
	claim, err := ownerauth.NewPortalClaimSession(t.TempDir(), approvalTestServer, "", scope)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(claim.Close)
	challenge, err := base64.RawURLEncoding.DecodeString(claim.CodeChallenge())
	if err != nil || len(challenge) != 32 {
		t.Fatal("invalid claim challenge")
	}
	attempt := uuid.NewV4()
	input := portalenrollment.SASInput{
		Environment: testPairEnv, AttemptID: attempt, OwnerScope: scopeString(scope),
		SessionMode: mode, CodeChallengeSHA256: [32]byte(challenge),
	}
	client := &approvalTestClient{t: t, proof: claim.PollProof(), request: &workspacev1.RedeemPortalEnrollmentRequest{
		Token: "mc_penr_test_sentinel", AttemptId: attempt.String(), CodeChallenge: claim.CodeChallenge(),
		PollProofSha256: claim.PollProofSHA256(), OwnerScope: scope, SessionMode: wireMode, ExpectedReuseSessionId: session,
		DeviceName: "Studio", Hostname: "host", Workdir: "/project",
	}}
	setup := &portalSetup{client: client, claim: claim, sas: input, staged: setupReplacementRecord{AttemptID: attempt.String()}}
	input.TenantID, input.EnrollmentID, input.ReservedWorkspaceID = testTeamID, "wen_01j9bjq7rkf0tbgt3a5c7w2ncd", testWorkspace
	client.receipt = &workspacev1.RedeemPortalEnrollmentResponse{
		ApprovalExpiresAt: timestamppb.New(time.Now().Add(10 * time.Minute)),
		TenantId:          input.TenantID, EnrollmentId: input.EnrollmentID, ReservedWorkspaceId: input.ReservedWorkspaceID,
		OwnerScope: scope, SessionMode: wireMode, VerificationFingerprint: portalenrollment.Fingerprint(input),
	}
	return setup, client, input
}

func (c *approvalTestClient) progress(state workspacev1.PortalEnrollmentState) *workspacev1.GetPortalEnrollmentProgressResponse {
	r := c.receipt
	return &workspacev1.GetPortalEnrollmentProgressResponse{
		ApprovalExpiresAt: r.GetApprovalExpiresAt(), ClaimExpiresAt: timestamppb.New(time.Now().Add(2 * time.Minute)),
		State: state, TenantId: r.GetTenantId(), EnrollmentId: r.GetEnrollmentId(), ReservedWorkspaceId: r.GetReservedWorkspaceId(),
		OwnerScope: r.GetOwnerScope(), SessionMode: r.GetSessionMode(), VerificationFingerprint: r.GetVerificationFingerprint(),
	}
}

func (c *approvalTestClient) poll(res *workspacev1.GetPortalEnrollmentProgressResponse, err error) {
	c.polls = append(c.polls, func() (*workspacev1.GetPortalEnrollmentProgressResponse, error) { return res, err })
}

func (c *approvalTestClient) await(ctx context.Context, a *portalSetup, out io.Writer, wantCalls string) error {
	c.t.Helper()
	req := proto.CloneOf(c.request)
	err := a.awaitApproval(ctx, req, out)
	if got := strings.Join(c.calls, " "); got != wantCalls || len(c.polls) != 0 {
		c.t.Fatalf("RPCs = %q, want %q, remaining polls=%d", got, wantCalls, len(c.polls))
	}
	if req.GetToken() != "" {
		c.t.Fatal("one-time token retained after redemption")
	}
	text := fmt.Sprint(err)
	if buf, ok := out.(*strings.Builder); ok {
		text += buf.String()
	}
	for _, forbidden := range []string{"mc_penr_", c.proof, c.request.GetCodeChallenge(), "ses_example", "/device", "config login", "Standby", "Installation complete"} {
		if strings.Contains(text, forbidden) {
			c.t.Fatal("approval disclosed private data or offered a fallback")
		}
	}
	return err
}

func TestAwaitApprovalSingleRedemption(t *testing.T) {
	for _, tc := range []struct {
		name               string
		reuse, lost, retry bool
	}{
		{"new", false, false, false},
		{"reuse", true, false, false},
		{"lost response", false, true, false},
		{"lost response and transient poll failure", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, c, want := newApprovalTestAttempt(t, tc.reuse)
				pending, approved := c.progress(portalAwaiting), c.progress(portalApproved)
				calls := "redeem"
				if tc.lost {
					c.receipt, c.redeemErr = nil, connectrpc.NewError(connectrpc.CodeUnavailable, "lost response")
				}
				if tc.retry {
					c.poll(nil, connectrpc.NewError(connectrpc.CodeDeadlineExceeded, "try again"))
					calls += " progress"
				}
				if !tc.lost || tc.retry {
					c.poll(pending, nil)
					calls += " progress"
				}
				c.poll(approved, nil)
				var out strings.Builder
				if err := c.await(t.Context(), a, &out, calls+" progress"); err != nil || a.sas != want {
					t.Fatalf("approval failed or did not pin the complete receipt: %v", err)
				}
				for _, field := range []string{"Device: Studio (host)", "Directory: /project", "Verification fingerprint: " + approved.GetVerificationFingerprint(), "original 1.5 Web dialog", "Click Approve only if they match."} {
					if strings.Count(out.String(), field) != 1 {
						t.Fatalf("expected one display of %q", field)
					}
				}
			})
		})
	}
}

func TestAwaitApprovalTerminalStates(t *testing.T) {
	for _, tc := range []struct {
		state workspacev1.PortalEnrollmentState
		want  string
	}{
		{workspacev1.PortalEnrollmentState_PORTAL_ENROLLMENT_STATE_DENIED, "portal approval denied"},
		{workspacev1.PortalEnrollmentState_PORTAL_ENROLLMENT_STATE_CANCELED, "portal approval canceled"},
		{workspacev1.PortalEnrollmentState_PORTAL_ENROLLMENT_STATE_EXPIRED, "portal approval expired"},
		{portalClaimed, "unexpected portal enrollment state"},
		{0, "unexpected portal enrollment state"},
	} {
		t.Run(tc.state.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, c, _ := newApprovalTestAttempt(t, false)
				c.poll(&workspacev1.GetPortalEnrollmentProgressResponse{State: tc.state}, nil)
				var out strings.Builder
				err := c.await(t.Context(), a, &out, "redeem progress")
				if err == nil || clikit.ExitCode(err) != clikit.ExitConfig || !strings.Contains(err.Error(), tc.want) ||
					strings.Count(out.String(), "Verification fingerprint:") != 1 {
					t.Fatalf("expected %q after displaying the receipt, got %v", tc.want, err)
				}
			})
		})
	}
}

func TestAwaitApprovalRejectsUnverifiedReceipt(t *testing.T) {
	for name, mutate := range map[string]func(*workspacev1.RedeemPortalEnrollmentResponse, *portalenrollment.SASInput){
		"wrong challenge": func(_ *workspacev1.RedeemPortalEnrollmentResponse, s *portalenrollment.SASInput) {
			s.CodeChallengeSHA256[0] ^= 1
		},
		"wrong environment": func(_ *workspacev1.RedeemPortalEnrollmentResponse, s *portalenrollment.SASInput) {
			s.Environment = "other"
		},
		"wrong attempt": func(_ *workspacev1.RedeemPortalEnrollmentResponse, s *portalenrollment.SASInput) {
			s.AttemptID = uuid.NewV4()
		},
		"wrong scope": func(r *workspacev1.RedeemPortalEnrollmentResponse, _ *portalenrollment.SASInput) {
			r.OwnerScope = workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT
		},
		"wrong session mode": func(r *workspacev1.RedeemPortalEnrollmentResponse, _ *portalenrollment.SASInput) {
			r.SessionMode = workspacev1.PortalSessionMode_PORTAL_SESSION_MODE_REUSE_SESSION
		},
		"invalid tenant": func(r *workspacev1.RedeemPortalEnrollmentResponse, s *portalenrollment.SASInput) {
			r.TenantId, s.TenantID = testWorkspace, testWorkspace
		},
		"invalid enrollment": func(r *workspacev1.RedeemPortalEnrollmentResponse, s *portalenrollment.SASInput) {
			r.EnrollmentId, s.EnrollmentID = testTeamID, testTeamID
		},
		"invalid reservation": func(r *workspacev1.RedeemPortalEnrollmentResponse, s *portalenrollment.SASInput) {
			r.ReservedWorkspaceId, s.ReservedWorkspaceID = testTeamID, testTeamID
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, c, input := newApprovalTestAttempt(t, false)
			mutate(c.receipt, &input)
			c.receipt.VerificationFingerprint = portalenrollment.Fingerprint(input)
			var out strings.Builder
			err := c.await(t.Context(), a, &out, "redeem cancel")
			if err == nil || !strings.Contains(err.Error(), "do not approve") || out.Len() != 0 || a.sas.EnrollmentID != "" {
				t.Fatalf("unverified receipt was displayed or pinned: %v", err)
			}
		})
	}
}

func TestAwaitApprovalPinsFirstVerifiedReceipt(t *testing.T) {
	for _, field := range []string{"fingerprint", "enrollment", "tenant", "workspace"} {
		t.Run(field, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, c, first := newApprovalTestAttempt(t, true)
				next, changed := c.progress(portalApproved), first
				switch field {
				case "enrollment":
					changed.EnrollmentID = "wen_00000000000000000000000001"
				case "tenant":
					changed.TenantID = "tnt_00000000000000000000000001"
				case "workspace":
					changed.ReservedWorkspaceID = "wks_00000000000000000000000001"
				}
				next.EnrollmentId, next.TenantId, next.ReservedWorkspaceId = changed.EnrollmentID, changed.TenantID, changed.ReservedWorkspaceID
				next.VerificationFingerprint = portalenrollment.Fingerprint(changed)
				if field == "fingerprint" {
					next.VerificationFingerprint = ""
				}
				c.poll(next, nil)
				var out strings.Builder
				err := c.await(t.Context(), a, &out, "redeem progress cancel")
				if err == nil || !strings.Contains(err.Error(), "do not approve") || a.sas != first ||
					strings.Count(out.String(), "Verification fingerprint:") != 1 || !strings.Contains(out.String(), c.receipt.GetVerificationFingerprint()) {
					t.Fatalf("accepted or displayed a changed receipt: %v", err)
				}
			})
		})
	}
}

func (approvalBrokenOutput) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestAwaitApprovalFailurePaths(t *testing.T) {
	t.Run("rejected redemption never polls", func(t *testing.T) {
		a, c, _ := newApprovalTestAttempt(t, false)
		c.receipt, c.redeemErr = nil, connectrpc.NewError(connectrpc.CodeUnauthenticated, c.request.GetToken())
		var out strings.Builder
		if err := c.await(t.Context(), a, &out, "redeem"); !isConfirmedExchangeRefusal(err) || out.Len() != 0 {
			t.Fatalf("expected confirmed rejection without approval instructions: %v", err)
		}
	})
	t.Run("empty response and rejected proof", func(t *testing.T) {
		a, c, _ := newApprovalTestAttempt(t, false)
		c.receipt = nil
		c.poll(nil, connectrpc.NewError(connectrpc.CodePermissionDenied, c.proof))
		var out strings.Builder
		err := c.await(t.Context(), a, &out, "redeem progress")
		if err == nil || !strings.Contains(err.Error(), "progress unavailable") || out.Len() != 0 {
			t.Fatalf("unexpected recovery result: %v", err)
		}
	})
	t.Run("lost response with invalid recovered fingerprint", func(t *testing.T) {
		a, c, _ := newApprovalTestAttempt(t, false)
		res := c.progress(portalApproved)
		res.VerificationFingerprint = "invalid"
		c.receipt, c.redeemErr = nil, io.ErrUnexpectedEOF
		c.poll(res, nil)
		var out strings.Builder
		err := c.await(t.Context(), a, &out, "redeem progress cancel")
		if err == nil || !strings.Contains(err.Error(), "do not approve") || out.Len() != 0 {
			t.Fatalf("unverified recovery: %v", err)
		}
	})
	t.Run("display failed", func(t *testing.T) {
		a, c, _ := newApprovalTestAttempt(t, false)
		err := c.await(t.Context(), a, approvalBrokenOutput{}, "redeem cancel")
		if err == nil || !strings.Contains(err.Error(), "cannot display") {
			t.Fatalf("unexpected display failure: %v", err)
		}
	})
	t.Run("local approval deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a, c, _ := newApprovalTestAttempt(t, false)
			c.receipt.PollIntervalSeconds = 700
			c.poll(c.progress(workspacev1.PortalEnrollmentState_PORTAL_ENROLLMENT_STATE_EXPIRED), nil)
			err := c.await(t.Context(), a, io.Discard, "redeem progress")
			if err == nil || !strings.Contains(err.Error(), "approval expired") {
				t.Fatalf("approval did not expire: %v", err)
			}
		})
	})
	t.Run("server deadline and final approval", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a, c, _ := newApprovalTestAttempt(t, false)
			start := time.Now()
			c.receipt.ApprovalExpiresAt = timestamppb.New(start.Add(8 * time.Second))
			c.receipt.PollIntervalSeconds = 70
			approved := c.progress(portalApproved)
			c.poll(approved, nil)
			if err := c.await(t.Context(), a, io.Discard, "redeem progress"); err != nil {
				t.Fatal(err)
			}
			if elapsed := time.Since(start); elapsed != 38*time.Second || !a.claimExpiresAt.Equal(approved.GetClaimExpiresAt().AsTime()) {
				t.Fatalf("approval elapsed=%v; claim deadline=%v", elapsed, a.claimExpiresAt)
			}
		})
	})
	t.Run("ctrl-c while polling", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a, c, _ := newApprovalTestAttempt(t, true)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c.polls = append(c.polls, func() (*workspacev1.GetPortalEnrollmentProgressResponse, error) {
				cancel()
				return nil, context.Canceled
			})
			var out strings.Builder
			err := c.await(ctx, a, &out, "redeem progress cancel")
			if !errors.Is(err, context.Canceled) || clikit.ExitCode(mapSetupContextError(err)) != exitCodeInterrupted ||
				strings.Count(out.String(), "Verification fingerprint:") != 1 {
				t.Fatalf("expected an interrupt after displaying the fingerprint: %v", err)
			}
		})
	})
}

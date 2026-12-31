package transport_test

import (
	"net/http"
	"strings"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestPasswordStepUpManualInviteAndDisabledEmailChangeCancelRoute(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 19, 0, 0, 0, time.UTC)
	userID := public.NewUserID()
	tenantID := public.NewTenantID()
	sessID := uuid.NewV4()
	sessionToken := strings.Repeat("S", public.SessionTokenLength)

	stub := &stubTransportService{
		loginResult: public.LoginResult{
			Outcome: public.AuthOutcomeAuthenticated,
			User:    public.User{ID: userID, Email: "owner@example.com", DisplayName: "Owner", Status: public.UserActive, CreatedAt: now},
			Tenants: []public.Membership{{
				Tenant: public.Tenant{ID: tenantID, Slug: "default", DisplayName: "Memoh", Status: public.TenantActive, CreatedAt: now},
				Member: public.TenantMember{TenantID: tenantID, UserID: userID, Role: public.RoleOwner, JoinedAt: now},
			}},
			Session:      public.Session{ID: sessID, UserID: userID, ExpiresAt: now.Add(24 * time.Hour)},
			SessionToken: sessionToken,
		},
		mfaStatus:          public.MFAStatus{TOTPEnabled: false, PasskeyCount: 0, HasPassword: true},
		inviteDeliveryMode: public.InvitationDeliveryModeManualLink,
		manualInvitePath:   "/teams/invites/mc_tinv_manual_token_123",
	}

	h := transport.New(stub.services(nil), transport.Options{
		SessionCookieName:  "__Host-memoh_sid",
		FrontendBaseURL:    "https://app.example.com",
		EmailChangeEnabled: false,
	})
	custAuth := authctxtest.Customer(userID.UUID(), tenantID.UUID(), public.PermissionsForRole(public.RoleOwner)...)
	custAuth.CredentialKind = authctx.CredentialSession
	custAuth.SessionID = public.FormatSessionID(sessID)
	srv := rpckittest.NewEdgeServer(t, h.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithHeaderAuth("Authorization", map[string]authctx.AuthContext{
			"Bearer sess": custAuth,
		}),
	)

	cli := srv.ConnectClient()
	authClient := iamv1connect.NewAuthServiceClient(cli)
	acctClient := iamv1connect.NewAccountServiceClient(cli)
	tenantClient := iamv1connect.NewTenantServiceClient(cli)

	// 1. RegisterWithPassword sets session cookie and Cache-Control: no-store on AUTHENTICATED.
	regCtx, regInfo := connect.NewClientContext(t.Context())
	regResp, err := authClient.RegisterWithPassword(regCtx, &iamv1.RegisterWithPasswordRequest{
		Email:       "owner@example.com",
		Password:    "correct horse battery staple",
		DisplayName: "Owner",
	})
	if err != nil {
		t.Fatalf("RegisterWithPassword RPC failed: %v", err)
	}
	if regResp.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED ||
		regResp.GetActiveTenantId() != tenantID.String() ||
		regInfo.ResponseHeader().Get(httpkit.HeaderCacheControl) != httpkit.CacheControlNoStore ||
		!strings.Contains(strings.Join(regInfo.ResponseHeader().Values(httpkit.HeaderSetCookie), ";"), sessionToken) {
		t.Fatalf("unexpected RegisterWithPassword response: msg=%+v headers=%+v", regResp, regInfo.ResponseHeader())
	}

	// 2. RegisterWithPassword INVITE_REQUIRED emits no cookie.
	stub.loginResult = public.LoginResult{Outcome: public.AuthOutcomeInviteRequired}
	invCtx, invInfo := connect.NewClientContext(t.Context())
	invReqResp, err := authClient.RegisterWithPassword(invCtx, &iamv1.RegisterWithPasswordRequest{
		Email:    "stranger@example.com",
		Password: "correct horse battery staple",
	})
	if err != nil || invReqResp.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_INVITE_REQUIRED ||
		len(invInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)) != 0 {
		t.Fatalf("unexpected INVITE_REQUIRED response: msg=%+v cookies=%v err=%v", invReqResp, invInfo.ResponseHeader().Values(httpkit.HeaderSetCookie), err)
	}

	// 3. LoginWithPassword MFA_REQUIRED returns ticket and methods with no-store.
	stub.loginResult = public.LoginResult{
		Outcome:    public.AuthOutcomeMFARequired,
		MFATicket:  "mc_mfa_ticket_123",
		MFAMethods: []string{"totp", "recovery_code"},
	}
	loginResp, err := authClient.LoginWithPassword(t.Context(), &iamv1.LoginWithPasswordRequest{
		Email:    "owner@example.com",
		Password: "correct horse battery staple",
	})
	if err != nil || loginResp.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_MFA_REQUIRED || loginResp.GetMfaTicket() != "mc_mfa_ticket_123" {
		t.Fatalf("unexpected LoginWithPassword MFA response: msg=%+v err=%v", loginResp, err)
	}

	// 4. GetMFAStatus exposes has_password=true and explicit login_mfa_enabled=false; VerifyStepUp forwards Password; ChangePassword forwards fields.
	mfaCtx, mfaInfo := connect.NewClientContext(t.Context())
	mfaInfo.RequestHeader().Set("Authorization", "Bearer sess")
	mfaStatusResp, err := acctClient.GetMFAStatus(mfaCtx, &iamv1.GetMFAStatusRequest{})
	if err != nil || !mfaStatusResp.GetHasPassword() || mfaStatusResp.LoginMfaEnabled == nil || mfaStatusResp.GetLoginMfaEnabled() {
		t.Fatalf("GetMFAStatus = (%+v, %v), want has_password=true login_mfa_enabled=false", mfaStatusResp, err)
	}

	stepCtx, stepInfo := connect.NewClientContext(t.Context())
	stepInfo.RequestHeader().Set("Authorization", "Bearer sess")
	if _, stepErr := acctClient.VerifyStepUp(stepCtx, &iamv1.VerifyStepUpRequest{Password: "step-up-password-value"}); stepErr != nil {
		t.Fatalf("VerifyStepUp(password) RPC failed: %v", stepErr)
	}
	if stub.lastStepUpProof.Password != "step-up-password-value" {
		t.Fatalf("VerifyStepUp did not forward password proof: %+v", stub.lastStepUpProof)
	}

	curPW := "old-password-value"
	cpCtx, cpInfo := connect.NewClientContext(t.Context())
	cpInfo.RequestHeader().Set("Authorization", "Bearer sess")
	if _, cpErr := acctClient.ChangePassword(cpCtx, &iamv1.ChangePasswordRequest{
		CurrentPassword:     &curPW,
		NewPassword:         "brand new passphrase value",
		RevokeOtherSessions: true,
	}); cpErr != nil {
		t.Fatalf("ChangePassword RPC failed: %v", cpErr)
	}
	if stub.lastChangePWIn.CurrentPassword != curPW || !stub.lastChangePWIn.RevokeOtherSessions {
		t.Fatalf("ChangePassword did not forward input: %+v", stub.lastChangePWIn)
	}

	// 5. CreateTenantInvitation and ResendTenantInvitation forward MANUAL_LINK + ManualInvitePath with Cache-Control: no-store.
	ciCtx, ciInfo := connect.NewClientContext(t.Context())
	ciInfo.RequestHeader().Set("Authorization", "Bearer sess")
	ciResp, err := tenantClient.CreateTenantInvitation(ciCtx, &iamv1.CreateTenantInvitationRequest{Email: "guest@example.com", Role: "MEMBER"})
	if err != nil || ciResp.GetDeliveryMode() != iamv1.InvitationDeliveryMode_INVITATION_DELIVERY_MODE_MANUAL_LINK ||
		ciResp.GetManualInvitePath() != stub.manualInvitePath ||
		ciInfo.ResponseHeader().Get(httpkit.HeaderCacheControl) != httpkit.CacheControlNoStore {
		t.Fatalf("unexpected CreateTenantInvitation response: msg=%+v headers=%+v err=%v", ciResp, ciInfo.ResponseHeader(), err)
	}

	riCtx, riInfo := connect.NewClientContext(t.Context())
	riInfo.RequestHeader().Set("Authorization", "Bearer sess")
	riResp, err := tenantClient.ResendTenantInvitation(riCtx, &iamv1.ResendTenantInvitationRequest{InvitationId: public.NewTenantInvitationID().String(), Locale: "en-US"})
	if err != nil || riResp.GetDeliveryMode() != iamv1.InvitationDeliveryMode_INVITATION_DELIVERY_MODE_MANUAL_LINK ||
		riResp.GetManualInvitePath() != stub.manualInvitePath ||
		riInfo.ResponseHeader().Get(httpkit.HeaderCacheControl) != httpkit.CacheControlNoStore {
		t.Fatalf("unexpected ResendTenantInvitation response: msg=%+v headers=%+v err=%v", riResp, riInfo.ResponseHeader(), err)
	}

	// 6. When EmailChangeEnabled == false (no Mailer), /auth/email-change/cancel MUST NOT be mounted (404).
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		req, _ := http.NewRequestWithContext(t.Context(), method, srv.URL()+public.EmailChangeCancelPath, nil)
		res, reqErr := srv.Client().Do(req)
		if reqErr != nil {
			t.Fatalf("%s email-change cancel failed: %v", method, reqErr)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("%s %s with EmailChangeEnabled=false status=%d, want 404", method, public.EmailChangeCancelPath, res.StatusCode)
		}
	}
}

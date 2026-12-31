package transport_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	iamauthzv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1/iamauthzv1connect"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

func TestIAMConnectTransportRoundTrip(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	ownerID := public.NewUserID()
	stepUpExp := now.Add(5 * time.Minute)
	stub := &stubTransportService{
		users:                []public.User{{ID: ownerID, Email: "ada@memoh.ai", DisplayName: "Ada Lovelace", CreatedAt: now}},
		tenants:              make(map[public.TenantID]public.Tenant),
		stepUpExpiresAt:      &stepUpExp,
		passkeyRecoveryCodes: []string{"AAAA-BBBB-CCCC-DDDD", "EEEE-FFFF-GGGG-HHHH"},
	}
	h := transport.New(stub.services(nil), transport.Options{})

	var activeTenantUUID uuid.UUID
	activeActorUUID := ownerID.UUID()

	pubSrv := rpckittest.NewEdgeServer(
		t,
		h.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithAuthenticator(httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
			if r.Header.Get("Authorization") == "Bearer owner-tok" {
				ac := authctxtest.Customer(activeActorUUID, activeTenantUUID, append(public.PermissionsForRole(public.RoleOwner), authctx.SelfRead)...)
				ac.SessionID = public.NewSessionID().String()
				return ac, nil
			}
			return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
		})),
	)

	pubCli := pubSrv.ConnectClient()
	tenantClient := iamv1connect.NewTenantServiceClient(pubCli)
	credClient := iamv1connect.NewCredentialServiceClient(pubCli)
	accountClient := iamv1connect.NewAccountServiceClient(pubCli)

	ownerCtx := func() context.Context {
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set("Authorization", "Bearer owner-tok")
		return ctx
	}
	ownerHeaderCtx := func() (context.Context, *connect.CallInfo) {
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set("Authorization", "Bearer owner-tok")
		return ctx, info
	}

	createResp, err := tenantClient.CreateTenant(ownerCtx(), &iamv1.CreateTenantRequest{Slug: "ada-labs", DisplayName: "Ada Labs"})
	if err != nil {
		t.Fatalf("CreateTenant failed: %v", err)
	}
	parsedTenantID, err := public.ParseTenantID(createResp.GetMembership().GetTenant().GetId())
	if err != nil {
		t.Fatalf("ParseTenantID: %v", err)
	}
	activeTenantUUID = parsedTenantID.UUID()

	getCtx, getInfo := ownerHeaderCtx()
	getResp, err := tenantClient.GetCurrentTenant(getCtx, &iamv1.GetCurrentTenantRequest{})
	if err != nil || getResp.GetTenant().GetId() != parsedTenantID.String() ||
		getResp.GetMyRole() != string(public.RoleOwner) ||
		!slices.Contains(getResp.GetPermissions(), string(public.PermTenantWrite)) ||
		getInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("GetCurrentTenant failed: resp=%+v err=%v", getResp, err)
	}

	// GetMe returns step_up_expires_at with no-store header.
	meCtx, meInfo := ownerHeaderCtx()
	meResp, err := accountClient.GetMe(meCtx, &iamv1.GetMeRequest{})
	if err != nil || meResp.GetUser().GetId() != ownerID.String() ||
		meResp.GetStepUpExpiresAt() == nil || !meResp.GetStepUpExpiresAt().AsTime().Equal(stepUpExp) ||
		meInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("GetMe failed: resp=%+v err=%v", meResp, err)
	}

	// AbortPendingEmailChange succeeds for authenticated browser session.
	if _, abortErr := accountClient.AbortPendingEmailChange(ownerCtx(), &iamv1.AbortPendingEmailChangeRequest{}); abortErr != nil || !stub.abortedChange {
		t.Fatalf("AbortPendingEmailChange failed: aborted=%v err=%v", stub.abortedChange, abortErr)
	}

	// FinishPasskeyRegistration returns initial recovery codes with Cache-Control: no-store and forwards optional require_login_mfa.
	pkCtx, pkInfo := ownerHeaderCtx()
	pkResp, err := accountClient.FinishPasskeyRegistration(pkCtx, &iamv1.FinishPasskeyRegistrationRequest{
		ChallengeId:                    public.NewChallengeID().String(),
		Nickname:                       "Work Laptop",
		CredentialCreationResponseJson: `{}`,
	})
	if err != nil || pkResp.GetPasskey().GetNickname() != "Work Laptop" ||
		!slices.Equal(pkResp.GetRecoveryCodes(), stub.passkeyRecoveryCodes) ||
		stub.lastPasskeyRequireLoginMFA != nil ||
		pkInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("FinishPasskeyRegistration failed: resp=%+v reqFlag=%v cache=%q err=%v", pkResp, stub.lastPasskeyRequireLoginMFA, pkInfo.ResponseHeader().Get("Cache-Control"), err)
	}
	if _, pkyErr := public.ParsePasskeyID(pkResp.GetPasskey().GetId()); pkyErr != nil {
		t.Fatalf("FinishPasskeyRegistration passkey id = %q, want pky_: %v", pkResp.GetPasskey().GetId(), pkyErr)
	}
	_, err = accountClient.FinishPasskeyRegistration(ownerCtx(), &iamv1.FinishPasskeyRegistrationRequest{
		ChallengeId:                    public.NewChallengeID().String(),
		Nickname:                       "Quick Login",
		CredentialCreationResponseJson: `{}`,
		RequireLoginMfa:                new(false),
	})
	if err != nil || stub.lastPasskeyRequireLoginMFA == nil || *stub.lastPasskeyRequireLoginMFA {
		t.Fatalf("FinishPasskeyRegistration(require_login_mfa=false) = (%v, %v)", stub.lastPasskeyRequireLoginMFA, err)
	}

	// GetMFAStatus always explicitly populates optional login_mfa_enabled (both false and true)
	// and maps login_recovery_expires_at when eligible (nil when ineligible).
	stub.mfaStatus = public.MFAStatus{PasskeyCount: 1, LoginMFAEnabled: false}
	mfaFalseCtx, mfaFalseInfo := ownerHeaderCtx()
	mfaFalseResp, err := accountClient.GetMFAStatus(mfaFalseCtx, &iamv1.GetMFAStatusRequest{})
	if err != nil || mfaFalseResp.LoginMfaEnabled == nil || mfaFalseResp.GetLoginMfaEnabled() ||
		mfaFalseResp.GetLoginRecoveryExpiresAt() != nil ||
		mfaFalseInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("GetMFAStatus(false) = (%+v, cache=%q, err=%v)", mfaFalseResp, mfaFalseInfo.ResponseHeader().Get("Cache-Control"), err)
	}
	loginRecoveryExp := now.Add(4 * time.Minute)
	stub.mfaStatus = public.MFAStatus{TOTPEnabled: true, LoginMFAEnabled: true, RecoveryCodesRemaining: 10, LoginRecoveryExpiresAt: &loginRecoveryExp}
	mfaTrueResp, err := accountClient.GetMFAStatus(ownerCtx(), &iamv1.GetMFAStatusRequest{})
	if err != nil || mfaTrueResp.LoginMfaEnabled == nil || !mfaTrueResp.GetLoginMfaEnabled() ||
		mfaTrueResp.GetLoginRecoveryExpiresAt() == nil || !mfaTrueResp.GetLoginRecoveryExpiresAt().AsTime().Equal(loginRecoveryExp) {
		t.Fatalf("GetMFAStatus(true) = (%+v, err=%v)", mfaTrueResp, err)
	}

	// SetLoginMFA rejects omitted enabled field; accepts explicit bool and returns recovery codes with Cache-Control: no-store.
	_, err = accountClient.SetLoginMFA(ownerCtx(), &iamv1.SetLoginMFARequest{})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	if stub.setLoginMFACalls != 0 {
		t.Fatalf("SetLoginMFA with omitted enabled must not invoke service, calls=%d", stub.setLoginMFACalls)
	}
	stub.setLoginMFARecoveryCodes = []string{"RRRR-SSSS-TTTT-UUUU"}
	setMFACtx, setMFAInfo := ownerHeaderCtx()
	setMFAResp, err := accountClient.SetLoginMFA(setMFACtx, &iamv1.SetLoginMFARequest{Enabled: new(true)})
	if err != nil || !stub.lastSetLoginMFAEnabled ||
		!slices.Equal(setMFAResp.GetRecoveryCodes(), stub.setLoginMFARecoveryCodes) ||
		setMFAInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("SetLoginMFA(true) = (%+v, enabled=%v, cache=%q, err=%v)", setMFAResp, stub.lastSetLoginMFAEnabled, setMFAInfo.ResponseHeader().Get("Cache-Control"), err)
	}

	// CompleteLoginMFAWithRecoveryCode forwards recovery_code and returns remaining count with Cache-Control: no-store.
	stub.recoveryCompleteRemaining = 9
	recCtx, recInfo := ownerHeaderCtx()
	recResp, err := accountClient.CompleteLoginMFAWithRecoveryCode(recCtx, &iamv1.CompleteLoginMFAWithRecoveryCodeRequest{
		RecoveryCode: "AAAA-BBBB-CCCC-DDDD",
	})
	if err != nil || stub.lastRecoveryCompleteCode != "AAAA-BBBB-CCCC-DDDD" ||
		recResp.GetRecoveryCodesRemaining() != 9 ||
		recInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("CompleteLoginMFAWithRecoveryCode = (%+v, code=%q, cache=%q, err=%v)", recResp, stub.lastRecoveryCompleteCode, recInfo.ResponseHeader().Get("Cache-Control"), err)
	}

	// ListMyTenants forwards optional status filters and bidirectional keyset pagination.
	myTenantsResp, err := tenantClient.ListMyTenants(ownerCtx(), &iamv1.ListMyTenantsRequest{Statuses: []string{"active"}, PageSize: 12, PageToken: "tok-0"})
	if err != nil || len(myTenantsResp.GetItems()) != 1 || myTenantsResp.GetNextPageToken() != "next-tenants" || myTenantsResp.GetPrevPageToken() != "prev-tenants" ||
		len(stub.lastMyTenantsIn.Statuses) != 1 || stub.lastMyTenantsIn.Statuses[0] != public.TenantActive ||
		stub.lastMyTenantsIn.PageSize != 12 || stub.lastMyTenantsIn.PageToken != "tok-0" {
		t.Fatalf("ListMyTenants failed: resp=%+v in=%+v err=%v", myTenantsResp, stub.lastMyTenantsIn, err)
	}

	// ListSessions forwards keyset pagination, sets Cache-Control: no-store, and preserves IsCurrent with canonical ses_ ID.
	sessCtx, sessInfo := ownerHeaderCtx()
	sessResp, err := accountClient.ListSessions(sessCtx, &iamv1.ListSessionsRequest{PageSize: 8, PageToken: "tok-sess"})
	if err != nil || len(sessResp.GetItems()) != 1 || !sessResp.GetItems()[0].GetIsCurrent() ||
		sessInfo.ResponseHeader().Get("Cache-Control") != "no-store" ||
		sessResp.GetNextPageToken() != "next-sessions" || sessResp.GetPrevPageToken() != "prev-sessions" ||
		stub.lastSessionsIn.PageSize != 8 || stub.lastSessionsIn.PageToken != "tok-sess" {
		t.Fatalf("ListSessions failed: resp=%+v in=%+v err=%v", sessResp, stub.lastSessionsIn, err)
	}
	// ListOAuthIdentities and SendEmailOTP emit Cache-Control: no-store.
	oaCtx, oaInfo := ownerHeaderCtx()
	if _, oaErr := accountClient.ListOAuthIdentities(oaCtx, &iamv1.ListOAuthIdentitiesRequest{}); oaErr != nil || oaInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("ListOAuthIdentities cache header = %q err=%v", oaInfo.ResponseHeader().Get("Cache-Control"), oaErr)
	}
	otpCtx, otpInfo := connect.NewClientContext(t.Context())
	if _, otpErr := iamv1connect.NewAuthServiceClient(pubCli).SendEmailOTP(otpCtx, &iamv1.SendEmailOTPRequest{Email: "ada@memoh.ai"}); otpErr != nil || otpInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("SendEmailOTP cache header = %q err=%v", otpInfo.ResponseHeader().Get("Cache-Control"), otpErr)
	}
	if _, sesErr := public.ParseSessionID(sessResp.GetItems()[0].GetId()); sesErr != nil {
		t.Fatalf("ListSessions item id = %q, want canonical ses_ TypeID: %v", sessResp.GetItems()[0].GetId(), sesErr)
	}

	// Paginated ListTenantMembers (with hydrated email/display_name/user_status), ListTenantInvitations, ResendTenantInvitation, ListTenantAPIKeys, ListPersonalAccessTokens.
	memResp, err := tenantClient.ListTenantMembers(ownerCtx(), &iamv1.ListTenantMembersRequest{Roles: []string{"OWNER"}, Query: "ada", PageSize: 25, PageToken: "tok-1"})
	if err != nil || memResp.GetNextPageToken() != "next-members" || memResp.GetPrevPageToken() != "prev-members" ||
		stub.lastMembersIn.PageSize != 25 || stub.lastMembersIn.PageToken != "tok-1" || stub.lastMembersIn.Query != "ada" ||
		len(memResp.GetItems()) != 1 || memResp.GetItems()[0].GetEmail() != "ada@memoh.ai" ||
		memResp.GetItems()[0].GetDisplayName() != "Ada Lovelace" || memResp.GetItems()[0].GetUserStatus() != string(public.UserActive) {
		t.Fatalf("ListTenantMembers failed: resp=%+v in=%+v err=%v", memResp, stub.lastMembersIn, err)
	}

	resendID := public.NewTenantInvitationID()
	resendResp, err := tenantClient.ResendTenantInvitation(ownerCtx(), &iamv1.ResendTenantInvitationRequest{InvitationId: resendID.String()})
	if err != nil || resendResp.GetInvitation().GetId() != resendID.String() || stub.resentInviteID != resendID {
		t.Fatalf("ResendTenantInvitation failed: resp=%+v err=%v", resendResp, err)
	}

	invResp, err := tenantClient.ListTenantInvitations(ownerCtx(), &iamv1.ListTenantInvitationsRequest{Statuses: []string{"PENDING"}, Query: "guest", PageSize: 15, PageToken: "tok-2"})
	if err != nil || invResp.GetNextPageToken() != "next-invites" || invResp.GetPrevPageToken() != "prev-invites" ||
		stub.lastInvitesIn.PageSize != 15 || stub.lastInvitesIn.PageToken != "tok-2" {
		t.Fatalf("ListTenantInvitations failed: resp=%+v in=%+v err=%v", invResp, stub.lastInvitesIn, err)
	}

	keyResp, err := credClient.ListTenantAPIKeys(ownerCtx(), &iamv1.ListTenantAPIKeysRequest{Statuses: []string{"ACTIVE"}, Query: "CI", PageSize: 20, PageToken: "tok-3"})
	if err != nil || keyResp.GetNextPageToken() != "next-keys" || keyResp.GetPrevPageToken() != "prev-keys" ||
		stub.lastTenantKeysIn.PageSize != 20 || stub.lastTenantKeysIn.Query != "CI" || stub.lastTenantKeysIn.PageToken != "tok-3" {
		t.Fatalf("ListTenantAPIKeys failed: resp=%+v in=%+v err=%v", keyResp, stub.lastTenantKeysIn, err)
	}
	if _, takErr := public.ParseTenantAPIKeyID(keyResp.GetItems()[0].GetId()); takErr != nil {
		t.Fatalf("ListTenantAPIKeys id = %q, want tak_: %v", keyResp.GetItems()[0].GetId(), takErr)
	}
	if _, takErr := public.ParseTenantAPIKeyID(keyResp.GetItems()[0].GetRotatedFromId()); takErr != nil {
		t.Fatalf("ListTenantAPIKeys rotated_from_id = %q, want tak_: %v", keyResp.GetItems()[0].GetRotatedFromId(), takErr)
	}

	patResp, err := credClient.ListPersonalAccessTokens(ownerCtx(), &iamv1.ListPersonalAccessTokensRequest{Statuses: []string{"ACTIVE"}, ScopedTenantId: parsedTenantID.String(), Query: "CLI", PageSize: 10, PageToken: "tok-4"})
	if err != nil || patResp.GetNextPageToken() != "next-pats" || patResp.GetPrevPageToken() != "prev-pats" ||
		stub.lastPATsIn.PageSize != 10 || stub.lastPATsIn.ScopedTenantID == nil || *stub.lastPATsIn.ScopedTenantID != parsedTenantID {
		t.Fatalf("ListPersonalAccessTokens failed: resp=%+v in=%+v err=%v", patResp, stub.lastPATsIn, err)
	}
	if _, patErr := public.ParsePersonalAccessTokenID(patResp.GetItems()[0].GetId()); patErr != nil {
		t.Fatalf("ListPersonalAccessTokens id = %q, want pat_: %v", patResp.GetItems()[0].GetId(), patErr)
	}
	if _, patErr := public.ParsePersonalAccessTokenID(patResp.GetItems()[0].GetRotatedFromId()); patErr != nil {
		t.Fatalf("ListPersonalAccessTokens rotated_from_id = %q, want pat_: %v", patResp.GetItems()[0].GetRotatedFromId(), patErr)
	}

	// GetGrantableScopes forwards tenant-key and PAT queries with Cache-Control: no-store.
	stub.grantableScopes = []string{"iam:member:read", "iam:tenant:read"}
	tkScopeCtx, tkScopeInfo := ownerHeaderCtx()
	tkScopeResp, err := credClient.GetGrantableScopes(tkScopeCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_TENANT_API_KEY})
	if err != nil || !slices.Equal(tkScopeResp.GetScopes(), stub.grantableScopes) ||
		stub.lastGrantableIn.Kind != public.CredentialKindTenantAPIKey ||
		stub.lastGrantableIn.UserID != ownerID ||
		stub.lastGrantableIn.TenantID != parsedTenantID ||
		stub.lastGrantableIn.ScopedTenantID != nil ||
		tkScopeInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("GetGrantableScopes(TENANT_API_KEY) failed: resp=%+v in=%+v err=%v", tkScopeResp, stub.lastGrantableIn, err)
	}

	stub.grantableScopes = []string{"iam:self:read", "iam:tenant:read"}
	patScopeCtx, patScopeInfo := ownerHeaderCtx()
	patScopeResp, err := credClient.GetGrantableScopes(patScopeCtx, &iamv1.GetGrantableScopesRequest{
		Kind:           iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN,
		ScopedTenantId: parsedTenantID.String(),
	})
	if err != nil || !slices.Equal(patScopeResp.GetScopes(), stub.grantableScopes) ||
		stub.lastGrantableIn.Kind != public.CredentialKindPersonalAccessToken ||
		stub.lastGrantableIn.UserID != ownerID ||
		stub.lastGrantableIn.ScopedTenantID == nil || *stub.lastGrantableIn.ScopedTenantID != parsedTenantID ||
		patScopeInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("GetGrantableScopes(PERSONAL_ACCESS_TOKEN) failed: resp=%+v in=%+v err=%v", patScopeResp, stub.lastGrantableIn, err)
	}

	// GetGrantableScopes rejects UNSPECIFIED/unknown kinds and malformed scoped_tenant_id.
	_, err = credClient.GetGrantableScopes(ownerCtx(), &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_UNSPECIFIED})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	_, err = credClient.GetGrantableScopes(ownerCtx(), &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind(99)})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	_, err = credClient.GetGrantableScopes(ownerCtx(), &iamv1.GetGrantableScopesRequest{
		Kind:           iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN,
		ScopedTenantId: "not-a-tenant-id",
	})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)

	// UpdateTenant updates display_name and slug.
	newName, newSlug := "Ada Research", "ada-research"
	updateResp, err := tenantClient.UpdateTenant(ownerCtx(), &iamv1.UpdateTenantRequest{DisplayName: &newName, Slug: &newSlug})
	if err != nil || updateResp.GetTenant().GetDisplayName() != "Ada Research" || updateResp.GetTenant().GetSlug() != "ada-research" {
		t.Fatalf("UpdateTenant failed: resp=%+v err=%v", updateResp, err)
	}

	// InspectTenantInvitation works publicly with no-store header and masked email.
	inspectCtx, inspectInfo := connect.NewClientContext(t.Context())
	inspectResp, err := tenantClient.InspectTenantInvitation(inspectCtx, &iamv1.InspectTenantInvitationRequest{Token: "mc_tinv_demo"})
	if err != nil || inspectResp.GetMaskedEmail() != "b***@example.com" || inspectInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("InspectTenantInvitation failed: resp=%+v err=%v", inspectResp, err)
	}

	// DeclineTenantInvitation succeeds for authenticated customer.
	if _, decErr := tenantClient.DeclineTenantInvitation(ownerCtx(), &iamv1.DeclineTenantInvitationRequest{Token: "mc_tinv_decline"}); decErr != nil || stub.declinedToken != "mc_tinv_decline" {
		t.Fatalf("DeclineTenantInvitation failed: token=%q err=%v", stub.declinedToken, decErr)
	}

	// GetPendingEmailChange returns nil pending when absent, and structured pending when present.
	pendingCtx, pendingInfo := ownerHeaderCtx()
	emptyPending, err := accountClient.GetPendingEmailChange(pendingCtx, &iamv1.GetPendingEmailChangeRequest{})
	if err != nil || emptyPending.GetPending() != nil || pendingInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("empty GetPendingEmailChange failed: resp=%+v err=%v", emptyPending, err)
	}
	changeID := uuid.NewV7()
	stub.pendingChange = &public.PendingEmailChange{
		RequestID: changeID, NewEmail: "new@memoh.ai",
		ExpiresAt: now.Add(20 * time.Minute), CreatedAt: now,
	}
	gotPending, err := accountClient.GetPendingEmailChange(ownerCtx(), &iamv1.GetPendingEmailChangeRequest{})
	if err != nil || gotPending.GetPending().GetRequestId() != public.FormatEmailChangeID(changeID) || gotPending.GetPending().GetNewEmail() != "new@memoh.ai" {
		t.Fatalf("populated GetPendingEmailChange failed: resp=%+v err=%v", gotPending, err)
	}
}

func TestIAMAuthCookieFlagsAndTypedAdmissionOutcomes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		outcome public.AuthOutcome
		want    iamv1.AuthOutcome
		tls     bool
	}{
		{"secure", public.AuthOutcomeAuthenticated, iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED, true},
		{"localhost exception", public.AuthOutcomeAuthenticated, iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED, false},
		{"mfa required", public.AuthOutcomeMFARequired, iamv1.AuthOutcome_AUTH_OUTCOME_MFA_REQUIRED, false},
		{"waitlist", public.AuthOutcomeWaitlistRequired, iamv1.AuthOutcome_AUTH_OUTCOME_WAITLIST_REQUIRED, false},
		{"invite required", public.AuthOutcomeInviteRequired, iamv1.AuthOutcome_AUTH_OUTCOME_INVITE_REQUIRED, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			expires := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
			user := public.User{ID: public.NewUserID()}
			membership := public.Membership{Tenant: public.Tenant{ID: public.NewTenantID()}}
			stub := &stubTransportService{loginResult: public.LoginResult{
				Outcome: tc.outcome, User: user, Tenants: []public.Membership{membership},
				Session: public.Session{ID: uuid.NewV4(), ExpiresAt: expires}, SessionToken: strings.Repeat("X", public.SessionTokenLength),
				MFATicket: "mc_mfa_tok", MFAMethods: []string{"totp", "passkey"},
			}}
			h := transport.New(stub.services(nil), transport.Options{})

			// Verify wide-event auth backfill directly on AuthHandler.VerifyEmailOTP for authenticated outcome.
			if tc.outcome == public.AuthOutcomeAuthenticated {
				ctx, we := telemetry.NewWideEvent(httpkit.WithRequestMeta(t.Context(), httpkit.RequestMeta{LocalPlainHTTP: !tc.tls}))
				if _, weErr := h.Auth.VerifyEmailOTP(ctx, &iamv1.VerifyEmailOTPRequest{ChallengeId: public.NewChallengeID().String()}); weErr != nil {
					t.Fatalf("direct VerifyEmailOTP failed: %v", weErr)
				}
				attrs, _ := we.Snapshot()
				if attrs["plane"] != string(authctx.PlaneCustomer) || attrs["actor_id"] != user.ID.UUID().String() || attrs["tenant_id"] != membership.Tenant.ID.UUID().String() {
					t.Fatalf("wide event auth was not backfilled with canonical UUIDs: %+v", attrs)
				}
			}

			edgeCfg := httpkit.DefaultEdgeConfig()
			edgeCfg.AllowLocalPlainHTTP = !tc.tls
			srvOpts := []rpckittest.Option{
				rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
				rpckittest.WithEdgeConfig(edgeCfg),
				rpckittest.WithAuthenticator(httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
					if r.Header.Get("Cookie") != "" {
						ac := authctxtest.Customer(user.ID.UUID(), uuid.Nil())
						ac.SessionID = public.FormatSessionID(stub.loginResult.Session.ID)
						return ac, nil
					}
					return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
				})),
			}
			if tc.tls {
				srvOpts = append(srvOpts, rpckittest.WithTLS())
			}
			srv := rpckittest.NewEdgeServer(t, h.RegisterPublic, srvOpts...)
			client := iamv1connect.NewAuthServiceClient(srv.ConnectClient())
			verifyCtx, verifyInfo := connect.NewClientContext(t.Context())
			resp, err := client.VerifyEmailOTP(verifyCtx, &iamv1.VerifyEmailOTPRequest{ChallengeId: public.NewChallengeID().String()})
			if err != nil || resp.GetOutcome() != tc.want || verifyInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
				t.Fatalf("VerifyEmailOTP response=%v error=%v", resp, err)
			}
			if tc.outcome == public.AuthOutcomeMFARequired {
				if resp.GetMfaTicket() != "mc_mfa_tok" || len(resp.GetMfaMethods()) != 2 {
					t.Fatalf("unexpected MFA_REQUIRED response: %+v", resp)
				}
				mfaCookies := (&http.Response{Header: http.Header{httpkit.HeaderSetCookie: verifyInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)}}).Cookies()
				wantMFACookie := public.MFATicketCookieName(!tc.tls)
				var gotMFA *http.Cookie
				for _, c := range mfaCookies {
					if strings.Contains(c.Name, "sid") {
						t.Fatalf("MFA_REQUIRED must not issue a browser session cookie: %+v", c)
					}
					if c.Name == wantMFACookie {
						gotMFA = c
					}
				}
				if gotMFA == nil || gotMFA.Value != "mc_mfa_tok" || !gotMFA.HttpOnly || gotMFA.Secure != tc.tls {
					t.Fatalf("MFA_REQUIRED missing expected HttpOnly MFA ticket cookie: %+v", mfaCookies)
				}
				return
			}
			if tc.outcome != public.AuthOutcomeAuthenticated {
				if verifyInfo.ResponseHeader().Get("Set-Cookie") != "" || resp.GetUser() != nil || len(resp.GetTenants()) != 0 || resp.GetActiveTenantId() != "" {
					t.Fatal("denied login response exposed identity or session")
				}
				return
			}
			if resp.GetUser().GetId() != user.ID.String() || resp.GetActiveTenantId() != membership.Tenant.ID.String() || len(resp.GetTenants()) != 1 {
				t.Fatal("authenticated login did not return the user and active tenant")
			}
			if strings.Contains(resp.String(), stub.loginResult.SessionToken) {
				t.Fatal("browser session token was serialized in the protobuf body")
			}
			cookies := (&http.Response{Header: http.Header{httpkit.HeaderSetCookie: verifyInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)}}).Cookies()
			wantName := "memoh_sid"
			if tc.tls {
				wantName = "__Host-memoh_sid"
			}
			if len(cookies) == 0 {
				t.Fatal("authenticated response did not set a cookie")
			}
			cookie := cookies[0]
			if cookie.Name != wantName || cookie.Value != stub.loginResult.SessionToken || cookie.Secure != tc.tls || !cookie.HttpOnly ||
				cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.Domain != "" || !cookie.Expires.Equal(expires) {
				t.Fatal("session cookie flags or scope incorrect")
			}
			logoutCtx, logoutInfo := connect.NewClientContext(t.Context())
			logoutInfo.RequestHeader().Set("Cookie", cookie.Name+"="+cookie.Value)
			if _, err := client.Logout(logoutCtx, &iamv1.LogoutRequest{}); err != nil {
				t.Fatal(err)
			}
			if gotCC := logoutInfo.ResponseHeader().Get("Cache-Control"); gotCC != "no-store" {
				t.Fatalf("Logout Cache-Control = %q, want no-store", gotCC)
			}
			cleared := (&http.Response{Header: http.Header{httpkit.HeaderSetCookie: logoutInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)}}).Cookies()
			if len(cleared) == 0 || cleared[0].Name != wantName || cleared[0].Value != "" || cleared[0].MaxAge != -1 || cleared[0].Secure != tc.tls {
				t.Fatal("Logout did not expire the same browser cookie")
			}
			if !tc.tls && (len(cleared) != 2 || cleared[1].Name != "__Host-memoh_sid" || !cleared[1].Secure || cleared[1].MaxAge != -1) {
				t.Fatal("local Logout did not expire an existing secure cookie")
			}
		})
	}
}

func TestInternalIAMTransportRoundTrip(t *testing.T) {
	t.Parallel()

	tenantID := public.NewTenantID()
	stub := &stubTransportService{}
	h := transport.New(stub.services(nil), transport.Options{})

	internalSecret := config.NewSecret("test-internal-secret")
	internalReg, internalRouter := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL), httpkit.NewRouter()
	internalReg.UseBeforeAuth(rpckit.NewInternalServerInterceptor(internalSecret))
	h.RegisterInternal(internalReg, internalRouter)

	internalSrv := httptest.NewTestServer(t, httpkit.InternalEdgeMiddleware(internalRouter, nil))
	internalSrv.Start()

	internalClient := iamauthzv1connect.NewAuthzServiceClient(rpckit.NewClient(internalSrv.Client(), internalSrv.URL))

	internalCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	internalCtx, resolveInfo := connect.NewClientContext(internalCtx)
	resolveInfo.RequestHeader().Set("X-Memoh-Internal-Token", internalSecret.ExposeSecret())
	resAccess, err := internalClient.ResolveAccess(internalCtx, &iamauthzv1.ResolveAccessRequest{BearerToken: "good", TenantId: tenantID.String()})
	if err != nil || !resAccess.GetAllowed() || resAccess.GetTenantId() != tenantID.String() || resAccess.GetCredentialIssuerId() == "" {
		t.Fatalf("ResolveAccess failed: resp=%+v err=%v", resAccess, err)
	}

	tenantState, err := internalClient.GetTenantLifecycleState(internalCtx, &iamauthzv1.GetTenantLifecycleStateRequest{TenantId: tenantID.String()})
	if err != nil || !tenantState.GetFound() || tenantState.GetTenantId() != tenantID.String() ||
		tenantState.GetStatus() != string(public.TenantPendingDeletion) || tenantState.GetSuspended() ||
		tenantState.GetDeleteAfter() == nil || tenantState.GetResolvedAt() == nil {
		t.Fatalf("GetTenantLifecycleState failed: resp=%+v err=%v", tenantState, err)
	}
	_, err = internalClient.GetTenantLifecycleState(internalCtx, &iamauthzv1.GetTenantLifecycleStateRequest{TenantId: ""})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)

	userID := public.NewUserID()
	userState, err := internalClient.GetUserLifecycleState(internalCtx, &iamauthzv1.GetUserLifecycleStateRequest{UserId: userID.String()})
	if err != nil || !userState.GetFound() || userState.GetUserId() != userID.String() ||
		userState.GetStatus() != string(public.UserSuspended) ||
		userState.GetSuspendedAt() == nil || userState.GetResolvedAt() == nil {
		t.Fatalf("GetUserLifecycleState failed: resp=%+v err=%v", userState, err)
	}
	_, err = internalClient.GetUserLifecycleState(internalCtx, &iamauthzv1.GetUserLifecycleStateRequest{UserId: "not-a-user-id"})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
}

func TestGetGrantableScopesTransportAuthBoundaries(t *testing.T) {
	t.Parallel()

	userID := public.NewUserID()
	tenantID := public.NewTenantID()
	stub := &stubTransportService{
		grantableScopes: []string{"iam:self:read", "iam:tenant:read"},
	}
	h := transport.New(stub.services(nil), transport.Options{})

	noTenantSession := authctxtest.Customer(userID.UUID(), uuid.Nil(), authctx.SelfRead)
	noTenantSession.SessionID = public.NewSessionID().String()
	patWithSelfRead := authctxtest.Machine(userID.UUID(), uuid.Nil(), authctx.CredentialPAT, authctx.SelfRead)
	patNoSelfRead := authctxtest.Machine(userID.UUID(), tenantID.UUID(), authctx.CredentialPAT, public.PermTenantRead)
	tenantAPIKey := authctxtest.Machine(uuid.NewV7(), tenantID.UUID(), authctx.CredentialTenantAPIKey, public.PermissionsForRole(public.RoleOwner)...)

	srv := rpckittest.NewEdgeServer(
		t,
		h.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithHeaderAuth("Authorization", map[string]authctx.AuthContext{
			"Bearer no-tenant-session": noTenantSession,
			"Bearer pat-self":          patWithSelfRead,
			"Bearer pat-no-self":       patNoSelfRead,
			"Bearer tenant-key":        tenantAPIKey,
		}),
	)
	credClient := iamv1connect.NewCredentialServiceClient(srv.ConnectClient())

	authCtx := func(tok string) (context.Context, *connect.CallInfo) {
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set("Authorization", "Bearer "+tok)
		return ctx, info
	}

	// 1. Account-level session without active tenant succeeds for PERSONAL_ACCESS_TOKEN, fails with auth.tenant_required for TENANT_API_KEY.
	patCtx, patInfo := authCtx("no-tenant-session")
	resp, err := credClient.GetGrantableScopes(patCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN})
	if err != nil || !slices.Equal(resp.GetScopes(), stub.grantableScopes) ||
		stub.lastGrantableIn.UserID != userID || stub.lastGrantableIn.ScopedTenantID != nil ||
		patInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("GetGrantableScopes(PAT, no-tenant session) failed: resp=%+v in=%+v err=%v", resp, stub.lastGrantableIn, err)
	}

	tkCtx, _ := authCtx("no-tenant-session")
	_, err = credClient.GetGrantableScopes(tkCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_TENANT_API_KEY})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeTenantRequired)

	// 2. PAT with iam:self:read succeeds for PERSONAL_ACCESS_TOKEN; PAT without iam:self:read is rejected with auth.forbidden.
	patMachCtx, _ := authCtx("pat-self")
	if _, err = credClient.GetGrantableScopes(patMachCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN}); err != nil {
		t.Fatalf("GetGrantableScopes(PAT caller with iam:self:read) failed: %v", err)
	}
	patNoSelfCtx, _ := authCtx("pat-no-self")
	_, err = credClient.GetGrantableScopes(patNoSelfCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)

	// 3. Tenant API Key caller is rejected at auth boundary and directly in handler defense-in-depth.
	keyCtx, _ := authCtx("tenant-key")
	_, err = credClient.GetGrantableScopes(keyCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_TENANT_API_KEY})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)

	// 4. AccountService login MFA policy and recovery-code completion reject machine credentials (PAT and Tenant API Key).
	acctClient := iamv1connect.NewAccountServiceClient(srv.ConnectClient())
	for _, tok := range []string{"pat-self", "tenant-key"} {
		mCtx, _ := authCtx(tok)
		_, err = acctClient.SetLoginMFA(mCtx, &iamv1.SetLoginMFARequest{Enabled: new(false)})
		rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
		rCtx, _ := authCtx(tok)
		_, err = acctClient.CompleteLoginMFAWithRecoveryCode(rCtx, &iamv1.CompleteLoginMFAWithRecoveryCodeRequest{RecoveryCode: "AAAA-BBBB-CCCC-DDDD"})
		rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	}

	directKeyCtx := authctx.WithContext(t.Context(), tenantAPIKey)
	if _, err = h.Credential.GetGrantableScopes(directKeyCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_TENANT_API_KEY}); err == nil {
		t.Fatal("expected direct CredentialTenantAPIKey call for TENANT_API_KEY to fail")
	}
	if _, err = h.Credential.GetGrantableScopes(directKeyCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN}); err == nil {
		t.Fatal("expected direct CredentialTenantAPIKey call for PERSONAL_ACCESS_TOKEN to fail")
	}
}

func TestStrictTypeIDWireOutputsAndBareUUIDRejection(t *testing.T) {
	t.Parallel()

	ownerID := public.NewUserID()
	tenantID := public.NewTenantID()
	sessID := public.NewSessionID()
	stub := &stubTransportService{
		loginResult: public.LoginResult{
			Outcome:      public.AuthOutcomeAuthenticated,
			User:         public.User{ID: ownerID, Email: "ada@memoh.ai", Status: public.UserActive},
			Tenants:      []public.Membership{{Tenant: public.Tenant{ID: tenantID, Status: public.TenantActive}}},
			Session:      public.Session{ID: sessID.UUID(), ExpiresAt: time.Now().UTC().Add(time.Hour)},
			SessionToken: strings.Repeat("Z", public.SessionTokenLength),
		},
	}
	h := transport.New(stub.services(nil), transport.Options{})

	ac := authctxtest.Customer(ownerID.UUID(), tenantID.UUID(), append(public.PermissionsForRole(public.RoleOwner), authctx.SelfRead)...)
	ac.SessionID = sessID.String()
	ctx := authctx.WithContext(t.Context(), ac)

	// 1. Canonical TypeID wire outputs on Auth, Account, and Credential RPCs.
	otpResp, err := h.Auth.SendEmailOTP(t.Context(), &iamv1.SendEmailOTPRequest{Email: "ada@memoh.ai"})
	if err != nil {
		t.Fatalf("SendEmailOTP failed: %v", err)
	}
	if _, parseErr := public.ParseChallengeID(otpResp.GetChallengeId()); parseErr != nil {
		t.Fatalf("SendEmailOTP challenge_id = %q, want chl_: %v", otpResp.GetChallengeId(), parseErr)
	}

	pkLoginResp, err := h.Auth.BeginPasskeyLogin(t.Context(), &iamv1.BeginPasskeyLoginRequest{})
	if err != nil {
		t.Fatalf("BeginPasskeyLogin failed: %v", err)
	}
	if _, parseErr := public.ParseChallengeID(pkLoginResp.GetChallengeId()); parseErr != nil {
		t.Fatalf("BeginPasskeyLogin challenge_id = %q, want chl_: %v", pkLoginResp.GetChallengeId(), parseErr)
	}

	pkRegResp, err := h.Account.BeginPasskeyRegistration(ctx, &iamv1.BeginPasskeyRegistrationRequest{})
	if err != nil {
		t.Fatalf("BeginPasskeyRegistration failed: %v", err)
	}
	if _, parseErr := public.ParseChallengeID(pkRegResp.GetChallengeId()); parseErr != nil {
		t.Fatalf("BeginPasskeyRegistration challenge_id = %q, want chl_: %v", pkRegResp.GetChallengeId(), parseErr)
	}

	stepUpResp, err := h.Account.BeginStepUp(ctx, &iamv1.BeginStepUpRequest{})
	if err != nil {
		t.Fatalf("BeginStepUp failed: %v", err)
	}
	if _, parseErr := public.ParseChallengeID(stepUpResp.GetChallengeId()); parseErr != nil {
		t.Fatalf("BeginStepUp challenge_id = %q, want chl_: %v", stepUpResp.GetChallengeId(), parseErr)
	}

	pkStepResp, err := h.Account.BeginPasskeyStepUp(ctx, &iamv1.BeginPasskeyStepUpRequest{})
	if err != nil {
		t.Fatalf("BeginPasskeyStepUp failed: %v", err)
	}
	if _, parseErr := public.ParseChallengeID(pkStepResp.GetChallengeId()); parseErr != nil {
		t.Fatalf("BeginPasskeyStepUp challenge_id = %q, want chl_: %v", pkStepResp.GetChallengeId(), parseErr)
	}

	passkeysResp, err := h.Account.ListPasskeys(ctx, &iamv1.ListPasskeysRequest{})
	if err != nil || len(passkeysResp.GetItems()) != 1 {
		t.Fatalf("ListPasskeys = (%+v, %v)", passkeysResp, err)
	}
	if _, parseErr := public.ParsePasskeyID(passkeysResp.GetItems()[0].GetId()); parseErr != nil {
		t.Fatalf("ListPasskeys id = %q, want pky_: %v", passkeysResp.GetItems()[0].GetId(), parseErr)
	}

	oauthResp, err := h.Account.ListOAuthIdentities(ctx, &iamv1.ListOAuthIdentitiesRequest{})
	if err != nil || len(oauthResp.GetItems()) != 1 {
		t.Fatalf("ListOAuthIdentities = (%+v, %v)", oauthResp, err)
	}
	if _, parseErr := public.ParseOAuthIdentityID(oauthResp.GetItems()[0].GetId()); parseErr != nil {
		t.Fatalf("ListOAuthIdentities id = %q, want oai_: %v", oauthResp.GetItems()[0].GetId(), parseErr)
	}

	beginEmailResp, err := h.Account.BeginEmailChange(ctx, &iamv1.BeginEmailChangeRequest{NewEmail: "new@memoh.ai"})
	if err != nil {
		t.Fatalf("BeginEmailChange failed: %v", err)
	}
	if _, parseErr := public.ParseEmailChangeID(beginEmailResp.GetRequestId()); parseErr != nil {
		t.Fatalf("BeginEmailChange request_id = %q, want emc_: %v", beginEmailResp.GetRequestId(), parseErr)
	}

	// 2. VerifyEmailOTP maps bare UUID challenge_id to uuid.Nil() so anti-oracle service path rejects it.
	bareUUID := uuid.NewV4().String()
	if _, err = h.Auth.VerifyEmailOTP(t.Context(), &iamv1.VerifyEmailOTPRequest{ChallengeId: bareUUID}); err != nil {
		t.Fatalf("VerifyEmailOTP(bare UUID) unexpected transport error: %v", err)
	}
	if stub.lastVerifyOTPIn.ChallengeID != uuid.Nil() {
		t.Fatalf("VerifyEmailOTP decoded bare UUID %q to %s, want uuid.Nil()", bareUUID, stub.lastVerifyOTPIn.ChallengeID)
	}
	validChl := public.NewChallengeID()
	if _, err = h.Auth.VerifyEmailOTP(t.Context(), &iamv1.VerifyEmailOTPRequest{ChallengeId: validChl.String()}); err != nil {
		t.Fatalf("VerifyEmailOTP(chl_) unexpected error: %v", err)
	}
	if stub.lastVerifyOTPIn.ChallengeID != validChl.UUID() {
		t.Fatalf("VerifyEmailOTP decoded chl_ to %s, want %s", stub.lastVerifyOTPIn.ChallengeID, validChl.UUID())
	}

	// 3. Bare UUIDs and mismatched prefixes are rejected across all strict typed-ID endpoints.
	wrongPrefix := public.NewUserID().String()
	for _, bad := range []string{bareUUID, wrongPrefix} {
		if _, err = h.Account.RevokeSession(ctx, &iamv1.RevokeSessionRequest{SessionId: bad}); err == nil {
			t.Fatalf("RevokeSession accepted invalid session_id %q", bad)
		}
		if _, err = h.Account.FinishPasskeyRegistration(ctx, &iamv1.FinishPasskeyRegistrationRequest{ChallengeId: bad}); err == nil {
			t.Fatalf("FinishPasskeyRegistration accepted invalid challenge_id %q", bad)
		}
		if _, err = h.Account.RenamePasskey(ctx, &iamv1.RenamePasskeyRequest{PasskeyId: bad, Nickname: "x"}); err == nil {
			t.Fatalf("RenamePasskey accepted invalid passkey_id %q", bad)
		}
		if _, err = h.Account.DeletePasskey(ctx, &iamv1.DeletePasskeyRequest{PasskeyId: bad}); err == nil {
			t.Fatalf("DeletePasskey accepted invalid passkey_id %q", bad)
		}
		if _, err = h.Account.VerifyStepUp(ctx, &iamv1.VerifyStepUpRequest{ChallengeId: bad}); err == nil {
			t.Fatalf("VerifyStepUp accepted invalid challenge_id %q", bad)
		}
		if _, err = h.Account.FinishPasskeyStepUp(ctx, &iamv1.FinishPasskeyStepUpRequest{ChallengeId: bad}); err == nil {
			t.Fatalf("FinishPasskeyStepUp accepted invalid challenge_id %q", bad)
		}
		if _, err = h.Account.ConfirmEmailChange(ctx, &iamv1.ConfirmEmailChangeRequest{RequestId: bad}); err == nil {
			t.Fatalf("ConfirmEmailChange accepted invalid request_id %q", bad)
		}
		if _, err = h.Auth.FinishPasskeyLogin(t.Context(), &iamv1.FinishPasskeyLoginRequest{ChallengeId: bad}); err == nil {
			t.Fatalf("FinishPasskeyLogin accepted invalid challenge_id %q", bad)
		}
		if _, err = h.Auth.FinishPasskeyMFAChallenge(t.Context(), &iamv1.FinishPasskeyMFAChallengeRequest{ChallengeId: bad}); err == nil {
			t.Fatalf("FinishPasskeyMFAChallenge accepted invalid challenge_id %q", bad)
		}
		if _, err = h.Credential.RotateTenantAPIKey(ctx, &iamv1.RotateTenantAPIKeyRequest{KeyId: bad}); err == nil {
			t.Fatalf("RotateTenantAPIKey accepted invalid key_id %q", bad)
		}
		if _, err = h.Credential.RevokeTenantAPIKey(ctx, &iamv1.RevokeTenantAPIKeyRequest{KeyId: bad}); err == nil {
			t.Fatalf("RevokeTenantAPIKey accepted invalid key_id %q", bad)
		}
		if _, err = h.Credential.RotatePersonalAccessToken(ctx, &iamv1.RotatePersonalAccessTokenRequest{TokenId: bad}); err == nil {
			t.Fatalf("RotatePersonalAccessToken accepted invalid token_id %q", bad)
		}
		if _, err = h.Credential.RevokePersonalAccessToken(ctx, &iamv1.RevokePersonalAccessTokenRequest{TokenId: bad}); err == nil {
			t.Fatalf("RevokePersonalAccessToken accepted invalid token_id %q", bad)
		}
	}

	// 4. Canonical TypeIDs succeed on strict typed-ID endpoints and emit canonical TypeID outputs.
	rotKeyResp, err := h.Credential.RotateTenantAPIKey(ctx, &iamv1.RotateTenantAPIKeyRequest{KeyId: public.NewTenantAPIKeyID().String()})
	if err != nil {
		t.Fatalf("RotateTenantAPIKey(tak_) failed: %v", err)
	}
	if _, parseErr := public.ParseTenantAPIKeyID(rotKeyResp.GetKey().GetId()); parseErr != nil {
		t.Fatalf("RotateTenantAPIKey id = %q, want tak_: %v", rotKeyResp.GetKey().GetId(), parseErr)
	}
	if _, parseErr := public.ParseTenantAPIKeyID(rotKeyResp.GetKey().GetRotatedFromId()); parseErr != nil {
		t.Fatalf("RotateTenantAPIKey rotated_from_id = %q, want tak_: %v", rotKeyResp.GetKey().GetRotatedFromId(), parseErr)
	}

	rotPATResp, err := h.Credential.RotatePersonalAccessToken(ctx, &iamv1.RotatePersonalAccessTokenRequest{TokenId: public.NewPersonalAccessTokenID().String()})
	if err != nil {
		t.Fatalf("RotatePersonalAccessToken(pat_) failed: %v", err)
	}
	if _, parseErr := public.ParsePersonalAccessTokenID(rotPATResp.GetToken().GetId()); parseErr != nil {
		t.Fatalf("RotatePersonalAccessToken id = %q, want pat_: %v", rotPATResp.GetToken().GetId(), parseErr)
	}
	if _, parseErr := public.ParsePersonalAccessTokenID(rotPATResp.GetToken().GetRotatedFromId()); parseErr != nil {
		t.Fatalf("RotatePersonalAccessToken rotated_from_id = %q, want pat_: %v", rotPATResp.GetToken().GetRotatedFromId(), parseErr)
	}
}

func TestCredentialServiceMachineAuthorization(t *testing.T) {
	t.Parallel()

	userID := public.NewUserID()
	tenantID := public.NewTenantID()
	patID := public.NewPersonalAccessTokenID()
	keyID := public.NewTenantAPIKeyID()
	stub := &stubTransportService{}
	h := transport.New(stub.services(nil), transport.Options{})

	patManage := authctxtest.Machine(userID.UUID(), tenantID.UUID(), authctx.CredentialPAT,
		authctx.SelfRead, public.PermPATManage, public.PermTenantRead, public.PermTenantKeyManage)
	patManage.CredentialID = patID.String()
	patReadOnly := authctxtest.Machine(userID.UUID(), tenantID.UUID(), authctx.CredentialPAT,
		authctx.SelfRead, public.PermTenantRead)
	patReadOnly.CredentialID = patID.String()
	tenantKey := authctxtest.Machine(keyID.UUID(), tenantID.UUID(), authctx.CredentialTenantAPIKey,
		public.PermTenantRead, public.PermTenantKeyManage)
	tenantKey.CredentialID = keyID.String()

	srv := rpckittest.NewEdgeServer(
		t,
		h.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithHeaderAuth("Authorization", map[string]authctx.AuthContext{
			"Bearer pat-manage":    patManage,
			"Bearer pat-read-only": patReadOnly,
			"Bearer tenant-key":    tenantKey,
		}),
	)
	credClient := iamv1connect.NewCredentialServiceClient(srv.ConnectClient())
	authCtx := func(tok string) context.Context {
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set("Authorization", "Bearer "+tok)
		return ctx
	}

	// PAT with explicit iam:pat:manage + iam:tenant_key:manage can manage both PATs and tenant keys.
	if _, err := credClient.ListPersonalAccessTokens(authCtx("pat-manage"), &iamv1.ListPersonalAccessTokensRequest{}); err != nil {
		t.Fatalf("PAT ListPersonalAccessTokens failed: %v", err)
	}
	if _, err := credClient.CreatePersonalAccessToken(authCtx("pat-manage"), &iamv1.CreatePersonalAccessTokenRequest{Name: "cli", Scopes: []string{string(authctx.SelfRead)}}); err != nil {
		t.Fatalf("PAT CreatePersonalAccessToken failed: %v", err)
	}
	if _, err := credClient.RotatePersonalAccessToken(authCtx("pat-manage"), &iamv1.RotatePersonalAccessTokenRequest{TokenId: patID.String()}); err != nil {
		t.Fatalf("PAT RotatePersonalAccessToken failed: %v", err)
	}
	if _, err := credClient.RevokePersonalAccessToken(authCtx("pat-manage"), &iamv1.RevokePersonalAccessTokenRequest{TokenId: patID.String()}); err != nil {
		t.Fatalf("PAT RevokePersonalAccessToken failed: %v", err)
	}
	if _, err := credClient.CreateTenantAPIKey(authCtx("pat-manage"), &iamv1.CreateTenantAPIKeyRequest{Name: "ci", Scopes: []string{string(public.PermTenantRead)}}); err != nil {
		t.Fatalf("PAT CreateTenantAPIKey failed: %v", err)
	}
	if _, err := credClient.RotateTenantAPIKey(authCtx("pat-manage"), &iamv1.RotateTenantAPIKeyRequest{KeyId: keyID.String()}); err != nil {
		t.Fatalf("PAT RotateTenantAPIKey failed: %v", err)
	}
	if _, err := credClient.RevokeTenantAPIKey(authCtx("pat-manage"), &iamv1.RevokeTenantAPIKeyRequest{KeyId: keyID.String()}); err != nil {
		t.Fatalf("PAT RevokeTenantAPIKey failed: %v", err)
	}

	// Read-only PAT can list PATs and self-revoke, but cannot create/rotate PATs or mutate tenant keys.
	if _, err := credClient.ListPersonalAccessTokens(authCtx("pat-read-only"), &iamv1.ListPersonalAccessTokensRequest{}); err != nil {
		t.Fatalf("read-only PAT ListPersonalAccessTokens failed: %v", err)
	}
	_, err := credClient.CreatePersonalAccessToken(authCtx("pat-read-only"), &iamv1.CreatePersonalAccessTokenRequest{Name: "cli", Scopes: []string{string(authctx.SelfRead)}})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = credClient.RotatePersonalAccessToken(authCtx("pat-read-only"), &iamv1.RotatePersonalAccessTokenRequest{TokenId: patID.String()})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = credClient.CreateTenantAPIKey(authCtx("pat-read-only"), &iamv1.CreateTenantAPIKeyRequest{Name: "ci", Scopes: []string{string(public.PermTenantRead)}})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)

	// Non-human Tenant API Key cannot mint/rotate/revoke tenant keys or access user PAT RPCs.
	_, err = credClient.CreateTenantAPIKey(authCtx("tenant-key"), &iamv1.CreateTenantAPIKeyRequest{Name: "ci", Scopes: []string{string(public.PermTenantRead)}})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeCustomerOnly)
	_, err = credClient.RotateTenantAPIKey(authCtx("tenant-key"), &iamv1.RotateTenantAPIKeyRequest{KeyId: keyID.String()})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeCustomerOnly)
	_, err = credClient.RevokeTenantAPIKey(authCtx("tenant-key"), &iamv1.RevokeTenantAPIKeyRequest{KeyId: keyID.String()})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeCustomerOnly)
	_, err = credClient.ListPersonalAccessTokens(authCtx("tenant-key"), &iamv1.ListPersonalAccessTokensRequest{})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
}

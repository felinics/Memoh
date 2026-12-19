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
		teams:                make(map[public.TeamID]public.Team),
		stepUpExpiresAt:      &stepUpExp,
		passkeyRecoveryCodes: []string{"AAAA-BBBB-CCCC-DDDD", "EEEE-FFFF-GGGG-HHHH"},
	}
	h := transport.New(stub.services(nil), transport.Options{})

	var activeTeamUUID uuid.UUID
	activeActorUUID := ownerID.UUID()

	pubSrv := rpckittest.NewEdgeServer(
		t,
		h.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithAuthenticator(httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
			if r.Header.Get("Authorization") == "Bearer owner-tok" {
				ac := authctxtest.Customer(activeActorUUID, activeTeamUUID, append(public.PermissionsForRole(public.RoleOwner), authctx.SelfRead)...)
				ac.SessionID = public.NewSessionID().String()
				return ac, nil
			}
			return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
		})),
	)

	pubCli := pubSrv.ConnectClient()
	teamClient := iamv1connect.NewTeamServiceClient(pubCli)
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

	createResp, err := teamClient.CreateTeam(ownerCtx(), &iamv1.CreateTeamRequest{Slug: "ada-labs", DisplayName: "Ada Labs"})
	if err != nil {
		t.Fatalf("CreateTeam failed: %v", err)
	}
	parsedTeamID, err := public.ParseTeamID(createResp.GetMembership().GetTeam().GetId())
	if err != nil {
		t.Fatalf("ParseTeamID: %v", err)
	}
	activeTeamUUID = parsedTeamID.UUID()

	getCtx, getInfo := ownerHeaderCtx()
	getResp, err := teamClient.GetCurrentTeam(getCtx, &iamv1.GetCurrentTeamRequest{})
	if err != nil || getResp.GetTeam().GetId() != parsedTeamID.String() ||
		getResp.GetMyRole() != string(public.RoleOwner) ||
		!slices.Contains(getResp.GetPermissions(), string(public.PermTeamWrite)) ||
		getInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("GetCurrentTeam failed: resp=%+v err=%v", getResp, err)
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

	// FinishPasskeyRegistration returns initial recovery codes with Cache-Control: no-store.
	pkCtx, pkInfo := ownerHeaderCtx()
	pkResp, err := accountClient.FinishPasskeyRegistration(pkCtx, &iamv1.FinishPasskeyRegistrationRequest{
		ChallengeId:                    public.NewChallengeID().String(),
		Nickname:                       "Work Laptop",
		CredentialCreationResponseJson: `{}`,
	})
	if err != nil || pkResp.GetPasskey().GetNickname() != "Work Laptop" ||
		!slices.Equal(pkResp.GetRecoveryCodes(), stub.passkeyRecoveryCodes) ||
		pkInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("FinishPasskeyRegistration failed: resp=%+v cache=%q err=%v", pkResp, pkInfo.ResponseHeader().Get("Cache-Control"), err)
	}
	if _, pkyErr := public.ParsePasskeyID(pkResp.GetPasskey().GetId()); pkyErr != nil {
		t.Fatalf("FinishPasskeyRegistration passkey id = %q, want pky_: %v", pkResp.GetPasskey().GetId(), pkyErr)
	}

	// ListMyTeams forwards optional status filters and bidirectional keyset pagination.
	myTeamsResp, err := teamClient.ListMyTeams(ownerCtx(), &iamv1.ListMyTeamsRequest{Statuses: []string{"active"}, PageSize: 12, PageToken: "tok-0"})
	if err != nil || len(myTeamsResp.GetItems()) != 1 || myTeamsResp.GetNextPageToken() != "next-teams" || myTeamsResp.GetPrevPageToken() != "prev-teams" ||
		len(stub.lastMyTeamsIn.Statuses) != 1 || stub.lastMyTeamsIn.Statuses[0] != public.TeamActive ||
		stub.lastMyTeamsIn.PageSize != 12 || stub.lastMyTeamsIn.PageToken != "tok-0" {
		t.Fatalf("ListMyTeams failed: resp=%+v in=%+v err=%v", myTeamsResp, stub.lastMyTeamsIn, err)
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

	// Paginated ListTeamMembers (with hydrated email/display_name/user_status), ListTeamInvitations, ResendTeamInvitation, ListTeamAPIKeys, ListPersonalAccessTokens.
	memResp, err := teamClient.ListTeamMembers(ownerCtx(), &iamv1.ListTeamMembersRequest{Roles: []string{"OWNER"}, Query: "ada", PageSize: 25, PageToken: "tok-1"})
	if err != nil || memResp.GetNextPageToken() != "next-members" || memResp.GetPrevPageToken() != "prev-members" ||
		stub.lastMembersIn.PageSize != 25 || stub.lastMembersIn.PageToken != "tok-1" || stub.lastMembersIn.Query != "ada" ||
		len(memResp.GetItems()) != 1 || memResp.GetItems()[0].GetEmail() != "ada@memoh.ai" ||
		memResp.GetItems()[0].GetDisplayName() != "Ada Lovelace" || memResp.GetItems()[0].GetUserStatus() != string(public.UserActive) {
		t.Fatalf("ListTeamMembers failed: resp=%+v in=%+v err=%v", memResp, stub.lastMembersIn, err)
	}

	resendID := public.NewTeamInvitationID()
	resendResp, err := teamClient.ResendTeamInvitation(ownerCtx(), &iamv1.ResendTeamInvitationRequest{InvitationId: resendID.String()})
	if err != nil || resendResp.GetInvitation().GetId() != resendID.String() || stub.resentInviteID != resendID {
		t.Fatalf("ResendTeamInvitation failed: resp=%+v err=%v", resendResp, err)
	}

	invResp, err := teamClient.ListTeamInvitations(ownerCtx(), &iamv1.ListTeamInvitationsRequest{Statuses: []string{"PENDING"}, Query: "guest", PageSize: 15, PageToken: "tok-2"})
	if err != nil || invResp.GetNextPageToken() != "next-invites" || invResp.GetPrevPageToken() != "prev-invites" ||
		stub.lastInvitesIn.PageSize != 15 || stub.lastInvitesIn.PageToken != "tok-2" {
		t.Fatalf("ListTeamInvitations failed: resp=%+v in=%+v err=%v", invResp, stub.lastInvitesIn, err)
	}

	keyResp, err := credClient.ListTeamAPIKeys(ownerCtx(), &iamv1.ListTeamAPIKeysRequest{Statuses: []string{"ACTIVE"}, Query: "CI", PageSize: 20, PageToken: "tok-3"})
	if err != nil || keyResp.GetNextPageToken() != "next-keys" || keyResp.GetPrevPageToken() != "prev-keys" ||
		stub.lastTeamKeysIn.PageSize != 20 || stub.lastTeamKeysIn.Query != "CI" || stub.lastTeamKeysIn.PageToken != "tok-3" {
		t.Fatalf("ListTeamAPIKeys failed: resp=%+v in=%+v err=%v", keyResp, stub.lastTeamKeysIn, err)
	}
	if _, takErr := public.ParseTeamAPIKeyID(keyResp.GetItems()[0].GetId()); takErr != nil {
		t.Fatalf("ListTeamAPIKeys id = %q, want tak_: %v", keyResp.GetItems()[0].GetId(), takErr)
	}
	if _, takErr := public.ParseTeamAPIKeyID(keyResp.GetItems()[0].GetRotatedFromId()); takErr != nil {
		t.Fatalf("ListTeamAPIKeys rotated_from_id = %q, want tak_: %v", keyResp.GetItems()[0].GetRotatedFromId(), takErr)
	}

	patResp, err := credClient.ListPersonalAccessTokens(ownerCtx(), &iamv1.ListPersonalAccessTokensRequest{Statuses: []string{"ACTIVE"}, ScopedTeamId: parsedTeamID.String(), Query: "CLI", PageSize: 10, PageToken: "tok-4"})
	if err != nil || patResp.GetNextPageToken() != "next-pats" || patResp.GetPrevPageToken() != "prev-pats" ||
		stub.lastPATsIn.PageSize != 10 || stub.lastPATsIn.ScopedTeamID == nil || *stub.lastPATsIn.ScopedTeamID != parsedTeamID {
		t.Fatalf("ListPersonalAccessTokens failed: resp=%+v in=%+v err=%v", patResp, stub.lastPATsIn, err)
	}
	if _, patErr := public.ParsePersonalAccessTokenID(patResp.GetItems()[0].GetId()); patErr != nil {
		t.Fatalf("ListPersonalAccessTokens id = %q, want pat_: %v", patResp.GetItems()[0].GetId(), patErr)
	}
	if _, patErr := public.ParsePersonalAccessTokenID(patResp.GetItems()[0].GetRotatedFromId()); patErr != nil {
		t.Fatalf("ListPersonalAccessTokens rotated_from_id = %q, want pat_: %v", patResp.GetItems()[0].GetRotatedFromId(), patErr)
	}

	// GetGrantableScopes forwards team-key and PAT queries with Cache-Control: no-store.
	stub.grantableScopes = []string{"iam:member:read", "iam:team:read"}
	tkScopeCtx, tkScopeInfo := ownerHeaderCtx()
	tkScopeResp, err := credClient.GetGrantableScopes(tkScopeCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_TEAM_API_KEY})
	if err != nil || !slices.Equal(tkScopeResp.GetScopes(), stub.grantableScopes) ||
		stub.lastGrantableIn.Kind != public.CredentialKindTeamAPIKey ||
		stub.lastGrantableIn.UserID != ownerID ||
		stub.lastGrantableIn.TeamID != parsedTeamID ||
		stub.lastGrantableIn.ScopedTeamID != nil ||
		tkScopeInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("GetGrantableScopes(TEAM_API_KEY) failed: resp=%+v in=%+v err=%v", tkScopeResp, stub.lastGrantableIn, err)
	}

	stub.grantableScopes = []string{"iam:self:read", "iam:team:read"}
	patScopeCtx, patScopeInfo := ownerHeaderCtx()
	patScopeResp, err := credClient.GetGrantableScopes(patScopeCtx, &iamv1.GetGrantableScopesRequest{
		Kind:         iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN,
		ScopedTeamId: parsedTeamID.String(),
	})
	if err != nil || !slices.Equal(patScopeResp.GetScopes(), stub.grantableScopes) ||
		stub.lastGrantableIn.Kind != public.CredentialKindPersonalAccessToken ||
		stub.lastGrantableIn.UserID != ownerID ||
		stub.lastGrantableIn.ScopedTeamID == nil || *stub.lastGrantableIn.ScopedTeamID != parsedTeamID ||
		patScopeInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("GetGrantableScopes(PERSONAL_ACCESS_TOKEN) failed: resp=%+v in=%+v err=%v", patScopeResp, stub.lastGrantableIn, err)
	}

	// GetGrantableScopes rejects UNSPECIFIED/unknown kinds and malformed scoped_team_id.
	_, err = credClient.GetGrantableScopes(ownerCtx(), &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_UNSPECIFIED})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	_, err = credClient.GetGrantableScopes(ownerCtx(), &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind(99)})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	_, err = credClient.GetGrantableScopes(ownerCtx(), &iamv1.GetGrantableScopesRequest{
		Kind:         iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN,
		ScopedTeamId: "not-a-team-id",
	})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)

	// UpdateTeam updates display_name and slug.
	newName, newSlug := "Ada Research", "ada-research"
	updateResp, err := teamClient.UpdateTeam(ownerCtx(), &iamv1.UpdateTeamRequest{DisplayName: &newName, Slug: &newSlug})
	if err != nil || updateResp.GetTeam().GetDisplayName() != "Ada Research" || updateResp.GetTeam().GetSlug() != "ada-research" {
		t.Fatalf("UpdateTeam failed: resp=%+v err=%v", updateResp, err)
	}

	// InspectTeamInvitation works publicly with no-store header and masked email.
	inspectCtx, inspectInfo := connect.NewClientContext(t.Context())
	inspectResp, err := teamClient.InspectTeamInvitation(inspectCtx, &iamv1.InspectTeamInvitationRequest{Token: "mc_tinv_demo"})
	if err != nil || inspectResp.GetMaskedEmail() != "b***@example.com" || inspectInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("InspectTeamInvitation failed: resp=%+v err=%v", inspectResp, err)
	}

	// DeclineTeamInvitation succeeds for authenticated customer.
	if _, decErr := teamClient.DeclineTeamInvitation(ownerCtx(), &iamv1.DeclineTeamInvitationRequest{Token: "mc_tinv_decline"}); decErr != nil || stub.declinedToken != "mc_tinv_decline" {
		t.Fatalf("DeclineTeamInvitation failed: token=%q err=%v", stub.declinedToken, decErr)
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
			membership := public.Membership{Team: public.Team{ID: public.NewTeamID()}}
			stub := &stubTransportService{loginResult: public.LoginResult{
				Outcome: tc.outcome, User: user, Teams: []public.Membership{membership},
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
				if attrs["plane"] != string(authctx.PlaneCustomer) || attrs["actor_id"] != user.ID.UUID().String() || attrs["team_id"] != membership.Team.ID.UUID().String() {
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
				if verifyInfo.ResponseHeader().Get("Set-Cookie") != "" || resp.GetUser() != nil || len(resp.GetTeams()) != 0 || resp.GetActiveTeamId() != "" {
					t.Fatal("denied login response exposed identity or session")
				}
				return
			}
			if resp.GetUser().GetId() != user.ID.String() || resp.GetActiveTeamId() != membership.Team.ID.String() || len(resp.GetTeams()) != 1 {
				t.Fatal("authenticated login did not return the user and active team")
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

	teamID := public.NewTeamID()
	stub := &stubTransportService{}
	h := transport.New(stub.services(nil), transport.Options{})

	internalSecret := config.NewSecret("test-internal-secret")
	internalReg, internalRouter := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL, rpckit.NewInternalServerInterceptor(internalSecret)), httpkit.NewRouter()
	h.RegisterInternal(internalReg, internalRouter)

	internalSrv := httptest.NewTestServer(t, httpkit.InternalEdgeMiddleware(internalRouter, nil))
	internalSrv.Start()

	internalClient := iamauthzv1connect.NewAuthzServiceClient(rpckit.NewClient(internalSrv.Client(), internalSrv.URL))

	internalCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	internalCtx, resolveInfo := connect.NewClientContext(internalCtx)
	resolveInfo.RequestHeader().Set("X-Memoh-Internal-Token", internalSecret.ExposeSecret())
	resAccess, err := internalClient.ResolveAccess(internalCtx, &iamauthzv1.ResolveAccessRequest{BearerToken: "good", TeamId: teamID.String()})
	if err != nil || !resAccess.GetAllowed() || resAccess.GetTeamId() != teamID.String() {
		t.Fatalf("ResolveAccess failed: resp=%+v err=%v", resAccess, err)
	}

	teamState, err := internalClient.GetTeamLifecycleState(internalCtx, &iamauthzv1.GetTeamLifecycleStateRequest{TeamId: teamID.String()})
	if err != nil || !teamState.GetFound() || teamState.GetTeamId() != teamID.String() ||
		teamState.GetStatus() != string(public.TeamPendingDeletion) || teamState.GetSuspended() ||
		teamState.GetDeleteAfter() == nil || teamState.GetResolvedAt() == nil {
		t.Fatalf("GetTeamLifecycleState failed: resp=%+v err=%v", teamState, err)
	}
	_, err = internalClient.GetTeamLifecycleState(internalCtx, &iamauthzv1.GetTeamLifecycleStateRequest{TeamId: ""})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)

	userID := public.NewUserID()
	userState, err := internalClient.GetUserLifecycleState(internalCtx, &iamauthzv1.GetUserLifecycleStateRequest{UserId: userID.String()})
	if err != nil || !userState.GetFound() || userState.GetUserId() != userID.String() ||
		userState.GetStatus() != string(public.UserSuspended) || !userState.GetSuspended() ||
		userState.GetSuspendedAt() == nil || userState.GetResolvedAt() == nil {
		t.Fatalf("GetUserLifecycleState failed: resp=%+v err=%v", userState, err)
	}
	_, err = internalClient.GetUserLifecycleState(internalCtx, &iamauthzv1.GetUserLifecycleStateRequest{UserId: "not-a-user-id"})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
}

func TestGetGrantableScopesTransportAuthBoundaries(t *testing.T) {
	t.Parallel()

	userID := public.NewUserID()
	teamID := public.NewTeamID()
	stub := &stubTransportService{
		grantableScopes: []string{"iam:self:read", "iam:team:read"},
	}
	h := transport.New(stub.services(nil), transport.Options{})

	noTeamSession := authctxtest.Customer(userID.UUID(), uuid.Nil(), authctx.SelfRead)
	noTeamSession.SessionID = public.NewSessionID().String()
	patWithSelfRead := authctxtest.Machine(userID.UUID(), uuid.Nil(), authctx.CredentialPAT, authctx.SelfRead)
	patNoSelfRead := authctxtest.Machine(userID.UUID(), teamID.UUID(), authctx.CredentialPAT, public.PermTeamRead)
	teamAPIKey := authctxtest.Machine(uuid.NewV7(), teamID.UUID(), authctx.CredentialTeamAPIKey, public.PermissionsForRole(public.RoleOwner)...)

	srv := rpckittest.NewEdgeServer(
		t,
		h.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithHeaderAuth("Authorization", map[string]authctx.AuthContext{
			"Bearer no-team-session": noTeamSession,
			"Bearer pat-self":        patWithSelfRead,
			"Bearer pat-no-self":     patNoSelfRead,
			"Bearer team-key":        teamAPIKey,
		}),
	)
	credClient := iamv1connect.NewCredentialServiceClient(srv.ConnectClient())

	authCtx := func(tok string) (context.Context, *connect.CallInfo) {
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set("Authorization", "Bearer "+tok)
		return ctx, info
	}

	// 1. Account-level session without active team succeeds for PERSONAL_ACCESS_TOKEN, fails with auth.team_required for TEAM_API_KEY.
	patCtx, patInfo := authCtx("no-team-session")
	resp, err := credClient.GetGrantableScopes(patCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN})
	if err != nil || !slices.Equal(resp.GetScopes(), stub.grantableScopes) ||
		stub.lastGrantableIn.UserID != userID || stub.lastGrantableIn.ScopedTeamID != nil ||
		patInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("GetGrantableScopes(PAT, no-team session) failed: resp=%+v in=%+v err=%v", resp, stub.lastGrantableIn, err)
	}

	tkCtx, _ := authCtx("no-team-session")
	_, err = credClient.GetGrantableScopes(tkCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_TEAM_API_KEY})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeTeamRequired)

	// 2. PAT with iam:self:read succeeds for PERSONAL_ACCESS_TOKEN; PAT without iam:self:read is rejected with auth.forbidden.
	patMachCtx, _ := authCtx("pat-self")
	if _, err = credClient.GetGrantableScopes(patMachCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN}); err != nil {
		t.Fatalf("GetGrantableScopes(PAT caller with iam:self:read) failed: %v", err)
	}
	patNoSelfCtx, _ := authCtx("pat-no-self")
	_, err = credClient.GetGrantableScopes(patNoSelfCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)

	// 3. Team API Key caller is rejected at auth boundary and directly in handler defense-in-depth.
	keyCtx, _ := authCtx("team-key")
	_, err = credClient.GetGrantableScopes(keyCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_TEAM_API_KEY})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)

	directKeyCtx := authctx.WithContext(t.Context(), teamAPIKey)
	if _, err = h.Credential.GetGrantableScopes(directKeyCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_TEAM_API_KEY}); err == nil {
		t.Fatal("expected direct CredentialTeamAPIKey call for TEAM_API_KEY to fail")
	}
	if _, err = h.Credential.GetGrantableScopes(directKeyCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN}); err == nil {
		t.Fatal("expected direct CredentialTeamAPIKey call for PERSONAL_ACCESS_TOKEN to fail")
	}
}

func TestStrictTypeIDWireOutputsAndBareUUIDRejection(t *testing.T) {
	t.Parallel()

	ownerID := public.NewUserID()
	teamID := public.NewTeamID()
	sessID := public.NewSessionID()
	stub := &stubTransportService{
		loginResult: public.LoginResult{
			Outcome:      public.AuthOutcomeAuthenticated,
			User:         public.User{ID: ownerID, Email: "ada@memoh.ai", Status: public.UserActive},
			Teams:        []public.Membership{{Team: public.Team{ID: teamID, Status: public.TeamActive}}},
			Session:      public.Session{ID: sessID.UUID(), ExpiresAt: time.Now().UTC().Add(time.Hour)},
			SessionToken: strings.Repeat("Z", public.SessionTokenLength),
		},
	}
	h := transport.New(stub.services(nil), transport.Options{})

	ac := authctxtest.Customer(ownerID.UUID(), teamID.UUID(), append(public.PermissionsForRole(public.RoleOwner), authctx.SelfRead)...)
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
		if _, err = h.Credential.RotateTeamAPIKey(ctx, &iamv1.RotateTeamAPIKeyRequest{KeyId: bad}); err == nil {
			t.Fatalf("RotateTeamAPIKey accepted invalid key_id %q", bad)
		}
		if _, err = h.Credential.RevokeTeamAPIKey(ctx, &iamv1.RevokeTeamAPIKeyRequest{KeyId: bad}); err == nil {
			t.Fatalf("RevokeTeamAPIKey accepted invalid key_id %q", bad)
		}
		if _, err = h.Credential.RotatePersonalAccessToken(ctx, &iamv1.RotatePersonalAccessTokenRequest{TokenId: bad}); err == nil {
			t.Fatalf("RotatePersonalAccessToken accepted invalid token_id %q", bad)
		}
		if _, err = h.Credential.RevokePersonalAccessToken(ctx, &iamv1.RevokePersonalAccessTokenRequest{TokenId: bad}); err == nil {
			t.Fatalf("RevokePersonalAccessToken accepted invalid token_id %q", bad)
		}
	}

	// 4. Canonical TypeIDs succeed on strict typed-ID endpoints and emit canonical TypeID outputs.
	rotKeyResp, err := h.Credential.RotateTeamAPIKey(ctx, &iamv1.RotateTeamAPIKeyRequest{KeyId: public.NewTeamAPIKeyID().String()})
	if err != nil {
		t.Fatalf("RotateTeamAPIKey(tak_) failed: %v", err)
	}
	if _, parseErr := public.ParseTeamAPIKeyID(rotKeyResp.GetKey().GetId()); parseErr != nil {
		t.Fatalf("RotateTeamAPIKey id = %q, want tak_: %v", rotKeyResp.GetKey().GetId(), parseErr)
	}
	if _, parseErr := public.ParseTeamAPIKeyID(rotKeyResp.GetKey().GetRotatedFromId()); parseErr != nil {
		t.Fatalf("RotateTeamAPIKey rotated_from_id = %q, want tak_: %v", rotKeyResp.GetKey().GetRotatedFromId(), parseErr)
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

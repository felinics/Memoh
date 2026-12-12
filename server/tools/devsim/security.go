package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/tools/devsim/simlib"
)

const (
	secEvilOrigin           = "https://evil.example"
	secUnregisteredPath     = "/memoh.nonexistent.v1.FakeService/Nope"
	secUnregisteredHTTPPath = "/unregistered-devsim-http-probe"
	secMaxProbeBodyBytes    = 16 << 10
)

type securityReport struct {
	Email  string      `json:"email"`
	UserID string      `json:"user_id"`
	TeamID string      `json:"team_id"`
	Steps  []stepTrace `json:"steps"`
}

type securityClients struct {
	baseURL    string
	httpClient *http.Client
	rawHTTP    *http.Client
	auth       iamv1connect.AuthServiceClient
	account    iamv1connect.AccountServiceClient
	team       iamv1connect.TeamServiceClient
	cred       iamv1connect.CredentialServiceClient
	notif      notificationsv1connect.NotificationServiceClient
	machine    iamv1connect.TeamServiceClient
}

type simSeedCreds struct {
	explicit             bool
	customerSessionToken string
}

type ossSeedJSONDoc struct {
	Credentials struct {
		CustomerSessionToken string `json:"customer_session_token"`
	} `json:"credentials"`
}

func newSecurityClients(baseURL string) (securityClients, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return securityClients{}, fmt.Errorf("create security cookie jar: %w", err)
	}
	browserHTTP := &http.Client{Jar: jar, Timeout: simlib.DefaultHTTPTimeout}
	rawHTTP := &http.Client{Timeout: simlib.DefaultHTTPTimeout}
	browserRPC := rpckit.NewClient(browserHTTP, baseURL)
	rawRPC := rpckit.NewClient(rawHTTP, baseURL)
	return securityClients{
		baseURL:    strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		httpClient: browserHTTP,
		rawHTTP:    rawHTTP,
		auth:       iamv1connect.NewAuthServiceClient(browserRPC),
		account:    iamv1connect.NewAccountServiceClient(browserRPC),
		team:       iamv1connect.NewTeamServiceClient(browserRPC),
		cred:       iamv1connect.NewCredentialServiceClient(browserRPC),
		notif:      notificationsv1connect.NewNotificationServiceClient(browserRPC),
		machine:    iamv1connect.NewTeamServiceClient(rawRPC),
	}, nil
}

func runSecurityScenario(ctx context.Context, opts simOptions) (securityReport, error) {
	creds, err := resolveSeedCreds(opts)
	if err != nil {
		return securityReport{}, err
	}
	clients, err := newSecurityClients(opts.baseURL)
	if err != nil {
		return securityReport{}, err
	}
	if attachErr := simlib.AttachSessionCookie(clients.httpClient.Jar, opts.baseURL, creds.customerSessionToken); attachErr != nil {
		return securityReport{}, attachErr
	}

	var report securityReport
	if err := runSecurityAuthAndTeamChecks(ctx, clients, &report); err != nil {
		return report, err
	}
	if err := runSecurityEdgeAndHygieneChecks(ctx, clients, opts.cfgPath, &report); err != nil {
		return report, err
	}
	return report, nil
}

func runSecurityAuthAndTeamChecks(
	ctx context.Context,
	c securityClients,
	report *securityReport,
) error {
	stepMailDisabled, err := stepVerifyEmailOTPUnavailable(ctx, c.auth)
	if err != nil {
		return err
	}
	report.Steps = append(report.Steps, stepMailDisabled)

	userID, email, teamID, stepSession, err := stepVerifySeededCustomerSession(ctx, c.account, c.team)
	if err != nil {
		return err
	}
	report.UserID, report.Email, report.TeamID = userID, email, teamID
	report.Steps = append(report.Steps, stepSession)

	stepTeam, err := stepVerifyCurrentTeamAndMembers(ctx, c.team, report.TeamID, report.Email)
	if err != nil {
		return err
	}
	report.Steps = append(report.Steps, stepTeam)
	return nil
}

func runSecurityEdgeAndHygieneChecks(
	ctx context.Context,
	c securityClients,
	cfgPath string,
	report *securityReport,
) error {
	steps := []func() (stepTrace, error){
		func() (stepTrace, error) {
			return stepVerifyNarrowPATDenial(ctx, c, report.TeamID, resolveSimCredEnv(cfgPath))
		},
		func() (stepTrace, error) { return stepVerifyCSRFRejected(ctx, c) },
		func() (stepTrace, error) { return stepVerifyUnregisteredRoute404(ctx, c) },
		func() (stepTrace, error) { return stepVerifyNULByteRejected(ctx, c.account) },
		func() (stepTrace, error) { return stepVerifyNegativeLimitRejected(ctx, c.team, report.TeamID) },
		func() (stepTrace, error) { return stepVerifyFabricatedChannelRejected(ctx, c.notif) },
		func() (stepTrace, error) { return stepVerifyMandatoryCategoryProtected(ctx, c.notif) },
	}
	for _, fn := range steps {
		st, err := fn()
		if err != nil {
			return err
		}
		report.Steps = append(report.Steps, st)
	}
	return nil
}

func stepVerifyEmailOTPUnavailable(ctx context.Context, authClient iamv1connect.AuthServiceClient) (stepTrace, error) {
	start := time.Now()
	callCtx, info := connect.NewClientContext(ctx)
	info.RequestHeader().Set(httpkit.HeaderOrigin, simlib.DefaultOrigin)
	_, err := authClient.SendEmailOTP(callCtx, &iamv1.SendEmailOTPRequest{
		Email:  "sim-oss-failclosed@dev.memoh.local",
		Locale: simlib.DefaultLocale,
	})
	if checkErr := simlib.RequireConnectCode(err, connect.CodeFailedPrecondition, iampub.CodeEmailDeliveryUnavailable, "OSS SendEmailOTP fail-closed without mailer"); checkErr != nil {
		return stepTrace{}, checkErr
	}
	return stepTrace{
		Name:       "OSSEmailOTPFailClosed",
		DurationMS: time.Since(start).Milliseconds(),
		Note:       "code=412 detail=" + iampub.CodeEmailDeliveryUnavailable,
	}, nil
}

func stepVerifyCurrentTeamAndMembers(
	ctx context.Context,
	teamClient iamv1connect.TeamServiceClient,
	teamID, email string,
) (stepTrace, error) {
	start := time.Now()
	teamCtx, teamInfo := connect.NewClientContext(ctx)
	teamInfo.RequestHeader().Set(httpkit.DefaultTeamHeader, teamID)
	teamInfo.RequestHeader().Set(httpkit.HeaderRequestID, simlib.SpoofedRequestID)
	teamResp, err := teamClient.GetCurrentTeam(teamCtx, &iamv1.GetCurrentTeamRequest{})
	if err != nil {
		return stepTrace{}, fmt.Errorf("security GetCurrentTeam: %w", err)
	}
	reqID, traceID, corrErr := simlib.RequireResponseCorrelation(teamInfo.ResponseHeader(), simlib.SpoofedRequestID, "GetCurrentTeam")
	if corrErr != nil {
		return stepTrace{}, corrErr
	}
	if valErr := validateCurrentTeamResponse(teamResp, teamID); valErr != nil {
		return stepTrace{}, valErr
	}

	memCtx, memInfo := connect.NewClientContext(ctx)
	memInfo.RequestHeader().Set(httpkit.DefaultTeamHeader, teamID)
	memResp, err := teamClient.ListTeamMembers(memCtx, &iamv1.ListTeamMembersRequest{PageSize: 20})
	if err != nil {
		return stepTrace{}, fmt.Errorf("security ListTeamMembers: %w", err)
	}
	if valErr := validateHydratedOwnerMember(memResp.GetItems(), email); valErr != nil {
		return stepTrace{}, valErr
	}
	return stepTrace{
		Name:       "TeamAndMemberHydration",
		DurationMS: time.Since(start).Milliseconds(),
		TraceID:    traceID,
		Note:       fmt.Sprintf("role=%s perms=%d req=%s", teamResp.GetMyRole(), len(teamResp.GetPermissions()), reqID),
	}, nil
}

func validateCurrentTeamResponse(msg *iamv1.GetCurrentTeamResponse, teamID string) error {
	gotID := msg.GetTeam().GetId()
	if !strings.HasPrefix(gotID, "tm_") || gotID != teamID {
		return fmt.Errorf("security GetCurrentTeam id = %q, want tm_ prefix matching %q", gotID, teamID)
	}
	if msg.GetMyRole() != string(iampub.RoleOwner) {
		return fmt.Errorf("security GetCurrentTeam my_role = %q, want OWNER", msg.GetMyRole())
	}
	if !slices.Contains(msg.GetPermissions(), string(iampub.PermTeamRead)) {
		return fmt.Errorf("security GetCurrentTeam permissions missing %s: %v", iampub.PermTeamRead, msg.GetPermissions())
	}
	return nil
}

func validateHydratedOwnerMember(items []*iamv1.TeamMember, email string) error {
	for _, m := range items {
		if strings.EqualFold(m.GetEmail(), email) {
			if strings.TrimSpace(m.GetDisplayName()) == "" || m.GetUserStatus() != string(iampub.UserActive) {
				return fmt.Errorf("security TeamMember hydration incomplete: %+v", m)
			}
			return nil
		}
	}
	return fmt.Errorf("security ListTeamMembers missing owner %s (got %d items)", email, len(items))
}

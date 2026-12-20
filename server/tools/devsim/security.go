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
	Email    string      `json:"email"`
	UserID   string      `json:"user_id"`
	TenantID string      `json:"tenant_id"`
	Steps    []stepTrace `json:"steps"`
}

type securityClients struct {
	baseURL    string
	httpClient *http.Client
	rawHTTP    *http.Client
	auth       iamv1connect.AuthServiceClient
	account    iamv1connect.AccountServiceClient
	tenant     iamv1connect.TenantServiceClient
	cred       iamv1connect.CredentialServiceClient
	notif      notificationsv1connect.NotificationServiceClient
	machine    iamv1connect.TenantServiceClient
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
		tenant:     iamv1connect.NewTenantServiceClient(browserRPC),
		cred:       iamv1connect.NewCredentialServiceClient(browserRPC),
		notif:      notificationsv1connect.NewNotificationServiceClient(browserRPC),
		machine:    iamv1connect.NewTenantServiceClient(rawRPC),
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
	if err := runSecurityAuthAndTenantChecks(ctx, clients, &report); err != nil {
		return report, err
	}
	if err := runSecurityEdgeAndHygieneChecks(ctx, clients, &report); err != nil {
		return report, err
	}
	return report, nil
}

func runSecurityAuthAndTenantChecks(
	ctx context.Context,
	c securityClients,
	report *securityReport,
) error {
	stepMailDisabled, err := stepVerifyEmailOTPUnavailable(ctx, c.auth)
	if err != nil {
		return err
	}
	report.Steps = append(report.Steps, stepMailDisabled)

	userID, email, tenantID, stepSession, err := stepVerifySeededCustomerSession(ctx, c.account, c.tenant)
	if err != nil {
		return err
	}
	report.UserID, report.Email, report.TenantID = userID, email, tenantID
	report.Steps = append(report.Steps, stepSession)

	stepTenant, err := stepVerifyCurrentTenantAndMembers(ctx, c.tenant, report.TenantID, report.Email)
	if err != nil {
		return err
	}
	report.Steps = append(report.Steps, stepTenant)
	return nil
}

func runSecurityEdgeAndHygieneChecks(
	ctx context.Context,
	c securityClients,
	report *securityReport,
) error {
	steps := []func() (stepTrace, error){
		func() (stepTrace, error) {
			return stepVerifyNarrowPATDenial(ctx, c, report.TenantID)
		},
		func() (stepTrace, error) { return stepVerifyCSRFRejected(ctx, c) },
		func() (stepTrace, error) { return stepVerifyUnregisteredRoute404(ctx, c) },
		func() (stepTrace, error) { return stepVerifyNULByteRejected(ctx, c.account) },
		func() (stepTrace, error) { return stepVerifyNegativeLimitRejected(ctx, c.tenant, report.TenantID) },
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

func stepVerifyCurrentTenantAndMembers(
	ctx context.Context,
	tenantClient iamv1connect.TenantServiceClient,
	tenantID, email string,
) (stepTrace, error) {
	start := time.Now()
	tenantCtx, tenantInfo := connect.NewClientContext(ctx)
	tenantInfo.RequestHeader().Set(httpkit.DefaultTenantHeader, tenantID)
	tenantInfo.RequestHeader().Set(httpkit.HeaderRequestID, simlib.SpoofedRequestID)
	tenantResp, err := tenantClient.GetCurrentTenant(tenantCtx, &iamv1.GetCurrentTenantRequest{})
	if err != nil {
		return stepTrace{}, fmt.Errorf("security GetCurrentTenant: %w", err)
	}
	reqID, traceID, corrErr := simlib.RequireResponseCorrelation(tenantInfo.ResponseHeader(), simlib.SpoofedRequestID, "GetCurrentTenant")
	if corrErr != nil {
		return stepTrace{}, corrErr
	}
	if valErr := validateCurrentTenantResponse(tenantResp, tenantID); valErr != nil {
		return stepTrace{}, valErr
	}

	memCtx, memInfo := connect.NewClientContext(ctx)
	memInfo.RequestHeader().Set(httpkit.DefaultTenantHeader, tenantID)
	memResp, err := tenantClient.ListTenantMembers(memCtx, &iamv1.ListTenantMembersRequest{PageSize: 20})
	if err != nil {
		return stepTrace{}, fmt.Errorf("security ListTenantMembers: %w", err)
	}
	if valErr := validateHydratedOwnerMember(memResp.GetItems(), email); valErr != nil {
		return stepTrace{}, valErr
	}
	return stepTrace{
		Name:       "TenantAndMemberHydration",
		DurationMS: time.Since(start).Milliseconds(),
		TraceID:    traceID,
		Note:       fmt.Sprintf("role=%s perms=%d req=%s", tenantResp.GetMyRole(), len(tenantResp.GetPermissions()), reqID),
	}, nil
}

func validateCurrentTenantResponse(msg *iamv1.GetCurrentTenantResponse, tenantID string) error {
	gotID := msg.GetTenant().GetId()
	if !strings.HasPrefix(gotID, "tnt_") || gotID != tenantID {
		return fmt.Errorf("security GetCurrentTenant id = %q, want tnt_ prefix matching %q", gotID, tenantID)
	}
	if msg.GetMyRole() != string(iampub.RoleOwner) {
		return fmt.Errorf("security GetCurrentTenant my_role = %q, want OWNER", msg.GetMyRole())
	}
	if !slices.Contains(msg.GetPermissions(), string(iampub.PermTenantRead)) {
		return fmt.Errorf("security GetCurrentTenant permissions missing %s: %v", iampub.PermTenantRead, msg.GetPermissions())
	}
	return nil
}

func validateHydratedOwnerMember(items []*iamv1.TenantMember, email string) error {
	for _, m := range items {
		if strings.EqualFold(m.GetEmail(), email) {
			if strings.TrimSpace(m.GetDisplayName()) == "" || m.GetUserStatus() != string(iampub.UserActive) {
				return fmt.Errorf("security TenantMember hydration incomplete: %+v", m)
			}
			return nil
		}
	}
	return fmt.Errorf("security ListTenantMembers missing owner %s (got %d items)", email, len(items))
}

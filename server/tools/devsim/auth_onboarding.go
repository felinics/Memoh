package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	notifv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	notifpub "github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/tools/devsim/simlib"
)

func runOSSAuthOnboardingScenario(ctx context.Context, opts simOptions) (authOnboardingReport, error) {
	creds, err := resolveSeedCreds(opts)
	if err != nil {
		return authOnboardingReport{}, err
	}
	clients, err := simlib.NewOnboardingClients(opts.baseURL)
	if err != nil {
		return authOnboardingReport{}, err
	}
	if attachErr := simlib.AttachSessionCookie(clients.HTTPClient.Jar, opts.baseURL, creds.customerSessionToken); attachErr != nil {
		return authOnboardingReport{}, attachErr
	}
	accountClient := iamv1connect.NewAccountServiceClient(rpckit.NewClient(clients.HTTPClient, opts.baseURL))

	userID, email, activeTenantID, stepSession, err := stepVerifySeededCustomerSession(ctx, accountClient, clients.Tenant)
	if err != nil {
		return authOnboardingReport{}, err
	}
	report := authOnboardingReport{
		Email:    email,
		UserID:   userID,
		TenantID: activeTenantID,
		Steps:    []stepTrace{stepSession},
	}

	shortID := strings.ReplaceAll(uuid.NewV4().String(), "-", "")[:10]
	tenantID, stepTenant, err := simlib.StepCreateTenant(
		ctx,
		clients.Tenant,
		"devsim-"+shortID,
		"DevSim Tenant "+shortID,
		activeTenantID,
		simlib.AuthOnboardingOptions{
			ExtraQuotaErrorCodes: []string{iampub.CodeSingleTenantMode},
			QuotaFallbackNote:    "single_tenant or max_tenants_per_user active; using default tenant",
		},
	)
	if err != nil {
		return report, err
	}
	report.TenantID = tenantID
	report.Steps = append(report.Steps, stepTenant)

	stepPrefs, err := stepVerifyPreferencesRoundTrip(ctx, clients.Notif)
	if err != nil {
		return report, err
	}
	report.Steps = append(report.Steps, stepPrefs)

	inboxCount, stepInbox, err := simlib.StepListInboxItems(ctx, clients.Notif)
	if err != nil {
		return report, err
	}
	report.InboxCount = inboxCount
	report.Steps = append(report.Steps, stepInbox)
	return report, nil
}

func stepVerifySeededCustomerSession(
	ctx context.Context,
	accountClient iamv1connect.AccountServiceClient,
	tenantClient iamv1connect.TenantServiceClient,
) (string, string, string, stepTrace, error) {
	start := time.Now()
	meCtx, meInfo := connect.NewClientContext(ctx)
	meResp, err := accountClient.GetMe(meCtx, &iamv1.GetMeRequest{})
	if err != nil {
		return "", "", "", stepTrace{}, fmt.Errorf("seeded GetMe: %w", err)
	}
	user := meResp.GetUser()
	if user.GetId() == "" || user.GetEmail() == "" {
		return "", "", "", stepTrace{}, errors.New("seeded GetMe returned empty user identity")
	}

	tenantsResp, err := tenantClient.ListMyTenants(ctx, &iamv1.ListMyTenantsRequest{})
	if err != nil {
		return "", "", "", stepTrace{}, fmt.Errorf("seeded ListMyTenants: %w", err)
	}
	var tenantID string
	for _, item := range tenantsResp.GetItems() {
		if id := item.GetTenant().GetId(); id != "" {
			tenantID = id
			break
		}
	}
	if tenantID == "" {
		return "", "", "", stepTrace{}, errors.New("seeded customer session has no tenant membership")
	}
	return user.GetId(), user.GetEmail(), tenantID, stepTrace{
		Name:       "SeededCustomerSession",
		DurationMS: time.Since(start).Milliseconds(),
		TraceID:    meInfo.ResponseHeader().Get(httpkit.HeaderTraceID),
		Note:       "tenants=" + strconv.Itoa(len(tenantsResp.GetItems())),
	}, nil
}

func stepVerifyPreferencesRoundTrip(
	ctx context.Context,
	notifClient notificationsv1connect.NotificationServiceClient,
) (stepTrace, error) {
	start := time.Now()
	initial, err := notifClient.GetPreferences(ctx, &notifv1.GetPreferencesRequest{})
	if err != nil {
		return stepTrace{}, fmt.Errorf("GetPreferences: %w", err)
	}
	if !hasInAppChannelPreference(initial.GetPreferences(), string(notifpub.CategoryOperational)) {
		return stepTrace{}, errors.New("GetPreferences missing OPERATIONAL/in_app entry")
	}

	updCtx, updInfo := connect.NewClientContext(ctx)
	updInfo.RequestHeader().Set(httpkit.HeaderOrigin, simlib.DefaultOrigin)
	if _, err := notifClient.UpdatePreferences(updCtx, &notifv1.UpdatePreferencesRequest{
		Patches: []*notifv1.ChannelPreferencePatch{
			{
				Category: string(notifpub.CategoryOperational),
				Channel:  string(notifpub.ChannelInApp),
				Action:   &notifv1.ChannelPreferencePatch_Enabled{Enabled: false},
			},
		},
	}); err != nil {
		return stepTrace{}, fmt.Errorf("UpdatePreferences: %w", err)
	}

	resetCtx, resetInfo := connect.NewClientContext(ctx)
	resetInfo.RequestHeader().Set(httpkit.HeaderOrigin, simlib.DefaultOrigin)
	if _, err := notifClient.ResetPreferences(resetCtx, &notifv1.ResetPreferencesRequest{
		Category: new(string(notifpub.CategoryOperational)),
	}); err != nil {
		return stepTrace{}, fmt.Errorf("ResetPreferences: %w", err)
	}
	return stepTrace{
		Name:       "Preferences4NFRoundTrip",
		DurationMS: time.Since(start).Milliseconds(),
		TraceID:    updInfo.ResponseHeader().Get(httpkit.HeaderTraceID),
		Note:       "categories=" + strconv.Itoa(len(initial.GetPreferences())),
	}, nil
}

func hasInAppChannelPreference(prefs []*notifv1.CategoryPreference, category string) bool {
	for _, cat := range prefs {
		if cat.GetCategory() != category {
			continue
		}
		for _, ch := range cat.GetChannels() {
			if ch.GetChannel() == string(notifpub.ChannelInApp) {
				return true
			}
		}
	}
	return false
}

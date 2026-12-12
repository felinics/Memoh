package simlib

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	notifv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	sitev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1/sitev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	// SimLoadEmail is the dedicated synthetic email used by bounded continuous load tests.
	SimLoadEmail = "sim-load@dev.memoh.local"
	// SimLoadTeamSlug is the dedicated isolated tenant slug used by bounded continuous load tests.
	SimLoadTeamSlug = "sim-load"
	// SimLoadTeamName is the display name of the dedicated continuous load tenant.
	SimLoadTeamName = "DevSim Isolated Load Tenant"
	// InvalidInviteProbeArg is the intentionally invalid invitation token used to exercise 4xx observability paths.
	InvalidInviteProbeArg = "invalid-devsim-load-probe"
)

// LoadReport summarizes throughput, outcome counts, and latency percentiles from a bounded load run.
type LoadReport struct {
	// TenantSlug is the isolated load-test tenant slug.
	TenantSlug string `json:"tenant_slug"`
	// TenantTeamID is the isolated load-test team TypeID.
	TenantTeamID string `json:"tenant_team_id,omitzero"`
	// TargetRPS is the configured request rate per second.
	TargetRPS float64 `json:"target_rps"`
	// AchievedRPS is the realized request rate per second.
	AchievedRPS float64 `json:"achieved_rps"`
	// ElapsedSeconds is the total wall-clock duration in seconds.
	ElapsedSeconds float64 `json:"elapsed_seconds"`
	// TotalRequests is the total completed requests excluding canceled tail calls.
	TotalRequests int `json:"total_requests"`
	// Succeeded is the count of successful requests.
	Succeeded int `json:"succeeded"`
	// Expected4xx is the count of intentional client 4xx probes that matched expected Connect codes.
	Expected4xx int `json:"expected_4xx"`
	// UnexpectedErrors is the count of unexpected request errors.
	UnexpectedErrors int `json:"unexpected_errors"`
	// P50LatencyMS is the 50th percentile request latency in milliseconds.
	P50LatencyMS float64 `json:"p50_latency_ms"`
	// P95LatencyMS is the 95th percentile request latency in milliseconds.
	P95LatencyMS float64 `json:"p95_latency_ms"`
	// P99LatencyMS is the 99th percentile request latency in milliseconds.
	P99LatencyMS float64 `json:"p99_latency_ms"`
}

// LoadClients bundles cookie-authenticated RPC clients for continuous load traffic.
type LoadClients struct {
	// HTTPClient is the underlying authenticated cookie-jar HTTP client.
	HTTPClient *http.Client
	// Auth calls IAM AuthService RPCs.
	Auth iamv1connect.AuthServiceClient
	// Team calls IAM TeamService RPCs.
	Team iamv1connect.TeamServiceClient
	// Notif calls Notifications NotificationService RPCs.
	Notif notificationsv1connect.NotificationServiceClient
	// Site calls SiteService RPCs.
	Site sitev1connect.SiteServiceClient
}

// LoadOpFunc executes one request tick for sequence number seq and reports whether a 4xx error was intentional.
type LoadOpFunc func(ctx context.Context, clients LoadClients, teamID string, seq int) (expected4xx bool, err error)

// NewLoadClients constructs cookie-jar backed RPC clients targeting baseURL.
func NewLoadClients(baseURL string) (LoadClients, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return LoadClients{}, fmt.Errorf("create load cookie jar: %w", err)
	}
	httpClient := &http.Client{Jar: jar, Timeout: DefaultHTTPTimeout}
	rpcClient := rpckit.NewClient(httpClient, baseURL)
	return LoadClients{
		HTTPClient: httpClient,
		Auth:       iamv1connect.NewAuthServiceClient(rpcClient),
		Team:       iamv1connect.NewTeamServiceClient(rpcClient),
		Notif:      notificationsv1connect.NewNotificationServiceClient(rpcClient),
		Site:       sitev1connect.NewSiteServiceClient(rpcClient),
	}, nil
}

// AttachSessionCookie stores a customer session cookie matching baseURL's scheme into jar.
func AttachSessionCookie(jar http.CookieJar, baseURL, sessionToken string) error {
	if jar == nil {
		return errors.New("devsim: cookie jar is required")
	}
	trimmed := strings.TrimSpace(sessionToken)
	if trimmed == "" {
		return errors.New("devsim: customer session token is required")
	}
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("devsim: invalid base URL %q", baseURL)
	}
	isTLS := strings.EqualFold(parsed.Scheme, "https")
	rawCookie := iampub.SessionCookieName("", !isTLS) + "=" + trimmed + "; Path=/; HttpOnly; SameSite=Lax"
	if isTLS {
		rawCookie += "; Secure"
	}
	cookie, err := http.ParseSetCookie(rawCookie)
	if err != nil {
		return fmt.Errorf("devsim: build session cookie: %w", err)
	}
	jar.SetCookies(parsed, []*http.Cookie{cookie})
	return nil
}

// RunContinuousLoadWithSession authenticates via an existing customer session token and executes op at targetRPS for duration.
func RunContinuousLoadWithSession(
	ctx context.Context,
	baseURL string,
	sessionToken string,
	targetRPS float64,
	duration time.Duration,
	quotaOpts AuthOnboardingOptions,
	op LoadOpFunc,
) (LoadReport, error) {
	if targetRPS <= 0 {
		return LoadReport{}, errors.New("devsim: -rps must be positive")
	}
	if duration <= 0 {
		return LoadReport{}, errors.New("devsim: -duration must be positive")
	}
	if op == nil {
		op = DefaultOSSLoadOp
	}

	clients, err := NewLoadClients(baseURL)
	if err != nil {
		return LoadReport{}, err
	}
	if attachErr := AttachSessionCookie(clients.HTTPClient.Jar, baseURL, sessionToken); attachErr != nil {
		return LoadReport{}, attachErr
	}
	teamID, err := bootstrapSeededLoadTenant(ctx, clients, quotaOpts)
	if err != nil {
		return LoadReport{}, fmt.Errorf("bootstrap seeded sim-load tenant: %w", err)
	}

	runCtx, cancel := context.WithTimeout(ctx, duration)
	defer cancel()

	interval := max(time.Duration(float64(time.Second)/targetRPS), time.Millisecond)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	return runLoadLoop(runCtx, ticker, clients, teamID, targetRPS, op), nil
}

func bootstrapSeededLoadTenant(
	ctx context.Context,
	clients LoadClients,
	quotaOpts AuthOnboardingOptions,
) (string, error) {
	listed, err := clients.Team.ListMyTeams(ctx, &iamv1.ListMyTeamsRequest{})
	if err != nil {
		return "", fmt.Errorf("ListMyTeams: %w", err)
	}
	var fallbackTeamID string
	for _, item := range listed.GetItems() {
		team := item.GetTeam()
		if team.GetSlug() == SimLoadTeamSlug {
			return team.GetId(), nil
		}
		if fallbackTeamID == "" && team.GetId() != "" {
			fallbackTeamID = team.GetId()
		}
	}
	if teamID, _, createErr := StepCreateTeam(ctx, clients.Team, SimLoadTeamSlug, SimLoadTeamName, fallbackTeamID, quotaOpts); createErr == nil && teamID != "" {
		return teamID, nil
	}
	if fallbackTeamID == "" {
		return "", errors.New("seeded customer session has no active team")
	}
	return fallbackTeamID, nil
}

// RunContinuousLoad bootstraps the isolated sim-load tenant and executes op at targetRPS for duration.
func RunContinuousLoad(
	ctx context.Context,
	baseURL string,
	targetRPS float64,
	duration time.Duration,
	mp *MailpitClient,
	quotaOpts AuthOnboardingOptions,
	op LoadOpFunc,
) (LoadReport, error) {
	if targetRPS <= 0 {
		return LoadReport{}, errors.New("devsim: -rps must be positive")
	}
	if duration <= 0 {
		return LoadReport{}, errors.New("devsim: -duration must be positive")
	}
	if op == nil {
		op = DefaultOSSLoadOp
	}

	clients, err := NewLoadClients(baseURL)
	if err != nil {
		return LoadReport{}, err
	}
	teamID, err := bootstrapSimLoadTenant(ctx, clients, mp, quotaOpts)
	if err != nil {
		return LoadReport{}, fmt.Errorf("bootstrap sim-load tenant: %w", err)
	}

	runCtx, cancel := context.WithTimeout(ctx, duration)
	defer cancel()

	interval := max(time.Duration(float64(time.Second)/targetRPS), time.Millisecond)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	return runLoadLoop(runCtx, ticker, clients, teamID, targetRPS, op), nil
}

func runLoadLoop(
	runCtx context.Context,
	ticker *time.Ticker,
	clients LoadClients,
	teamID string,
	targetRPS float64,
	op LoadOpFunc,
) LoadReport {
	started := time.Now()
	var (
		latencies        []float64
		succeeded        int
		expected4xx      int
		unexpectedErrors int
		seq              int
	)
	for {
		select {
		case <-runCtx.Done():
			elapsed := time.Since(started).Seconds()
			return BuildLoadReport(teamID, targetRPS, elapsed, latencies, succeeded, expected4xx, unexpectedErrors)
		case <-ticker.C:
			seq++
			reqStart := time.Now()
			exp4xx, reqErr := op(runCtx, clients, teamID, seq)
			if errors.Is(reqErr, context.Canceled) || errors.Is(reqErr, context.DeadlineExceeded) {
				continue
			}
			latencies = append(latencies, float64(time.Since(reqStart).Microseconds())/1000.0)
			switch {
			case reqErr == nil:
				succeeded++
			case exp4xx && IsClient4xxConnectError(reqErr):
				expected4xx++
			default:
				unexpectedErrors++
			}
		}
	}
}

func bootstrapSimLoadTenant(
	ctx context.Context,
	clients LoadClients,
	mp *MailpitClient,
	quotaOpts AuthOnboardingOptions,
) (string, error) {
	challengeID, _, err := StepSendEmailOTP(ctx, clients.Auth, SimLoadEmail)
	if err != nil {
		return "", err
	}
	code, _, err := StepExtractOTPFromMailpit(ctx, mp, SimLoadEmail)
	if err != nil {
		return "", err
	}
	_, activeTeamID, _, err := verifyEmailOTP(ctx, clients.Auth, SimLoadEmail, challengeID, code, SimLoadTeamName)
	if err != nil {
		return "", err
	}
	if teamID, _, createErr := StepCreateTeam(ctx, clients.Team, SimLoadTeamSlug, SimLoadTeamName, activeTeamID, quotaOpts); createErr == nil && teamID != "" {
		return teamID, nil
	}
	return activeTeamID, nil
}

// DefaultOSSLoadOp executes the standard OSS mixed read and 5% intentional 4xx workload.
func DefaultOSSLoadOp(ctx context.Context, clients LoadClients, teamID string, seq int) (bool, error) {
	slot := seq % 20
	switch {
	case slot == 19:
		_, err := clients.Team.InspectTeamInvitation(ctx, &iamv1.InspectTeamInvitationRequest{
			Token: InvalidInviteProbeArg,
		})
		return true, err
	case slot >= 16:
		_, err := clients.Notif.GetUnreadCount(ctx, &notifv1.GetUnreadCountRequest{ScopeTeamId: &teamID})
		return false, err
	case slot%4 == 0:
		_, err := clients.Site.GetSiteMeta(ctx, &sitev1.GetSiteMetaRequest{})
		return false, err
	case slot%4 == 1:
		_, err := clients.Notif.GetPreferences(ctx, &notifv1.GetPreferencesRequest{})
		return false, err
	case slot%4 == 2:
		_, err := clients.Notif.ListInboxItems(ctx, &notifv1.ListInboxItemsRequest{PageSize: 10})
		return false, err
	default:
		callCtx, info := connect.NewClientContext(ctx)
		info.RequestHeader().Set(httpkit.DefaultTeamHeader, teamID)
		_, err := clients.Team.GetCurrentTeam(callCtx, &iamv1.GetCurrentTeamRequest{})
		return false, err
	}
}

// IsClient4xxConnectError reports whether err has an expected client-side 4xx Connect error code.
func IsClient4xxConnectError(err error) bool {
	if err == nil {
		return false
	}
	switch connect.CodeOf(err) {
	case connect.CodeInvalidArgument, connect.CodeNotFound, connect.CodeFailedPrecondition, connect.CodePermissionDenied:
		return true
	default:
		return false
	}
}

// BuildLoadReport computes throughput and latency percentile statistics from raw request latencies.
func BuildLoadReport(
	teamID string,
	targetRPS, elapsedSec float64,
	latencies []float64,
	succeeded, expected4xx, unexpectedErrors int,
) LoadReport {
	total := len(latencies)
	achieved := 0.0
	if elapsedSec > 0 {
		achieved = float64(total) / elapsedSec
	}
	sorted := slices.Clone(latencies)
	slices.Sort(sorted)
	return LoadReport{
		TenantSlug:       SimLoadTeamSlug,
		TenantTeamID:     teamID,
		TargetRPS:        targetRPS,
		AchievedRPS:      Round2(achieved),
		ElapsedSeconds:   Round2(elapsedSec),
		TotalRequests:    total,
		Succeeded:        succeeded,
		Expected4xx:      expected4xx,
		UnexpectedErrors: unexpectedErrors,
		P50LatencyMS:     Round2(Percentile(sorted, 0.50)),
		P95LatencyMS:     Round2(Percentile(sorted, 0.95)),
		P99LatencyMS:     Round2(Percentile(sorted, 0.99)),
	}
}

// Percentile returns the nearest-rank percentile p (0..1) from an already-sorted slice of values.
func Percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := max(int(math.Ceil(p*float64(len(sorted))))-1, 0)
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// Round2 rounds v to two decimal places.
func Round2(v float64) float64 {
	return math.Round(v*100) / 100
}

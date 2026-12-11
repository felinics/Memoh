package simlib

import (
	"context"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"slices"
	"strings"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	notifv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	iampub "github.com/felinics/memoh/v2/domains/iam/public"
	"github.com/felinics/memoh/v2/kernel/httpkit"
	"github.com/felinics/memoh/v2/kernel/rpckit"
)

const defaultTeamQuotaFallbackNote = "max_teams_per_user quota respected; using provisioned team"

// AuthOnboardingReport summarizes the end-to-end OTP onboarding and workspace simulation.
type AuthOnboardingReport struct {
	// Email is the synthetic onboarding user email.
	Email string `json:"email"`
	// UserID is the created user's canonical TypeID.
	UserID string `json:"user_id"`
	// TeamID is the active or created team's canonical TypeID.
	TeamID string `json:"team_id"`
	// InvitationID is the created team invitation identifier.
	InvitationID string `json:"invitation_id"`
	// InboxCount is the number of inbox items returned after onboarding.
	InboxCount int `json:"inbox_count"`
	// Steps records timing and trace details for each RPC/Mailpit step.
	Steps []StepTrace `json:"steps"`
}

// AuthOnboardingOptions customizes CreateTeam quota-fallback handling during onboarding.
type AuthOnboardingOptions struct {
	// ExtraQuotaErrorCodes lists additional domain error detail codes treated as expected team-creation quota limits.
	ExtraQuotaErrorCodes []string
	// QuotaFallbackNote overrides the step note emitted when falling back to the auto-provisioned team.
	QuotaFallbackNote string
}

// OnboardingClients bundles cookie-authenticated ConnectRPC clients for onboarding flows.
type OnboardingClients struct {
	// HTTPClient is the shared cookie-jar HTTP client.
	HTTPClient *http.Client
	// Auth calls IAM AuthService RPCs.
	Auth iamv1connect.AuthServiceClient
	// Team calls IAM TeamService RPCs.
	Team iamv1connect.TeamServiceClient
	// Notif calls Notifications NotificationService RPCs.
	Notif notificationsv1connect.NotificationServiceClient
}

// NewOnboardingClients constructs cookie-jar backed ConnectRPC clients for baseURL.
func NewOnboardingClients(baseURL string) (OnboardingClients, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return OnboardingClients{}, fmt.Errorf("create cookie jar: %w", err)
	}
	client := &http.Client{Jar: jar, Timeout: DefaultHTTPTimeout}
	rpcClient := rpckit.NewClient(client, baseURL)
	return OnboardingClients{
		HTTPClient: client,
		Auth:       iamv1connect.NewAuthServiceClient(rpcClient),
		Team:       iamv1connect.NewTeamServiceClient(rpcClient),
		Notif:      notificationsv1connect.NewNotificationServiceClient(rpcClient),
	}, nil
}

// RunAuthOnboarding executes the 6-step OTP login, team creation, invitation, and inbox verification flow.
func RunAuthOnboarding(
	ctx context.Context,
	baseURL string,
	mp *MailpitClient,
	opts AuthOnboardingOptions,
) (AuthOnboardingReport, error) {
	clients, err := NewOnboardingClients(baseURL)
	if err != nil {
		return AuthOnboardingReport{}, err
	}

	shortID := strings.ReplaceAll(uuid.NewV4().String(), "-", "")[:10]
	email := fmt.Sprintf("devsim-onboard-%s@dev.memoh.local", shortID)
	report := AuthOnboardingReport{Email: email}

	if err := runOnboardingAuthSteps(ctx, clients.Auth, mp, &report); err != nil {
		return report, err
	}
	if err := runOnboardingWorkspaceSteps(ctx, clients, shortID, opts, &report); err != nil {
		return report, err
	}
	return report, nil
}

func runOnboardingAuthSteps(
	ctx context.Context,
	authClient iamv1connect.AuthServiceClient,
	mp *MailpitClient,
	report *AuthOnboardingReport,
) error {
	challengeID, step1, err := StepSendEmailOTP(ctx, authClient, report.Email)
	if err != nil {
		return err
	}
	report.Steps = append(report.Steps, step1)

	otpCode, step2, err := StepExtractOTPFromMailpit(ctx, mp, report.Email)
	if err != nil {
		return err
	}
	report.Steps = append(report.Steps, step2)

	userID, teamID, step3, err := StepVerifyEmailOTP(ctx, authClient, report.Email, challengeID, otpCode)
	if err != nil {
		return err
	}
	report.UserID = userID
	report.TeamID = teamID
	report.Steps = append(report.Steps, step3)
	return nil
}

func runOnboardingWorkspaceSteps(
	ctx context.Context,
	clients OnboardingClients,
	shortID string,
	opts AuthOnboardingOptions,
	report *AuthOnboardingReport,
) error {
	teamSlug := "devsim-" + shortID
	inviteeEmail := fmt.Sprintf("devsim-invitee-%s@dev.memoh.local", shortID)

	createdTeamID, step4, err := StepCreateTeam(ctx, clients.Team, teamSlug, "DevSim Team "+shortID, report.TeamID, opts)
	if err != nil {
		return err
	}
	report.TeamID = createdTeamID
	report.Steps = append(report.Steps, step4)

	invID, step5, err := StepCreateTeamInvitation(ctx, clients.Team, report.TeamID, inviteeEmail)
	if err != nil {
		return err
	}
	report.InvitationID = invID
	report.Steps = append(report.Steps, step5)

	inboxCount, step6, err := StepListInboxItems(ctx, clients.Notif)
	if err != nil {
		return err
	}
	report.InboxCount = inboxCount
	report.Steps = append(report.Steps, step6)
	return nil
}

// StepSendEmailOTP initiates an email OTP authentication challenge for email.
func StepSendEmailOTP(
	ctx context.Context,
	authClient iamv1connect.AuthServiceClient,
	email string,
) (string, StepTrace, error) {
	start := time.Now()
	callCtx, info := connect.NewClientContext(ctx)
	info.RequestHeader().Set(httpkit.HeaderOrigin, DefaultOrigin)
	resp, err := authClient.SendEmailOTP(callCtx, &iamv1.SendEmailOTPRequest{
		Email:  email,
		Locale: DefaultLocale,
	})
	if err != nil {
		return "", StepTrace{}, fmt.Errorf("SendEmailOTP: %w", err)
	}
	return resp.GetChallengeId(), StepTrace{
		Name:       "SendEmailOTP",
		DurationMS: time.Since(start).Milliseconds(),
		TraceID:    info.ResponseHeader().Get(httpkit.HeaderTraceID),
	}, nil
}

// StepExtractOTPFromMailpit waits for an OTP email sent to email and returns its 6-digit verification code.
func StepExtractOTPFromMailpit(
	ctx context.Context,
	mp *MailpitClient,
	email string,
) (string, StepTrace, error) {
	start := time.Now()
	msg, err := mp.WaitForMessage(ctx, OTPPollTimeout, func(m MailpitMessageSummary) bool {
		for _, recipient := range m.To {
			if strings.EqualFold(strings.TrimSpace(recipient.Address), email) {
				return true
			}
		}
		return false
	})
	if err != nil {
		return "", StepTrace{}, fmt.Errorf("wait OTP email for %s: %w", email, err)
	}
	detail, err := mp.GetMessage(ctx, msg.ID)
	if err != nil {
		return "", StepTrace{}, fmt.Errorf("fetch OTP email %s: %w", msg.ID, err)
	}
	code, err := ExtractOTPCode(detail.Text)
	if err != nil {
		return "", StepTrace{}, err
	}
	return code, StepTrace{
		Name:       "WaitMailpitOTP",
		DurationMS: time.Since(start).Milliseconds(),
		Note:       "mailpit_id=" + msg.ID,
	}, nil
}

// StepVerifyEmailOTP completes email OTP authentication and returns the authenticated user ID and active team ID.
func StepVerifyEmailOTP(
	ctx context.Context,
	authClient iamv1connect.AuthServiceClient,
	email, challengeID, code string,
) (string, string, StepTrace, error) {
	start := time.Now()
	callCtx, info := connect.NewClientContext(ctx)
	info.RequestHeader().Set(httpkit.HeaderOrigin, DefaultOrigin)
	resp, err := authClient.VerifyEmailOTP(callCtx, &iamv1.VerifyEmailOTPRequest{
		Email:           email,
		ChallengeId:     challengeID,
		Code:            code,
		UserDisplayName: UserDisplayName,
	})
	if err != nil {
		return "", "", StepTrace{}, fmt.Errorf("VerifyEmailOTP: %w", err)
	}
	if resp.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED {
		return "", "", StepTrace{}, fmt.Errorf("VerifyEmailOTP unexpected outcome: %v", resp.GetOutcome())
	}
	return resp.GetUser().GetId(), resp.GetActiveTeamId(), StepTrace{
		Name:       "VerifyEmailOTP",
		DurationMS: time.Since(start).Milliseconds(),
		TraceID:    info.ResponseHeader().Get(httpkit.HeaderTraceID),
	}, nil
}

// StepCreateTeam creates a new team or falls back to fallbackTeamID when a configured team-creation quota is reached.
func StepCreateTeam(
	ctx context.Context,
	teamClient iamv1connect.TeamServiceClient,
	slug, displayName, fallbackTeamID string,
	opts AuthOnboardingOptions,
) (string, StepTrace, error) {
	start := time.Now()
	callCtx, info := connect.NewClientContext(ctx)
	info.RequestHeader().Set(httpkit.HeaderOrigin, DefaultOrigin)
	resp, err := teamClient.CreateTeam(callCtx, &iamv1.CreateTeamRequest{
		Slug:        slug,
		DisplayName: displayName,
	})
	if err != nil {
		if fallbackTeamID != "" && isTeamQuotaError(err, opts.ExtraQuotaErrorCodes) {
			note := opts.QuotaFallbackNote
			if note == "" {
				note = defaultTeamQuotaFallbackNote
			}
			return fallbackTeamID, StepTrace{
				Name:       "CreateTeam",
				DurationMS: time.Since(start).Milliseconds(),
				Note:       note,
			}, nil
		}
		return "", StepTrace{}, fmt.Errorf("CreateTeam: %w", err)
	}
	return resp.GetMembership().GetTeam().GetId(), StepTrace{
		Name:       "CreateTeam",
		DurationMS: time.Since(start).Milliseconds(),
		TraceID:    info.ResponseHeader().Get(httpkit.HeaderTraceID),
	}, nil
}

func isTeamQuotaError(err error, extraCodes []string) bool {
	d, ok := rpckit.ExtractErrorDetail(err)
	if !ok {
		return false
	}
	code := d.GetCode()
	return code == iampub.CodeTeamLimitExceeded || slices.Contains(extraCodes, code)
}

// StepCreateTeamInvitation creates a member invitation for inviteeEmail inside teamID.
func StepCreateTeamInvitation(
	ctx context.Context,
	teamClient iamv1connect.TeamServiceClient,
	teamID, inviteeEmail string,
) (string, StepTrace, error) {
	start := time.Now()
	callCtx, info := connect.NewClientContext(ctx)
	info.RequestHeader().Set(httpkit.HeaderOrigin, DefaultOrigin)
	info.RequestHeader().Set(httpkit.DefaultTeamHeader, teamID)
	resp, err := teamClient.CreateTeamInvitation(callCtx, &iamv1.CreateTeamInvitationRequest{
		Email:  inviteeEmail,
		Role:   string(iampub.RoleMember),
		Locale: DefaultLocale,
	})
	if err != nil {
		return "", StepTrace{}, fmt.Errorf("CreateTeamInvitation: %w", err)
	}
	return resp.GetInvitation().GetId(), StepTrace{
		Name:       "CreateTeamInvitation",
		DurationMS: time.Since(start).Milliseconds(),
		TraceID:    info.ResponseHeader().Get(httpkit.HeaderTraceID),
	}, nil
}

// StepListInboxItems lists the authenticated user's notification inbox items.
func StepListInboxItems(
	ctx context.Context,
	notifClient notificationsv1connect.NotificationServiceClient,
) (int, StepTrace, error) {
	start := time.Now()
	callCtx, info := connect.NewClientContext(ctx)
	resp, err := notifClient.ListInboxItems(callCtx, &notifv1.ListInboxItemsRequest{PageSize: 20})
	if err != nil {
		return 0, StepTrace{}, fmt.Errorf("ListInboxItems: %w", err)
	}
	return len(resp.GetItems()), StepTrace{
		Name:       "ListInboxItems",
		DurationMS: time.Since(start).Milliseconds(),
		TraceID:    info.ResponseHeader().Get(httpkit.HeaderTraceID),
	}, nil
}

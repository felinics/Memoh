package seedlib

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	notifpub "github.com/felinics/memoh/v2/server/domains/notifications/public"
)

const (
	maxExtraUserSessions   = 200
	maxExtraUserPATs       = 100
	maxExtraTeamKeys       = 200
	maxExtraInviteTeams    = 100
	extraSessionAAL2Stride = 3

	targetTypeSession      = "SESSION"
	targetTypeUser         = "USER"
	targetTypeOTPChallenge = "OTP_CHALLENGE"
	targetTypePasskey      = "PASSKEY"
	outcomeFailure         = "failure"
	inviteStatusExpired    = "EXPIRED"
)

var (
	memberPATScopes = []string{
		string(iampub.PermSelfRead),
		string(notifpub.PermInboxRead),
		string(notifpub.PermInboxWrite),
		string(iampub.PermTeamRead),
	}
	adminPATScopes = []string{
		string(iampub.PermSelfRead),
		string(notifpub.PermInboxRead),
		string(notifpub.PermInboxWrite),
		string(iampub.PermTeamRead),
		string(iampub.PermTeamWrite),
		string(iampub.PermMemberRead),
		string(iampub.PermInvitationManage),
	}
	teamKeyReadScopes = []string{
		string(iampub.PermTeamRead),
		string(iampub.PermMemberRead),
	}
	teamKeyWriteScopes = []string{
		string(iampub.PermTeamRead),
		string(iampub.PermTeamWrite),
		string(iampub.PermMemberRead),
		string(iampub.PermInvitationManage),
	}

	securityEventCatalog = []securityEventTemplate{
		{action: "iam.session.authenticated", targetType: targetTypeSession, outcome: outcomeSuccess, teamScoped: true},
		{action: "iam.otp.verify", targetType: targetTypeOTPChallenge, outcome: outcomeSuccess, teamScoped: true},
		{action: "iam.oauth.link", targetType: "OAUTH_IDENTITY", outcome: outcomeSuccess, teamScoped: true},
		{action: "iam.passkey.register", targetType: targetTypePasskey, outcome: outcomeSuccess},
		{action: "iam.pat.create", targetType: "PERSONAL_ACCESS_TOKEN", outcome: outcomeSuccess},
		{action: "iam.session.revoke", targetType: targetTypeSession, outcome: outcomeSuccess, teamScoped: true},
		{action: "iam.totp.enable", targetType: "TOTP_FACTOR", outcome: outcomeSuccess},
		{action: "iam.password.change", targetType: targetTypeUser, outcome: outcomeSuccess, teamScoped: true},
		{action: "iam.otp.verify", targetType: targetTypeOTPChallenge, outcome: outcomeFailure, reason: "invalid_otp_code", anonymous: true},
		{action: "iam.password.login", targetType: targetTypeUser, outcome: outcomeFailure, reason: "invalid_credentials", anonymous: true},
		{action: "iam.password.login", targetType: targetTypeUser, outcome: "denied", reason: "user_suspended", suspended: true},
		{action: "iam.passkey.clone_detected", targetType: targetTypePasskey, outcome: outcomeFailure, reason: "cloned_authenticator_counter"},
	}
)

type iamInvitationFixture struct {
	id        uuid.UUID
	teamID    uuid.UUID
	invitedBy uuid.UUID
	email     string
	role      string
	status    string
	expiresAt time.Time
	createdAt time.Time
	tokenSeed string
}

type securityEventTemplate struct {
	action     string
	targetType string
	outcome    string
	reason     string
	anonymous  bool
	suspended  bool
	teamScoped bool
}

func seedIAMCustomerResources(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	credEnv string,
	opts IAMOptions,
	summary *IAMSummary,
) error {
	oauthCount, err := seedIAMOAuthIdentities(ctx, tx, plan)
	if err != nil {
		return err
	}
	summary.OAuthIdentities = oauthCount

	sessCount, err := seedIAMSessions(ctx, tx, plan)
	if err != nil {
		return err
	}
	summary.Sessions = sessCount

	patToken, patCount, err := seedIAMPATs(ctx, tx, plan, credEnv, opts)
	if err != nil {
		return err
	}
	summary.PATToken = patToken
	summary.PATs = patCount

	tkToken, tkCount, err := seedIAMTeamAPIKeys(ctx, tx, plan, credEnv, opts)
	if err != nil {
		return err
	}
	summary.TeamAPIKeyToken = tkToken
	summary.TeamAPIKeys = tkCount

	pendingInv, invCount, err := seedIAMInvitations(ctx, tx, plan)
	if err != nil {
		return err
	}
	summary.PendingInvitation = pendingInv
	summary.Invitations = invCount

	if err = seedIAMAuthFactors(ctx, tx, plan, opts, summary); err != nil {
		return err
	}

	evCount, err := seedIAMSecurityEvents(ctx, tx, plan)
	if err != nil {
		return err
	}
	summary.SecurityEvents = evCount
	return nil
}

func seedIAMAuthFactors(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	opts IAMOptions,
	summary *IAMSummary,
) error {
	localPW, pwCount, err := seedIAMLocalPasswords(ctx, tx, plan, opts)
	if err != nil {
		return err
	}
	summary.LocalPassword = localPW
	summary.LocalPasswords = pwCount

	mfaAcct, totpCount, rcCount, err := seedIAMMFAAccount(ctx, tx, plan, opts)
	if err != nil {
		return err
	}
	summary.MFAAccount = mfaAcct
	summary.TOTPFactors = totpCount
	summary.RecoveryCodes = rcCount
	return nil
}

func seedIAMOAuthIdentities(ctx context.Context, tx pgx.Tx, plan iamSeedPlan) (int, error) {
	for _, n := range plan.named {
		id := plan.gen.UUID("oauth-identity", fmt.Sprintf("%s-%d", n.customer.Role, n.customer.Index))
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.iam_oauth_identities
				(id, user_id, provider, provider_subject, provider_email, email_verified, created_at, last_used_at)
			VALUES ($1, $2, $3, $4, $5, true, $6, $7)
			ON CONFLICT (provider, provider_subject) DO NOTHING`,
			id, n.customer.UserID, providerOIDC, n.customer.OIDCSubject, n.customer.Email, n.createdAt, plan.refNow,
		); err != nil {
			return 0, fmt.Errorf("insert oauth identity %s: %w", n.customer.Email, err)
		}
	}
	return len(plan.named), nil
}

func seedIAMSessions(ctx context.Context, tx pgx.Tx, plan iamSeedPlan) (int, error) {
	expiresAt := plan.refNow.Add(DevCredentialTTL)
	count := 0
	for _, n := range plan.named {
		if err := insertSessionRow(ctx, tx, n.sessionID, n.customer.UserID, n.session.SHA256Digest[:], "AAL1", n.createdAt, plan.refNow, expiresAt, nil); err != nil {
			return 0, fmt.Errorf("insert named session %s: %w", n.customer.Email, err)
		}
		count++
	}
	extraCap := min(len(plan.activeExtraPool), maxExtraUserSessions)
	for i := range extraCap {
		u := plan.activeExtraPool[i]
		aal := "AAL1"
		if i%extraSessionAAL2Stride == 0 {
			aal = "AAL2"
		}
		sessID := plan.gen.UUID("extra-session", strconv.Itoa(i+1))
		sec := plan.gen.SessionSecret(fmt.Sprintf("extra-user-%d", i+1))
		if err := insertSessionRow(ctx, tx, sessID, u.ID, sec.SHA256Digest[:], aal, u.CreatedAt, plan.refNow.Add(-time.Duration(i+1)*time.Minute), expiresAt, nil); err != nil {
			return 0, fmt.Errorf("insert extra session %s: %w", u.Email, err)
		}
		count++
		if i%5 == 0 {
			revAt := plan.refNow.Add(-time.Duration(12+i) * time.Hour)
			revID := plan.gen.UUID("extra-session-revoked", strconv.Itoa(i+1))
			revSec := plan.gen.SessionSecret(fmt.Sprintf("extra-user-revoked-%d", i+1))
			if err := insertSessionRow(ctx, tx, revID, u.ID, revSec.SHA256Digest[:], "AAL1", u.CreatedAt, revAt, expiresAt, &revAt); err != nil {
				return 0, fmt.Errorf("insert revoked extra session %s: %w", u.Email, err)
			}
			count++
		}
	}
	return count, nil
}

func insertSessionRow(
	ctx context.Context,
	tx pgx.Tx,
	id, userID uuid.UUID,
	digest []byte,
	aal string,
	createdAt, lastSeenAt, expiresAt time.Time,
	revokedAt *time.Time,
) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO public.iam_sessions (id, user_id, token_sha256, user_agent_summary, ip_masked, aal, created_at, last_seen_at, expires_at, revoked_at)
		VALUES ($1, $2, $3, 'Memoh Dev Seed', '127.0.0.1', $4, $5, $6, $7, $8)
		ON CONFLICT DO NOTHING`,
		id, userID, digest, aal, createdAt, lastSeenAt, expiresAt, revokedAt,
	)
	return err
}

func seedIAMPATs(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	credEnv string,
	opts IAMOptions,
) (string, int, error) {
	expiresAt := plan.refNow.Add(DevCredentialTTL)
	ownerScopes := slices.Concat(defaultOwnerPATScopes, opts.ExtraPATScopes)
	founderID := plan.named[0].customer.UserID
	patPrefix := "mc_pat_" + credEnv

	primaryPATID := activePATID
	if !plan.gen.IsDefaultSeed() {
		primaryPATID = plan.gen.UUID("pat", "founder-primary")
	}
	primarySecret := plan.gen.StructuredSecret(patPrefix, "founder-primary")
	if err := insertPAT(ctx, tx, primaryPATID, founderID, nil, "Dev CLI Token", primarySecret, ownerScopes, credEnv, expiresAt, nil); err != nil {
		return "", 0, err
	}
	count := 1

	if plan.spec.Profile != ProfileMinimal {
		revokedAt := plan.refNow.Add(-24 * time.Hour)
		revID := revokedPATID
		if !plan.gen.IsDefaultSeed() {
			revID = plan.gen.UUID("pat", "founder-revoked")
		}
		revSecret := plan.gen.StructuredSecret(patPrefix, "founder-revoked")
		if err := insertPAT(ctx, tx, revID, founderID, nil, "Rotated Laptop Token", revSecret, ownerScopes, credEnv, expiresAt, &revokedAt); err != nil {
			return "", 0, err
		}
		count++
	}

	namedExtra, err := seedNamedSecondaryPATs(ctx, tx, plan, patPrefix, credEnv, ownerScopes, expiresAt)
	if err != nil {
		return "", 0, err
	}
	count += namedExtra

	poolExtra, err := seedExtraUserPATs(ctx, tx, plan, patPrefix, credEnv, expiresAt)
	if err != nil {
		return "", 0, err
	}
	count += poolExtra
	return primarySecret.Plaintext, count, nil
}

func seedNamedSecondaryPATs(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	patPrefix, credEnv string,
	ownerScopes []string,
	expiresAt time.Time,
) (int, error) {
	count := 0
	for i := 1; i < len(plan.named); i++ {
		n := plan.named[i]
		scopes := patScopesForRole(n.customer.Role, ownerScopes)
		key := fmt.Sprintf("named-%s-%d", roleLowerKey(n.customer.Role), n.customer.Index)
		patID := plan.gen.UUID("pat", key)
		sec := plan.gen.StructuredSecret(patPrefix, key)
		if err := insertPAT(ctx, tx, patID, n.customer.UserID, nil, n.customer.DisplayName+" CLI Token", sec, scopes, credEnv, expiresAt, nil); err != nil {
			return 0, err
		}
		count++
	}
	return count, nil
}

func seedExtraUserPATs(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	patPrefix, credEnv string,
	expiresAt time.Time,
) (int, error) {
	count := 0
	limit := min(len(plan.activeExtraPool), maxExtraUserPATs*2)
	for i := 0; i < limit; i += 2 {
		u := plan.activeExtraPool[i]
		key := fmt.Sprintf("extra-user-%d", i+1)
		patID := plan.gen.UUID("pat", key)
		sec := plan.gen.StructuredSecret(patPrefix, key)
		scopes := memberPATScopes
		if i%4 == 0 {
			scopes = adminPATScopes
		}
		var scopedTeam *uuid.UUID
		if tid, ok := plan.userPrimaryTeam[u.ID]; ok && i%3 == 0 {
			scopedTeam = &tid
		}
		var revokedAt *time.Time
		if i%8 == 6 {
			rt := plan.refNow.Add(-time.Duration(36+i) * time.Hour)
			revokedAt = &rt
		}
		if err := insertPAT(ctx, tx, patID, u.ID, scopedTeam, fmt.Sprintf("Automation Token %02d", i+1), sec, scopes, credEnv, expiresAt, revokedAt); err != nil {
			return 0, err
		}
		count++
	}
	return count, nil
}

func seedIAMTeamAPIKeys(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	credEnv string,
	opts IAMOptions,
) (string, int, error) {
	expiresAt := plan.refNow.Add(DevCredentialTTL)
	fullScopes := slices.Concat(defaultOwnerTeamKeyScopes, opts.ExtraTeamKeyScopes)
	tkPrefix := "mc_tk_" + credEnv
	devTeam := plan.teams[0].team
	founderID := plan.named[0].customer.UserID

	primaryID := activeTeamKeyID
	if !plan.gen.IsDefaultSeed() {
		primaryID = plan.gen.UUID("team-key", "memoh-dev-primary")
	}
	primarySecret := plan.gen.StructuredSecret(tkPrefix, "memoh-dev-primary")
	if err := insertTeamAPIKey(ctx, tx, devTeam.ID, founderID, primaryID, "Dev Primary API Key", primarySecret, fullScopes, credEnv, expiresAt, nil); err != nil {
		return "", 0, err
	}
	count := 1

	if plan.spec.Profile != ProfileMinimal {
		revAt := plan.refNow.Add(-24 * time.Hour)
		revID := revokedTeamKeyID
		if !plan.gen.IsDefaultSeed() {
			revID = plan.gen.UUID("team-key", "memoh-dev-revoked")
		}
		revSecret := plan.gen.StructuredSecret(tkPrefix, "memoh-dev-revoked")
		if err := insertTeamAPIKey(ctx, tx, devTeam.ID, founderID, revID, "Legacy CI API Key", revSecret, fullScopes, credEnv, expiresAt, &revAt); err != nil {
			return "", 0, err
		}
		count++
	}

	extraCount, err := seedExtraTeamAPIKeys(ctx, tx, plan, tkPrefix, credEnv, fullScopes, expiresAt)
	if err != nil {
		return "", 0, err
	}
	return primarySecret.Plaintext, count + extraCount, nil
}

func seedExtraTeamAPIKeys(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	tkPrefix, credEnv string,
	fullScopes []string,
	expiresAt time.Time,
) (int, error) {
	count := 0
	limit := min(len(plan.teams), maxExtraTeamKeys+1)
	for i := 1; i < limit; i++ {
		tm := plan.teams[i].team
		scopes := teamKeyScopesForIndex(i, fullScopes)
		keyLabel := fmt.Sprintf("team-%s-primary", tm.Slug)
		kid := plan.gen.UUID("team-key", keyLabel)
		sec := plan.gen.StructuredSecret(tkPrefix, keyLabel)
		if err := insertTeamAPIKey(ctx, tx, tm.ID, tm.OwnerID, kid, tm.DisplayName+" API Key", sec, scopes, credEnv, expiresAt, nil); err != nil {
			return 0, err
		}
		count++
		if i%3 == 0 {
			revAt := plan.refNow.Add(-time.Duration(48+i) * time.Hour)
			revLabel := fmt.Sprintf("team-%s-revoked", tm.Slug)
			revID := plan.gen.UUID("team-key", revLabel)
			revSec := plan.gen.StructuredSecret(tkPrefix, revLabel)
			if err := insertTeamAPIKey(ctx, tx, tm.ID, tm.OwnerID, revID, tm.DisplayName+" Rotated Key", revSec, teamKeyReadScopes, credEnv, expiresAt, &revAt); err != nil {
				return 0, err
			}
			count++
		}
	}
	return count, nil
}

func seedIAMInvitations(ctx context.Context, tx pgx.Tx, plan iamSeedPlan) (*SeededInvitation, int, error) {
	if plan.spec.Profile == ProfileMinimal && len(plan.teams) <= 1 {
		return nil, 0, nil
	}
	fixtures := buildInvitationFixtures(plan)
	var pending *SeededInvitation
	for _, inv := range fixtures {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.team_id', $1, true)`, inv.teamID.String()); err != nil {
			return nil, 0, fmt.Errorf("set invitation rls scope %s: %w", inv.teamID, err)
		}
		tok := plan.gen.StructuredSecret(iampub.TeamInvitationTokenPrefix, inv.tokenSeed)
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.iam_team_invitations
				(id, team_id, email_normalized, role, token_sha256, invited_by_user_id, status, expires_at, created_at)
			VALUES ($1, $2, lower(btrim($3)), $4, $5, $6, $7, $8, $9)
			ON CONFLICT DO NOTHING`,
			inv.id, inv.teamID, inv.email, inv.role, tok.SHA256Digest[:], inv.invitedBy, inv.status, inv.expiresAt, inv.createdAt,
		); err != nil {
			return nil, 0, fmt.Errorf("insert team invitation %s: %w", inv.email, err)
		}
		if inv.tokenSeed == "invite-pending" && pending == nil {
			pending = &SeededInvitation{
				Email:    inv.email,
				TeamSlug: plan.teams[0].team.Slug,
				Role:     inv.role,
				Token:    tok.Plaintext,
			}
		}
	}
	return pending, len(fixtures), nil
}

func buildInvitationFixtures(plan iamSeedPlan) []iamInvitationFixture {
	var fixtures []iamInvitationFixture
	devTeamID := plan.teams[0].team.ID
	founderID := plan.named[0].customer.UserID
	if plan.spec.Profile != ProfileMinimal {
		fixtures = append(fixtures,
			iamInvitationFixture{
				id: anchorOrGenUUID(plan.gen, 0x200, 1, "invite", "pending"), teamID: devTeamID, invitedBy: founderID,
				email: "invitee-pending@" + DefaultDevEmailDomain, role: string(iampub.RoleMember), status: "PENDING",
				expiresAt: plan.refNow.Add(7 * 24 * time.Hour), createdAt: plan.refNow.Add(-1 * time.Hour), tokenSeed: "invite-pending",
			},
			iamInvitationFixture{
				id: anchorOrGenUUID(plan.gen, 0x200, 2, "invite", "expired"), teamID: devTeamID, invitedBy: founderID,
				email: "invitee-expired@" + DefaultDevEmailDomain, role: string(iampub.RoleAdmin), status: inviteStatusExpired,
				expiresAt: plan.refNow.Add(-48 * time.Hour), createdAt: plan.refNow.Add(-72 * time.Hour), tokenSeed: "invite-expired",
			},
			iamInvitationFixture{
				id: anchorOrGenUUID(plan.gen, 0x200, 3, "invite", "revoked"), teamID: devTeamID, invitedBy: founderID,
				email: "invitee-revoked@" + DefaultDevEmailDomain, role: string(iampub.RoleMember), status: "REVOKED",
				expiresAt: plan.refNow.Add(5 * 24 * time.Hour), createdAt: plan.refNow.Add(-24 * time.Hour), tokenSeed: "invite-revoked",
			},
		)
	}
	statuses := []string{"PENDING", "ACCEPTED", "REVOKED", inviteStatusExpired}
	roles := []string{string(iampub.RoleMember), string(iampub.RoleAdmin)}
	extraTeamCount := min(max(0, len(plan.teams)-1), maxExtraInviteTeams)
	selectedTeams := min(extraTeamCount, max(4, extraTeamCount/2))
	for i := range selectedTeams {
		tm := plan.teams[i+1].team
		st := statuses[i%len(statuses)]
		exp := plan.refNow.Add(6 * 24 * time.Hour)
		if st == inviteStatusExpired {
			exp = plan.refNow.Add(-24 * time.Hour)
		}
		fixtures = append(fixtures, iamInvitationFixture{
			id:        plan.gen.UUID("extra-invite", tm.Slug),
			teamID:    tm.ID,
			invitedBy: tm.OwnerID,
			email:     fmt.Sprintf("invitee-%s@%s", tm.Slug, DefaultDevEmailDomain),
			role:      roles[i%len(roles)],
			status:    st,
			expiresAt: exp,
			createdAt: plan.refNow.Add(-time.Duration(6+i*4) * time.Hour),
			tokenSeed: "invite-" + tm.Slug,
		})
	}
	return fixtures
}

func seedIAMSecurityEvents(ctx context.Context, tx pgx.Tx, plan iamSeedPlan) (int, error) {
	total := plan.spec.Volumes.SecurityEvents
	if total <= 0 {
		return 0, nil
	}
	activeUsers, suspendedUsers := partitionUsersByStatus(plan.users)
	rng := plan.gen.RNG("security-events")
	recentCount := max(1, total/4)

	for i := range total {
		tpl := securityEventCatalog[i%len(securityEventCatalog)]
		id := anchorOrGenUUID(plan.gen, 0x400, i+1, "security-event", strconv.Itoa(i+1))
		actorType, actorPtr, teamPtr := pickSecurityEventActor(rng, tpl, activeUsers, suspendedUsers, plan.teams)
		occurredAt := securityEventTimestamp(i, total, recentCount, plan.refNow)
		targetID := securityEventTargetID(plan.gen, tpl.targetType, actorPtr, i+1)
		metaJSON := fmt.Sprintf(`{"seed_index":%d,"profile":%q}`, i+1, plan.spec.Profile)
		requestID := securityEventRequestID(plan.gen, i+1)
		traceID := securityEventTraceID(plan.gen, i+1)

		if _, err := tx.Exec(ctx, `
			INSERT INTO public.iam_auth_security_events
				(id, occurred_at, actor_type, actor_id, context_team_id, action, target_type, target_id, outcome, ip_masked, user_agent_summary, reason, request_id, trace_id, metadata)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, '127.0.0.1', 'Memoh Dev Seed', $10, $11, $12, $13::jsonb)
			ON CONFLICT (id) DO NOTHING`,
			id, occurredAt, actorType, actorPtr, teamPtr, tpl.action, tpl.targetType, targetID, tpl.outcome, tpl.reason, requestID, traceID, metaJSON,
		); err != nil {
			return 0, fmt.Errorf("insert security event %d: %w", i+1, err)
		}
	}
	return total, nil
}

func insertPAT(
	ctx context.Context,
	tx pgx.Tx,
	id, userID uuid.UUID,
	scopedTeamID *uuid.UUID,
	name string,
	secret StructuredSecret,
	scopes []string,
	credEnv string,
	expiresAt time.Time,
	revokedAt *time.Time,
) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO public.iam_personal_access_tokens
			(id, user_id, name, token_prefix, token_sha256, scopes, scoped_team_id, environment, expires_at, revoked_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT DO NOTHING`,
		id, userID, name, secret.DisplayPrefix, secret.SHA256Digest[:], scopes, scopedTeamID, credEnv, expiresAt, revokedAt, SeedBaseTimestamp,
	)
	if err != nil {
		return fmt.Errorf("insert pat %s: %w", name, err)
	}
	return nil
}

func insertTeamAPIKey(
	ctx context.Context,
	tx pgx.Tx,
	teamID, createdBy, id uuid.UUID,
	name string,
	secret StructuredSecret,
	scopes []string,
	credEnv string,
	expiresAt time.Time,
	revokedAt *time.Time,
) error {
	if _, err := tx.Exec(ctx, `SELECT set_config('app.team_id', $1, true)`, teamID.String()); err != nil {
		return fmt.Errorf("set team api key rls scope: %w", err)
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO public.iam_team_api_keys
			(id, team_id, name, key_prefix, token_sha256, scopes, environment, created_by_user_id, expires_at, revoked_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT DO NOTHING`,
		id, teamID, name, secret.DisplayPrefix, secret.SHA256Digest[:], scopes, credEnv, createdBy, expiresAt, revokedAt, SeedBaseTimestamp,
	)
	if err != nil {
		return fmt.Errorf("insert team api key %s: %w", name, err)
	}
	return nil
}

func patScopesForRole(role string, ownerScopes []string) []string {
	switch role {
	case string(iampub.RoleOwner):
		return ownerScopes
	case string(iampub.RoleAdmin):
		return adminPATScopes
	default:
		return memberPATScopes
	}
}

func teamKeyScopesForIndex(index int, fullScopes []string) []string {
	switch index % 3 {
	case 0:
		return fullScopes
	case 1:
		return teamKeyWriteScopes
	default:
		return teamKeyReadScopes
	}
}

func partitionUsersByStatus(users []SeededUser) ([]uuid.UUID, []uuid.UUID) {
	active := make([]uuid.UUID, 0, len(users))
	suspended := make([]uuid.UUID, 0, 4)
	for _, u := range users {
		switch u.Status {
		case StatusActive:
			active = append(active, u.ID)
		case StatusSuspended:
			suspended = append(suspended, u.ID)
		}
	}
	return active, suspended
}

func pickSecurityEventActor(
	rng interface{ IntN(int) int },
	tpl securityEventTemplate,
	activeUsers, suspendedUsers []uuid.UUID,
	teams []iamTeamFixture,
) (string, *uuid.UUID, *uuid.UUID) {
	if tpl.anonymous {
		return "anonymous", nil, nil
	}
	var actorID uuid.UUID
	if tpl.suspended && len(suspendedUsers) > 0 {
		actorID = suspendedUsers[rng.IntN(len(suspendedUsers))]
	} else {
		actorID = activeUsers[rng.IntN(len(activeUsers))]
	}
	var teamPtr *uuid.UUID
	if tpl.teamScoped && len(teams) > 0 {
		tid := teams[rng.IntN(len(teams))].team.ID
		teamPtr = &tid
	}
	return actorCustomer, &actorID, teamPtr
}

func securityEventTimestamp(index, total, recentCount int, refNow time.Time) time.Time {
	if index < recentCount {
		// Distribute within LAST_1H (3..55 minutes ago).
		mins := 3 + (index*52)/max(recentCount, 1)
		return refNow.Add(-time.Duration(mins) * time.Minute)
	}
	// Distribute remaining events smoothly across 2h..28d ago (LAST_30D).
	histIdx := index - recentCount
	histTotal := max(1, total-recentCount)
	hours := 2 + (histIdx*660)/histTotal
	return refNow.Add(-time.Duration(hours) * time.Hour)
}

func anchorOrGenUUID(gen *Generator, group uint16, seq int, scope, key string) uuid.UUID {
	if gen.IsDefaultSeed() && seq > 0 {
		return DeterministicUUIDv7(group, uint32(seq)) //nolint:gosec // seq is bounded by MaxSpecCount.
	}
	return gen.UUID(scope, key)
}

func securityEventTargetID(gen *Generator, targetType string, actorPtr *uuid.UUID, seq int) string {
	seqKey := strconv.Itoa(seq)
	switch targetType {
	case targetTypeSession:
		return iampub.FormatSessionID(gen.UUID("security-event-target-ses", seqKey))
	case targetTypeOTPChallenge:
		return iampub.FormatChallengeID(gen.UUID("security-event-target-chl", seqKey))
	case "OAUTH_IDENTITY":
		return iampub.FormatOAuthIdentityID(gen.UUID("security-event-target-oai", seqKey))
	case targetTypePasskey:
		return iampub.FormatPasskeyID(gen.UUID("security-event-target-pky", seqKey))
	case "PERSONAL_ACCESS_TOKEN":
		return iampub.FormatPersonalAccessTokenID(gen.UUID("security-event-target-pat", seqKey))
	case "EMAIL_CHANGE":
		return iampub.FormatEmailChangeID(gen.UUID("security-event-target-emc", seqKey))
	case "DEVICE_AUTHORIZATION":
		return iampub.FormatDeviceAuthorizationID(gen.UUID("security-event-target-dva", seqKey))
	case targetTypeUser, "TOTP_FACTOR":
		if actorPtr != nil && *actorPtr != uuid.Nil() {
			return iampub.FormatUserID(*actorPtr)
		}
		return iampub.FormatUserID(gen.UUID("security-event-target-usr", seqKey))
	default:
		return iampub.FormatUserID(gen.UUID("security-event-target-usr", seqKey))
	}
}

func securityEventRequestID(gen *Generator, seq int) string {
	if gen.IsDefaultSeed() && seq > 0 {
		return DeterministicRequestID(0x401, uint32(seq)) //nolint:gosec // seq is bounded by MaxSpecCount.
	}
	return gen.RequestID("security-event-req", strconv.Itoa(seq))
}

func securityEventTraceID(gen *Generator, seq int) string {
	if gen.IsDefaultSeed() && seq > 0 {
		return DeterministicTraceID(0x402, uint32(seq)) //nolint:gosec // seq is bounded by MaxSpecCount.
	}
	return gen.TraceID("security-event-trace", strconv.Itoa(seq))
}

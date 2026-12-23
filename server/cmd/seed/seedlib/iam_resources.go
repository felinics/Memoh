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
	maxExtraUserSessions  = 200
	maxExtraUserPATs      = 100
	maxExtraTenantKeys    = 200
	maxExtraInviteTenants = 100

	patSeedTTL = 360 * 24 * time.Hour

	targetTypeSession      = "SESSION"
	targetTypeUser         = "USER"
	targetTypeOTPChallenge = "OTP_CHALLENGE"
	targetTypeOAuth        = "OAUTH_IDENTITY"
	targetTypePAT          = "PERSONAL_ACCESS_TOKEN"
	targetTypeTOTP         = "TOTP_FACTOR"
	outcomeFailure         = "failure"
	inviteStatusPending    = "PENDING"
	inviteStatusAccepted   = "ACCEPTED"
	inviteStatusRevoked    = "REVOKED"
	inviteStatusExpired    = "EXPIRED"
)

var (
	memberPATScopes = []string{
		string(iampub.PermSelfRead),
		string(notifpub.PermInboxRead),
		string(notifpub.PermInboxWrite),
		string(iampub.PermTenantRead),
	}
	adminPATScopes = []string{
		string(iampub.PermSelfRead),
		string(notifpub.PermInboxRead),
		string(notifpub.PermInboxWrite),
		string(iampub.PermTenantRead),
		string(iampub.PermTenantWrite),
		string(iampub.PermMemberRead),
		string(iampub.PermInvitationManage),
	}
	tenantScopedMemberPATScopes = []string{
		string(iampub.PermSelfRead),
		string(iampub.PermTenantRead),
	}
	tenantScopedAdminPATScopes = []string{
		string(iampub.PermSelfRead),
		string(iampub.PermTenantRead),
		string(iampub.PermTenantWrite),
		string(iampub.PermMemberRead),
		string(iampub.PermInvitationManage),
	}
	tenantKeyReadScopes = []string{
		string(iampub.PermTenantRead),
		string(iampub.PermMemberRead),
	}
	tenantKeyWriteScopes = []string{
		string(iampub.PermTenantRead),
		string(iampub.PermTenantWrite),
		string(iampub.PermMemberRead),
		string(iampub.PermInvitationManage),
	}
)

type iamInvitationFixture struct {
	id         uuid.UUID
	tenantID   uuid.UUID
	invitedBy  uuid.UUID
	email      string
	role       string
	status     string
	expiresAt  time.Time
	acceptedBy *uuid.UUID
	acceptedAt *time.Time
	createdAt  time.Time
	updatedAt  time.Time
	tokenSeed  string
}

type seededEntityRef struct {
	id        uuid.UUID
	userID    uuid.UUID
	createdAt time.Time
	actionAt  time.Time
}

type seededIAMArtifacts struct {
	mfaUserID       *uuid.UUID
	mfaCreatedAt    time.Time
	passwordUsers   []SeededUser
	oauthRefs       []seededEntityRef
	activeSessions  []seededEntityRef
	revokedSessions []seededEntityRef
	patRefs         []seededEntityRef
}

type patRowSpec struct {
	id             uuid.UUID
	userID         uuid.UUID
	scopedTenantID *uuid.UUID
	name           string
	secret         StructuredSecret
	scopes         []string
	credEnv        string
	expiresAt      time.Time
	graceEndsAt    *time.Time
	rotatedFromID  *uuid.UUID
	lastUsedAt     *time.Time
	revokedAt      *time.Time
	createdAt      time.Time
}

type tenantAPIKeyRowSpec struct {
	id            uuid.UUID
	tenantID      uuid.UUID
	createdBy     uuid.UUID
	name          string
	secret        StructuredSecret
	scopes        []string
	credEnv       string
	expiresAt     time.Time
	graceEndsAt   *time.Time
	rotatedFromID *uuid.UUID
	lastUsedAt    *time.Time
	revokedAt     *time.Time
	createdAt     time.Time
}

type concreteSecurityEvent struct {
	actorType  string
	actorID    *uuid.UUID
	action     string
	targetType string
	targetID   string
	outcome    string
	reason     string
	minTime    time.Time
}

func seedIAMCustomerResources(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	credEnv string,
	opts IAMOptions,
	summary *IAMSummary,
) error {
	var artifacts seededIAMArtifacts
	if err := seedIAMIdentityAndSessions(ctx, tx, plan, opts, summary, &artifacts); err != nil {
		return err
	}
	if err := seedIAMMachineCredentials(ctx, tx, plan, credEnv, opts, summary, &artifacts); err != nil {
		return err
	}
	pendingInv, invCount, err := seedIAMInvitations(ctx, tx, plan)
	if err != nil {
		return err
	}
	summary.PendingInvitation = pendingInv
	summary.Invitations = invCount

	evCount, err := seedIAMSecurityEvents(ctx, tx, plan, artifacts)
	if err != nil {
		return err
	}
	summary.SecurityEvents = evCount
	return nil
}

func seedIAMIdentityAndSessions(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	opts IAMOptions,
	summary *IAMSummary,
	artifacts *seededIAMArtifacts,
) error {
	if err := seedIAMAuthFactors(ctx, tx, plan, opts, summary, artifacts); err != nil {
		return err
	}
	if opts.SkipCustomerOIDC {
		if err := deleteSeededIAMOAuthIdentities(ctx, tx, plan); err != nil {
			return err
		}
	} else {
		oauthCount, err := seedIAMOAuthIdentities(ctx, tx, plan, artifacts)
		if err != nil {
			return err
		}
		summary.OAuthIdentities = oauthCount
	}

	sessCount, err := seedIAMSessions(ctx, tx, plan, artifacts)
	if err != nil {
		return err
	}
	summary.Sessions = sessCount
	return nil
}

func seedIAMMachineCredentials(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	credEnv string,
	opts IAMOptions,
	summary *IAMSummary,
	artifacts *seededIAMArtifacts,
) error {
	patToken, patCount, err := seedIAMPATs(ctx, tx, plan, credEnv, opts, artifacts)
	if err != nil {
		return err
	}
	summary.PATToken = patToken
	summary.PATs = patCount
	for _, ref := range artifacts.patRefs {
		if _, exists := summary.PATByUser[ref.userID]; !exists {
			summary.PATByUser[ref.userID] = ref.id
		}
	}

	tkToken, tkCount, err := seedIAMTenantAPIKeys(ctx, tx, plan, credEnv, opts, summary.TenantAPIKeyByTenant)
	if err != nil {
		return err
	}
	summary.TenantAPIKeyToken = tkToken
	summary.TenantAPIKeys = tkCount
	return nil
}

func seedIAMAuthFactors(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	opts IAMOptions,
	summary *IAMSummary,
	artifacts *seededIAMArtifacts,
) error {
	localPW, pwCount, err := seedIAMLocalPasswords(ctx, tx, plan, opts)
	if err != nil {
		return err
	}
	summary.LocalPassword = localPW
	summary.LocalPasswords = pwCount
	if pwCount > 0 {
		for _, u := range plan.users {
			if u.IsNamed && u.Status == StatusActive {
				artifacts.passwordUsers = append(artifacts.passwordUsers, u)
			}
		}
	}

	mfaAcct, totpCount, rcCount, err := seedIAMMFAAccount(ctx, tx, plan, opts)
	if err != nil {
		return err
	}
	summary.MFAAccount = mfaAcct
	summary.TOTPFactors = totpCount
	summary.RecoveryCodes = rcCount
	if totpCount > 0 {
		if target := findNamedByRole(plan.named, string(iampub.RoleAdmin), 2); target != nil {
			uid := target.customer.UserID
			artifacts.mfaUserID = &uid
			artifacts.mfaCreatedAt = target.createdAt
		}
	}
	return nil
}

func seedIAMOAuthIdentities(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	artifacts *seededIAMArtifacts,
) (int, error) {
	for _, n := range plan.named {
		id := plan.gen.UUID("oauth-identity", fmt.Sprintf("%s-%d", n.customer.Role, n.customer.Index))
		lastUsed := ClampBefore(MaxTime(n.createdAt, plan.refNow.Add(-time.Hour)), plan.refNow)
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.iam_oauth_identities
				(id, user_id, provider, provider_subject, provider_email, email_verified, created_at, last_used_at)
			VALUES ($1, $2, $3, $4, $5, true, $6, $7)
			ON CONFLICT (provider, provider_subject) DO NOTHING`,
			id, n.customer.UserID, providerOIDC, n.customer.OIDCSubject, n.customer.Email, n.createdAt, lastUsed,
		); err != nil {
			return 0, fmt.Errorf("insert oauth identity %s: %w", n.customer.Email, err)
		}
		artifacts.oauthRefs = append(artifacts.oauthRefs, seededEntityRef{
			id:        id,
			userID:    n.customer.UserID,
			createdAt: n.createdAt,
			actionAt:  n.createdAt,
		})
	}
	return len(plan.named), nil
}

func deleteSeededIAMOAuthIdentities(ctx context.Context, tx pgx.Tx, plan iamSeedPlan) error {
	subjects := make([]string, 0, len(plan.named))
	for _, n := range plan.named {
		if n.customer.OIDCSubject != "" {
			subjects = append(subjects, n.customer.OIDCSubject)
		}
	}
	if len(subjects) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM public.iam_oauth_identities
		WHERE provider = $1 AND provider_subject = ANY($2)`,
		providerOIDC, subjects,
	); err != nil {
		return fmt.Errorf("delete stale seeded oauth identities: %w", err)
	}
	return nil
}

func seedIAMSessions(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	artifacts *seededIAMArtifacts,
) (int, error) {
	expiresAt := plan.refNow.Add(DevCredentialTTL)
	count := 0
	for _, n := range plan.named {
		aal := "AAL1"
		var stepUpAt *time.Time
		if artifacts.mfaUserID != nil && n.customer.UserID == *artifacts.mfaUserID {
			aal = "AAL2"
			su := ClampBefore(MaxTime(n.createdAt.Add(time.Minute), plan.refNow.Add(-30*time.Minute)), plan.refNow)
			stepUpAt = &su
		}
		lastSeen := ClampBefore(MaxTime(n.createdAt, plan.refNow.Add(-5*time.Minute)), plan.refNow)
		if err := insertSessionRow(ctx, tx, n.sessionID, n.customer.UserID, n.session.SHA256Digest[:], aal, stepUpAt, n.createdAt, lastSeen, expiresAt, nil); err != nil {
			return 0, fmt.Errorf("insert named session %s: %w", n.customer.Email, err)
		}
		artifacts.activeSessions = append(artifacts.activeSessions, seededEntityRef{
			id: n.sessionID, userID: n.customer.UserID, createdAt: n.createdAt, actionAt: n.createdAt,
		})
		count++
	}
	extraCount, err := seedExtraUserSessions(ctx, tx, plan, expiresAt, artifacts)
	if err != nil {
		return 0, err
	}
	return count + extraCount, nil
}

func seedExtraUserSessions(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	expiresAt time.Time,
	artifacts *seededIAMArtifacts,
) (int, error) {
	count := 0
	extraCap := min(len(plan.activeExtraPool), maxExtraUserSessions)
	for i := range extraCap {
		u := plan.activeExtraPool[i]
		sessID := plan.gen.UUID("extra-session", strconv.Itoa(i+1))
		sec := plan.gen.SessionSecret(fmt.Sprintf("extra-user-%d", i+1))
		sessCreated := ClampBefore(u.CreatedAt.Add(2*time.Minute), plan.refNow.Add(-time.Minute))
		lastSeen := ClampBefore(MaxTime(sessCreated, plan.refNow.Add(-time.Duration(i+1)*time.Minute)), plan.refNow)
		if err := insertSessionRow(ctx, tx, sessID, u.ID, sec.SHA256Digest[:], "AAL1", nil, sessCreated, lastSeen, expiresAt, nil); err != nil {
			return 0, fmt.Errorf("insert extra session %s: %w", u.Email, err)
		}
		artifacts.activeSessions = append(artifacts.activeSessions, seededEntityRef{
			id: sessID, userID: u.ID, createdAt: sessCreated, actionAt: sessCreated,
		})
		count++
		if i%5 == 0 && plan.refNow.Sub(u.CreatedAt) >= 30*time.Minute {
			revCreated := ClampBefore(u.CreatedAt.Add(time.Minute), plan.refNow.Add(-20*time.Minute))
			revAt := ClampBefore(MaxTime(revCreated.Add(10*time.Minute), plan.refNow.Add(-time.Duration(12+i)*time.Hour)), plan.refNow.Add(-5*time.Minute))
			revID := plan.gen.UUID("extra-session-revoked", strconv.Itoa(i+1))
			revSec := plan.gen.SessionSecret(fmt.Sprintf("extra-user-revoked-%d", i+1))
			if err := insertSessionRow(ctx, tx, revID, u.ID, revSec.SHA256Digest[:], "AAL1", nil, revCreated, revAt, expiresAt, &revAt); err != nil {
				return 0, fmt.Errorf("insert revoked extra session %s: %w", u.Email, err)
			}
			artifacts.revokedSessions = append(artifacts.revokedSessions, seededEntityRef{
				id: revID, userID: u.ID, createdAt: revCreated, actionAt: revAt,
			})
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
	stepUpVerifiedAt *time.Time,
	createdAt, lastSeenAt, expiresAt time.Time,
	revokedAt *time.Time,
) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO public.iam_sessions
			(id, user_id, token_sha256, user_agent_summary, ip_masked, aal, step_up_verified_at, created_at, last_seen_at, expires_at, absolute_expires_at, revoked_at)
		VALUES ($1, $2, $3, 'Memoh Dev Seed', $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT DO NOTHING`,
		id, userID, digest, DefaultIPMasked, aal, stepUpVerifiedAt, createdAt, lastSeenAt, expiresAt, expiresAt, revokedAt,
	)
	return err
}

func seedIAMPATs(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	credEnv string,
	opts IAMOptions,
	artifacts *seededIAMArtifacts,
) (string, int, error) {
	ownerScopes := slices.Concat(defaultOwnerPATScopes, opts.ExtraPATScopes)
	founder := plan.named[0]
	founderID := founder.customer.UserID
	patPrefix := "mc_pat_" + credEnv

	primaryCreated := patCreatedAt(founder.createdAt, plan.refNow)
	primaryExpires := primaryCreated.Add(patSeedTTL)
	primaryLastUsed := ClampBefore(MaxTime(primaryCreated.Add(time.Minute), plan.refNow.Add(-15*time.Minute)), plan.refNow)
	primaryPATID := activePATID
	if !plan.gen.IsDefaultSeed() {
		primaryPATID = plan.gen.UUID("pat", "founder-primary")
	}
	primarySecret := plan.gen.StructuredSecret(patPrefix, "founder-primary")
	if err := insertPAT(ctx, tx, patRowSpec{
		id: primaryPATID, userID: founderID, name: "Dev CLI Token", secret: primarySecret,
		scopes: ownerScopes, credEnv: credEnv, expiresAt: primaryExpires, lastUsedAt: &primaryLastUsed, createdAt: primaryCreated,
	}); err != nil {
		return "", 0, err
	}
	artifacts.patRefs = append(artifacts.patRefs, seededEntityRef{id: primaryPATID, userID: founderID, createdAt: primaryCreated, actionAt: primaryCreated})
	count := 1
	if plan.spec.Profile != ProfileMinimal {
		richCount, err := seedFounderRichPATs(ctx, tx, plan, founder, patPrefix, credEnv, ownerScopes, artifacts)
		if err != nil {
			return "", 0, err
		}
		count += richCount
	}

	namedExtra, err := seedNamedSecondaryPATs(ctx, tx, plan, patPrefix, credEnv, ownerScopes, artifacts)
	if err != nil {
		return "", 0, err
	}
	count += namedExtra

	poolExtra, err := seedExtraUserPATs(ctx, tx, plan, patPrefix, credEnv, artifacts)
	if err != nil {
		return "", 0, err
	}
	count += poolExtra
	return primarySecret.Plaintext, count, nil
}

func seedFounderRichPATs(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	founder namedCustomerPlan,
	patPrefix, credEnv string,
	ownerScopes []string,
	artifacts *seededIAMArtifacts,
) (int, error) {
	founderID := founder.customer.UserID
	revCreated := ClampBefore(founder.createdAt.Add(24*time.Hour), plan.refNow.Add(-48*time.Hour))
	revokedAt := ClampBefore(MaxTime(revCreated.Add(time.Hour), plan.refNow.Add(-24*time.Hour)), plan.refNow.Add(-time.Hour))
	revID := revokedPATID
	if !plan.gen.IsDefaultSeed() {
		revID = plan.gen.UUID("pat", "founder-revoked")
	}

	expCreated := ClampBefore(founder.createdAt.Add(48*time.Hour), plan.refNow.Add(-96*time.Hour))
	expExpires := ClampBefore(MaxTime(expCreated.Add(24*time.Hour), plan.refNow.Add(-48*time.Hour)), plan.refNow.Add(-2*time.Hour))
	rotPredID := plan.gen.UUID("pat", "founder-rotated-prev")
	rotPredCreated := ClampBefore(founder.createdAt.Add(72*time.Hour), plan.refNow.Add(-48*time.Hour))
	rotSuccCreated := ClampBefore(MaxTime(rotPredCreated.Add(24*time.Hour), plan.refNow.Add(-6*time.Hour)), plan.refNow.Add(-15*time.Minute))
	graceEnds := plan.refNow.Add(24 * time.Hour)

	specs := []patRowSpec{
		{
			id: revID, userID: founderID, name: "Revoked Laptop Token",
			secret: plan.gen.StructuredSecret(patPrefix, "founder-revoked"), scopes: ownerScopes,
			credEnv: credEnv, expiresAt: revCreated.Add(patSeedTTL), revokedAt: &revokedAt, createdAt: revCreated,
		},
		{
			id: plan.gen.UUID("pat", "founder-expired"), userID: founderID, name: "Expired CI Token",
			secret: plan.gen.StructuredSecret(patPrefix, "founder-expired"), scopes: memberPATScopes,
			credEnv: credEnv, expiresAt: expExpires, createdAt: expCreated,
		},
		{
			id: rotPredID, userID: founderID, name: "Rotated Dev CLI Token",
			secret: plan.gen.StructuredSecret(patPrefix, "founder-rotated-prev"), scopes: ownerScopes,
			credEnv: credEnv, expiresAt: rotPredCreated.Add(patSeedTTL),
			graceEndsAt: &graceEnds, createdAt: rotPredCreated,
		},
		{
			id: plan.gen.UUID("pat", "founder-rotated-next"), userID: founderID, name: "Rotated Dev CLI Token",
			secret: plan.gen.StructuredSecret(patPrefix, "founder-rotated-next"), scopes: ownerScopes,
			credEnv: credEnv, expiresAt: rotPredCreated.Add(patSeedTTL),
			rotatedFromID: &rotPredID, createdAt: rotSuccCreated,
		},
	}
	for _, sp := range specs {
		if err := insertPAT(ctx, tx, sp); err != nil {
			return 0, err
		}
		artifacts.patRefs = append(artifacts.patRefs, seededEntityRef{id: sp.id, userID: founderID, createdAt: sp.createdAt, actionAt: sp.createdAt})
	}
	return len(specs), nil
}

func seedNamedSecondaryPATs(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	patPrefix, credEnv string,
	ownerScopes []string,
	artifacts *seededIAMArtifacts,
) (int, error) {
	count := 0
	for i := 1; i < len(plan.named); i++ {
		n := plan.named[i]
		scopes := patScopesForRole(n.customer.Role, ownerScopes)
		key := fmt.Sprintf("named-%s-%d", roleLowerKey(n.customer.Role), n.customer.Index)
		patID := plan.gen.UUID("pat", key)
		sec := plan.gen.StructuredSecret(patPrefix, key)
		createdAt := patCreatedAt(n.createdAt, plan.refNow)
		if err := insertPAT(ctx, tx, patRowSpec{
			id: patID, userID: n.customer.UserID, name: n.customer.DisplayName + " CLI Token",
			secret: sec, scopes: scopes, credEnv: credEnv, expiresAt: createdAt.Add(patSeedTTL), createdAt: createdAt,
		}); err != nil {
			return 0, err
		}
		artifacts.patRefs = append(artifacts.patRefs, seededEntityRef{id: patID, userID: n.customer.UserID, createdAt: createdAt, actionAt: createdAt})
		count++
	}
	return count, nil
}

func seedExtraUserPATs(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	patPrefix, credEnv string,
	artifacts *seededIAMArtifacts,
) (int, error) {
	tenantByID := make(map[uuid.UUID]SeededTenant, len(plan.tenants))
	for _, tf := range plan.tenants {
		tenantByID[tf.tenant.ID] = tf.tenant
	}

	count := 0
	limit := min(len(plan.activeExtraPool), maxExtraUserPATs*2)
	for i := 0; i < limit; i += 2 {
		u := plan.activeExtraPool[i]
		key := fmt.Sprintf("extra-user-%d", i+1)
		patID := plan.gen.UUID("pat", key)
		sec := plan.gen.StructuredSecret(patPrefix, key)
		scopedTenant, scopes, createdAt := resolveExtraUserPATScope(plan, tenantByID, u, i)
		var revokedAt *time.Time
		if i%8 == 6 && plan.refNow.Sub(createdAt) >= 30*time.Minute {
			rt := ClampBefore(MaxTime(createdAt.Add(15*time.Minute), plan.refNow.Add(-time.Duration(36+i)*time.Hour)), plan.refNow.Add(-5*time.Minute))
			revokedAt = &rt
		}
		if err := insertPAT(ctx, tx, patRowSpec{
			id: patID, userID: u.ID, scopedTenantID: scopedTenant, name: fmt.Sprintf("Automation Token %02d", i+1),
			secret: sec, scopes: scopes, credEnv: credEnv, expiresAt: createdAt.Add(patSeedTTL), revokedAt: revokedAt, createdAt: createdAt,
		}); err != nil {
			return 0, err
		}
		artifacts.patRefs = append(artifacts.patRefs, seededEntityRef{id: patID, userID: u.ID, createdAt: createdAt, actionAt: createdAt})
		count++
	}
	return count, nil
}

func resolveExtraUserPATScope(
	plan iamSeedPlan,
	tenantByID map[uuid.UUID]SeededTenant,
	u SeededUser,
	idx int,
) (*uuid.UUID, []string, time.Time) {
	createdAt := patCreatedAt(u.CreatedAt, plan.refNow)
	scopes := memberPATScopes
	if idx%4 == 0 {
		scopes = adminPATScopes
	}
	if idx%3 != 0 {
		return nil, scopes, createdAt
	}
	tid, ok := plan.userPrimaryTenant[u.ID]
	if !ok {
		return nil, scopes, createdAt
	}
	tm, okTm := tenantByID[tid]
	if !okTm || tm.Status != StatusActive || tm.Suspended {
		return nil, scopes, createdAt
	}
	role, okRole := tm.MemberRoles[u.ID]
	if !okRole {
		return nil, scopes, createdAt
	}
	scopedScopes := tenantScopedMemberPATScopes
	if role == string(iampub.RoleOwner) || role == string(iampub.RoleAdmin) {
		scopedScopes = tenantScopedAdminPATScopes
	}
	return &tid, scopedScopes, MinTime(MaxTime(createdAt, tm.CreatedAt), plan.refNow)
}

func seedIAMTenantAPIKeys(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	credEnv string,
	opts IAMOptions,
	tenantKeyByTenant map[uuid.UUID]uuid.UUID,
) (string, int, error) {
	fullScopes := slices.Concat(defaultOwnerTenantKeyScopes, opts.ExtraTenantKeyScopes)
	tkPrefix := "mc_tk_" + credEnv
	devTenant := plan.tenants[0].tenant
	founderID := plan.named[0].customer.UserID

	primaryCreated := ClampBefore(MaxTime(devTenant.CreatedAt.Add(10*time.Minute), plan.refNow.Add(-20*24*time.Hour)), plan.refNow.Add(-10*time.Minute))
	primaryLastUsed := ClampBefore(MaxTime(primaryCreated.Add(time.Minute), plan.refNow.Add(-10*time.Minute)), plan.refNow)
	primaryID := activeTenantKeyID
	if !plan.gen.IsDefaultSeed() {
		primaryID = plan.gen.UUID("tenant-key", "memoh-dev-primary")
	}
	primarySecret := plan.gen.StructuredSecret(tkPrefix, "memoh-dev-primary")
	if err := insertTenantAPIKey(ctx, tx, tenantAPIKeyRowSpec{
		id: primaryID, tenantID: devTenant.ID, createdBy: founderID, name: "Dev Primary API Key",
		secret: primarySecret, scopes: fullScopes, credEnv: credEnv,
		expiresAt: primaryCreated.Add(patSeedTTL), lastUsedAt: &primaryLastUsed, createdAt: primaryCreated,
	}); err != nil {
		return "", 0, err
	}
	if tenantKeyByTenant != nil {
		tenantKeyByTenant[devTenant.ID] = primaryID
	}
	count := 1
	if plan.spec.Profile != ProfileMinimal {
		richCount, err := seedDevTenantRichAPIKeys(ctx, tx, plan, devTenant, founderID, tkPrefix, credEnv, fullScopes)
		if err != nil {
			return "", 0, err
		}
		count += richCount
	}

	extraCount, err := seedExtraTenantAPIKeys(ctx, tx, plan, tkPrefix, credEnv, fullScopes, tenantKeyByTenant)
	if err != nil {
		return "", 0, err
	}
	return primarySecret.Plaintext, count + extraCount, nil
}

func seedDevTenantRichAPIKeys(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	devTenant SeededTenant,
	founderID uuid.UUID,
	tkPrefix, credEnv string,
	fullScopes []string,
) (int, error) {
	revCreated := ClampBefore(devTenant.CreatedAt.Add(24*time.Hour), plan.refNow.Add(-48*time.Hour))
	revAt := ClampBefore(MaxTime(revCreated.Add(time.Hour), plan.refNow.Add(-24*time.Hour)), plan.refNow.Add(-time.Hour))
	revID := revokedTenantKeyID
	if !plan.gen.IsDefaultSeed() {
		revID = plan.gen.UUID("tenant-key", "memoh-dev-revoked")
	}

	expCreated := ClampBefore(devTenant.CreatedAt.Add(48*time.Hour), plan.refNow.Add(-96*time.Hour))
	expExpires := ClampBefore(MaxTime(expCreated.Add(24*time.Hour), plan.refNow.Add(-24*time.Hour)), plan.refNow.Add(-2*time.Hour))
	rotPredID := plan.gen.UUID("tenant-key", "memoh-dev-rotated-prev")
	rotPredCreated := ClampBefore(devTenant.CreatedAt.Add(72*time.Hour), plan.refNow.Add(-48*time.Hour))
	rotSuccCreated := ClampBefore(MaxTime(rotPredCreated.Add(24*time.Hour), plan.refNow.Add(-4*time.Hour)), plan.refNow.Add(-15*time.Minute))
	graceEnds := plan.refNow.Add(24 * time.Hour)

	specs := []tenantAPIKeyRowSpec{
		{
			id: revID, tenantID: devTenant.ID, createdBy: founderID, name: "Legacy CI API Key",
			secret: plan.gen.StructuredSecret(tkPrefix, "memoh-dev-revoked"), scopes: fullScopes,
			credEnv: credEnv, expiresAt: revCreated.Add(patSeedTTL), revokedAt: &revAt, createdAt: revCreated,
		},
		{
			id: plan.gen.UUID("tenant-key", "memoh-dev-expired"), tenantID: devTenant.ID, createdBy: founderID, name: "Expired Build API Key",
			secret: plan.gen.StructuredSecret(tkPrefix, "memoh-dev-expired"), scopes: tenantKeyReadScopes,
			credEnv: credEnv, expiresAt: expExpires, createdAt: expCreated,
		},
		{
			id: rotPredID, tenantID: devTenant.ID, createdBy: founderID, name: "Rotated Dev API Key",
			secret: plan.gen.StructuredSecret(tkPrefix, "memoh-dev-rotated-prev"), scopes: fullScopes,
			credEnv: credEnv, expiresAt: rotPredCreated.Add(patSeedTTL),
			graceEndsAt: &graceEnds, createdAt: rotPredCreated,
		},
		{
			id: plan.gen.UUID("tenant-key", "memoh-dev-rotated-next"), tenantID: devTenant.ID, createdBy: founderID, name: "Rotated Dev API Key",
			secret: plan.gen.StructuredSecret(tkPrefix, "memoh-dev-rotated-next"), scopes: fullScopes,
			credEnv: credEnv, expiresAt: rotPredCreated.Add(patSeedTTL),
			rotatedFromID: &rotPredID, createdAt: rotSuccCreated,
		},
	}
	for _, sp := range specs {
		if err := insertTenantAPIKey(ctx, tx, sp); err != nil {
			return 0, err
		}
	}
	return len(specs), nil
}

func seedExtraTenantAPIKeys(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	tkPrefix, credEnv string,
	fullScopes []string,
	tenantKeyByTenant map[uuid.UUID]uuid.UUID,
) (int, error) {
	count := 0
	limit := min(len(plan.tenants), maxExtraTenantKeys+1)
	for i := 1; i < limit; i++ {
		tm := plan.tenants[i].tenant
		primaryID, n, err := seedOneExtraTenantAPIKeys(ctx, tx, plan, tm, i, tkPrefix, credEnv, fullScopes)
		if err != nil {
			return 0, err
		}
		if tenantKeyByTenant != nil && primaryID != uuid.Nil() {
			tenantKeyByTenant[tm.ID] = primaryID
		}
		count += n
	}
	return count, nil
}

func seedOneExtraTenantAPIKeys(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	tm SeededTenant,
	idx int,
	tkPrefix, credEnv string,
	fullScopes []string,
) (uuid.UUID, int, error) {
	owner := plan.usersByID[tm.OwnerID]
	scopes := tenantKeyScopesForIndex(idx, fullScopes)
	keyLabel := fmt.Sprintf("tenant-%s-primary", tm.Slug)
	kid := plan.gen.UUID("tenant-key", keyLabel)
	sec := plan.gen.StructuredSecret(tkPrefix, keyLabel)
	baseCreated := MinTime(MaxTime(tm.CreatedAt, owner.CreatedAt), plan.refNow)

	// Suspended and DELETED tenants must never retain active (unrevoked) API keys.
	if tm.Suspended || tm.Status == StatusDeleted {
		revAt := tm.UpdatedAt
		if tm.SuspendedAt != nil {
			revAt = *tm.SuspendedAt
		}
		revCreated := MaxTime(MinTime(baseCreated, revAt.Add(-30*time.Minute)), tm.CreatedAt)
		if !revAt.After(revCreated) {
			revAt = revCreated.Add(time.Minute)
		}
		if err := insertTenantAPIKey(ctx, tx, tenantAPIKeyRowSpec{
			id: kid, tenantID: tm.ID, createdBy: tm.OwnerID, name: tm.DisplayName + " API Key",
			secret: sec, scopes: scopes, credEnv: credEnv,
			expiresAt: revCreated.Add(patSeedTTL), revokedAt: &revAt, createdAt: revCreated,
		}); err != nil {
			return uuid.Nil(), 0, err
		}
		return kid, 1, nil
	}

	if err := insertTenantAPIKey(ctx, tx, tenantAPIKeyRowSpec{
		id: kid, tenantID: tm.ID, createdBy: tm.OwnerID, name: tm.DisplayName + " API Key",
		secret: sec, scopes: scopes, credEnv: credEnv,
		expiresAt: baseCreated.Add(patSeedTTL), createdAt: baseCreated,
	}); err != nil {
		return uuid.Nil(), 0, err
	}
	if idx%3 != 0 || plan.refNow.Sub(baseCreated) < 30*time.Minute {
		return kid, 1, nil
	}
	revAt := ClampBefore(MaxTime(baseCreated.Add(15*time.Minute), plan.refNow.Add(-time.Duration(48+idx)*time.Hour)), plan.refNow.Add(-5*time.Minute))
	revLabel := fmt.Sprintf("tenant-%s-revoked", tm.Slug)
	if err := insertTenantAPIKey(ctx, tx, tenantAPIKeyRowSpec{
		id: plan.gen.UUID("tenant-key", revLabel), tenantID: tm.ID, createdBy: tm.OwnerID, name: tm.DisplayName + " Revoked Key",
		secret: plan.gen.StructuredSecret(tkPrefix, revLabel), scopes: tenantKeyReadScopes, credEnv: credEnv,
		expiresAt: baseCreated.Add(patSeedTTL), revokedAt: &revAt, createdAt: baseCreated,
	}); err != nil {
		return uuid.Nil(), 0, err
	}
	return kid, 2, nil
}

func seedIAMInvitations(ctx context.Context, tx pgx.Tx, plan iamSeedPlan) (*SeededInvitation, int, error) {
	if plan.spec.Profile == ProfileMinimal && len(plan.tenants) <= 1 {
		return nil, 0, nil
	}
	fixtures := buildInvitationFixtures(plan)
	var pending *SeededInvitation
	for _, inv := range fixtures {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, inv.tenantID.String()); err != nil {
			return nil, 0, fmt.Errorf("set invitation rls scope %s: %w", inv.tenantID, err)
		}
		tok := plan.gen.StructuredSecret(iampub.TenantInvitationTokenPrefix, inv.tokenSeed)
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.iam_tenant_invitations
				(id, tenant_id, email_normalized, role, token_sha256, invited_by_user_id, status, expires_at, accepted_by_user_id, accepted_at, created_at, updated_at)
			VALUES ($1, $2, lower(btrim($3)), $4, $5, $6, $7, $8, $9, $10, $11, $12)
			ON CONFLICT DO NOTHING`,
			inv.id, inv.tenantID, inv.email, inv.role, tok.SHA256Digest[:], inv.invitedBy,
			inv.status, inv.expiresAt, inv.acceptedBy, inv.acceptedAt, inv.createdAt, inv.updatedAt,
		); err != nil {
			return nil, 0, fmt.Errorf("insert tenant invitation %s: %w", inv.email, err)
		}
		if inv.tokenSeed == "invite-pending" && pending == nil {
			pending = &SeededInvitation{
				Email:      inv.email,
				TenantSlug: plan.tenants[0].tenant.Slug,
				Role:       inv.role,
				Token:      tok.Plaintext,
			}
		}
	}
	return pending, len(fixtures), nil
}

func buildInvitationFixtures(plan iamSeedPlan) []iamInvitationFixture {
	var fixtures []iamInvitationFixture
	devTenantID := plan.tenants[0].tenant.ID
	founderID := plan.named[0].customer.UserID
	if plan.spec.Profile != ProfileMinimal {
		pendCreated := plan.refNow.Add(-1 * time.Hour)
		expCreated := plan.refNow.Add(-72 * time.Hour)
		expAt := plan.refNow.Add(-48 * time.Hour)
		revCreated := plan.refNow.Add(-24 * time.Hour)
		revUpdated := plan.refNow.Add(-12 * time.Hour)
		fixtures = append(fixtures,
			iamInvitationFixture{
				id: anchorOrGenUUID(plan.gen, 0x200, 1, "invite", "pending"), tenantID: devTenantID, invitedBy: founderID,
				email: "invitee-pending@" + DefaultDevEmailDomain, role: string(iampub.RoleMember), status: inviteStatusPending,
				expiresAt: plan.refNow.Add(7 * 24 * time.Hour), createdAt: pendCreated, updatedAt: pendCreated, tokenSeed: "invite-pending",
			},
			iamInvitationFixture{
				id: anchorOrGenUUID(plan.gen, 0x200, 2, "invite", "expired"), tenantID: devTenantID, invitedBy: founderID,
				email: "invitee-expired@" + DefaultDevEmailDomain, role: string(iampub.RoleAdmin), status: inviteStatusExpired,
				expiresAt: expAt, createdAt: expCreated, updatedAt: expAt, tokenSeed: "invite-expired",
			},
			iamInvitationFixture{
				id: anchorOrGenUUID(plan.gen, 0x200, 3, "invite", "revoked"), tenantID: devTenantID, invitedBy: founderID,
				email: "invitee-revoked@" + DefaultDevEmailDomain, role: string(iampub.RoleMember), status: inviteStatusRevoked,
				expiresAt: plan.refNow.Add(5 * 24 * time.Hour), createdAt: revCreated, updatedAt: revUpdated, tokenSeed: "invite-revoked",
			},
		)
	}
	statuses := []string{inviteStatusPending, inviteStatusAccepted, inviteStatusRevoked, inviteStatusExpired}
	roles := []string{string(iampub.RoleMember), string(iampub.RoleAdmin)}
	extraTenantCount := min(max(0, len(plan.tenants)-1), maxExtraInviteTenants)
	selectedTenants := min(extraTenantCount, max(4, extraTenantCount/2))
	for i := range selectedTenants {
		tf := plan.tenants[i+1]
		tm := tf.tenant
		st := statuses[i%len(statuses)]
		if tm.Status == StatusDeleted && st == inviteStatusPending {
			st = inviteStatusRevoked
		}
		inv := buildExtraTenantInvitation(plan, tf, i, st, roles[i%len(roles)])
		fixtures = append(fixtures, inv)
	}
	return fixtures
}

func buildExtraTenantInvitation(
	plan iamSeedPlan,
	tf iamTenantFixture,
	idx int,
	status, defaultRole string,
) iamInvitationFixture {
	tm := tf.tenant
	base := iamInvitationFixture{
		id:        plan.gen.UUID("extra-invite", tm.Slug),
		tenantID:  tm.ID,
		invitedBy: tm.OwnerID,
		email:     fmt.Sprintf("invitee-%s@%s", tm.Slug, DefaultDevEmailDomain),
		role:      defaultRole,
		tokenSeed: "invite-" + tm.Slug,
	}

	if status == inviteStatusAccepted {
		if acc, ok := populateAcceptedInvitation(base, tf, plan.usersByID); ok {
			return acc
		}
		status = inviteStatusRevoked
	}
	if status == inviteStatusExpired {
		if exp, ok := populateExpiredInvitation(base, tm, plan.refNow); ok {
			return exp
		}
		if tm.Status == StatusDeleted {
			status = inviteStatusRevoked
		} else {
			status = inviteStatusPending
		}
	}

	created := MaxTime(tm.CreatedAt, ClampBefore(MaxTime(tm.CreatedAt.Add(10*time.Minute), plan.refNow.Add(-time.Duration(6+idx*4)*time.Hour)), plan.refNow.Add(-15*time.Minute)))
	base.status = status
	base.createdAt = created
	base.expiresAt = created.Add(7 * 24 * time.Hour)
	base.updatedAt = created
	if status == inviteStatusRevoked {
		base.updatedAt = MaxTime(created, ClampBefore(created.Add(time.Hour), plan.refNow.Add(-5*time.Minute)))
	}
	return base
}

func populateAcceptedInvitation(base iamInvitationFixture, tf iamTenantFixture, usersByID map[uuid.UUID]SeededUser) (iamInvitationFixture, bool) {
	m, u, ok := findAcceptedInviteMember(tf.members, usersByID)
	if !ok {
		return iamInvitationFixture{}, false
	}
	created := MaxTime(tf.tenant.CreatedAt, m.joinedAt.Add(-2*time.Hour))
	if !m.joinedAt.After(created) {
		created = tf.tenant.CreatedAt
	}
	acceptedAt := m.joinedAt
	uid := u.ID
	base.email = u.Email
	base.role = m.role
	base.status = inviteStatusAccepted
	base.createdAt = created
	base.expiresAt = created.Add(7 * 24 * time.Hour)
	base.acceptedBy = &uid
	base.acceptedAt = &acceptedAt
	base.updatedAt = acceptedAt
	return base, true
}

func populateExpiredInvitation(base iamInvitationFixture, tm SeededTenant, refNow time.Time) (iamInvitationFixture, bool) {
	if refNow.Sub(tm.CreatedAt) < 36*time.Hour {
		return iamInvitationFixture{}, false
	}
	created := MaxTime(tm.CreatedAt, refNow.Add(-72*time.Hour))
	exp := MinTime(created.Add(24*time.Hour), refNow.Add(-2*time.Hour))
	base.status = inviteStatusExpired
	base.createdAt = created
	base.expiresAt = exp
	base.updatedAt = exp
	return base, true
}

func findAcceptedInviteMember(members []iamMemberFixture, usersByID map[uuid.UUID]SeededUser) (iamMemberFixture, SeededUser, bool) {
	for _, m := range members {
		if m.role == string(iampub.RoleOwner) {
			continue
		}
		u, ok := usersByID[m.userID]
		if ok && u.Status == StatusActive {
			return m, u, true
		}
	}
	return iamMemberFixture{}, SeededUser{}, false
}

func seedIAMSecurityEvents(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	artifacts seededIAMArtifacts,
) (int, error) {
	total := plan.spec.Volumes.SecurityEvents
	if total <= 0 {
		return 0, nil
	}
	templates := buildConcreteSecurityEventPool(plan, artifacts)
	recentCount := max(1, total/4)

	for i := range total {
		id := anchorOrGenUUID(plan.gen, 0x400, i+1, "security-event", strconv.Itoa(i+1))
		ev := pickConcreteSecurityEvent(templates, i, total, recentCount, plan.refNow)
		occurredAt := securityEventTimestamp(i, total, recentCount, plan.refNow)
		if occurredAt.Before(ev.minTime) {
			occurredAt = MaxTime(ev.minTime, ClampBefore(ev.minTime.Add(time.Minute), plan.refNow.Add(-time.Minute)))
		}
		requestID := securityEventRequestID(plan.gen, i+1)
		traceID := securityEventTraceID(plan.gen, i+1)

		if _, err := tx.Exec(ctx, `
			INSERT INTO public.iam_auth_security_events
				(id, occurred_at, actor_type, actor_id, context_tenant_id, action, target_type, target_id, outcome, ip_masked, user_agent_summary, reason, request_id, trace_id, metadata)
			VALUES ($1, $2, $3, $4, NULL, $5, $6, $7, $8, $9, 'Memoh Dev Seed', $10, $11, $12, '{}'::jsonb)
			ON CONFLICT (id) DO NOTHING`,
			id, occurredAt, ev.actorType, ev.actorID, ev.action, ev.targetType, ev.targetID, ev.outcome, DefaultIPMasked, ev.reason, requestID, traceID,
		); err != nil {
			return 0, fmt.Errorf("insert security event %d: %w", i+1, err)
		}
	}
	return total, nil
}

// buildConcreteSecurityEventPool constructs realistic account-level IAM auth security events
// backed strictly by real seeded sessions, OAuth links, PATs, passwords, and TOTP factors.
func buildConcreteSecurityEventPool(plan iamSeedPlan, artifacts seededIAMArtifacts) []concreteSecurityEvent {
	var pool []concreteSecurityEvent
	pool = appendSessionAndCredSecurityEvents(pool, artifacts)
	return appendFactorAndOTPSecurityEvents(pool, plan, artifacts)
}

func appendSessionAndCredSecurityEvents(pool []concreteSecurityEvent, artifacts seededIAMArtifacts) []concreteSecurityEvent {
	for _, s := range artifacts.activeSessions {
		uid := s.userID
		pool = append(pool, concreteSecurityEvent{
			actorType: actorCustomer, actorID: &uid, action: "iam.session.authenticated",
			targetType: targetTypeSession, targetID: iampub.FormatSessionID(s.id),
			outcome: outcomeSuccess, minTime: s.createdAt,
		})
	}
	for _, s := range artifacts.revokedSessions {
		uid := s.userID
		pool = append(pool, concreteSecurityEvent{
			actorType: actorCustomer, actorID: &uid, action: "iam.session.revoke",
			targetType: targetTypeSession, targetID: iampub.FormatSessionID(s.id),
			outcome: outcomeSuccess, minTime: s.actionAt,
		})
	}
	for _, o := range artifacts.oauthRefs {
		uid := o.userID
		pool = append(pool, concreteSecurityEvent{
			actorType: actorCustomer, actorID: &uid, action: "iam.oauth.link",
			targetType: targetTypeOAuth, targetID: iampub.FormatOAuthIdentityID(o.id),
			outcome: outcomeSuccess, minTime: o.createdAt,
		})
	}
	for _, p := range artifacts.patRefs {
		uid := p.userID
		pool = append(pool, concreteSecurityEvent{
			actorType: actorCustomer, actorID: &uid, action: "iam.pat.create",
			targetType: targetTypePAT, targetID: iampub.FormatPersonalAccessTokenID(p.id),
			outcome: outcomeSuccess, minTime: p.createdAt,
		})
	}
	return pool
}

func appendFactorAndOTPSecurityEvents(pool []concreteSecurityEvent, plan iamSeedPlan, artifacts seededIAMArtifacts) []concreteSecurityEvent {
	for _, u := range artifacts.passwordUsers {
		uid := u.ID
		pool = append(pool,
			concreteSecurityEvent{
				actorType: actorCustomer, actorID: &uid, action: "iam.password.change",
				targetType: targetTypeUser, targetID: iampub.FormatUserID(uid),
				outcome: outcomeSuccess, minTime: u.CreatedAt,
			},
			concreteSecurityEvent{
				actorType: actorCustomer, actorID: &uid, action: "iam.password.login",
				targetType: targetTypeUser, targetID: iampub.FormatUserID(uid),
				outcome: outcomeFailure, minTime: u.CreatedAt,
			},
		)
	}
	if artifacts.mfaUserID != nil {
		uid := *artifacts.mfaUserID
		pool = append(pool, concreteSecurityEvent{
			actorType: actorCustomer, actorID: &uid, action: "iam.totp.enable",
			targetType: targetTypeTOTP, targetID: iampub.FormatUserID(uid),
			outcome: outcomeSuccess, minTime: artifacts.mfaCreatedAt,
		})
	}
	for i := range 3 {
		pool = append(pool, concreteSecurityEvent{
			actorType: "anonymous", actorID: nil, action: "iam.otp.verify",
			targetType: targetTypeOTPChallenge, targetID: iampub.FormatChallengeID(plan.gen.UUID("security-event-otp", strconv.Itoa(i+1))),
			outcome: outcomeFailure, reason: "invalid_otp_code", minTime: plan.refNow.Add(-35 * 24 * time.Hour),
		})
	}
	return pool
}

func pickConcreteSecurityEvent(pool []concreteSecurityEvent, idx, total, recentCount int, refNow time.Time) concreteSecurityEvent {
	targetTs := securityEventTimestamp(idx, total, recentCount, refNow)
	// Keep explicit failure coverage every 4th event so both success and failure outcomes appear across windows.
	wantFailure := idx%4 == 3
	n := len(pool)
	for pass := range 2 {
		for step := range n {
			cand := pool[(idx+step)%n]
			if pass == 0 && (cand.outcome == outcomeFailure) != wantFailure {
				continue
			}
			if !targetTs.Before(cand.minTime) {
				return cand
			}
		}
	}
	return pool[idx%n]
}

func insertPAT(ctx context.Context, tx pgx.Tx, row patRowSpec) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO public.iam_personal_access_tokens
			(id, user_id, name, token_prefix, token_sha256, scopes, scoped_tenant_id, environment, expires_at, grace_ends_at, rotated_from_id, last_used_at, revoked_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		ON CONFLICT DO NOTHING`,
		row.id, row.userID, row.name, row.secret.DisplayPrefix, row.secret.SHA256Digest[:],
		row.scopes, row.scopedTenantID, row.credEnv, row.expiresAt,
		row.graceEndsAt, row.rotatedFromID, row.lastUsedAt, row.revokedAt, row.createdAt,
	)
	if err != nil {
		return fmt.Errorf("insert pat %s: %w", row.name, err)
	}
	return nil
}

func insertTenantAPIKey(ctx context.Context, tx pgx.Tx, row tenantAPIKeyRowSpec) error {
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, row.tenantID.String()); err != nil {
		return fmt.Errorf("set tenant api key rls scope: %w", err)
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO public.iam_tenant_api_keys
			(id, tenant_id, name, key_prefix, token_sha256, scopes, environment, created_by_user_id, expires_at, grace_ends_at, rotated_from_id, last_used_at, revoked_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		ON CONFLICT DO NOTHING`,
		row.id, row.tenantID, row.name, row.secret.DisplayPrefix, row.secret.SHA256Digest[:],
		row.scopes, row.credEnv, row.createdBy, row.expiresAt,
		row.graceEndsAt, row.rotatedFromID, row.lastUsedAt, row.revokedAt, row.createdAt,
	)
	if err != nil {
		return fmt.Errorf("insert tenant api key %s: %w", row.name, err)
	}
	return nil
}

func patCreatedAt(userCreatedAt, refNow time.Time) time.Time {
	return MinTime(MaxTime(userCreatedAt, refNow.Add(-14*24*time.Hour)), refNow)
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

func tenantKeyScopesForIndex(index int, fullScopes []string) []string {
	switch index % 3 {
	case 0:
		return fullScopes
	case 1:
		return tenantKeyWriteScopes
	default:
		return tenantKeyReadScopes
	}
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

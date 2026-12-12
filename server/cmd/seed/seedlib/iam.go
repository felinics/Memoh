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
	// FounderEmail is the deterministic email of the primary seeded owner user.
	FounderEmail = "founder@dev.memoh.ai"
	// FounderName is the display name of the primary seeded owner user.
	FounderName = "Founder Dev"
	// AdminUserEmail is the deterministic email of the seeded team admin user.
	AdminUserEmail = "admin@dev.memoh.ai"
	// AdminUserName is the display name of the seeded team admin user.
	AdminUserName = "Team Admin"
	// MemberEmail is the deterministic email of the seeded team member user.
	MemberEmail = "member@dev.memoh.ai"
	// MemberName is the display name of the seeded team member user.
	MemberName = "Team Member"
	// SuspendedEmail is the deterministic email of the seeded suspended user.
	SuspendedEmail = "suspended@dev.memoh.ai"
	// SuspendedName is the display name of the seeded suspended user.
	SuspendedName = "Suspended User"

	// DevTeamSlug is the slug of the primary active development team.
	DevTeamSlug = "memoh-dev"
	// DevTeamName is the display name of the primary active development team.
	DevTeamName = "Memoh Dev Team"
	// FreeTeamSlug is the slug of the secondary free-tier development team.
	FreeTeamSlug = "memoh-free"
	// FreeTeamName is the display name of the secondary free-tier development team.
	FreeTeamName = "Memoh Free Team"
	// SuspendedTeamSlug is the slug of the suspended development team fixture.
	SuspendedTeamSlug = "memoh-suspended"
	// SuspendedTeamName is the display name of the suspended development team fixture.
	SuspendedTeamName = "Memoh Suspended Team"
	// DeletingTeamSlug is the slug of the pending-deletion team fixture.
	DeletingTeamSlug = "memoh-deleting"
	// DeletingTeamName is the display name of the pending-deletion team fixture.
	DeletingTeamName = "Memoh Deleting Team"

	// DevCredentialTTL is the validity duration applied to seeded sessions, PATs, and API keys.
	DevCredentialTTL = 365 * 24 * time.Hour
	// RichExtraUserCount is the default rich-profile count of additional customer users.
	RichExtraUserCount = 22
	// RichExtraTeamCount is the default rich-profile count of additional customer teams.
	RichExtraTeamCount = 20
	// SecurityEventSeedCount is the default rich-profile count of IAM auth security events.
	SecurityEventSeedCount = 28

	// StatusActive is the active lifecycle status string for seeded IAM records.
	StatusActive = "ACTIVE"
	// StatusSuspended is the suspended lifecycle status string for seeded IAM user records.
	StatusSuspended = "SUSPENDED"
	// StatusDeletedTombstone is the tombstoned lifecycle status string for seeded IAM user records.
	StatusDeletedTombstone = "DELETED_TOMBSTONE"
	// StatusPendingDeletion is the pending-deletion lifecycle status string for seeded IAM team records.
	StatusPendingDeletion = "PENDING_DELETION"

	// LocaleEnUS is the US English BCP-47 locale tag used in fixtures.
	LocaleEnUS = "en-US"
	// LocaleZhCN is the Simplified Chinese BCP-47 locale tag used in fixtures.
	LocaleZhCN = "zh-CN"
	// LocaleZhHK is the Traditional Chinese (Hong Kong) BCP-47 locale tag used in fixtures.
	LocaleZhHK = "zh-HK"
	// LocaleJaJP is the Japanese BCP-47 locale tag used in fixtures.
	LocaleJaJP = "ja-JP"

	actorCustomer  = "customer"
	outcomeSuccess = "success"
	providerOIDC   = "oidc"
)

var (
	// FounderUserID is the deterministic UUID of the primary founder user.
	FounderUserID = DeterministicUUIDv7(0x000, 1)
	// AdminUserID is the deterministic UUID of the primary team admin user.
	AdminUserID = DeterministicUUIDv7(0x000, 2)
	// MemberUserID is the deterministic UUID of the primary team member user.
	MemberUserID = DeterministicUUIDv7(0x000, 3)
	// SuspendedUserID is the deterministic UUID of the anchor suspended user.
	SuspendedUserID = DeterministicUUIDv7(0x000, 4)

	// DevTeamID is the deterministic UUID of the primary development team.
	DevTeamID = DeterministicUUIDv7(0x000, 0x10)
	// FreeTeamID is the deterministic UUID of the secondary free team.
	FreeTeamID = DeterministicUUIDv7(0x000, 0x11)
	// SuspendedTeamID is the deterministic UUID of the suspended team.
	SuspendedTeamID = DeterministicUUIDv7(0x000, 0x12)
	// DeletingTeamID is the deterministic UUID of the pending-deletion team.
	DeletingTeamID = DeterministicUUIDv7(0x000, 0x13)

	founderSessionID = DeterministicUUIDv7(0x100, 1)
	activePATID      = DeterministicUUIDv7(0x100, 0x11)
	revokedPATID     = DeterministicUUIDv7(0x100, 0x12)
	activeTeamKeyID  = DeterministicUUIDv7(0x100, 0x21)
	revokedTeamKeyID = DeterministicUUIDv7(0x100, 0x22)

	// SeedBaseTimestamp is the fixed anchor timestamp for deterministic historical seed rows.
	SeedBaseTimestamp = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	extraUserLocaleRing = []string{LocaleEnUS, LocaleEnUS, LocaleZhCN, LocaleEnUS, LocaleZhHK, LocaleJaJP}

	defaultOwnerPATScopes = []string{
		string(iampub.PermSelfRead),
		string(notifpub.PermInboxRead),
		string(notifpub.PermInboxWrite),
		string(iampub.PermTeamRead),
		string(iampub.PermTeamWrite),
		string(iampub.PermMemberRead),
		string(iampub.PermMemberWrite),
		string(iampub.PermMemberManage),
		string(iampub.PermInvitationManage),
		string(iampub.PermTeamKeyManage),
	}

	defaultOwnerTeamKeyScopes = []string{
		string(iampub.PermTeamRead),
		string(iampub.PermTeamWrite),
		string(iampub.PermMemberRead),
		string(iampub.PermMemberWrite),
		string(iampub.PermMemberManage),
		string(iampub.PermInvitationManage),
		string(iampub.PermTeamKeyManage),
	}
)

// IAMOptions customizes IAM fixture seeding with additional scopes, tenancy mode, or interactive factor fixtures.
type IAMOptions struct {
	// ExtraPATScopes appends extra permission scopes to seeded owner personal access tokens.
	ExtraPATScopes []string
	// ExtraTeamKeyScopes appends extra permission scopes to seeded team API keys.
	ExtraTeamKeyScopes []string
	// SingleTenant restricts seeded teams to the primary DevTeamID and records public.iam_instance_state.
	SingleTenant bool
	// SeedLocalPasswords writes deterministic OWASP Argon2id password hashes to public.iam_user_passwords
	// for named interactive accounts (and the anchor suspended user). Leave false for passwordless deployments.
	SeedLocalPasswords bool
	// LocalPassword overrides DefaultLocalPassword when SeedLocalPasswords is true.
	LocalPassword string
	// TOTPEncryptionKey enables deterministic verified TOTP + recovery-code seeding for the
	// designated MFA customer anchor (admin-2) when at least 32 characters.
	TOTPEncryptionKey string
	// TOTPKeyID is the AEAD key identifier paired with TOTPEncryptionKey (defaults to "v1").
	TOTPKeyID string
	// OTPPepper is the HMAC pepper used for recovery codes (falls back to HKDF from TOTPEncryptionKey when empty).
	OTPPepper string
	// TOTPIssuer is the display issuer embedded in otpauth:// URIs (defaults to "Memoh").
	TOTPIssuer string
}

// SeededCustomer describes one named interactive customer account provisioned in both Postgres and Dex.
type SeededCustomer struct {
	// Role is the team role in memoh-dev (OWNER, ADMIN, or MEMBER).
	Role string `json:"role"`
	// Index is the 1-based ordinal within Role.
	Index int `json:"index"`
	// UserID is the customer user UUID.
	UserID uuid.UUID `json:"user_uuid"`
	// UserTypeID is the canonical usr_ TypeID string.
	UserTypeID string `json:"user_id"`
	// Email is the canonical login email address.
	Email string `json:"email"`
	// DisplayName is the human-readable display name.
	DisplayName string `json:"display_name"`
	// SessionToken is the deterministic active session cookie secret.
	SessionToken string `json:"session_token"`
	// OIDCUserID is the Dex staticPasswords userID for this account.
	OIDCUserID string `json:"oidc_user_id"`
	// OIDCSubject is the exact Dex local-connector OIDC sub claim for OIDCUserID.
	OIDCSubject string `json:"oidc_subject"`
}

// SeededUser describes any customer user row persisted by SeedIAMFixtures.
type SeededUser struct {
	// ID is the user UUID.
	ID uuid.UUID
	// Email is the normalized email address.
	Email string
	// DisplayName is the user display name.
	DisplayName string
	// Status is the lifecycle status (ACTIVE, SUSPENDED, or DELETED_TOMBSTONE).
	Status string
	// Locale is the BCP-47 locale tag.
	Locale string
	// CreatedAt is the deterministic creation timestamp.
	CreatedAt time.Time
	// IsNamed reports whether this user is a named interactive customer account.
	IsNamed bool
	// NamedRole holds the named role when IsNamed is true.
	NamedRole string
	// NamedIndex holds the 1-based named role index when IsNamed is true.
	NamedIndex int
}

// SeededTeam describes any team row persisted by SeedIAMFixtures.
type SeededTeam struct {
	// ID is the team UUID.
	ID uuid.UUID
	// Slug is the unique lowercase team slug.
	Slug string
	// DisplayName is the team display name.
	DisplayName string
	// Status is the lifecycle status (ACTIVE or PENDING_DELETION).
	Status string
	// Suspended reports whether suspended_at is non-nil.
	Suspended bool
	// SuspendedAt is the suspension timestamp when Suspended is true.
	SuspendedAt *time.Time
	// DeleteAfter is the scheduled deletion timestamp when Status is PENDING_DELETION.
	DeleteAfter *time.Time
	// OwnerID is the creating owner user UUID.
	OwnerID uuid.UUID
	// MemberIDs holds the deterministic ordered member user UUIDs for this team.
	MemberIDs []uuid.UUID
	// CreatedAt is the deterministic creation timestamp.
	CreatedAt time.Time
	// IsAnchor reports whether this team is one of the semantic anchor teams.
	IsAnchor bool
}

// IAMSummary reports the deterministic identities, relational catalog, tokens, and row counts created by SeedIAMFixtures.
type IAMSummary struct {
	// FounderID is the primary owner (#1) user UUID.
	FounderID uuid.UUID
	// DevTeamID is the primary development team UUID.
	DevTeamID uuid.UUID
	// CustomerSessionToken is the plaintext primary owner (#1) session cookie token.
	CustomerSessionToken string
	// PATToken is the plaintext primary owner (#1) personal access token.
	PATToken string
	// TeamAPIKeyToken is the plaintext primary team API key.
	TeamAPIKeyToken string
	// LocalPassword is the plaintext local development password seeded when IAMOptions.SeedLocalPasswords is true.
	LocalPassword string
	// SuspendedEmail is the anchor suspended user email when IncludeSuspendedUser is enabled.
	SuspendedEmail string
	// PendingInvitation is the deterministic pending team invitation on memoh-dev when seeded.
	PendingInvitation *SeededInvitation
	// MFAAccount is the deterministic TOTP MFA customer account (admin-2) when seeded.
	MFAAccount *SeededMFAAccount

	// Customers lists all named interactive customer accounts (1..N owners, admins, members).
	Customers []SeededCustomer
	// UsersList lists every user seeded into public.iam_users.
	UsersList []SeededUser
	// TeamsList lists every team seeded into public.iam_teams with its member roster.
	TeamsList []SeededTeam
	// ExtraUserIDs lists the deterministic UUIDs of generated extra pool users.
	ExtraUserIDs []uuid.UUID
	// ExtraTeamIDs lists the deterministic UUIDs of generated extra teams.
	ExtraTeamIDs []uuid.UUID

	// Users is the count of seeded users.
	Users int
	// Teams is the count of seeded teams.
	Teams int
	// Memberships is the count of seeded team membership rows.
	Memberships int
	// Sessions is the count of seeded customer sessions.
	Sessions int
	// OAuthIdentities is the count of seeded customer OIDC external identity links.
	OAuthIdentities int
	// Invitations is the count of seeded team invitations.
	Invitations int
	// TeamAPIKeys is the count of seeded team API keys.
	TeamAPIKeys int
	// PATs is the count of seeded personal access tokens.
	PATs int
	// SecurityEvents is the count of seeded auth security events.
	SecurityEvents int
	// LocalPasswords is the count of seeded local password credentials.
	LocalPasswords int
	// TOTPFactors is the count of seeded verified TOTP factors.
	TOTPFactors int
	// RecoveryCodes is the count of seeded single-use MFA recovery codes.
	RecoveryCodes int
}

type iamTeamFixture struct {
	team    SeededTeam
	members []iamMemberFixture
}

type iamMemberFixture struct {
	userID   uuid.UUID
	role     string
	joinedAt time.Time
}

type namedCustomerPlan struct {
	customer  SeededCustomer
	sessionID uuid.UUID
	session   SessionSecret
	locale    string
	createdAt time.Time
}

type iamSeedPlan struct {
	gen             *Generator
	spec            CoreSpec
	refNow          time.Time
	named           []namedCustomerPlan
	users           []SeededUser
	extraUsers      []SeededUser
	activeExtraPool []SeededUser
	teams           []iamTeamFixture
	extraTeamIDs    []uuid.UUID
	userPrimaryTeam map[uuid.UUID]uuid.UUID
}

// RichExtraUserID returns the deterministic UUID for the 1-based extra rich-profile user index.
func RichExtraUserID(index uint32) uuid.UUID {
	return DeterministicUUIDv7(0x001, index)
}

// RichExtraTeamID returns the deterministic UUID for the 1-based extra rich-profile team index.
func RichExtraTeamID(index uint32) uuid.UUID {
	return DeterministicUUIDv7(0x002, index)
}

// PlanNamedCustomers deterministically computes all named interactive customer accounts for spec
// without touching PostgreSQL, guaranteeing 1:1 identity parity between DB seed and Dex rendering.
func PlanNamedCustomers(spec CoreSpec) []SeededCustomer {
	plans := buildNamedCustomerPlans(NewGenerator(spec.Seed), spec, SeedBaseTimestamp)
	out := make([]SeededCustomer, 0, len(plans))
	for _, p := range plans {
		out = append(out, p.customer)
	}
	return out
}

// SeedIAMFixtures idempotently populates parameterized IAM users, teams, memberships, OIDC links,
// sessions, PATs, team API keys, invitations, and security events.
func SeedIAMFixtures(
	ctx context.Context,
	conns Conns,
	spec CoreSpec,
	credEnv string,
	now time.Time,
	opts IAMOptions,
) (IAMSummary, error) {
	if err := spec.Validate(); err != nil {
		return IAMSummary{}, err
	}
	refNow, err := spec.ReferenceTime(now)
	if err != nil {
		return IAMSummary{}, err
	}
	return seedIAMCoreApp(ctx, conns.App, spec, credEnv, refNow, opts)
}

func seedIAMCoreApp(
	ctx context.Context,
	appConn *pgx.Conn,
	spec CoreSpec,
	credEnv string,
	refNow time.Time,
	opts IAMOptions,
) (IAMSummary, error) {
	tx, err := appConn.Begin(ctx)
	if err != nil {
		return IAMSummary{}, fmt.Errorf("begin iam app tx: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	plan := buildIAMSeedPlan(spec, refNow, opts)
	summary := newIAMSummaryFromPlan(plan)

	if err := persistIAMUsersAndTeams(ctx, tx, plan, opts, &summary); err != nil {
		return IAMSummary{}, err
	}
	if err := seedIAMCustomerResources(ctx, tx, plan, credEnv, opts, &summary); err != nil {
		return IAMSummary{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return IAMSummary{}, fmt.Errorf("commit iam app tx: %w", err)
	}
	return summary, nil
}

func buildIAMSeedPlan(spec CoreSpec, refNow time.Time, opts IAMOptions) iamSeedPlan {
	gen := NewGenerator(spec.Seed)
	named := buildNamedCustomerPlans(gen, spec, refNow)
	users, extraUsers, activeExtra := buildUserPool(gen, spec, refNow, named)
	teams, extraTeamIDs, primaryTeam := buildTeamPool(gen, spec, refNow, opts.SingleTenant, named, activeExtra)
	return iamSeedPlan{
		gen:             gen,
		spec:            spec,
		refNow:          refNow,
		named:           named,
		users:           users,
		extraUsers:      extraUsers,
		activeExtraPool: activeExtra,
		teams:           teams,
		extraTeamIDs:    extraTeamIDs,
		userPrimaryTeam: primaryTeam,
	}
}

func newIAMSummaryFromPlan(plan iamSeedPlan) IAMSummary {
	customers := make([]SeededCustomer, 0, len(plan.named))
	for _, n := range plan.named {
		customers = append(customers, n.customer)
	}
	teamsList := make([]SeededTeam, 0, len(plan.teams))
	memberTotal := 0
	for _, tf := range plan.teams {
		teamsList = append(teamsList, tf.team)
		memberTotal += len(tf.members)
	}
	extraUserIDs := make([]uuid.UUID, 0, len(plan.extraUsers))
	for _, u := range plan.extraUsers {
		extraUserIDs = append(extraUserIDs, u.ID)
	}
	suspendedEmail := ""
	if plan.spec.Actors.IncludeSuspendedUser {
		suspendedEmail = SuspendedEmail
	}
	return IAMSummary{
		FounderID:            plan.named[0].customer.UserID,
		DevTeamID:            plan.teams[0].team.ID,
		CustomerSessionToken: plan.named[0].customer.SessionToken,
		SuspendedEmail:       suspendedEmail,
		Customers:            customers,
		UsersList:            slices.Clone(plan.users),
		TeamsList:            teamsList,
		ExtraUserIDs:         extraUserIDs,
		ExtraTeamIDs:         slices.Clone(plan.extraTeamIDs),
		Users:                len(plan.users),
		Teams:                len(plan.teams),
		Memberships:          memberTotal,
	}
}

func persistIAMUsersAndTeams(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	opts IAMOptions,
	summary *IAMSummary,
) error {
	for _, u := range plan.users {
		if err := insertIAMUser(ctx, tx, u); err != nil {
			return err
		}
	}
	for _, tm := range plan.teams {
		if err := insertIAMTeamAndMembers(ctx, tx, tm); err != nil {
			return err
		}
	}
	if opts.SingleTenant {
		return insertIAMInstanceState(ctx, tx, summary.DevTeamID, SeedBaseTimestamp)
	}
	return nil
}

func buildNamedCustomerPlans(gen *Generator, spec CoreSpec, refNow time.Time) []namedCustomerPlan {
	total := spec.Actors.Owners + spec.Actors.Admins + spec.Actors.Members
	out := make([]namedCustomerPlan, 0, total)
	out = append(out, buildNamedRolePlans(gen, string(iampub.RoleOwner), "founder", FounderName, spec.Actors.Owners, FounderUserID, refNow)...)
	out = append(out, buildNamedRolePlans(gen, string(iampub.RoleAdmin), "admin", AdminUserName, spec.Actors.Admins, AdminUserID, refNow)...)
	out = append(out, buildNamedRolePlans(gen, string(iampub.RoleMember), "member", MemberName, spec.Actors.Members, MemberUserID, refNow)...)
	return out
}

func buildNamedRolePlans(
	gen *Generator,
	role, prefix, baseName string,
	count int,
	anchorID uuid.UUID,
	refNow time.Time,
) []namedCustomerPlan {
	plans := make([]namedCustomerPlan, 0, count)
	roleKey := roleLowerKey(role)
	for i := 1; i <= count; i++ {
		uid := gen.UUID("customer-"+roleKey, strconv.Itoa(i))
		sessID := gen.UUID("customer-session", fmt.Sprintf("%s-%d", roleKey, i))
		sessLabel := fmt.Sprintf("customer-%s-%d", prefix, i)
		if i == 1 {
			if gen.IsDefaultSeed() {
				uid = anchorID
				if role == string(iampub.RoleOwner) {
					sessID = founderSessionID
				}
			}
			sessLabel = "customer-" + prefix
		}
		sess := gen.SessionSecret(sessLabel)
		email := gen.NamedEmail(prefix, DefaultDevEmailDomain, i)
		display := gen.NamedDisplay(baseName, i)
		locale := LocaleEnUS
		if role == string(iampub.RoleMember) || i%3 == 0 {
			locale = LocaleZhCN
		}
		createdAt := refNow.Add(-time.Duration(30-min(i, 20)) * 24 * time.Hour)
		if i == 1 && gen.IsDefaultSeed() {
			createdAt = SeedBaseTimestamp
		}
		plans = append(plans, namedCustomerPlan{
			customer: SeededCustomer{
				Role:         role,
				Index:        i,
				UserID:       uid,
				UserTypeID:   iampub.UserIDFromUUID(uid).String(),
				Email:        email,
				DisplayName:  display,
				SessionToken: sess.Plaintext,
				OIDCUserID:   uid.String(),
				OIDCSubject:  DexLocalSubject(uid.String()),
			},
			sessionID: sessID,
			session:   sess,
			locale:    locale,
			createdAt: createdAt,
		})
	}
	return plans
}

func buildUserPool(
	gen *Generator,
	spec CoreSpec,
	refNow time.Time,
	named []namedCustomerPlan,
) ([]SeededUser, []SeededUser, []SeededUser) {
	capUsers := len(named) + spec.Actors.ExtraUsers + 1
	users := make([]SeededUser, 0, capUsers)
	for _, n := range named {
		users = append(users, SeededUser{
			ID:          n.customer.UserID,
			Email:       n.customer.Email,
			DisplayName: n.customer.DisplayName,
			Status:      StatusActive,
			Locale:      n.locale,
			CreatedAt:   n.createdAt,
			IsNamed:     true,
			NamedRole:   n.customer.Role,
			NamedIndex:  n.customer.Index,
		})
	}
	if spec.Actors.IncludeSuspendedUser {
		suspID := SuspendedUserID
		if !gen.IsDefaultSeed() {
			suspID = gen.UUID("customer-suspended", "1")
		}
		users = append(users, SeededUser{
			ID:          suspID,
			Email:       SuspendedEmail,
			DisplayName: SuspendedName,
			Status:      StatusSuspended,
			Locale:      LocaleEnUS,
			CreatedAt:   SeedBaseTimestamp.Add(-3 * time.Hour),
		})
	}
	extra, activeExtra := buildExtraUsers(gen, spec.Actors.ExtraUsers, refNow)
	users = append(users, extra...)
	return users, extra, activeExtra
}

func buildExtraUsers(gen *Generator, count int, refNow time.Time) ([]SeededUser, []SeededUser) {
	if count <= 0 {
		return nil, nil
	}
	tombstoneCount, suspendedCount := extraUserStatusCounts(count)
	extra := make([]SeededUser, 0, count)
	active := make([]SeededUser, 0, count)
	for i := range count {
		idx := i + 1
		uid := extraUserUUID(gen, idx)
		status := StatusActive
		switch {
		case i >= count-tombstoneCount:
			status = StatusDeletedTombstone
		case i >= count-tombstoneCount-suspendedCount:
			status = StatusSuspended
		}
		ageHours := 2 + (idx*680)/max(count, 1)
		u := SeededUser{
			ID:          uid,
			Email:       fmt.Sprintf("user-%02d@%s", idx, DefaultDevEmailDomain),
			DisplayName: fmt.Sprintf("Dev Member %02d", idx),
			Status:      status,
			Locale:      extraUserLocaleRing[i%len(extraUserLocaleRing)],
			CreatedAt:   refNow.Add(-time.Duration(ageHours) * time.Hour),
		}
		extra = append(extra, u)
		if status == StatusActive {
			active = append(active, u)
		}
	}
	return extra, active
}

func extraUserStatusCounts(total int) (int, int) {
	tombstones := 0
	if total >= 6 {
		tombstones = max(1, total/15)
	}
	suspended := 0
	if total >= 4 {
		suspended = max(2, (total*14)/100)
	}
	if tombstones+suspended > total/2 {
		suspended = max(0, total/2-tombstones)
	}
	return tombstones, suspended
}

func buildTeamPool(
	gen *Generator,
	spec CoreSpec,
	refNow time.Time,
	singleTenant bool,
	named []namedCustomerPlan,
	activeExtra []SeededUser,
) ([]iamTeamFixture, []uuid.UUID, map[uuid.UUID]uuid.UUID) {
	devTeamID := DevTeamID
	if !gen.IsDefaultSeed() {
		devTeamID = gen.UUID("team-anchor", DevTeamSlug)
	}
	founderID := named[0].customer.UserID
	devMembers := buildDevTeamMembers(named, activeExtra, refNow)
	teams := []iamTeamFixture{
		makeTeamFixture(devTeamID, DevTeamSlug, DevTeamName, StatusActive, nil, nil, founderID, SeedBaseTimestamp, true, devMembers),
	}
	if singleTenant {
		return teams, nil, indexUserPrimaryTeams(teams)
	}
	if spec.Profile != ProfileMinimal {
		teams = append(teams, buildSemanticAnchorTeams(gen, named, activeExtra, refNow)...)
	}
	extraTeams, extraIDs := buildExtraTeams(gen, spec.Actors.ExtraTeams, refNow, named, activeExtra)
	teams = append(teams, extraTeams...)
	return teams, extraIDs, indexUserPrimaryTeams(teams)
}

func buildDevTeamMembers(named []namedCustomerPlan, activeExtra []SeededUser, refNow time.Time) []iamMemberFixture {
	members := make([]iamMemberFixture, 0, len(named)+min(11, len(activeExtra)))
	for i, n := range named {
		members = append(members, iamMemberFixture{
			userID:   n.customer.UserID,
			role:     n.customer.Role,
			joinedAt: refNow.Add(-time.Duration(30-min(i, 20)) * 24 * time.Hour),
		})
	}
	extraCap := min(11, len(activeExtra))
	for i := range extraCap {
		role := string(iampub.RoleMember)
		if i < 2 {
			role = string(iampub.RoleAdmin)
		}
		members = append(members, iamMemberFixture{
			userID:   activeExtra[i].ID,
			role:     role,
			joinedAt: refNow.Add(-time.Duration(25-min(i, 20)) * 24 * time.Hour),
		})
	}
	return members
}

func buildSemanticAnchorTeams(
	gen *Generator,
	named []namedCustomerPlan,
	activeExtra []SeededUser,
	refNow time.Time,
) []iamTeamFixture {
	founderID := named[0].customer.UserID
	deleteAfter := refNow.Add(7 * 24 * time.Hour)
	suspendedAt := refNow.Add(-2 * time.Hour)

	freeID, suspID, delID := FreeTeamID, SuspendedTeamID, DeletingTeamID
	if !gen.IsDefaultSeed() {
		freeID = gen.UUID("team-anchor", FreeTeamSlug)
		suspID = gen.UUID("team-anchor", SuspendedTeamSlug)
		delID = gen.UUID("team-anchor", DeletingTeamSlug)
	}

	freeMembers := []iamMemberFixture{{userID: founderID, role: string(iampub.RoleOwner), joinedAt: refNow.Add(-26 * 24 * time.Hour)}}
	if second := findNamedByRole(named, string(iampub.RoleMember), 1); second != nil {
		freeMembers = append(freeMembers, iamMemberFixture{userID: second.customer.UserID, role: string(iampub.RoleMember), joinedAt: refNow.Add(-25 * 24 * time.Hour)})
	}
	if len(activeExtra) > 0 {
		freeMembers = append(freeMembers, iamMemberFixture{userID: activeExtra[0].ID, role: string(iampub.RoleAdmin), joinedAt: refNow.Add(-24 * 24 * time.Hour)})
	}

	suspMembers := []iamMemberFixture{{userID: founderID, role: string(iampub.RoleOwner), joinedAt: refNow.Add(-24 * 24 * time.Hour)}}
	if admin := findNamedByRole(named, string(iampub.RoleAdmin), 1); admin != nil {
		suspMembers = append(suspMembers, iamMemberFixture{userID: admin.customer.UserID, role: string(iampub.RoleAdmin), joinedAt: refNow.Add(-23 * 24 * time.Hour)})
	}

	delMembers := []iamMemberFixture{{userID: founderID, role: string(iampub.RoleOwner), joinedAt: refNow.Add(-23 * 24 * time.Hour)}}
	if len(activeExtra) > 1 {
		delMembers = append(delMembers, iamMemberFixture{userID: activeExtra[1].ID, role: string(iampub.RoleMember), joinedAt: refNow.Add(-22 * 24 * time.Hour)})
	}

	return []iamTeamFixture{
		makeTeamFixture(freeID, FreeTeamSlug, FreeTeamName, StatusActive, nil, nil, founderID, refNow.Add(-26*24*time.Hour), true, freeMembers),
		makeTeamFixture(suspID, SuspendedTeamSlug, SuspendedTeamName, StatusActive, &suspendedAt, nil, founderID, refNow.Add(-24*24*time.Hour), true, suspMembers),
		makeTeamFixture(delID, DeletingTeamSlug, DeletingTeamName, StatusPendingDeletion, nil, &deleteAfter, founderID, refNow.Add(-23*24*time.Hour), true, delMembers),
	}
}

func buildExtraTeams(
	gen *Generator,
	count int,
	refNow time.Time,
	named []namedCustomerPlan,
	activeExtra []SeededUser,
) ([]iamTeamFixture, []uuid.UUID) {
	if count <= 0 {
		return nil, nil
	}
	pendingCount, suspendedCount := extraTeamStatusCounts(count)
	activePool := collectActiveUserIDs(named, activeExtra)
	rng := gen.RNG("team-members")
	founderID := named[0].customer.UserID

	teams := make([]iamTeamFixture, 0, count)
	ids := make([]uuid.UUID, 0, count)
	for i := range count {
		idx := i + 1
		teamID := extraTeamUUID(gen, idx)
		status, suspendedAt, deleteAfter := extraTeamLifecycle(i, count, pendingCount, suspendedCount, refNow)
		ownerID := pickExtraTeamOwner(i, activeExtra, named)
		ageHours := 4 + (idx*640)/max(count, 1)
		createdAt := refNow.Add(-time.Duration(ageHours) * time.Hour)
		members := buildExtraTeamRoster(rng, i, ownerID, founderID, activePool, createdAt)

		tf := makeTeamFixture(
			teamID,
			fmt.Sprintf("workspace-%02d", idx),
			fmt.Sprintf("Workspace Team %02d", idx),
			status, suspendedAt, deleteAfter, ownerID, createdAt, false, members,
		)
		teams = append(teams, tf)
		ids = append(ids, teamID)
	}
	return teams, ids
}

func extraTeamStatusCounts(total int) (int, int) {
	pending := 0
	if total >= 5 {
		pending = max(1, total/10)
	}
	suspended := 0
	if total >= 4 {
		suspended = max(1, (total*15)/100)
	}
	if pending+suspended > total/2 {
		suspended = max(0, total/2-pending)
	}
	return pending, suspended
}

func extraTeamLifecycle(index, total, pendingCount, suspendedCount int, refNow time.Time) (string, *time.Time, *time.Time) {
	switch {
	case index >= total-pendingCount:
		del := refNow.Add(time.Duration(2+(index%6)) * 24 * time.Hour)
		return StatusPendingDeletion, nil, &del
	case index >= total-pendingCount-suspendedCount:
		susp := refNow.Add(-time.Duration(3+(index%12)) * time.Hour)
		return StatusActive, &susp, nil
	default:
		return StatusActive, nil, nil
	}
}

func buildExtraTeamRoster(
	rng interface{ IntN(int) int },
	teamIdx int,
	ownerID, founderID uuid.UUID,
	activePool []uuid.UUID,
	createdAt time.Time,
) []iamMemberFixture {
	seen := map[uuid.UUID]struct{}{ownerID: {}}
	members := []iamMemberFixture{{userID: ownerID, role: string(iampub.RoleOwner), joinedAt: createdAt}}

	// Keep Founder attached to the first 8 extra teams so user team listings paginate cleanly.
	if teamIdx < 8 {
		if _, dup := seen[founderID]; !dup {
			role := string(iampub.RoleAdmin)
			if teamIdx%2 == 1 {
				role = string(iampub.RoleMember)
			}
			members = append(members, iamMemberFixture{userID: founderID, role: role, joinedAt: createdAt.Add(time.Hour)})
			seen[founderID] = struct{}{}
		}
	}
	// Every 5th extra team (after index 0) stays a solo-owner workspace; all others get 2..5 members.
	if teamIdx > 0 && teamIdx%5 == 0 {
		return members
	}
	targetSize := min(len(activePool), 2+rng.IntN(4))
	attempts := 0
	for len(members) < targetSize && attempts < len(activePool)*2 {
		attempts++
		cand := activePool[rng.IntN(len(activePool))]
		if _, dup := seen[cand]; dup {
			continue
		}
		role := string(iampub.RoleMember)
		if len(members) == 1 && targetSize >= 3 {
			role = string(iampub.RoleAdmin)
		}
		members = append(members, iamMemberFixture{
			userID:   cand,
			role:     role,
			joinedAt: createdAt.Add(time.Duration(len(members)+1) * time.Hour),
		})
		seen[cand] = struct{}{}
	}
	return members
}

func makeTeamFixture(
	id uuid.UUID,
	slug, displayName, status string,
	suspendedAt, deleteAfter *time.Time,
	ownerID uuid.UUID,
	createdAt time.Time,
	isAnchor bool,
	members []iamMemberFixture,
) iamTeamFixture {
	memberIDs := make([]uuid.UUID, 0, len(members))
	for _, m := range members {
		memberIDs = append(memberIDs, m.userID)
	}
	return iamTeamFixture{
		team: SeededTeam{
			ID:          id,
			Slug:        slug,
			DisplayName: displayName,
			Status:      status,
			Suspended:   suspendedAt != nil,
			SuspendedAt: suspendedAt,
			DeleteAfter: deleteAfter,
			OwnerID:     ownerID,
			MemberIDs:   memberIDs,
			CreatedAt:   createdAt,
			IsAnchor:    isAnchor,
		},
		members: members,
	}
}

func insertIAMUser(ctx context.Context, tx pgx.Tx, u SeededUser) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO public.iam_users (id, email, email_normalized, display_name, status, locale, created_at, updated_at)
		VALUES ($1, $2, lower(btrim($2)), $3, $4, $5, $6, $6)
		ON CONFLICT DO NOTHING`,
		u.ID, u.Email, u.DisplayName, u.Status, u.Locale, u.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("insert iam user %s: %w", u.Email, err)
	}
	return nil
}

func insertIAMInstanceState(ctx context.Context, tx pgx.Tx, defaultTeamID uuid.UUID, initializedAt time.Time) error {
	if _, err := tx.Exec(ctx, `SELECT set_config('app.team_id', '', true), set_config('app.global_tx', 'on', true)`); err != nil {
		return fmt.Errorf("set iam_instance_state global tx scope: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.iam_instance_state (singleton, default_team_id, initialized_at)
		VALUES (true, $1, $2)
		ON CONFLICT (singleton) DO NOTHING`,
		defaultTeamID, initializedAt,
	); err != nil {
		return fmt.Errorf("insert iam_instance_state: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('app.global_tx', '', true)`); err != nil {
		return fmt.Errorf("reset iam_instance_state global tx scope: %w", err)
	}
	return nil
}

func insertIAMTeamAndMembers(ctx context.Context, tx pgx.Tx, tf iamTeamFixture) error {
	tm := tf.team
	if _, err := tx.Exec(ctx,
		`SELECT set_config('app.team_id', $1, true), set_config('app.actor_id', $2, true)`,
		tm.ID.String(), tm.OwnerID.String(),
	); err != nil {
		return fmt.Errorf("set team rls scope %s: %w", tm.Slug, err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.iam_teams (id, slug, display_name, status, suspended_at, delete_after, created_by, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8)
		ON CONFLICT DO NOTHING`,
		tm.ID, tm.Slug, tm.DisplayName, tm.Status, tm.SuspendedAt, tm.DeleteAfter, tm.OwnerID, tm.CreatedAt,
	); err != nil {
		return fmt.Errorf("insert iam team %s: %w", tm.Slug, err)
	}
	for _, m := range tf.members {
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.iam_team_members (team_id, user_id, role, joined_at)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (team_id, user_id) DO NOTHING`,
			tm.ID, m.userID, m.role, m.joinedAt,
		); err != nil {
			return fmt.Errorf("insert team member %s/%s: %w", tm.Slug, m.userID, err)
		}
	}
	return nil
}

func extraUserUUID(gen *Generator, idx int) uuid.UUID {
	if gen.IsDefaultSeed() && idx > 0 {
		return RichExtraUserID(uint32(idx)) //nolint:gosec // idx is validated within [1, MaxSpecCount].
	}
	return gen.UUID("extra-user", strconv.Itoa(idx))
}

func extraTeamUUID(gen *Generator, idx int) uuid.UUID {
	if gen.IsDefaultSeed() && idx > 0 {
		return RichExtraTeamID(uint32(idx)) //nolint:gosec // idx is validated within [1, MaxSpecCount].
	}
	return gen.UUID("extra-team", strconv.Itoa(idx))
}

func roleLowerKey(role string) string {
	switch role {
	case string(iampub.RoleOwner):
		return "owner"
	case string(iampub.RoleAdmin):
		return "admin"
	default:
		return "member"
	}
}

func findNamedByRole(named []namedCustomerPlan, role string, idx int) *namedCustomerPlan {
	for i := range named {
		if named[i].customer.Role == role && named[i].customer.Index == idx {
			return &named[i]
		}
	}
	return nil
}

func collectActiveUserIDs(named []namedCustomerPlan, activeExtra []SeededUser) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(named)+len(activeExtra))
	for _, n := range named {
		out = append(out, n.customer.UserID)
	}
	for _, u := range activeExtra {
		out = append(out, u.ID)
	}
	return out
}

func pickExtraTeamOwner(teamIdx int, activeExtra []SeededUser, named []namedCustomerPlan) uuid.UUID {
	if len(activeExtra) > 0 {
		return activeExtra[teamIdx%len(activeExtra)].ID
	}
	return named[teamIdx%len(named)].customer.UserID
}

func indexUserPrimaryTeams(teams []iamTeamFixture) map[uuid.UUID]uuid.UUID {
	out := make(map[uuid.UUID]uuid.UUID, len(teams)*2)
	for _, tf := range teams {
		if _, exists := out[tf.team.OwnerID]; !exists {
			out[tf.team.OwnerID] = tf.team.ID
		}
		for _, m := range tf.members {
			if _, exists := out[m.userID]; !exists {
				out[m.userID] = tf.team.ID
			}
		}
	}
	return out
}

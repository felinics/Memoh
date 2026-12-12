package e2e_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	explainTenantCount          = 500
	explainUserCount            = 2000
	explainMembersPerUser       = 5
	explainActiveSessionCount   = 10000
	explainTerminalSessionCount = 10000
	explainDueSessionCount      = 50
	explainPATCount             = 10000
	explainAPIKeysPerTeam       = 20
	explainActiveOTPCount       = 12000
	explainDueOTPCount          = 50
	explainInvitationsPerTeam   = 20
	explainDueInviteCount       = 50
	explainInboxPerUser         = 10
	explainTargetUserExtraInbox = 200
	explainAuthSecurityCount    = 10000
	explainCleanupBatchLimit    = int32(2000)
)

const (
	sqlResolveSessionWithTeam = `
SELECT s.id, s.user_id, s.last_seen_at, s.expires_at, s.revoked_at,
       u.status AS user_status,
       coalesce(t.status, '')::text AS team_status,
       coalesce(m.role, '')::text AS team_role
FROM iam_sessions AS s
JOIN iam_users AS u ON u.id = s.user_id
LEFT JOIN iam_teams AS t ON t.id = $1
LEFT JOIN iam_team_members AS m ON m.team_id = $1 AND m.user_id = s.user_id
WHERE s.token_sha256 = $2`

	sqlResolvePATWithTeam = `
SELECT p.id, p.user_id, p.scopes, p.scoped_team_id, p.expires_at, p.grace_ends_at, p.last_used_at, p.revoked_at,
       u.status AS user_status,
       coalesce(t.status, '')::text AS team_status,
       coalesce(m.role, '')::text AS team_role
FROM iam_personal_access_tokens AS p
JOIN iam_users AS u ON u.id = p.user_id
LEFT JOIN iam_teams AS t ON t.id = $1
LEFT JOIN iam_team_members AS m ON m.team_id = $1 AND m.user_id = p.user_id
WHERE p.token_sha256 = $2`

	sqlResolveTeamAPIKey = `
SELECT k.id, k.team_id, k.name, k.key_prefix, k.scopes, k.environment, k.created_by_user_id,
       k.expires_at, k.grace_ends_at, k.rotated_from_id, k.last_used_at, k.revoked_at, k.created_at,
       t.status AS team_status
FROM iam_team_api_keys AS k
JOIN iam_teams AS t ON t.id = k.team_id
WHERE k.team_id = $1 AND k.token_sha256 = $2`

	sqlGetTeamAPIKeyByHash = `
SELECT id, team_id, name, key_prefix, scopes, environment, created_by_user_id, expires_at, grace_ends_at,
       rotated_from_id, last_used_at, revoked_at, created_at
FROM iam_team_api_keys
WHERE token_sha256 = $1
  AND (SELECT NULLIF(current_setting('app.team_id', true), '')) IS NULL
  AND token_sha256 = (SELECT decode(NULLIF(current_setting('app.api_key_sha256', true), ''), 'hex'))`

	sqlListTeamAPIKeysFirst = `
SELECT id, team_id, name, key_prefix, scopes, environment, created_by_user_id, expires_at, grace_ends_at,
       rotated_from_id, last_used_at, revoked_at, created_at
FROM iam_team_api_keys
WHERE team_id = $1
  AND (
    COALESCE(cardinality($2::text[]), 0) = 0
    OR ('REVOKED' = ANY($2::text[]) AND revoked_at IS NOT NULL)
    OR ('EXPIRED' = ANY($2::text[]) AND revoked_at IS NULL AND (
      (expires_at IS NOT NULL AND expires_at <= $3::timestamptz)
      OR (grace_ends_at IS NOT NULL AND grace_ends_at <= $3::timestamptz)
    ))
    OR ('ACTIVE' = ANY($2::text[]) AND revoked_at IS NULL
      AND (expires_at IS NULL OR expires_at > $3::timestamptz)
      AND (grace_ends_at IS NULL OR grace_ends_at > $3::timestamptz))
  )
  AND (
    $4::text = ''
    OR lower(name) LIKE '%' || lower($4::text) || '%' ESCAPE '\'
    OR lower(key_prefix) LIKE '%' || lower($4::text) || '%' ESCAPE '\'
  )
ORDER BY created_at DESC, id DESC
LIMIT $5`

	sqlListTeamInvitationsFirst = `
SELECT id, team_id, email_normalized, role, invited_by_user_id, status, expires_at,
       accepted_by_user_id, accepted_at, created_at
FROM iam_team_invitations
WHERE team_id = $1
  AND (COALESCE(cardinality($2::text[]), 0) = 0 OR status = ANY($2::text[]))
  AND (
    $3::text = ''
    OR email_normalized LIKE '%' || lower($3::text) || '%' ESCAPE '\'
  )
ORDER BY created_at DESC, id DESC
LIMIT $4`

	sqlGetTeamByID = `
SELECT id, slug, display_name, status, delete_after, created_by, created_at, updated_at
FROM iam_teams
WHERE id = $1`

	sqlGetTeamWithMemberRole = `
SELECT t.id, t.slug, t.display_name, t.status, t.suspended_at, t.delete_after,
       t.created_by, t.created_at, t.updated_at,
       coalesce(m.role, '')::text AS member_role
FROM iam_teams AS t
LEFT JOIN iam_team_members AS m
       ON m.team_id = t.id AND m.user_id = $1::uuid
WHERE t.id = $2::uuid`

	sqlGetTeamMember = `
SELECT m.team_id, m.user_id, m.role, m.joined_at,
       u.email, u.display_name, u.status AS user_status
FROM iam_team_members AS m
JOIN iam_users AS u ON u.id = m.user_id
WHERE m.team_id = $1 AND m.user_id = $2`

	sqlGetUserTeamMembership = `
SELECT m.team_id, m.user_id, m.role, m.joined_at,
       t.id, t.slug, t.display_name, t.status, t.suspended_at, t.delete_after,
       t.created_by, t.created_at, t.updated_at,
       u.email, u.display_name, u.status
FROM public.iam_team_members AS m
JOIN public.iam_teams AS t ON t.id = m.team_id
JOIN public.iam_users AS u ON u.id = m.user_id
WHERE m.user_id = $1::uuid
  AND m.user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
  AND m.team_id = $2::uuid`

	sqlListUserMembershipsFirst = `
SELECT m.team_id, m.user_id, m.role, m.joined_at,
       t.id, t.slug, t.display_name, t.status, t.delete_after, t.created_by, t.created_at, t.updated_at,
       u.email AS user_email, u.display_name AS user_display_name, u.status AS user_status
FROM iam_team_members AS m
JOIN iam_teams AS t ON t.id = m.team_id
JOIN iam_users AS u ON u.id = m.user_id
WHERE m.user_id = $1
  AND m.user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
  AND (COALESCE(cardinality($2::text[]), 0) = 0 OR t.status = ANY($2::text[]))
ORDER BY m.joined_at ASC, m.team_id ASC
LIMIT $3`

	sqlListInboxItemsFirst = `
SELECT created_at, id, recipient_user_id, scope_team_id, category, severity, locale,
       title, body, template_id, template_params, action_path, read_at, dedup_key
FROM public.notif_inbox_items
WHERE recipient_user_id = $1
  AND (
    $2::text IN ('', 'ALL')
    OR ($2::text = 'READ' AND read_at IS NOT NULL)
    OR ($2::text = 'UNREAD' AND read_at IS NULL)
  )
  AND ($3::uuid IS NULL OR scope_team_id = $3::uuid)
  AND (COALESCE(cardinality($4::text[]), 0) = 0 OR category = ANY($4::text[]))
  AND (COALESCE(cardinality($5::text[]), 0) = 0 OR severity = ANY($5::text[]))
ORDER BY created_at DESC, id DESC
LIMIT $6`

	sqlListInboxItemsDescSeek = `
SELECT created_at, id, recipient_user_id, scope_team_id, category, severity, locale,
       title, body, template_id, template_params, action_path, read_at, dedup_key
FROM public.notif_inbox_items
WHERE recipient_user_id = $1
  AND (
    $2::text IN ('', 'ALL')
    OR ($2::text = 'READ' AND read_at IS NOT NULL)
    OR ($2::text = 'UNREAD' AND read_at IS NULL)
  )
  AND ($3::uuid IS NULL OR scope_team_id = $3::uuid)
  AND (COALESCE(cardinality($4::text[]), 0) = 0 OR category = ANY($4::text[]))
  AND (COALESCE(cardinality($5::text[]), 0) = 0 OR severity = ANY($5::text[]))
  AND (created_at, id) < ($6::timestamptz, $7::uuid)
ORDER BY created_at DESC, id DESC
LIMIT $8`

	sqlListInboxItemsAscSeek = `
SELECT created_at, id, recipient_user_id, scope_team_id, category, severity, locale,
       title, body, template_id, template_params, action_path, read_at, dedup_key
FROM public.notif_inbox_items
WHERE recipient_user_id = $1
  AND (
    $2::text IN ('', 'ALL')
    OR ($2::text = 'READ' AND read_at IS NOT NULL)
    OR ($2::text = 'UNREAD' AND read_at IS NULL)
  )
  AND ($3::uuid IS NULL OR scope_team_id = $3::uuid)
  AND (COALESCE(cardinality($4::text[]), 0) = 0 OR category = ANY($4::text[]))
  AND (COALESCE(cardinality($5::text[]), 0) = 0 OR severity = ANY($5::text[]))
  AND (created_at, id) > ($6::timestamptz, $7::uuid)
ORDER BY created_at ASC, id ASC
LIMIT $8`

	sqlCountUnreadInboxItems = `
SELECT count(*)
FROM public.notif_inbox_items
WHERE recipient_user_id = $1
  AND read_at IS NULL
  AND ($2::uuid IS NULL OR scope_team_id = $2::uuid)`

	sqlListUserPreferencesForScopes = `
SELECT id, user_id, scope_team_id, category, channel, enabled, updated_at
FROM public.notif_preferences
WHERE user_id = $1
  AND (
    scope_team_id IS NULL
    OR ($2::uuid IS NOT NULL AND scope_team_id = $2::uuid)
  )
ORDER BY category ASC, channel ASC, (scope_team_id IS NOT NULL) ASC`

	sqlPurgeExpiredOTPChallenges = `
DELETE FROM iam_otp_challenges
WHERE id IN (
    SELECT id FROM iam_otp_challenges
    WHERE expires_at <= $1::timestamptz
    LIMIT $2::int
)`

	sqlPurgeExpiredCustomerSessions = `
DELETE FROM iam_sessions
WHERE id IN (
    SELECT s.id FROM iam_sessions AS s
    WHERE s.expires_at <= $1::timestamptz
    LIMIT $2::int
)`

	sqlExpirePastDueInvitations = `
UPDATE iam_team_invitations
SET status = 'EXPIRED'
WHERE id IN (
    SELECT id FROM iam_team_invitations
    WHERE status = 'PENDING' AND expires_at <= $1::timestamptz
    LIMIT $2::int
)`

	sqlListExpiredPendingDeletionTeamsFirst = `
SELECT id, delete_after
FROM iam_teams
WHERE status = 'PENDING_DELETION'
  AND delete_after IS NOT NULL
  AND delete_after <= $1::timestamptz
ORDER BY delete_after ASC, id ASC
LIMIT $2`

	sqlListTeamAPIKeysDescSeek = `
SELECT id, team_id, name, key_prefix, scopes, environment, created_by_user_id, expires_at, grace_ends_at,
       rotated_from_id, last_used_at, revoked_at, created_at
FROM iam_team_api_keys
WHERE team_id = $1::uuid
  AND (
    COALESCE(cardinality($2::text[]), 0) = 0
    OR ('REVOKED' = ANY($2::text[]) AND revoked_at IS NOT NULL)
    OR ('EXPIRED' = ANY($2::text[]) AND revoked_at IS NULL AND (
      (expires_at IS NOT NULL AND expires_at <= $3::timestamptz)
      OR (grace_ends_at IS NOT NULL AND grace_ends_at <= $3::timestamptz)
    ))
    OR ('ACTIVE' = ANY($2::text[]) AND revoked_at IS NULL
      AND (expires_at IS NULL OR expires_at > $3::timestamptz)
      AND (grace_ends_at IS NULL OR grace_ends_at > $3::timestamptz))
  )
  AND (
    $4::text = ''
    OR lower(name) LIKE '%' || lower($4::text) || '%' ESCAPE '\'
    OR lower(key_prefix) LIKE '%' || lower($4::text) || '%' ESCAPE '\'
  )
  AND (created_at, id) < ($5::timestamptz, $6::uuid)
ORDER BY created_at DESC, id DESC
LIMIT $7::int`

	sqlListTeamInvitationsDescSeek = `
SELECT id, team_id, email_normalized, role, invited_by_user_id, status, expires_at,
       accepted_by_user_id, accepted_at, created_at
FROM iam_team_invitations
WHERE team_id = $1::uuid
  AND (
    COALESCE(cardinality($2::text[]), 0) = 0
    OR ('EXPIRED' = ANY($2::text[]) AND (status = 'EXPIRED' OR (status = 'PENDING' AND expires_at <= $3::timestamptz)))
    OR ('PENDING' = ANY($2::text[]) AND status = 'PENDING' AND expires_at > $3::timestamptz)
    OR (status IN ('ACCEPTED', 'REVOKED') AND status = ANY($2::text[]))
  )
  AND (
    $4::text = ''
    OR email_normalized LIKE '%' || lower($4::text) || '%' ESCAPE '\'
  )
  AND (created_at, id) < ($5::timestamptz, $6::uuid)
ORDER BY created_at DESC, id DESC
LIMIT $7::int`

	sqlListUserMembershipsAscSeek = `
SELECT m.team_id, m.user_id, m.role, m.joined_at,
       t.id, t.slug, t.display_name, t.status, t.delete_after, t.created_by, t.created_at, t.updated_at,
       u.email AS user_email, u.display_name AS user_display_name, u.status AS user_status
FROM iam_team_members AS m
JOIN iam_teams AS t ON t.id = m.team_id
JOIN iam_users AS u ON u.id = m.user_id
WHERE m.user_id = $1::uuid
  AND m.user_id = (SELECT NULLIF(current_setting('app.actor_id', true), '')::uuid)
  AND (COALESCE(cardinality($2::text[]), 0) = 0 OR t.status = ANY($2::text[]))
  AND (
    NOT $3::bool
    OR t.status = 'ACTIVE'
    OR (t.status = 'PENDING_DELETION' AND t.suspended_at IS NULL AND m.role = 'OWNER')
  )
  AND (m.joined_at, m.team_id) > ($4::timestamptz, $5::uuid)
ORDER BY m.joined_at ASC, m.team_id ASC
LIMIT $6::int`

	sqlListInboxItemsGenericDescSeek = `
SELECT created_at, id, recipient_user_id, scope_team_id, category, severity, locale,
       title, body, template_id, template_params, action_path, read_at, dedup_key
FROM public.notif_inbox_items
WHERE recipient_user_id = $1::uuid
  AND (
    $2::text IN ('', 'ALL')
    OR ($2::text = 'READ' AND read_at IS NOT NULL)
    OR ($2::text = 'UNREAD' AND read_at IS NULL)
  )
  AND ($3::uuid IS NULL OR scope_team_id = $3::uuid)
  AND (COALESCE(cardinality($4::text[]), 0) = 0 OR category = ANY($4::text[]))
  AND (COALESCE(cardinality($5::text[]), 0) = 0 OR severity = ANY($5::text[]))
  AND (created_at, id) < ($6::timestamptz, $7::uuid)
ORDER BY created_at DESC, id DESC
LIMIT $8::int`

	sqlListInboxItemsGenericAscSeek = `
SELECT created_at, id, recipient_user_id, scope_team_id, category, severity, locale,
       title, body, template_id, template_params, action_path, read_at, dedup_key
FROM public.notif_inbox_items
WHERE recipient_user_id = $1::uuid
  AND (
    $2::text IN ('', 'ALL')
    OR ($2::text = 'READ' AND read_at IS NOT NULL)
    OR ($2::text = 'UNREAD' AND read_at IS NULL)
  )
  AND ($3::uuid IS NULL OR scope_team_id = $3::uuid)
  AND (COALESCE(cardinality($4::text[]), 0) = 0 OR category = ANY($4::text[]))
  AND (COALESCE(cardinality($5::text[]), 0) = 0 OR severity = ANY($5::text[]))
  AND (created_at, id) > ($6::timestamptz, $7::uuid)
ORDER BY created_at ASC, id ASC
LIMIT $8::int`

	sqlListTeamsDeleteAfterAscUnionAllSeek = `
SELECT id, slug, display_name, status, suspended_at, delete_after, created_by, created_at, updated_at
FROM (
    (SELECT id, slug, display_name, status, suspended_at, delete_after, created_by, created_at, updated_at
     FROM public.iam_teams
     WHERE delete_after IS NOT NULL
       AND (delete_after, id) > ($1::timestamptz, $2::uuid)
     ORDER BY delete_after ASC, id ASC
     LIMIT $3::int)
    UNION ALL
    (SELECT id, slug, display_name, status, suspended_at, delete_after, created_by, created_at, updated_at
     FROM public.iam_teams
     WHERE delete_after IS NULL
     ORDER BY id ASC
     LIMIT $3::int)
) AS page
ORDER BY (delete_after IS NULL) ASC, delete_after ASC NULLS LAST, id ASC
LIMIT $3::int`

	sqlListAuthSecurityEventsGenericDescSeek = `
SELECT id, occurred_at, actor_type, actor_id, impersonator_staff_id, context_team_id,
       action, target_type, target_id, outcome, ip_masked, user_agent_summary, reason,
       request_id, trace_id, metadata
FROM iam_auth_security_events
WHERE (occurred_at, id) < ($1::timestamptz, $2::uuid)
ORDER BY occurred_at DESC, id DESC
LIMIT $3::int`

	sqlListAuthSecurityEventsFirst = `
SELECT id, occurred_at, actor_type, actor_id, impersonator_staff_id, context_team_id,
       action, target_type, target_id, outcome, ip_masked, user_agent_summary, reason,
       request_id, trace_id, metadata
FROM iam_auth_security_events
WHERE ($1::text = '' OR actor_type = $1::text)
  AND ($2::uuid IS NULL OR actor_id = $2::uuid)
  AND ($3::uuid IS NULL OR context_team_id = $3::uuid)
  AND (COALESCE(cardinality($4::text[]), 0) = 0 OR action = ANY($4::text[]))
  AND (COALESCE(cardinality($5::text[]), 0) = 0 OR outcome = ANY($5::text[]))
  AND ($6::text = '' OR lower(target_type) = lower($6::text))
  AND (COALESCE(cardinality($7::text[]), 0) = 0 OR target_id = ANY($7::text[]))
  AND ($8::text = '' OR request_id = $8::text)
  AND ($9::text = '' OR trace_id = $9::text)
  AND ($10::timestamptz IS NULL OR occurred_at >= $10::timestamptz)
  AND ($11::timestamptz IS NULL OR occurred_at < $11::timestamptz)
ORDER BY occurred_at DESC, id DESC
LIMIT $12`
)

type explainSeedFixture struct {
	now                    time.Time
	targetTeamID           uuid.UUID
	otherTeamID            uuid.UUID
	targetUserID           uuid.UUID
	targetUserEmail        string
	targetSessionDigest    []byte
	targetPATDigest        []byte
	targetAPIKeyDigest     []byte
	otherAPIKeyDigest      []byte
	targetInviteDigest     []byte
	targetInboxCursorTS    time.Time
	targetInboxCursorID    uuid.UUID
	targetAuthSecRequestID string
	targetAuthSecTraceID   string
}

type explainPlanCase struct {
	name                     string
	roleScope                string
	run                      func(context.Context) (harness.ExplainPlan, error)
	forbiddenSeqTabs         []string
	checkNoSeqScan           bool
	forbidBitmapOr           bool
	forbidSort               bool
	requireInitPlan          bool
	requireIndexOnly         bool
	forbidBareCurrentSetting bool
	maxSharedBlocks          int64
	maxFilteredRows          int64
}

func TestOSSExplainPlans100k(t *testing.T) {
	var fx explainSeedFixture
	seedStart := time.Now()
	testDB := harness.StartSeededTemplate(t, bootstrap.RunMigrations, func(ctx context.Context, conn *pgx.Conn) error {
		var err error
		fx, err = seedOSSExplainFixture(ctx, conn)
		return err
	})
	t.Logf("seeded 500-tenant ~155k-row PostgreSQL 18 fixture in %s", time.Since(seedStart).Round(time.Millisecond))

	appPool := testDB.OpenRolePool(t, dbtest.RoleAppTenant, 4)
	workerPool := testDB.OpenRolePool(t, dbtest.RoleWorker, 4)
	adminROPool := testDB.OpenRolePool(t, dbtest.RoleAdminRO, 4)

	for _, tc := range buildOSSExplainCases(fx, appPool, workerPool, adminROPool) {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := tc.run(t.Context())
			if err != nil {
				t.Fatalf("EXPLAIN %s failed: %v", tc.name, err)
			}
			t.Logf(
				"EXPLAIN_REPORT | %-36s | %-30s | %s | filters=%v",
				tc.name,
				tc.roleScope,
				harness.Summary(plan),
				harness.PlanFilters(plan),
			)
			if tc.checkNoSeqScan {
				harness.AssertNoSeqScan(t, plan, tc.forbiddenSeqTabs...)
			}
			if tc.forbidBitmapOr && harness.HasBitmapOr(plan) {
				t.Fatalf("unexpected BitmapOr in %s: %s", tc.name, harness.Summary(plan))
			}
			if tc.forbidSort {
				assertNoPlanNodeType(t, plan, "Sort")
			}
			if tc.requireInitPlan && !harness.HasInitPlan(plan) {
				t.Fatalf("expected RLS InitPlan in %s: %s", tc.name, harness.Summary(plan))
			}
			if tc.requireIndexOnly {
				assertHasPlanNodeType(t, plan, "Index Only Scan")
			}
			if tc.forbidBareCurrentSetting {
				assertNoBareCurrentSettingFilter(t, plan)
			}
			harness.AssertZeroTempBlocks(t, plan)
			harness.AssertMaxBuffers(t, plan, tc.maxSharedBlocks)
			harness.AssertMaxFilteredRows(t, plan, tc.maxFilteredRows)
		})
	}

	t.Run("RLSPolicyEquivalence", func(t *testing.T) {
		assertOSSRLSPolicyEquivalence(t, appPool, fx)
	})

	t.Run("GenericPlanKeysetSeeks", func(t *testing.T) {
		assertOSSGenericPlanKeysetSeeks(t, fx, appPool, adminROPool)
	})
}

func assertOSSGenericPlanKeysetSeeks(t *testing.T, fx explainSeedFixture, appPool, adminROPool *db.Pool) {
	t.Helper()

	type genericCase struct {
		name            string
		roleScope       string
		run             func(context.Context) (harness.ExplainPlan, error)
		allowUnionMerge bool
		requiredIndexes []string
	}

	cases := []genericCase{
		{
			name:      "ListInboxItems_DescSeek",
			roleScope: "role_app_tenant/WithinActorRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainGenericPlanActorRead(ctx, appPool, fx.targetUserID, sqlListInboxItemsGenericDescSeek)
			},
		},
		{
			name:      "ListInboxItems_AscSeek",
			roleScope: "role_app_tenant/WithinActorRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainGenericPlanActorRead(ctx, appPool, fx.targetUserID, sqlListInboxItemsGenericAscSeek)
			},
		},
		{
			name:      "ListTeamAPIKeys_DescSeek",
			roleScope: "role_app_tenant/WithinTeamRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainGenericPlanTeamRead(ctx, appPool, fx.targetTeamID, sqlListTeamAPIKeysDescSeek)
			},
		},
		{
			name:      "ListTeamInvitations_DescSeek",
			roleScope: "role_app_tenant/WithinTeamRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainGenericPlanTeamRead(ctx, appPool, fx.targetTeamID, sqlListTeamInvitationsDescSeek)
			},
		},
		{
			name:      "ListUserMemberships_AscSeek",
			roleScope: "role_app_tenant/WithinActorRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainGenericPlanActorRead(ctx, appPool, fx.targetUserID, sqlListUserMembershipsAscSeek)
			},
		},
		{
			name:      "Teams_DeleteAfterAsc_TwoPhaseUnionAll",
			roleScope: "role_admin_ro/WithinGlobalRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainGenericPlanGlobalRead(ctx, adminROPool, nil, sqlListTeamsDeleteAfterAscUnionAllSeek)
			},
			allowUnionMerge: true,
			requiredIndexes: []string{"idx_iam_teams_delete_after", "idx_iam_teams_delete_after_null"},
		},
		{
			name:      "AuthSecurityEvents_OccurredAtDescSeek",
			roleScope: "role_admin_ro/WithinGlobalRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainGenericPlanGlobalRead(ctx, adminROPool, nil, sqlListAuthSecurityEventsGenericDescSeek)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := tc.run(t.Context())
			if err != nil {
				t.Fatalf("EXPLAIN GENERIC_PLAN %s failed: %v", tc.name, err)
			}
			t.Logf("GENERIC_PLAN_REPORT | %-38s | %-30s | %s", tc.name, tc.roleScope, harness.Summary(plan))
			harness.AssertHasIndexCondScan(t, plan)
			harness.AssertNoSeqScan(t, plan)
			if harness.HasBitmapOr(plan) {
				t.Fatalf("unexpected BitmapOr in generic plan %s: %s", tc.name, harness.Summary(plan))
			}
			if tc.allowUnionMerge {
				harness.AssertNoTableSort(t, plan)
			} else {
				harness.AssertNoSort(t, plan)
			}
			for _, idx := range tc.requiredIndexes {
				harness.AssertUsesIndex(t, plan, idx)
			}
		})
	}
}

func buildOSSExplainCases(fx explainSeedFixture, appPool, workerPool, adminROPool *db.Pool) []explainPlanCase {
	var (
		nilUUID *uuid.UUID
		nilTime *time.Time
		noTags  []string
	)
	cursorTS := fx.targetInboxCursorTS
	cursorID := fx.targetInboxCursorID
	apiKeyHex := hex.EncodeToString(fx.targetAPIKeyDigest)

	return []explainPlanCase{
		{
			name:      "ResolveSessionWithTeam",
			roleScope: "role_app_tenant/WithinTeamRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainTeamRead(ctx, appPool, fx.targetTeamID, sqlResolveSessionWithTeam, fx.targetTeamID, fx.targetSessionDigest)
			},
			checkNoSeqScan:           true,
			forbidBitmapOr:           true,
			forbidSort:               true,
			requireInitPlan:          true,
			forbidBareCurrentSetting: true,
			maxSharedBlocks:          20,
			maxFilteredRows:          5,
		},
		{
			name:      "ResolvePATWithTeam",
			roleScope: "role_app_tenant/WithinTeamRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainTeamRead(ctx, appPool, fx.targetTeamID, sqlResolvePATWithTeam, fx.targetTeamID, fx.targetPATDigest)
			},
			checkNoSeqScan:           true,
			forbidBitmapOr:           true,
			forbidSort:               true,
			requireInitPlan:          true,
			forbidBareCurrentSetting: true,
			maxSharedBlocks:          20,
			maxFilteredRows:          5,
		},
		{
			name:      "ResolveTeamAPIKey",
			roleScope: "role_app_tenant/WithinTeamRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainTeamRead(ctx, appPool, fx.targetTeamID, sqlResolveTeamAPIKey, fx.targetTeamID, fx.targetAPIKeyDigest)
			},
			checkNoSeqScan:           true,
			forbidBitmapOr:           true,
			forbidSort:               true,
			requireInitPlan:          true,
			forbidBareCurrentSetting: true,
			maxSharedBlocks:          15,
			maxFilteredRows:          5,
		},
		{
			name:      "GetTeamAPIKeyByHash",
			roleScope: "role_app_tenant/WithinGlobalRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainGlobalRead(
					ctx, appPool, map[string]string{"app.api_key_sha256": apiKeyHex},
					sqlGetTeamAPIKeyByHash, fx.targetAPIKeyDigest,
				)
			},
			checkNoSeqScan:           true,
			forbidBitmapOr:           true,
			forbidSort:               true,
			requireInitPlan:          true,
			forbidBareCurrentSetting: true,
			maxSharedBlocks:          10,
			maxFilteredRows:          5,
		},
		{
			name:      "ListTeamAPIKeys",
			roleScope: "role_app_tenant/WithinTeamRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainTeamRead(
					ctx, appPool, fx.targetTeamID, sqlListTeamAPIKeysFirst,
					fx.targetTeamID, noTags, fx.now, "", int32(25),
				)
			},
			checkNoSeqScan:           true,
			forbidBitmapOr:           true,
			forbidSort:               true,
			requireInitPlan:          true,
			forbidBareCurrentSetting: true,
			maxSharedBlocks:          15,
			maxFilteredRows:          5,
		},
		{
			name:      "ListTeamInvitations",
			roleScope: "role_app_tenant/WithinTeamRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainTeamRead(
					ctx, appPool, fx.targetTeamID, sqlListTeamInvitationsFirst,
					fx.targetTeamID, noTags, "", int32(25),
				)
			},
			checkNoSeqScan:           true,
			forbidBitmapOr:           true,
			forbidSort:               true,
			requireInitPlan:          true,
			forbidBareCurrentSetting: true,
			maxSharedBlocks:          15,
			maxFilteredRows:          5,
		},
		{
			name:      "GetCurrentTeam_GetTeamByID",
			roleScope: "role_app_tenant/WithinTeamRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainTeamRead(ctx, appPool, fx.targetTeamID, sqlGetTeamByID, fx.targetTeamID)
			},
			checkNoSeqScan:           true,
			forbidBitmapOr:           true,
			forbidSort:               true,
			requireInitPlan:          true,
			forbidBareCurrentSetting: true,
			maxSharedBlocks:          10,
			maxFilteredRows:          5,
		},
		{
			name:      "GetCurrentTeam_GetTeamWithMemberRole",
			roleScope: "role_app_tenant/WithinTeamRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainTeamRead(ctx, appPool, fx.targetTeamID, sqlGetTeamWithMemberRole, fx.targetUserID, fx.targetTeamID)
			},
			checkNoSeqScan:           true,
			forbidBitmapOr:           true,
			forbidSort:               true,
			requireInitPlan:          true,
			forbidBareCurrentSetting: true,
			maxSharedBlocks:          15,
			maxFilteredRows:          5,
		},
		{
			name:      "GetUserTeamMembership",
			roleScope: "role_app_tenant/WithinActorRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainGlobalRead(
					ctx, appPool, map[string]string{"app.actor_id": fx.targetUserID.String()},
					sqlGetUserTeamMembership, fx.targetUserID, fx.targetTeamID,
				)
			},
			checkNoSeqScan:           true,
			forbidBitmapOr:           true,
			forbidSort:               true,
			requireInitPlan:          true,
			forbidBareCurrentSetting: true,
			maxSharedBlocks:          15,
			maxFilteredRows:          5,
		},
		{
			name:      "GetCurrentTeam_GetTeamMember",
			roleScope: "role_app_tenant/WithinTeamRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainTeamRead(ctx, appPool, fx.targetTeamID, sqlGetTeamMember, fx.targetTeamID, fx.targetUserID)
			},
			checkNoSeqScan:           true,
			forbidBitmapOr:           true,
			forbidSort:               true,
			requireInitPlan:          true,
			forbidBareCurrentSetting: true,
			maxSharedBlocks:          15,
			maxFilteredRows:          5,
		},
		{
			name:      "ListUserMemberships",
			roleScope: "role_app_tenant/WithinActorRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainActorRead(ctx, appPool, fx.targetUserID, sqlListUserMembershipsFirst, fx.targetUserID, noTags, int32(51))
			},
			checkNoSeqScan:           true,
			forbidBitmapOr:           true,
			requireInitPlan:          true,
			forbidBareCurrentSetting: true,
			maxSharedBlocks:          40,
			maxFilteredRows:          10,
		},
		{
			name:      "ListInboxItems_Page1",
			roleScope: "role_app_tenant/WithinActorRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainActorRead(
					ctx, appPool, fx.targetUserID, sqlListInboxItemsFirst,
					fx.targetUserID, "ALL", nilUUID, noTags, noTags, int32(25),
				)
			},
			checkNoSeqScan:           true,
			forbidBitmapOr:           true,
			forbidSort:               true,
			requireInitPlan:          true,
			forbidBareCurrentSetting: true,
			maxSharedBlocks:          20,
			maxFilteredRows:          5,
		},
		{
			name:      "ListInboxItems_Page2_Keyset",
			roleScope: "role_app_tenant/WithinActorRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainActorRead(
					ctx, appPool, fx.targetUserID, sqlListInboxItemsDescSeek,
					fx.targetUserID, "ALL", nilUUID, noTags, noTags, cursorTS, cursorID, int32(25),
				)
			},
			checkNoSeqScan:           true,
			forbidBitmapOr:           true,
			forbidSort:               true,
			requireInitPlan:          true,
			forbidBareCurrentSetting: true,
			maxSharedBlocks:          20,
			maxFilteredRows:          5,
		},
		{
			name:      "ListInboxItems_Page2_Backward",
			roleScope: "role_app_tenant/WithinActorRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainActorRead(
					ctx, appPool, fx.targetUserID, sqlListInboxItemsAscSeek,
					fx.targetUserID, "ALL", nilUUID, noTags, noTags, cursorTS, cursorID, int32(25),
				)
			},
			checkNoSeqScan:           true,
			forbidBitmapOr:           true,
			forbidSort:               true,
			requireInitPlan:          true,
			forbidBareCurrentSetting: true,
			maxSharedBlocks:          20,
			maxFilteredRows:          5,
		},
		{
			name:      "CountUnreadInboxItems",
			roleScope: "role_app_tenant/WithinActorRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainActorRead(ctx, appPool, fx.targetUserID, sqlCountUnreadInboxItems, fx.targetUserID, nilUUID)
			},
			checkNoSeqScan:           true,
			forbidBitmapOr:           true,
			forbidSort:               true,
			requireInitPlan:          true,
			requireIndexOnly:         true,
			forbidBareCurrentSetting: true,
			maxSharedBlocks:          25,
			maxFilteredRows:          5,
		},
		{
			name:      "ListUserPreferencesForScopes",
			roleScope: "role_app_tenant/WithinActorRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				targetTeam := fx.targetTeamID
				return harness.ExplainActorRead(ctx, appPool, fx.targetUserID, sqlListUserPreferencesForScopes, fx.targetUserID, &targetTeam)
			},
			checkNoSeqScan:           true,
			forbidBitmapOr:           true,
			requireInitPlan:          true,
			forbidBareCurrentSetting: true,
			maxSharedBlocks:          20,
			maxFilteredRows:          5,
		},
		{
			name:      "IAM_PurgeExpiredOTPChallenges",
			roleScope: "role_worker/RollbackTx",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainRollbackTx(ctx, workerPool, nil, sqlPurgeExpiredOTPChallenges, fx.now, explainCleanupBatchLimit)
			},
			checkNoSeqScan:  true,
			forbidBitmapOr:  true,
			maxSharedBlocks: 500,
			maxFilteredRows: 10,
		},
		{
			name:      "IAM_PurgeExpiredCustomerSessions",
			roleScope: "role_worker/RollbackTx",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainRollbackTx(ctx, workerPool, nil, sqlPurgeExpiredCustomerSessions, fx.now, explainCleanupBatchLimit)
			},
			checkNoSeqScan:   true,
			forbiddenSeqTabs: []string{"iam_sessions"},
			forbidBitmapOr:   true,
			maxSharedBlocks:  800,
			maxFilteredRows:  10,
		},
		{
			name:      "IAM_ExpirePastDueInvitations",
			roleScope: "role_worker/RollbackTx",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainRollbackTx(ctx, workerPool, nil, sqlExpirePastDueInvitations, fx.now, explainCleanupBatchLimit)
			},
			checkNoSeqScan:           true,
			forbidBitmapOr:           true,
			requireInitPlan:          true,
			forbidBareCurrentSetting: true,
			maxSharedBlocks:          1500,
			maxFilteredRows:          10,
		},
		{
			name:      "IAM_ListExpiredPendingDeletionTeams",
			roleScope: "role_worker/WithinSystemRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainSystemRead(
					ctx, workerPool, sqlListExpiredPendingDeletionTeamsFirst,
					fx.now, int32(100),
				)
			},
			checkNoSeqScan:  true,
			forbidBitmapOr:  true,
			maxSharedBlocks: 30,
			maxFilteredRows: 20,
		},
		{
			name:      "IAM_ListAuthSecurityEvents_RequestIDFilter",
			roleScope: "role_admin_ro/WithinGlobalRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainGlobalRead(
					ctx, adminROPool, nil, sqlListAuthSecurityEventsFirst,
					"", nilUUID, nilUUID, noTags, noTags, "", noTags, fx.targetAuthSecRequestID, "", nilTime, nilTime, int32(25),
				)
			},
			checkNoSeqScan:  true,
			forbidBitmapOr:  true,
			maxSharedBlocks: 20,
			maxFilteredRows: 0,
		},
		{
			name:      "IAM_ListAuthSecurityEvents_TraceIDFilter",
			roleScope: "role_admin_ro/WithinGlobalRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainGlobalRead(
					ctx, adminROPool, nil, sqlListAuthSecurityEventsFirst,
					"", nilUUID, nilUUID, noTags, noTags, "", noTags, "", fx.targetAuthSecTraceID, nilTime, nilTime, int32(25),
				)
			},
			checkNoSeqScan:  true,
			forbidBitmapOr:  true,
			maxSharedBlocks: 20,
			maxFilteredRows: 0,
		},
		{
			name:      "IAM_ListAuthSecurityEvents_TargetTypeFilter",
			roleScope: "role_admin_ro/WithinGlobalRead",
			run: func(ctx context.Context) (harness.ExplainPlan, error) {
				return harness.ExplainGlobalRead(
					ctx, adminROPool, nil, sqlListAuthSecurityEventsFirst,
					"", nilUUID, nilUUID, noTags, noTags, "team_api_key", noTags, "", "", nilTime, nilTime, int32(25),
				)
			},
			checkNoSeqScan:  true,
			forbidBitmapOr:  true,
			forbidSort:      true,
			maxSharedBlocks: 20,
			maxFilteredRows: 0,
		},
	}
}

func seedOSSExplainFixture(ctx context.Context, conn *pgx.Conn) (explainSeedFixture, error) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	users := make([]uuid.UUID, explainUserCount)
	for i := range users {
		users[i] = uuid.NewV7()
	}
	teams := make([]uuid.UUID, explainTenantCount)
	for i := range teams {
		teams[i] = uuid.NewV7()
	}

	fx := explainSeedFixture{
		now:             now,
		targetTeamID:    teams[0],
		otherTeamID:     teams[1],
		targetUserID:    users[0],
		targetUserEmail: "user-00000@example.test",
	}

	if err := seedIAMCoreTables(ctx, conn, now, users, teams); err != nil {
		return explainSeedFixture{}, err
	}
	if err := seedIAMCredentialTables(ctx, conn, now, users, teams, &fx); err != nil {
		return explainSeedFixture{}, err
	}
	if err := seedNotificationTables(ctx, conn, now, users, teams, &fx); err != nil {
		return explainSeedFixture{}, err
	}
	if err := seedIAMAuthSecurityEventRows(ctx, conn, now, users, teams, &fx); err != nil {
		return explainSeedFixture{}, err
	}
	return fx, nil
}

func seedIAMCoreTables(ctx context.Context, conn *pgx.Conn, now time.Time, users, teams []uuid.UUID) error {
	userRows := make([][]any, len(users))
	for i, uid := range users {
		email := fmt.Sprintf("user-%05d@example.test", i)
		created := now.Add(-time.Duration(i+1) * time.Minute)
		userRows[i] = []any{uid, email, email, fmt.Sprintf("User %d", i), "ACTIVE", "en-US", created, created}
	}
	if _, err := conn.CopyFrom(
		ctx,
		pgx.Identifier{"iam_users"},
		[]string{"id", "email", "email_normalized", "display_name", "status", "locale", "created_at", "updated_at"},
		pgx.CopyFromRows(userRows),
	); err != nil {
		return fmt.Errorf("copy iam_users: %w", err)
	}

	teamRows := make([][]any, len(teams))
	for i, tid := range teams {
		status := "ACTIVE"
		var (
			suspendedAt *time.Time
			deleteAfter *time.Time
		)
		switch {
		case i >= len(teams)-5:
			status = "PENDING_DELETION"
			dt := now.Add(-time.Duration(i-(len(teams)-5)+1) * time.Hour)
			deleteAfter = &dt
		case i >= len(teams)-10:
			st := now.Add(-time.Hour)
			suspendedAt = &st
		}
		created := now.Add(-time.Duration(i+1) * time.Hour)
		teamRows[i] = []any{
			tid,
			fmt.Sprintf("team-%04d", i),
			fmt.Sprintf("Team %d", i),
			status,
			suspendedAt,
			deleteAfter,
			users[i%len(users)],
			created,
			created,
		}
	}
	if _, err := conn.CopyFrom(
		ctx,
		pgx.Identifier{"iam_teams"},
		[]string{"id", "slug", "display_name", "status", "suspended_at", "delete_after", "created_by", "created_at", "updated_at"},
		pgx.CopyFromRows(teamRows),
	); err != nil {
		return fmt.Errorf("copy iam_teams: %w", err)
	}

	memberRows := make([][]any, 0, len(users)*explainMembersPerUser)
	for uIdx, uid := range users {
		baseTeam := uIdx % len(teams)
		for m := range explainMembersPerUser {
			tIdx := (baseTeam + m*7) % len(teams)
			role := "MEMBER"
			if m == 0 {
				role = "OWNER"
			}
			memberRows = append(memberRows, []any{teams[tIdx], uid, role, now.Add(-time.Duration(uIdx+m+1) * time.Minute)})
		}
	}
	if _, err := conn.CopyFrom(
		ctx,
		pgx.Identifier{"iam_team_members"},
		[]string{"team_id", "user_id", "role", "joined_at"},
		pgx.CopyFromRows(memberRows),
	); err != nil {
		return fmt.Errorf("copy iam_team_members: %w", err)
	}
	return nil
}

func seedIAMCredentialTables(
	ctx context.Context,
	conn *pgx.Conn,
	now time.Time,
	users []uuid.UUID,
	teams []uuid.UUID,
	fx *explainSeedFixture,
) error {
	totalSessions := explainActiveSessionCount + explainTerminalSessionCount + explainDueSessionCount
	sessionRows := make([][]any, totalSessions)
	for i := range totalSessions {
		sid := uuid.NewV7()
		digest := deterministicDigest("session", i)
		if i == 0 {
			fx.targetSessionDigest = digest
		}
		expiresAt := now.Add(24 * time.Hour)
		var revokedAt *time.Time
		switch {
		case i >= explainActiveSessionCount+explainTerminalSessionCount:
			expiresAt = now.Add(-48 * time.Hour)
		case i >= explainActiveSessionCount:
			r := now.Add(-time.Hour)
			revokedAt = &r
		}
		created := now.Add(-time.Duration(i+1) * time.Second)
		sessionRows[i] = []any{
			sid, users[i%len(users)], digest, "bench-agent", "127.0.0.0", "AAL1",
			created, created, expiresAt, revokedAt,
		}
	}
	if _, err := conn.CopyFrom(
		ctx,
		pgx.Identifier{"iam_sessions"},
		[]string{"id", "user_id", "token_sha256", "user_agent_summary", "ip_masked", "aal", "created_at", "last_seen_at", "expires_at", "revoked_at"},
		pgx.CopyFromRows(sessionRows),
	); err != nil {
		return fmt.Errorf("copy iam_sessions: %w", err)
	}

	patRows := make([][]any, explainPATCount)
	scopes := []string{"iam:team:read"}
	for i := range explainPATCount {
		digest := deterministicDigest("pat", i)
		if i == 0 {
			fx.targetPATDigest = digest
		}
		expiresAt := now.Add(30 * 24 * time.Hour)
		if i >= explainPATCount-2000 {
			expiresAt = now.Add(-24 * time.Hour)
		}
		created := now.Add(-time.Duration(i+1) * time.Second)
		patRows[i] = []any{
			uuid.NewV7(), users[i%len(users)], fmt.Sprintf("pat-%d", i), "mc_pat_live", digest,
			scopes, (*uuid.UUID)(nil), "live", expiresAt, (*time.Time)(nil), (*time.Time)(nil), created,
		}
	}
	if _, err := conn.CopyFrom(
		ctx,
		pgx.Identifier{"iam_personal_access_tokens"},
		[]string{"id", "user_id", "name", "token_prefix", "token_sha256", "scopes", "scoped_team_id", "environment", "expires_at", "last_used_at", "revoked_at", "created_at"},
		pgx.CopyFromRows(patRows),
	); err != nil {
		return fmt.Errorf("copy iam_personal_access_tokens: %w", err)
	}

	keyRows := make([][]any, 0, len(teams)*explainAPIKeysPerTeam)
	keyIdx := 0
	for tIdx, tid := range teams {
		owner := users[tIdx%len(users)]
		for k := range explainAPIKeysPerTeam {
			digest := deterministicDigest("apikey", keyIdx)
			if keyIdx == 0 {
				fx.targetAPIKeyDigest = digest
			}
			if tIdx == 1 && k == 0 {
				fx.otherAPIKeyDigest = digest
			}
			created := now.Add(-time.Duration(keyIdx+1) * time.Second)
			keyRows = append(keyRows, []any{
				uuid.NewV7(), tid, fmt.Sprintf("key-%d", k), "mc_tk_live", digest,
				scopes, "live", owner, (*time.Time)(nil), (*time.Time)(nil), (*time.Time)(nil), created,
			})
			keyIdx++
		}
	}
	if _, err := conn.CopyFrom(
		ctx,
		pgx.Identifier{"iam_team_api_keys"},
		[]string{"id", "team_id", "name", "key_prefix", "token_sha256", "scopes", "environment", "created_by_user_id", "expires_at", "last_used_at", "revoked_at", "created_at"},
		pgx.CopyFromRows(keyRows),
	); err != nil {
		return fmt.Errorf("copy iam_team_api_keys: %w", err)
	}

	return seedIAMChallengeAndInviteTables(ctx, conn, now, users, teams, fx)
}

func seedIAMChallengeAndInviteTables(
	ctx context.Context,
	conn *pgx.Conn,
	now time.Time,
	users []uuid.UUID,
	teams []uuid.UUID,
	fx *explainSeedFixture,
) error {
	totalOTP := explainActiveOTPCount + explainDueOTPCount
	otpRows := make([][]any, totalOTP)
	for i := range totalOTP {
		expiresAt := now.Add(15 * time.Minute)
		var consumedAt *time.Time
		switch {
		case i >= explainActiveOTPCount:
			expiresAt = now.Add(-time.Duration(i-explainActiveOTPCount+1) * time.Minute)
		case i >= 2000:
			c := now.Add(-time.Minute)
			consumedAt = &c
		}
		otpRows[i] = []any{
			uuid.NewV7(), fmt.Sprintf("user-%05d@example.test", i%len(users)), "LOGIN",
			deterministicDigest("otp", i), 0, 5, expiresAt, consumedAt, "en-US", now.Add(-time.Hour),
		}
	}
	if _, err := conn.CopyFrom(
		ctx,
		pgx.Identifier{"iam_otp_challenges"},
		[]string{"id", "email_normalized", "purpose", "code_hmac", "attempts", "max_attempts", "expires_at", "consumed_at", "locale", "created_at"},
		pgx.CopyFromRows(otpRows),
	); err != nil {
		return fmt.Errorf("copy iam_otp_challenges: %w", err)
	}

	inviteRows := make([][]any, 0, len(teams)*explainInvitationsPerTeam+explainDueInviteCount)
	invIdx := 0
	for tIdx, tid := range teams {
		inviter := users[tIdx%len(users)]
		for j := range explainInvitationsPerTeam {
			status := "EXPIRED"
			expiresAt := now.Add(-48 * time.Hour)
			if j < 2 {
				status = "PENDING"
				expiresAt = now.Add(72 * time.Hour)
			}
			invDigest := deterministicDigest("invite", invIdx)
			if invIdx == 0 {
				fx.targetInviteDigest = invDigest
			}
			email := fmt.Sprintf("invite-%d@example.test", invIdx)
			if tIdx == 1 && j == 0 {
				email = fx.targetUserEmail
			}
			inviteRows = append(inviteRows, []any{
				uuid.NewV7(), tid, email, "MEMBER",
				invDigest, inviter, status, expiresAt, now.Add(-24 * time.Hour),
			})
			invIdx++
		}
	}
	for d := range explainDueInviteCount {
		tid := teams[d%len(teams)]
		inviter := users[d%len(users)]
		inviteRows = append(inviteRows, []any{
			uuid.NewV7(), tid, fmt.Sprintf("due-invite-%d@example.test", d), "MEMBER",
			deterministicDigest("due-invite", d), inviter, "PENDING", now.Add(-2 * time.Hour), now.Add(-24 * time.Hour),
		})
	}
	if _, err := conn.CopyFrom(
		ctx,
		pgx.Identifier{"iam_team_invitations"},
		[]string{"id", "team_id", "email_normalized", "role", "token_sha256", "invited_by_user_id", "status", "expires_at", "created_at"},
		pgx.CopyFromRows(inviteRows),
	); err != nil {
		return fmt.Errorf("copy iam_team_invitations: %w", err)
	}
	return nil
}

func seedNotificationTables(
	ctx context.Context,
	conn *pgx.Conn,
	now time.Time,
	users []uuid.UUID,
	teams []uuid.UUID,
	fx *explainSeedFixture,
) error {
	wideBody := strings.Repeat("notification payload detail text for wide row check; ", 64)
	inboxRows := make([][]any, 0, len(users)*explainInboxPerUser+explainTargetUserExtraInbox)
	for uIdx, uid := range users {
		tid := teams[uIdx%len(teams)]
		for j := range explainInboxPerUser {
			created := now.Add(-time.Duration(uIdx*10+j+1) * time.Minute)
			var readAt *time.Time
			if j%2 == 0 {
				r := created.Add(time.Minute)
				readAt = &r
			}
			inboxRows = append(inboxRows, []any{
				created, uuid.NewV7(), uid, &tid, "TEAM", "INFO", "en-US",
				fmt.Sprintf("Inbox notice %d", j), "Short summary body", "/team", readAt, (*string)(nil),
			})
		}
	}
	targetTeam := fx.targetTeamID
	for j := range explainTargetUserExtraInbox {
		created := now.Add(-time.Duration(j+1) * time.Second)
		itemID := uuid.NewV7()
		var readAt *time.Time
		if j%2 == 1 {
			r := created.Add(time.Second)
			readAt = &r
		}
		if j == 24 {
			fx.targetInboxCursorTS = created
			fx.targetInboxCursorID = itemID
		}
		inboxRows = append(inboxRows, []any{
			created, itemID, fx.targetUserID, &targetTeam, "TEAM", "INFO", "en-US",
			fmt.Sprintf("Wide inbox notice %d", j), wideBody, "/team/inbox", readAt, (*string)(nil),
		})
	}
	if _, err := conn.CopyFrom(
		ctx,
		pgx.Identifier{"notif_inbox_items"},
		[]string{"created_at", "id", "recipient_user_id", "scope_team_id", "category", "severity", "locale", "title", "body", "action_path", "read_at", "dedup_key"},
		pgx.CopyFromRows(inboxRows),
	); err != nil {
		return fmt.Errorf("copy notif_inbox_items: %w", err)
	}

	prefRows := make([][]any, 0, len(users)*2)
	for uIdx, uid := range users {
		tid := teams[uIdx%len(teams)]
		prefRows = append(prefRows,
			[]any{uuid.NewV7(), uid, (*uuid.UUID)(nil), "ACCOUNT", "in_app", true, now},
			[]any{uuid.NewV7(), uid, &tid, "TEAM", "in_app", uIdx%2 == 0, now},
		)
	}
	if _, err := conn.CopyFrom(
		ctx,
		pgx.Identifier{"notif_preferences"},
		[]string{"id", "user_id", "scope_team_id", "category", "channel", "enabled", "updated_at"},
		pgx.CopyFromRows(prefRows),
	); err != nil {
		return fmt.Errorf("copy notif_preferences: %w", err)
	}
	return nil
}

func seedIAMAuthSecurityEventRows(
	ctx context.Context,
	conn *pgx.Conn,
	now time.Time,
	users []uuid.UUID,
	teams []uuid.UUID,
	fx *explainSeedFixture,
) error {
	rows := make([][]any, explainAuthSecurityCount)
	actions := []string{
		"iam.session.authenticated",
		"iam.otp.verify",
		"iam.password.login",
		"iam.pat.create",
	}
	for i := range explainAuthSecurityCount {
		uid := users[i%len(users)]
		tid := teams[i%len(teams)]
		occ := now.Add(-time.Duration(i+1) * time.Second)
		reqID := telemetry.NewRequestID().String()
		traceID := fmt.Sprintf("%032x", i+1)
		targetType := "SESSION"
		if i == 0 {
			fx.targetAuthSecRequestID = reqID
			fx.targetAuthSecTraceID = traceID
			targetType = "TEAM_API_KEY"
		}
		rows[i] = []any{
			uuid.NewV7(), occ, "customer", &uid, nil, &tid,
			actions[i%len(actions)], targetType, uid.String(), "success",
			"198.51.100.0/24", "Mozilla/5.0", "", reqID, traceID, `{"source":"explain"}`,
		}
	}
	if _, err := conn.CopyFrom(
		ctx,
		pgx.Identifier{"iam_auth_security_events"},
		[]string{
			"id", "occurred_at", "actor_type", "actor_id", "impersonator_staff_id", "context_team_id",
			"action", "target_type", "target_id", "outcome", "ip_masked", "user_agent_summary", "reason",
			"request_id", "trace_id", "metadata",
		},
		pgx.CopyFromRows(rows),
	); err != nil {
		return fmt.Errorf("copy iam_auth_security_events: %w", err)
	}
	return nil
}

func deterministicDigest(prefix string, idx int) []byte {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s:%08d", prefix, idx))
	return sum[:]
}

func assertNoPlanNodeType(tb testing.TB, plan harness.ExplainPlan, forbidden string) {
	tb.Helper()
	for _, node := range plan.Nodes {
		if node.NodeType == forbidden {
			tb.Fatalf("unexpected %s node in plan: %s", forbidden, harness.Summary(plan))
		}
	}
}

func assertHasPlanNodeType(tb testing.TB, plan harness.ExplainPlan, required string) {
	tb.Helper()
	for _, node := range plan.Nodes {
		if node.NodeType == required {
			return
		}
	}
	tb.Fatalf("expected %s node in plan: %s", required, harness.Summary(plan))
}

func assertNoBareCurrentSettingFilter(tb testing.TB, plan harness.ExplainPlan) {
	tb.Helper()
	for _, filter := range harness.PlanFilters(plan) {
		if strings.Contains(filter, "current_setting(") {
			tb.Fatalf("unexpected unwrapped current_setting() in plan filter %q; plan=%s", filter, harness.Summary(plan))
		}
	}
}

func assertOSSRLSPolicyEquivalence(t *testing.T, appPool *db.Pool, fx explainSeedFixture) {
	t.Helper()

	countWithGUCs := func(gucs map[string]string, query string) int64 {
		t.Helper()
		tx, err := appPool.RawPool().BeginTx(t.Context(), pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatalf("begin read tx: %v", err)
		}
		defer func() { _ = tx.Rollback(t.Context()) }()

		for _, name := range []string{"app.team_id", "app.global_tx", "app.actor_id", "app.api_key_sha256", "app.invite_token_sha256", "app.iam_erasure_email"} {
			if _, err := tx.Exec(t.Context(), "SELECT set_config($1, $2, true)", name, gucs[name]); err != nil {
				t.Fatalf("set_config(%q): %v", name, err)
			}
		}
		var count int64
		if err := tx.QueryRow(t.Context(), query).Scan(&count); err != nil {
			t.Fatalf("query %q with GUCs %v failed: %v", query, gucs, err)
		}
		return count
	}

	// 1. iam_team_members_read: verify team-only, actor-only, combined team+actor (WithActorScope), and empty scopes.
	const expectedTeamMembers = (explainUserCount * explainMembersPerUser) / explainTenantCount
	if got := countWithGUCs(map[string]string{"app.team_id": fx.otherTeamID.String()}, `SELECT count(*) FROM iam_team_members`); got != expectedTeamMembers {
		t.Fatalf("iam_team_members(team_id=other) = %d, want %d", got, expectedTeamMembers)
	}
	if got := countWithGUCs(map[string]string{"app.actor_id": fx.targetUserID.String()}, `SELECT count(*) FROM iam_team_members`); got != explainMembersPerUser {
		t.Fatalf("iam_team_members(actor_id=U) = %d, want %d", got, explainMembersPerUser)
	}
	// targetUserID is not a member of otherTeamID (teams[1]), so union must be exact sum.
	wantUnionMembers := int64(expectedTeamMembers + explainMembersPerUser)
	if got := countWithGUCs(map[string]string{"app.team_id": fx.otherTeamID.String(), "app.actor_id": fx.targetUserID.String()}, `SELECT count(*) FROM iam_team_members`); got != wantUnionMembers {
		t.Fatalf("iam_team_members(team_id=other, actor_id=U) = %d, want %d", got, wantUnionMembers)
	}
	if got := countWithGUCs(map[string]string{}, `SELECT count(*) FROM iam_team_members`); got != 0 {
		t.Fatalf("iam_team_members(empty) = %d, want 0", got)
	}

	// 2. iam_teams_read: verify team-only, actor-only, combined team+actor, and empty scopes.
	if got := countWithGUCs(map[string]string{"app.team_id": fx.otherTeamID.String()}, `SELECT count(*) FROM iam_teams`); got != 1 {
		t.Fatalf("iam_teams(team_id=other) = %d, want 1", got)
	}
	if got := countWithGUCs(map[string]string{"app.actor_id": fx.targetUserID.String()}, `SELECT count(*) FROM iam_teams`); got != explainMembersPerUser {
		t.Fatalf("iam_teams(actor_id=U) = %d, want %d", got, explainMembersPerUser)
	}
	if got := countWithGUCs(map[string]string{"app.team_id": fx.otherTeamID.String(), "app.actor_id": fx.targetUserID.String()}, `SELECT count(*) FROM iam_teams`); got != explainMembersPerUser+1 {
		t.Fatalf("iam_teams(team_id=other, actor_id=U) = %d, want %d", got, explainMembersPerUser+1)
	}
	if got := countWithGUCs(map[string]string{}, `SELECT count(*) FROM iam_teams`); got != 0 {
		t.Fatalf("iam_teams(empty) = %d, want 0", got)
	}

	// 3. iam_team_api_keys_tenant_read: team scope excludes token_sha256 fallback; global token lookup sees 1 row.
	otherKeyHex := hex.EncodeToString(fx.otherAPIKeyDigest)
	if got := countWithGUCs(map[string]string{"app.team_id": fx.targetTeamID.String(), "app.api_key_sha256": otherKeyHex}, `SELECT count(*) FROM iam_team_api_keys`); got != explainAPIKeysPerTeam {
		t.Fatalf("iam_team_api_keys(team_id=T, other api_key_sha256) = %d, want %d", got, explainAPIKeysPerTeam)
	}
	if got := countWithGUCs(map[string]string{"app.api_key_sha256": otherKeyHex}, `SELECT count(*) FROM iam_team_api_keys`); got != 1 {
		t.Fatalf("iam_team_api_keys(api_key_sha256=H) = %d, want 1", got)
	}
	if got := countWithGUCs(map[string]string{}, `SELECT count(*) FROM iam_team_api_keys`); got != 0 {
		t.Fatalf("iam_team_api_keys(empty) = %d, want 0", got)
	}

	// 4. iam_team_invitations_tenant_read: team, token, erasure, and empty scopes.
	inviteHex := hex.EncodeToString(fx.targetInviteDigest)
	if got := countWithGUCs(map[string]string{"app.invite_token_sha256": inviteHex}, `SELECT count(*) FROM iam_team_invitations`); got != 1 {
		t.Fatalf("iam_team_invitations(invite_token_sha256=H) = %d, want 1", got)
	}
	if got := countWithGUCs(map[string]string{"app.actor_id": fx.targetUserID.String(), "app.iam_erasure_email": fx.targetUserEmail}, `SELECT count(*) FROM iam_team_invitations`); got != 1 {
		t.Fatalf("iam_team_invitations(erasure actor+email) = %d, want 1", got)
	}
	if got := countWithGUCs(map[string]string{"app.actor_id": fx.targetUserID.String(), "app.iam_erasure_email": "someone-else@example.test"}, `SELECT count(*) FROM iam_team_invitations`); got != 0 {
		t.Fatalf("iam_team_invitations(mismatched erasure email) = %d, want 0", got)
	}
	if got := countWithGUCs(map[string]string{}, `SELECT count(*) FROM iam_team_invitations`); got != 0 {
		t.Fatalf("iam_team_invitations(empty) = %d, want 0", got)
	}
}

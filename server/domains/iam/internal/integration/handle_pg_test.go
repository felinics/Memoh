package integration_test

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestUserHandleLifecycleConflictErasureAndSearchPG(t *testing.T) {
	t.Parallel()

	h := newIAMServiceHarness(t, withFakeLimiter())
	now := h.currentNow()

	userA := h.seedUser(func(u *public.User) {
		u.Email = "alpha@acme.example"
		u.EmailNormalized = "alpha@acme.example"
		u.DisplayName = "Alpha User"
	})
	userB := h.seedUser(func(u *public.User) {
		u.Email = "beta@other.example"
		u.EmailNormalized = "beta@other.example"
		u.DisplayName = "Beta User"
	})
	userC := h.seedUser(func(u *public.User) {
		u.Email = "gamma@other.example"
		u.EmailNormalized = "gamma@other.example"
		u.DisplayName = "Gamma User"
	})

	// 1. Set handle via UpdateMyProfile with leading "@" and uppercase normalization.
	rawHandle := "  @Alice_Dev  "
	updatedA, err := h.identitySvc.UpdateMyProfile(t.Context(), public.UpdateMyProfileInput{
		UserID: userA.ID,
		Handle: &rawHandle,
	})
	okResult(t, err)
	if updatedA.Handle != "alice_dev" {
		t.Fatalf("updatedA.Handle = %q, want alice_dev", updatedA.Handle)
	}

	// 2. Updating display_name with Handle == nil preserves the existing handle.
	newDisplayName := "Alpha Renamed"
	updatedA, err = h.identitySvc.UpdateMyProfile(t.Context(), public.UpdateMyProfileInput{
		UserID:      userA.ID,
		DisplayName: &newDisplayName,
	})
	okResult(t, err)
	if updatedA.DisplayName != "Alpha Renamed" || updatedA.Handle != "alice_dev" {
		t.Fatalf("unexpected profile after nil-handle update: %+v", updatedA)
	}

	// 3. Reserved, malformed, and blank handles fail with structured handle field violations.
	reserved := "@ADMIN"
	_, err = h.identitySvc.UpdateMyProfile(t.Context(), public.UpdateMyProfileInput{
		UserID: userB.ID,
		Handle: &reserved,
	})
	resErr := apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeHandleReserved)
	if len(resErr.Violations) != 1 || resErr.Violations[0].Field != "handle" || resErr.Violations[0].Code != apperr.ViolationNotAllowed {
		t.Fatalf("unexpected reserved handle violations: %+v", resErr.Violations)
	}

	bareAt := "@"
	_, err = h.identitySvc.UpdateMyProfile(t.Context(), public.UpdateMyProfileInput{
		UserID: userB.ID,
		Handle: &bareAt,
	})
	badErr := apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	if len(badErr.Violations) != 1 || badErr.Violations[0].Field != "handle" || badErr.Violations[0].Code != apperr.ViolationInvalidFormat {
		t.Fatalf("unexpected bare-@ violations: %+v", badErr.Violations)
	}

	blank := "   "
	_, err = h.identitySvc.UpdateMyProfile(t.Context(), public.UpdateMyProfileInput{
		UserID: userA.ID,
		Handle: &blank,
	})
	reqErr := apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	if len(reqErr.Violations) != 1 || reqErr.Violations[0].Field != "handle" || reqErr.Violations[0].Code != apperr.ViolationRequired {
		t.Fatalf("unexpected blank-handle violations: %+v", reqErr.Violations)
	}
	if storedA := h.getUser(userA.ID); storedA.Handle != "alice_dev" {
		t.Fatalf("blank handle update mutated userA.Handle = %q", storedA.Handle)
	}

	// 4. Duplicate handle fails with KindConflict + iam.handle_taken + handle/conflict violation.
	duplicate := "alice_dev"
	_, err = h.identitySvc.UpdateMyProfile(t.Context(), public.UpdateMyProfileInput{
		UserID: userB.ID,
		Handle: &duplicate,
	})
	dupErr := apperrtest.RequireError(t, err, apperr.KindConflict, public.CodeHandleTaken)
	if len(dupErr.Violations) != 1 || dupErr.Violations[0].Field != "handle" || dupErr.Violations[0].Code != apperr.ViolationConflict {
		t.Fatalf("unexpected duplicate handle violations: %+v", dupErr.Violations)
	}

	// 5. Renaming userA's handle releases the previous handle immediately for userB.
	renamedHandle := "alice_renamed"
	updatedA, err = h.identitySvc.UpdateMyProfile(t.Context(), public.UpdateMyProfileInput{
		UserID: userA.ID,
		Handle: &renamedHandle,
	})
	okResult(t, err)
	if updatedA.Handle != renamedHandle {
		t.Fatalf("updatedA.Handle = %q, want %q", updatedA.Handle, renamedHandle)
	}

	claimedB, err := h.identitySvc.UpdateMyProfile(t.Context(), public.UpdateMyProfileInput{
		UserID: userB.ID,
		Handle: &duplicate,
	})
	okResult(t, err)
	if claimedB.Handle != "alice_dev" {
		t.Fatalf("claimedB.Handle = %q, want alice_dev", claimedB.Handle)
	}

	// 6. GDPR account deletion sets status = DELETED_TOMBSTONE and handle = NULL atomically so userC can immediately reclaim the handle.
	sessB, _ := h.seedSession(userB.ID, func(s *public.Session) { s.StepUpVerifiedAt = &now })
	okResult(t, h.identitySvc.DeleteMyAccount(t.Context(), public.SessionActor{UserID: userB.ID, SessionID: sessB.ID}))
	tombstonedB := h.getUser(userB.ID)
	if tombstonedB.Status != public.UserDeletedTombstone || tombstonedB.Handle != "" {
		t.Fatalf("expected tombstoned user with empty handle, got %+v", tombstonedB)
	}
	var nullCheck *string
	okResult(t, h.observer.QueryRow(t.Context(), `SELECT handle FROM public.iam_users WHERE id = $1`, userB.ID.UUID()).Scan(&nullCheck))
	if nullCheck != nil {
		t.Fatalf("expected NULL handle in DB after tombstone, got %q", *nullCheck)
	}

	claimedC, err := h.identitySvc.UpdateMyProfile(t.Context(), public.UpdateMyProfileInput{
		UserID: userC.ID,
		Handle: &duplicate,
	})
	okResult(t, err)
	if claimedC.Handle != "alice_dev" {
		t.Fatalf("claimedC.Handle = %q, want alice_dev", claimedC.Handle)
	}

	// 7. DB CHECK constraint enforces non-null valid handle for ACTIVE/SUSPENDED and NULL handle for DELETED_TOMBSTONE.
	_, activeNullErr := h.observer.Exec(t.Context(), `
		INSERT INTO public.iam_users (id, email, email_normalized, display_name, handle, status, locale, created_at, updated_at)
		VALUES ($1, 'nullhandle@example.test', 'nullhandle@example.test', 'Null Handle', NULL, 'ACTIVE', 'en-US', $2, $2)`,
		uuid.NewV7(), now,
	)
	if pgErr, ok := errors.AsType[*pgconn.PgError](activeNullErr); !ok || pgErr.Code != "23514" {
		t.Fatalf("expected SQLSTATE 23514 for ACTIVE user with NULL handle, got %v", activeNullErr)
	}
	_, tombNonNullErr := h.observer.Exec(t.Context(), `
		INSERT INTO public.iam_users (id, email, email_normalized, display_name, handle, status, locale, created_at, updated_at)
		VALUES ($1, 'tombhandle@example.test', 'tombhandle@example.test', 'Deleted User', 'still_set', 'DELETED_TOMBSTONE', 'en-US', $2, $2)`,
		uuid.NewV7(), now,
	)
	if pgErr, ok := errors.AsType[*pgconn.PgError](tombNonNullErr); !ok || pgErr.Code != "23514" {
		t.Fatalf("expected SQLSTATE 23514 for DELETED_TOMBSTONE user with non-NULL handle, got %v", tombNonNullErr)
	}

	// 8. Tenant member hydration and search support @handle, plain handle, and @email-domain without breaking.
	tm := h.seedTenant(userA.ID)
	h.seedMember(tm.ID, userA.ID, public.RoleOwner, now)
	h.seedMember(tm.ID, userC.ID, public.RoleMember, now.Add(time.Second))
	actor := public.TenantActor{TenantID: tm.ID, ActorID: userA.ID}

	resHandleAt, err := h.tenantSvc.ListTenantMembers(t.Context(), public.ListTenantMembersInput{
		TenantActor: actor,
		Query:       "@ALICE_DEV",
		PageSize:    10,
	})
	okResult(t, err)
	if len(resHandleAt.Items) != 1 || resHandleAt.Items[0].UserID != userC.ID || resHandleAt.Items[0].Handle != "alice_dev" {
		t.Fatalf("ListTenantMembers(@ALICE_DEV) = %+v, want single match userC with handle alice_dev", resHandleAt.Items)
	}

	resDomain, err := h.tenantSvc.ListTenantMembers(t.Context(), public.ListTenantMembersInput{
		TenantActor: actor,
		Query:       "@acme.example",
		PageSize:    10,
	})
	okResult(t, err)
	if len(resDomain.Items) != 1 || resDomain.Items[0].UserID != userA.ID {
		t.Fatalf("ListTenantMembers(@acme.example) = %+v, want single match userA", resDomain.Items)
	}

	// Bare "@" must not act as a wildcard on handles.
	resNoAtEmail, err := h.tenantSvc.ListTenantMembers(t.Context(), public.ListTenantMembersInput{
		TenantActor: actor,
		Query:       "@nonexistent_handle_xyz",
		PageSize:    10,
	})
	okResult(t, err)
	if len(resNoAtEmail.Items) != 0 {
		t.Fatalf("ListTenantMembers(@nonexistent_handle_xyz) = %+v, want 0 matches", resNoAtEmail.Items)
	}
}

func TestSignupAutoHandleDerivationAndCollisionRetryPG(t *testing.T) {
	t.Parallel()

	var attempt atomic.Int32
	scripted := []string{"collide-user", "collide-user-aaaaaa", "collide-user-bbbbbb"}
	var useScripted atomic.Bool

	h := newIAMServiceHarness(t,
		withFakeLimiter(),
		withSettings(func(s *shared.CustomerSettings) {
			s.LocalPasswordEnabled = true
			s.OTPPepper = config.NewSecret("signup-handle-test-pepper-123456")
		}),
		withGenerateHandle(func(displayName, email string, attemptIdx int) (string, error) {
			if useScripted.Load() {
				idx := int(attempt.Add(1)) - 1
				if idx < len(scripted) {
					return scripted[idx], nil
				}
			}
			return domain.GenerateUserHandle(displayName, email, attemptIdx)
		}),
	)

	// 1. Local password signup derives a clean handle from DisplayName.
	reg1, err := h.identitySvc.RegisterWithPassword(t.Context(), public.RegisterWithPasswordInput{
		Email:       "first@example.com",
		Password:    "correct horse battery staple",
		DisplayName: "Ada Lovelace",
	})
	okResult(t, err)
	if reg1.User.Handle != "ada-lovelace" {
		t.Fatalf("reg1.User.Handle = %q, want ada-lovelace", reg1.User.Handle)
	}

	// 2. Second user with the same DisplayName collides on attempt 0 and auto-retries with random suffix.
	reg2, err := h.identitySvc.RegisterWithPassword(t.Context(), public.RegisterWithPasswordInput{
		Email:       "second@example.com",
		Password:    "correct horse battery staple",
		DisplayName: "Ada Lovelace",
	})
	okResult(t, err)
	if !strings.HasPrefix(reg2.User.Handle, "ada-lovelace-") || reg2.User.Handle == reg1.User.Handle {
		t.Fatalf("reg2.User.Handle = %q, want ada-lovelace-<suffix>", reg2.User.Handle)
	}

	// 3. Reserved email local part with empty displayName automatically receives a non-reserved suffixed handle.
	reg3, err := h.identitySvc.RegisterWithPassword(t.Context(), public.RegisterWithPasswordInput{
		Email:    "admin@example.com",
		Password: "correct horse battery staple",
	})
	okResult(t, err)
	if !strings.HasPrefix(reg3.User.Handle, "admin-") || domain.IsReservedHandle(reg3.User.Handle) {
		t.Fatalf("reg3.User.Handle = %q, want non-reserved admin-<suffix>", reg3.User.Handle)
	}

	// 4. Real PG18 23505 multi-collision retry across scripted colliding handles.
	h.seedUser(func(u *public.User) {
		u.Email = "holder1@example.com"
		u.EmailNormalized = "holder1@example.com"
		u.Handle = "collide-user"
	})
	h.seedUser(func(u *public.User) {
		u.Email = "holder2@example.com"
		u.EmailNormalized = "holder2@example.com"
		u.Handle = "collide-user-aaaaaa"
	})
	useScripted.Store(true)
	reg4, err := h.identitySvc.RegisterWithPassword(t.Context(), public.RegisterWithPasswordInput{
		Email:       "retry@example.com",
		Password:    "correct horse battery staple",
		DisplayName: "Collide User",
	})
	okResult(t, err)
	if attempt.Load() != 3 || reg4.User.Handle != "collide-user-bbbbbb" {
		t.Fatalf("collision retry = (attempts=%d, handle=%q), want (3, collide-user-bbbbbb)", attempt.Load(), reg4.User.Handle)
	}
}

func TestUserHandleIndexExplainPG(t *testing.T) {
	t.Parallel()

	dbtest.RequirePostgres(t)
	testDB := ossIAMCluster.NewDatabase(t)
	super := testDB.OpenSuperuser(t)

	// Seed 6,000 users in one set-based insert: active users with canonical handles and tombstoned users
	// with NULL handles, large enough for PostgreSQL's planner to prefer a 3-way GIN BitmapOr over Seq Scan.
	_, err := super.Exec(t.Context(), `
		INSERT INTO public.iam_users (id, email, email_normalized, display_name, handle, status, locale, created_at, updated_at)
		SELECT
			gen_random_uuid(),
			'bulk-' || lpad(g::text, 5, '0') || '@example.test',
			'bulk-' || lpad(g::text, 5, '0') || '@example.test',
			'Bulk User ' || lpad(g::text, 5, '0'),
			CASE WHEN g % 5 = 0 THEN NULL ELSE 'handle_' || lpad(g::text, 5, '0') END,
			CASE WHEN g % 5 = 0 THEN 'DELETED_TOMBSTONE' ELSE 'ACTIVE' END,
			'en-US',
			now() - (g * interval '1 second'),
			now() - (g * interval '1 second')
		FROM generate_series(0, 5999) AS g`)
	okResult(t, err)
	_, err = super.Exec(t.Context(), `VACUUM ANALYZE public.iam_users`)
	okResult(t, err)

	// Run EXPLAIN under production role_admin_ro (never superuser).
	adminRO := testDB.OpenConn(t, dbtest.RoleAdminRO)

	exactPlan := explainPlanText(t, adminRO,
		`EXPLAIN (FORMAT TEXT) SELECT id FROM public.iam_users WHERE handle = $1`,
		"handle_00501",
	)
	if !strings.Contains(exactPlan, "uq_iam_users_handle") || strings.Contains(exactPlan, "Seq Scan") {
		t.Fatalf("exact handle lookup plan did not use uq_iam_users_handle without Seq Scan:\n%s", exactPlan)
	}

	trgmPlan := explainPlanText(t, adminRO,
		`EXPLAIN (FORMAT TEXT) SELECT id FROM public.iam_users WHERE handle IS NOT NULL AND handle LIKE '%' || lower($1::text) || '%' ESCAPE '\'`,
		"dle_0050",
	)
	if !strings.Contains(trgmPlan, "idx_iam_users_handle_trgm") || strings.Contains(trgmPlan, "Seq Scan") {
		t.Fatalf("trigram handle search plan did not use idx_iam_users_handle_trgm without Seq Scan:\n%s", trgmPlan)
	}

	combinedPlan := explainPlanText(t, adminRO, `
		EXPLAIN (FORMAT TEXT)
		SELECT id FROM public.iam_users
		WHERE email_normalized LIKE '%' || lower($1::text) || '%' ESCAPE '\'
		   OR lower(display_name) LIKE '%' || lower($1::text) || '%' ESCAPE '\'
		   OR ($2::text <> '' AND handle IS NOT NULL AND handle LIKE '%' || lower($2::text) || '%' ESCAPE '\')`,
		"@dle_0050", "dle_0050",
	)
	if !strings.Contains(combinedPlan, "idx_iam_users_handle_trgm") || strings.Contains(combinedPlan, "Seq Scan") {
		t.Fatalf("combined user search plan did not use idx_iam_users_handle_trgm without Seq Scan:\n%s", combinedPlan)
	}
}

func explainPlanText(t *testing.T, conn *pgx.Conn, query string, args ...any) string {
	t.Helper()
	rows, err := conn.Query(t.Context(), query, args...)
	okResult(t, err)
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		okResult(t, rows.Scan(&line))
		lines = append(lines, line)
	}
	okResult(t, rows.Err())
	return strings.Join(lines, "\n")
}

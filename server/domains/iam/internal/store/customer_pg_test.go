package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

var iamStoreCluster = dbtest.NewManagedCluster(dbtest.ClusterSpec{
	TemplateKey: dbtest.MigrationFingerprint("oss_full", jobs.MigrateOptionsFingerprint(app.RiverMigrateOptions()), migrations.FS),
	Migrate:     migrateStoreOSSSchema,
})

func TestMain(m *testing.M) {
	os.Exit(iamStoreCluster.RunMain(m))
}

func migrateStoreOSSSchema(ctx context.Context, cfg db.MigrateConfig) error {
	if err := db.MigrateUp(ctx, cfg, migrations.FS); err != nil {
		return err
	}
	return jobs.MigrateWithConfig(ctx, cfg, app.RiverMigrateOptions())
}

func TestCustomerPostgresStore(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	pools := iamStoreCluster.NewDatabase(t).OpenRolePools(t)
	pool := pools.App
	adminWriter := pools.AdminRW
	adminReader := pools.AdminRO
	workerPool := pools.Worker

	var restricted bool
	err := raw.UnwrapGlobalReader(pool).QueryRow(ctx, `
SELECT NOT rolsuper AND NOT rolbypassrls AND rolname = 'role_app_tenant' FROM pg_roles WHERE rolname = current_user
`).Scan(&restricted)
	mustSucceed(t, err)
	if !restricted {
		t.Fatal("store test requires the real zero-BYPASSRLS tenant role")
	}

	s := New()
	at := time.Now().UTC().Truncate(time.Microsecond)
	owner, recipient := public.NewUserID(), public.NewUserID()
	tenant, otherTenant := public.NewTenantID(), public.NewTenantID()
	email := recipient.String() + "@example.test"
	issuer := public.User{ID: owner, Email: owner.String() + "@example.test", DisplayName: "Owner User", Handle: "owner-store", CreatedAt: at}
	_, err = s.InsertUserGlobal(ctx, pool, issuer)
	mustSucceed(t, err)
	user, err := s.InsertUserGlobal(ctx, pool, public.User{ID: recipient, Email: " " + recipient.String() + "@EXAMPLE.TEST ", DisplayName: "Recipient User", Handle: "recipient-store", CreatedAt: at})
	mustSucceed(t, err)
	if user.EmailNormalized != email || user.Status != public.UserActive || user.Locale != "en-US" {
		t.Fatalf("incorrect normalized email/status/locale: %+v", user)
	}
	for _, fixture := range []struct {
		tenantID public.TenantID
		userID   public.UserID
	}{{tenant, owner}, {otherTenant, recipient}} {
		mustSucceed(t, pool.WithinTenantTx(ctx, fixture.tenantID.UUID(), nil, func(ctx context.Context, tx db.Tx) error {
			_, err := s.InsertTenant(ctx, tx, public.Tenant{ID: fixture.tenantID, Slug: fixture.tenantID.String(), DisplayName: "Tenant " + fixture.tenantID.String()[:8], CreatedBy: fixture.userID, CreatedAt: at})
			if err != nil {
				return err
			}
			_, err = s.InsertTenantMember(ctx, tx, public.TenantMember{TenantID: fixture.tenantID, UserID: fixture.userID, Role: public.RoleOwner, JoinedAt: at})
			return err
		}))
	}

	t.Run("actor and digest scopes", func(t *testing.T) {
		ctx := t.Context()
		inv := public.TenantInvitation{
			ID: public.NewTenantInvitationID(), TenantID: tenant, EmailNormalized: email,
			Role: public.RoleMember, InvitedByUserID: owner, ExpiresAt: at.Add(time.Hour), CreatedAt: at,
		}
		key := public.TenantAPIKey{
			ID: uuid.NewV7(), TenantID: tenant, Name: "test key", KeyPrefix: "test", Scopes: []string{string(public.PermTenantRead)},
			Environment: public.EnvLive, CreatedByUserID: owner, CreatedAt: at,
		}
		invUUID := inv.ID.UUID()
		invDigest, keyDigest := sha256.Sum256(invUUID[:]), sha256.Sum256(key.ID[:])
		mustSucceed(t, pool.WithinTenantTx(ctx, tenant.UUID(), nil, func(ctx context.Context, tx db.Tx) error {
			if _, err := s.InsertTenantInvitation(ctx, tx, inv, invDigest[:]); err != nil {
				return err
			}
			_, err := s.CreateTenantAPIKey(ctx, tx, key, keyDigest[:])
			return err
		}))

		mustSucceed(t, pool.WithinGlobalTx(ctx, nil, func(ctx context.Context, tx db.GlobalTx) error {
			if err := db.WithActorScope(ctx, tx, owner.UUID(), func(aCtx context.Context) error {
				memberships, err := s.ListUserMemberships(aCtx, tx, ListUserMembershipsFilter{UserID: owner, Limit: 50})
				if err != nil {
					return err
				}
				if len(memberships) != 1 || memberships[0].Tenant.ID != tenant || memberships[0].Member.UserID != owner {
					return fmt.Errorf("actor did not see exactly its own joined membership: %+v", memberships)
				}
				other, err := s.ListUserMemberships(aCtx, tx, ListUserMembershipsFilter{UserID: recipient, Limit: 50})
				if err != nil || len(other) != 0 {
					return fmt.Errorf("actor scope leaked another user's membership: %v (err %w)", other, err)
				}
				pg := raw.UnwrapGlobalTx(tx)
				// Actor-derived visibility must not authorize tenant writes.
				if tag, writeErr := pg.Exec(aCtx, `UPDATE iam_tenants SET display_name = 'wrong' WHERE id = $1`, tenant.UUID()); writeErr != nil || tag.RowsAffected() != 0 {
					return fmt.Errorf("actor-only scope wrote a visible tenant: %v (err %w)", tag, writeErr)
				}
				return nil
			}); err != nil {
				return err
			}
			pg := raw.UnwrapGlobalTx(tx)
			foundKey, err := s.GetTenantAPIKeyByHash(ctx, tx, keyDigest[:])
			if err != nil || foundKey.ID != key.ID {
				return fmt.Errorf("key digest discovery returned %v (err %w)", foundKey.ID, err)
			}
			var visible int
			if scanErr := pg.QueryRow(ctx, `SELECT count(*) FROM iam_tenant_api_keys`).Scan(&visible); scanErr != nil || visible != 0 {
				return fmt.Errorf("key digest scope was not cleared after GetTenantAPIKeyByHash: %d (err %w)", visible, scanErr)
			}
			if scanErr := pg.QueryRow(ctx, `SELECT count(*) FROM iam_tenant_invitations`).Scan(&visible); scanErr != nil || visible != 0 {
				return fmt.Errorf("key scope leaked invitation rows: %d (err %w)", visible, scanErr)
			}
			foundInvite, err := s.DiscoverTenantInvitationByHash(ctx, tx, invDigest[:])
			if err != nil || foundInvite.ID != inv.ID {
				return fmt.Errorf("invitation digest discovery returned %v (err %w)", foundInvite.ID, err)
			}
			if scanErr := pg.QueryRow(ctx, `SELECT count(*) FROM iam_tenant_invitations`).Scan(&visible); scanErr != nil || visible != 0 {
				return fmt.Errorf("invitation digest scope was not cleared after DiscoverTenantInvitationByHash: %d (err %w)", visible, scanErr)
			}
			if tag, err := pg.Exec(ctx, `UPDATE iam_tenant_invitations SET status = 'REVOKED' WHERE id = $1`, inv.ID); err != nil || tag.RowsAffected() != 0 {
				return fmt.Errorf("digest-only scope wrote a visible invitation: %v (err %w)", tag, err)
			}
			return nil
		}))
		mustSucceed(t, pool.WithinTenantTx(ctx, otherTenant.UUID(), nil, func(ctx context.Context, tx db.Tx) error {
			pg := raw.UnwrapTx(tx)
			if err := s.q.SetInviteTokenSHA256(ctx, pg, invDigest[:]); err != nil {
				return err
			}
			if err := s.q.SetAPIKeySHA256(ctx, pg, keyDigest[:]); err != nil {
				return err
			}
			var visible int
			if err := pg.QueryRow(ctx, `SELECT (SELECT count(*) FROM iam_tenant_api_keys) + (SELECT count(*) FROM iam_tenant_invitations)`).Scan(&visible); err != nil || visible != 0 {
				return fmt.Errorf("digest scope widened an explicit tenant scope: %d (err %w)", visible, err)
			}
			return nil
		}))
		mustSucceed(t, pool.WithinGlobalTx(ctx, nil, func(ctx context.Context, tx db.GlobalTx) error {
			var visible int
			err := raw.UnwrapGlobalTx(tx).QueryRow(ctx, `SELECT (SELECT count(*) FROM iam_tenant_api_keys)
+ (SELECT count(*) FROM iam_tenant_invitations) + (SELECT count(*) FROM iam_tenant_members)`).Scan(&visible)
			if err != nil || visible != 0 {
				return fmt.Errorf("transaction-local scope escaped: %d (err %w)", visible, err)
			}
			return nil
		}))
		mustSucceed(t, pool.WithinTenantTx(ctx, tenant.UUID(), nil, func(ctx context.Context, tx db.Tx) error {
			if _, err := s.GetTenantInvitationForUpdate(ctx, tx, tenant, invDigest[:]); err != nil {
				return err
			}
			_, respErr := s.RespondTenantInvitation(ctx, tx, tenant, inv.ID, owner, at, true)
			_ = apperrtest.RequireCode(t, respErr, public.CodeTenantInvitationNotFound)
			res, err := s.RespondTenantInvitation(ctx, tx, tenant, inv.ID, recipient, at, true)
			if err != nil || res.AcceptedByUserID == nil || *res.AcceptedByUserID != recipient || res.Status != public.TenantInvitationAccepted {
				return fmt.Errorf("targeted recipient could not accept: %+v (err %w)", res, err)
			}
			// Verify filtered paginated tenant queries under FORCE RLS.
			members, err := s.ListTenantMembersPaginated(ctx, tx, ListTenantMembersFilter{
				TenantID: tenant,
				Roles:    []string{string(public.RoleOwner)},
				Limit:    10,
			})
			if err != nil || len(members) != 1 || members[0].UserID != owner {
				return fmt.Errorf("ListTenantMembersPaginated failed: %+v (err %w)", members, err)
			}
			invs, err := s.ListTenantInvitations(ctx, tx, ListTenantInvitationsFilter{
				TenantID: tenant,
				Statuses: []string{string(public.TenantInvitationAccepted)},
				Limit:    10,
			})
			if err != nil || len(invs) != 1 || invs[0].ID != inv.ID {
				return fmt.Errorf("ListTenantInvitations failed: %+v (err %w)", invs, err)
			}
			keys, err := s.ListTenantAPIKeys(ctx, tx, ListTenantAPIKeysFilter{
				TenantID: tenant,
				Statuses: []string{"ACTIVE"},
				Now:      at,
				Limit:    10,
			})
			if err != nil || len(keys) != 1 || keys[0].ID != key.ID {
				return fmt.Errorf("ListTenantAPIKeys failed: %+v (err %w)", keys, err)
			}
			return nil
		}))
		assertSingleRotation(t, func(ctx context.Context, rotation CredentialRotation) error {
			return pool.WithinTenantTx(ctx, tenant.UUID(), nil, func(ctx context.Context, tx db.Tx) error {
				next, oldDigest, err := s.RotateTenantAPIKey(ctx, tx, tenant, key.ID, owner, rotation)
				if err == nil && (!bytes.Equal(oldDigest, keyDigest[:]) || next.RotatedFromID == nil || *next.RotatedFromID != key.ID || next.TenantID != tenant) {
					return errors.New("tenant key rotation lost predecessor digest, linkage, or ownership")
				}
				return err
			})
		}, at)
	})

	t.Run("global credentials and admission", func(t *testing.T) {
		ctx := t.Context()
		pat := public.PersonalAccessToken{
			ID: uuid.NewV7(), UserID: owner, Name: "test PAT", TokenPrefix: "test", Scopes: []string{string(authctx.SelfRead)},
			Environment: public.EnvLive, CreatedAt: at, ExpiresAt: at.Add(time.Hour), ScopedTenantID: new(public.NewTenantID()),
		}
		patDigest := sha256.Sum256(pat.ID[:])
		_, err := s.CreatePAT(ctx, pool, pat, patDigest[:])
		mustSucceed(t, err) // deliberately scoped to a UUID with no corresponding tenant
		listedPATs, err := s.ListPATs(ctx, pool, ListPATsFilter{
			UserID:   owner,
			Statuses: []string{"ACTIVE"},
			Now:      at,
			Limit:    10,
		})
		mustSucceed(t, err)
		if len(listedPATs) != 1 || listedPATs[0].ID != pat.ID {
			t.Fatalf("ListPATs failed: %+v", listedPATs)
		}
		_, revokeErr := s.RevokePAT(ctx, pool, recipient, pat.ID, at)
		_ = apperrtest.RequireError(t, revokeErr, apperr.KindNotFound, public.CodeKeyNotFound)
		assertSingleRotation(t, func(ctx context.Context, rotation CredentialRotation) error {
			return pool.WithinGlobalTx(ctx, nil, func(ctx context.Context, tx db.GlobalTx) error {
				next, oldDigest, rotErr := s.RotatePAT(ctx, tx, owner, pat.ID, rotation)
				if rotErr == nil && (!bytes.Equal(oldDigest, patDigest[:]) || next.ScopedTenantID == nil || *next.ScopedTenantID != *pat.ScopedTenantID || next.UserID != owner) {
					return errors.New("PAT rotation lost predecessor digest, scope, or ownership")
				}
				return rotErr
			})
		}, at)

		session := public.Session{ID: uuid.NewV7(), UserID: owner, CreatedAt: at, ExpiresAt: at.Add(time.Hour), AAL: "AAL1"}
		sessionDigest := sha256.Sum256(session.ID[:])
		_, err = s.CreateSession(ctx, pool, session, sessionDigest[:])
		mustSucceed(t, err)
		_, revokeErr = s.RevokeSession(ctx, pool, recipient, session.ID, at)
		_ = apperrtest.RequireError(t, revokeErr, apperr.KindNotFound, public.CodeSessionNotFound)
		digest, err := s.RevokeSession(ctx, pool, owner, session.ID, at)
		mustSucceed(t, err)
		if !bytes.Equal(digest, sessionDigest[:]) {
			t.Fatal("revocation did not return the session digest")
		}

		otp := domain.OTPChallengeRecord{
			ID: uuid.NewV7(), EmailNormalized: email, Purpose: "LOGIN", CodeHMAC: []byte{1},
			CreatedAt: at, ExpiresAt: at.Add(time.Minute), MaxAttempts: 1,
		}
		mustSucceed(t, s.CreateOTPChallenge(ctx, pool, otp))
		mustSucceed(t, pool.WithinGlobalTx(ctx, nil, func(ctx context.Context, tx db.GlobalTx) error {
			if _, lockErr := s.GetOTPChallengeForUpdate(ctx, tx, otp.ID); lockErr != nil {
				return lockErr
			}
			if changed, attemptErr := s.AttemptOrConsumeOTPChallenge(ctx, tx, otp.ID, at, false); attemptErr != nil || !changed {
				return fmt.Errorf("failed attempt was not recorded: %w", attemptErr)
			}
			if changed, attemptErr := s.AttemptOrConsumeOTPChallenge(ctx, tx, otp.ID, at, true); attemptErr != nil || changed {
				return fmt.Errorf("attempt budget did not protect exhausted OTP: %w", attemptErr)
			}
			return nil
		}))
	})

	t.Run("tenant profile, email change cancel, global batch reads, and cleanup", func(t *testing.T) {
		ctx := t.Context()

		// UpdateTenantProfile updates display_name/slug and maps unique slug conflict to CodeTenantSlugTaken.
		mustSucceed(t, pool.WithinTenantTx(ctx, tenant.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
			updated, updErr := s.UpdateTenantProfile(txCtx, tx, tenant, "Updated Tenant", "updated-slug-"+tenant.String()[3:11], at.Add(time.Minute))
			if updErr != nil || updated.DisplayName != "Updated Tenant" {
				return fmt.Errorf("UpdateTenantProfile failed: tenant=%+v err=%w", updated, updErr)
			}
			return nil
		}))
		conflictErr := pool.WithinTenantTx(ctx, tenant.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
			_, updErr := s.UpdateTenantProfile(txCtx, tx, tenant, "Clash", otherTenant.String(), at.Add(2*time.Minute))
			return updErr
		})
		_ = apperrtest.RequireError(t, conflictErr, apperr.KindConflict, public.CodeTenantSlugTaken)

		// GetPendingEmailChangeByUser returns active unexpired row, false past expiry, and CancelEmailChange transitions to CANCELED.
		_, found, err := s.GetPendingEmailChangeByUser(ctx, pool, owner, at)
		mustSucceed(t, err)
		if found {
			t.Fatal("expected no pending email change before insert")
		}
		changeID := uuid.NewV7()
		cancelDigest := sha256.Sum256(changeID[:])
		liveSess := public.Session{ID: uuid.NewV7(), UserID: owner, CreatedAt: at, ExpiresAt: at.Add(time.Hour), AAL: "AAL1"}
		liveSessDigest := sha256.Sum256(liveSess.ID[:])
		_, err = s.CreateSession(ctx, pool, liveSess, liveSessDigest[:])
		mustSucceed(t, err)
		emailChange := domain.EmailChangeRecord{
			RequestID:    changeID,
			ExpiresAt:    at.Add(20 * time.Minute),
			UserID:       owner,
			OldEmail:     issuer.Email,
			NewEmail:     "new-" + owner.String() + "@example.test",
			NewCodeHMAC:  []byte{3, 4},
			CancelDigest: cancelDigest[:],
			CreatedAt:    at,
		}
		mustSucceed(t, pool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
			return s.InsertEmailChange(txCtx, tx, emailChange)
		}))
		pending, found, err := s.GetPendingEmailChangeByUser(ctx, pool, owner, at.Add(time.Minute))
		mustSucceed(t, err)
		if !found || pending.RequestID != changeID || pending.NewEmail != emailChange.NewEmail {
			t.Fatalf("unexpected GetPendingEmailChangeByUser result: found=%v pending=%+v", found, pending)
		}
		_, foundAfterExpiry, err := s.GetPendingEmailChangeByUser(ctx, pool, owner, at.Add(21*time.Minute))
		mustSucceed(t, err)
		if foundAfterExpiry {
			t.Fatal("expected expired email change not to be returned")
		}
		var canceledDigests [][]byte
		mustSucceed(t, pool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
			locked, lockErr := s.LockEmailChange(txCtx, tx, owner, changeID)
			if lockErr != nil {
				return lockErr
			}
			var cancelErr error
			canceledDigests, cancelErr = s.CancelEmailChange(txCtx, tx, locked, at.Add(2*time.Minute))
			if cancelErr != nil {
				return cancelErr
			}
			reloaded, reloadErr := s.LockEmailChange(txCtx, tx, owner, changeID)
			if reloadErr != nil {
				return reloadErr
			}
			if reloaded.Status != domain.EmailChangeStatusCanceled {
				return fmt.Errorf("expected CANCELED status after CancelEmailChange, got %q", reloaded.Status)
			}
			return nil
		}))
		if len(canceledDigests) == 0 {
			t.Fatal("CancelEmailChange did not revoke active customer sessions")
		}

		if adminWriter != nil && adminReader != nil {
			batchTenants, err := s.ListTenantsByIDs(ctx, adminReader, []public.TenantID{tenant, otherTenant})
			mustSucceed(t, err)
			if len(batchTenants) != 2 {
				t.Fatalf("ListTenantsByIDs returned %d tenants, want 2", len(batchTenants))
			}
			tenantsPage, err := s.SearchTenantsDirectory(ctx, adminReader, "updated tenant", nil, 10)
			mustSucceed(t, err)
			if len(tenantsPage) != 1 || tenantsPage[0].ID != tenant {
				t.Fatalf("SearchTenantsDirectory returned %+v", tenantsPage)
			}
			secEvtID := uuid.NewV7()
			mustSucceed(t, s.InsertAuthSecurityEvent(ctx, adminWriter, domain.AuthSecurityEvent{
				ID: secEvtID, OccurredAt: at, ActorType: "SYSTEM",
				Action: "iam.user.suspend", TargetType: "USER", TargetID: owner.String(), Outcome: "success",
			}))
		}

		if workerPool != nil {
			// PurgeExpiredOperationalStateBatch purges expired rows on role_worker.
			expiredOTP := domain.OTPChallengeRecord{
				ID: uuid.NewV7(), EmailNormalized: "expired@example.test", Purpose: "LOGIN", CodeHMAC: []byte{9},
				CreatedAt: at.Add(-2 * time.Hour), ExpiresAt: at.Add(-time.Hour), MaxAttempts: 3,
			}
			mustSucceed(t, s.CreateOTPChallenge(ctx, pool, expiredOTP))
			deleted, err := s.PurgeExpiredOperationalStateBatch(ctx, workerPool, at.Add(2*time.Hour), 100)
			mustSucceed(t, err)
			if deleted < 1 {
				t.Fatalf("PurgeExpiredOperationalStateBatch deleted %d rows, want >= 1", deleted)
			}
		}
	})

	t.Run("session sliding renewal constraints and role grants", func(t *testing.T) {
		ctx := t.Context()

		sessID := uuid.NewV7()
		sessDigest := sha256.Sum256(sessID[:])
		otherDigest := sha256.Sum256([]byte("rotated-session-digest"))
		initExp := at.Add(24 * time.Hour)
		absExp := at.Add(72 * time.Hour)
		created, err := s.CreateSession(ctx, pool, public.Session{
			ID:                sessID,
			UserID:            owner,
			CreatedAt:         at,
			LastSeenAt:        at,
			ExpiresAt:         initExp,
			AbsoluteExpiresAt: absExp,
			AAL:               "AAL1",
		}, sessDigest[:])
		mustSucceed(t, err)
		if !created.ExpiresAt.Equal(initExp) || !created.AbsoluteExpiresAt.Equal(absExp) {
			t.Fatalf("CreateSession returned expires=%v abs=%v, want %v/%v", created.ExpiresAt, created.AbsoluteExpiresAt, initExp, absExp)
		}

		resolved, err := s.ResolveSession(ctx, pool, sessDigest[:])
		mustSucceed(t, err)
		if !resolved.ExpiresAt.Equal(initExp) || !resolved.AbsoluteExpiresAt.Equal(absExp) {
			t.Fatalf("ResolveSession returned expires=%v abs=%v, want %v/%v", resolved.ExpiresAt, resolved.AbsoluteExpiresAt, initExp, absExp)
		}

		// 1. Wrong/rotated token_sha256 fails the CAS predicate without updating expires_at.
		const idle24h = 24 * time.Hour
		const step6h = 6 * time.Hour
		t1 := at.Add(8 * time.Hour)
		target1 := t1.Add(idle24h)
		cutoff1 := target1.Add(-step6h)
		if gotExp, renewed, renewErr := s.RenewSession(ctx, pool, owner, sessID, otherDigest[:], t1, cutoff1, target1); renewErr != nil || renewed || !gotExp.IsZero() {
			t.Fatalf("RenewSession with wrong digest = (%v, %v, %v), want (zero, false, nil)", gotExp, renewed, renewErr)
		}

		// 2. Atomic sliding renewal advances expires_at and last_seen_at once; a concurrent SPA request
		// arriving 10ms later with a slightly larger target hits 0 rows because expires_at > renewal_cutoff.
		newExp, renewed, err := s.RenewSession(ctx, pool, owner, sessID, sessDigest[:], t1, cutoff1, target1)
		mustSucceed(t, err)
		if !renewed || !newExp.Equal(target1) {
			t.Fatalf("RenewSession(1) = (%v, %v), want (%v, true)", newExp, renewed, target1)
		}
		tConcurrent := t1.Add(10 * time.Millisecond)
		targetConcurrent := tConcurrent.Add(idle24h)
		cutoffConcurrent := targetConcurrent.Add(-step6h)
		if gotExp, burstRenewed, burstErr := s.RenewSession(ctx, pool, owner, sessID, sessDigest[:], tConcurrent, cutoffConcurrent, targetConcurrent); burstErr != nil || burstRenewed || !gotExp.IsZero() {
			t.Fatalf("concurrent burst RenewSession(+10ms) = (%v, %v, %v), want (zero, false, nil)", gotExp, burstRenewed, burstErr)
		}
		afterBurst, err := s.ResolveSession(ctx, pool, sessDigest[:])
		mustSucceed(t, err)
		if !afterBurst.ExpiresAt.Equal(target1) {
			t.Fatalf("concurrent burst mutated expires_at from %v to %v", target1, afterBurst.ExpiresAt)
		}

		// 3. Target past absolute_expires_at clamps cleanly to absolute_expires_at, then stops permanently.
		// Also verify an already-expired timestamp (at + 60h > current expires_at at + 32h) cannot renew.
		if _, expRenewed, expErr := s.RenewSession(ctx, pool, owner, sessID, sessDigest[:], at.Add(60*time.Hour), at.Add(78*time.Hour), at.Add(84*time.Hour)); expErr != nil || expRenewed {
			t.Fatalf("expired RenewSession = (%v, %v), want (false, nil)", expRenewed, expErr)
		}
		// Advance session near the absolute cap (expires_at = absExp - 4h) and verify tail clamp runs once and stops.
		tNearCap := at.Add(20 * time.Hour)
		if _, capRenewed, capErr := s.RenewSession(ctx, pool, owner, sessID, sessDigest[:], tNearCap, tNearCap.Add(idle24h-step6h), tNearCap.Add(idle24h)); capErr != nil || !capRenewed {
			t.Fatalf("mid-window advance RenewSession = (%v, %v), want (true, nil)", capRenewed, capErr)
		}
		// Now expires_at = at + 44h; advance with idle=36h (step=9h) at tTail = at + 40h so desired = at + 76h > absExp (at + 72h), cutoff = at + 67h >= expires_at.
		tTail := at.Add(40 * time.Hour)
		clampedExp, renewed, err := s.RenewSession(ctx, pool, owner, sessID, sessDigest[:], tTail, at.Add(67*time.Hour), at.Add(76*time.Hour))
		mustSucceed(t, err)
		if !renewed || !clampedExp.Equal(absExp) {
			t.Fatalf("clamped RenewSession = (%v, %v), want (%v, true)", clampedExp, renewed, absExp)
		}
		if _, againRenewed, againErr := s.RenewSession(ctx, pool, owner, sessID, sessDigest[:], tTail.Add(time.Hour), at.Add(68*time.Hour), at.Add(77*time.Hour)); againErr != nil || againRenewed {
			t.Fatalf("post-clamp RenewSession = (%v, %v), want (false, nil)", againRenewed, againErr)
		}

		// 4. Revoked session cannot be renewed.
		revSessID := uuid.NewV7()
		revDigest := sha256.Sum256(revSessID[:])
		_, err = s.CreateSession(ctx, pool, public.Session{
			ID: revSessID, UserID: owner, CreatedAt: at, LastSeenAt: at,
			ExpiresAt: at.Add(24 * time.Hour), AbsoluteExpiresAt: at.Add(72 * time.Hour), AAL: "AAL1",
		}, revDigest[:])
		mustSucceed(t, err)
		_, err = s.RevokeSession(ctx, pool, owner, revSessID, at.Add(time.Minute))
		mustSucceed(t, err)
		if _, revRenewed, revErr := s.RenewSession(ctx, pool, owner, revSessID, revDigest[:], at.Add(2*time.Minute), at.Add(42*time.Hour), at.Add(48*time.Hour)); revErr != nil || revRenewed {
			t.Fatalf("revoked RenewSession = (%v, %v), want (false, nil)", revRenewed, revErr)
		}

		// 5. CHECK (expires_at <= absolute_expires_at) rejects invalid bounds with SQLSTATE 23514.
		badCheckDigest := sha256.Sum256([]byte("bad-check-bounds"))
		_, checkErr := raw.UnwrapGlobalReader(pool).Exec(ctx, `
			INSERT INTO public.iam_sessions (id, user_id, token_sha256, user_agent_summary, ip_masked, created_at, last_seen_at, expires_at, absolute_expires_at, aal)
			VALUES ($1, $2, $3, 'test', '127.0.0.1', $4, $4, $5, $6, 'AAL1')`,
			uuid.NewV7(), owner.UUID(), badCheckDigest[:], at, at.Add(48*time.Hour), at.Add(24*time.Hour),
		)
		assertPGSQLState(t, checkErr, "23514", "CHECK expires_at <= absolute_expires_at")

		// 6. Negative column privilege checks: role_app_tenant cannot update created_at or absolute_expires_at.
		_, createdPrivErr := raw.UnwrapGlobalReader(pool).Exec(ctx, `UPDATE public.iam_sessions SET created_at = $1 WHERE id = $2`, at.Add(time.Hour), sessID)
		assertPGSQLState(t, createdPrivErr, "42501", "role_app_tenant UPDATE created_at")

		_, absPrivErr := raw.UnwrapGlobalReader(pool).Exec(ctx, `UPDATE public.iam_sessions SET absolute_expires_at = $1 WHERE id = $2`, absExp.Add(time.Hour), sessID)
		assertPGSQLState(t, absPrivErr, "42501", "role_app_tenant UPDATE absolute_expires_at")

		// 7. Negative column privilege checks: role_admin_rw cannot update expires_at or absolute_expires_at.
		if adminWriter != nil {
			_, adminExpErr := raw.UnwrapGlobalReader(adminWriter).Exec(ctx, `UPDATE public.iam_sessions SET expires_at = $1 WHERE id = $2`, absExp, sessID)
			assertPGSQLState(t, adminExpErr, "42501", "role_admin_rw UPDATE expires_at")

			_, adminAbsErr := raw.UnwrapGlobalReader(adminWriter).Exec(ctx, `UPDATE public.iam_sessions SET absolute_expires_at = $1 WHERE id = $2`, absExp.Add(time.Hour), sessID)
			assertPGSQLState(t, adminAbsErr, "42501", "role_admin_rw UPDATE absolute_expires_at")
		}
	})
}

func assertPGSQLState(t *testing.T, err error, wantCode, label string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected PostgreSQL error %s, got nil", label, wantCode)
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok || pgErr.Code != wantCode {
		t.Fatalf("%s: got error %v, want PostgreSQL SQLSTATE %s", label, err, wantCode)
	}
}

func assertSingleRotation(t *testing.T, rotate func(context.Context, CredentialRotation) error, at time.Time) {
	t.Helper()
	start, results := make(chan struct{}), make(chan error, 2)
	ctx := t.Context()
	for range 2 {
		go func() {
			id := uuid.NewV7()
			digest := sha256.Sum256(id[:])
			<-start
			results <- rotate(ctx, CredentialRotation{NewID: id, Prefix: "rotated", TokenSHA256: digest[:], At: at, GraceEndsAt: at.Add(time.Minute)})
		}()
	}
	close(start)
	first, second := <-results, <-results
	if second == nil {
		first, second = second, first
	}
	if first != nil {
		t.Fatalf("expected one successful rotation, got %v and %v", first, second)
	}
	_ = apperrtest.RequireCode(t, second, public.CodeKeyNotRotatable)
}

func mustSucceed(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

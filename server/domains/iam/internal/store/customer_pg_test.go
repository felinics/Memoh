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

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

func migrateStoreOSSSchema(ctx context.Context, cfg db.MigrateConfig) error {
	if err := db.MigrateUp(ctx, cfg, migrations.FS); err != nil {
		return err
	}
	return jobs.MigrateWithConfig(ctx, cfg, app.RiverMigrateOptions())
}

func openRolePool(t *testing.T, dsn string) *db.Pool {
	t.Helper()
	cfg := db.DefaultPoolConfig()
	cfg.DSN = config.NewSecret(dsn)
	cfg.MinConns, cfg.MaxConns = 0, 2
	pool, err := db.Open(t.Context(), cfg)
	mustSucceed(t, err)
	t.Cleanup(pool.Close)
	return pool
}

func TestCustomerPostgresStore(t *testing.T) {
	dsn := os.Getenv("MEMOH_IAM_STORE_TEST_DSN")
	adminRWDSN := os.Getenv("MEMOH_IAM_ADMIN_RW_TEST_DSN")
	adminRODSN := os.Getenv("MEMOH_IAM_ADMIN_RO_TEST_DSN")
	workerDSN := os.Getenv("MEMOH_IAM_WORKER_TEST_DSN")

	ctx := t.Context()
	var pool, adminWriter, adminReader, workerPool *db.Pool
	if dsn == "" {
		dbtest.RequirePostgres(t)
		cluster := dbtest.StartCluster(t, dbtest.ClusterSpec{
			Migrate: migrateStoreOSSSchema,
		})
		pools := cluster.NewDatabase(t).OpenRolePools(t)
		pool = pools.App
		adminWriter = pools.AdminRW
		adminReader = pools.AdminRO
		workerPool = pools.Worker
	} else {
		pool = openRolePool(t, dsn)
		if adminRWDSN != "" {
			adminWriter = openRolePool(t, adminRWDSN)
		}
		if adminRODSN != "" {
			adminReader = openRolePool(t, adminRODSN)
		}
		if workerDSN != "" {
			workerPool = openRolePool(t, workerDSN)
		}
	}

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
	issuer := public.User{ID: owner, Email: owner.String() + "@example.test", DisplayName: "Owner User", CreatedAt: at}
	_, err = s.InsertUserGlobal(ctx, pool, issuer)
	mustSucceed(t, err)
	user, err := s.InsertUserGlobal(ctx, pool, public.User{ID: recipient, Email: " " + recipient.String() + "@EXAMPLE.TEST ", DisplayName: "Recipient User", CreatedAt: at})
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
				memberships, err := s.ListUserMemberships(aCtx, tx, ports.ListUserMembershipsFilter{UserID: owner, Limit: 50})
				if err != nil {
					return err
				}
				if len(memberships) != 1 || memberships[0].Tenant.ID != tenant || memberships[0].Member.UserID != owner {
					return fmt.Errorf("actor did not see exactly its own joined membership: %+v", memberships)
				}
				other, err := s.ListUserMemberships(aCtx, tx, ports.ListUserMembershipsFilter{UserID: recipient, Limit: 50})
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
			members, err := s.ListTenantMembersPaginated(ctx, tx, ports.ListTenantMembersFilter{
				TenantID: tenant,
				Roles:    []string{string(public.RoleOwner)},
				Limit:    10,
			})
			if err != nil || len(members) != 1 || members[0].UserID != owner {
				return fmt.Errorf("ListTenantMembersPaginated failed: %+v (err %w)", members, err)
			}
			invs, err := s.ListTenantInvitations(ctx, tx, ports.ListTenantInvitationsFilter{
				TenantID: tenant,
				Statuses: []string{string(public.TenantInvitationAccepted)},
				Limit:    10,
			})
			if err != nil || len(invs) != 1 || invs[0].ID != inv.ID {
				return fmt.Errorf("ListTenantInvitations failed: %+v (err %w)", invs, err)
			}
			keys, err := s.ListTenantAPIKeys(ctx, tx, ports.ListTenantAPIKeysFilter{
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
		assertSingleRotation(t, func(ctx context.Context, rotation ports.CredentialRotation) error {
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
		listedPATs, err := s.ListPATs(ctx, pool, ports.ListPATsFilter{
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
		assertSingleRotation(t, func(ctx context.Context, rotation ports.CredentialRotation) error {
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
			mustSucceed(t, s.InsertAuthSecurityEvent(ctx, adminWriter, ports.AuthSecurityEvent{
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
}

func assertSingleRotation(t *testing.T, rotate func(context.Context, ports.CredentialRotation) error, at time.Time) {
	t.Helper()
	start, results := make(chan struct{}), make(chan error, 2)
	ctx := t.Context()
	for range 2 {
		go func() {
			id := uuid.NewV7()
			digest := sha256.Sum256(id[:])
			<-start
			results <- rotate(ctx, ports.CredentialRotation{NewID: id, Prefix: "rotated", TokenSHA256: digest[:], At: at, GraceEndsAt: at.Add(time.Minute)})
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

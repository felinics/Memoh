package store

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

func TestOSSIAMPrivateGUCResetAndActorPreservationPostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	pools := iamStoreCluster.NewDatabase(t).OpenRolePools(t)
	ctx := t.Context()
	s := New()
	at := time.Now().UTC().Truncate(time.Microsecond)

	ownerID := public.NewUserID()
	victimID := public.NewUserID()
	outerActorID := uuid.NewV7()
	tenantID := public.NewTenantID()

	_, err := s.InsertUserGlobal(ctx, pools.App, public.User{
		ID:          ownerID,
		Email:       ownerID.String() + "@example.test",
		DisplayName: "Owner",
		Handle:      "owner-guc",
		CreatedAt:   at,
	})
	mustSucceed(t, err)
	victimUser, err := s.InsertUserGlobal(ctx, pools.App, public.User{
		ID:          victimID,
		Email:       victimID.String() + "@example.test",
		DisplayName: "Victim",
		Handle:      "victim-guc",
		CreatedAt:   at,
	})
	mustSucceed(t, err)

	invDigest := sha256.Sum256([]byte("oss-guc-reset-invite-token"))
	keyDigest := sha256.Sum256([]byte("oss-guc-reset-api-key"))
	missingDigest := sha256.Sum256([]byte("oss-guc-reset-missing-token"))

	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantID.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
		if _, err := s.InsertTenant(txCtx, tx, public.Tenant{
			ID:          tenantID,
			Slug:        "guc-" + tenantID.String()[:8],
			DisplayName: "GUC Test Tenant",
			CreatedBy:   ownerID,
			CreatedAt:   at,
		}); err != nil {
			return err
		}
		if _, err := s.InsertTenantMember(txCtx, tx, public.TenantMember{
			TenantID: tenantID,
			UserID:   ownerID,
			Role:     public.RoleOwner,
			JoinedAt: at,
		}); err != nil {
			return err
		}
		if _, err := s.InsertTenantInvitation(txCtx, tx, public.TenantInvitation{
			ID:              public.NewTenantInvitationID(),
			TenantID:        tenantID,
			EmailNormalized: victimUser.EmailNormalized,
			Role:            public.RoleMember,
			InvitedByUserID: ownerID,
			ExpiresAt:       at.Add(time.Hour),
			CreatedAt:       at,
		}, invDigest[:]); err != nil {
			return err
		}
		exp := at.Add(time.Hour)
		_, err := s.CreateTenantAPIKey(txCtx, tx, public.TenantAPIKey{
			ID:              uuid.NewV7(),
			TenantID:        tenantID,
			Name:            "guc-reset-key",
			KeyPrefix:       "mk_live_guc",
			Scopes:          []string{"read"},
			Environment:     "live",
			CreatedByUserID: ownerID,
			ExpiresAt:       &exp,
			CreatedAt:       at,
		}, keyDigest[:])
		return err
	}))

	nativeSessDigest := sha256.Sum256([]byte("oss-guc-reset-native-session"))
	nativeTicketDigest := sha256.Sum256([]byte("oss-guc-reset-native-ticket"))
	nativeSessID := uuid.NewV4()
	mustSucceed(t, pools.App.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		if _, createErr := s.CreateNativeSession(
			txCtx, tx, nativeSessID, ownerID, nativeSessDigest[:], "memoh/1.0", "198.51.100.0/24",
			&tenantID, at, at.Add(time.Hour), at.Add(24*time.Hour),
		); createErr != nil {
			return createErr
		}
		return s.InsertNativeTicket(txCtx, tx, domain.NativeTicketRecord{
			ID:                uuid.NewV7(),
			TokenSHA256:       nativeTicketDigest[:],
			SessionID:         nativeSessID,
			UserID:            ownerID,
			TenantID:          &tenantID,
			Audience:          public.NativeTicketAudienceAPI,
			ContextGeneration: 1,
			ExpiresAt:         at.Add(5 * time.Minute),
			CreatedAt:         at,
		})
	}))

	readSetting := func(qCtx context.Context, r db.GlobalReader, name string) string {
		t.Helper()
		var val *string
		if scanErr := raw.UnwrapGlobalReader(r).QueryRow(qCtx, "SELECT current_setting($1, true)", name).Scan(&val); scanErr != nil {
			t.Fatalf("read %s: %v", name, scanErr)
		}
		if val == nil {
			return ""
		}
		return *val
	}

	// 1. DiscoverTenantInvitationByHash and GetTenantAPIKeyByHash clear GUCs on both hit and miss paths.
	mustSucceed(t, pools.App.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		foundInv, err := s.DiscoverTenantInvitationByHash(txCtx, tx, invDigest[:])
		mustSucceed(t, err)
		if foundInv.TenantID != tenantID {
			t.Fatalf("discovered invitation tenant = %s, want %s", foundInv.TenantID, tenantID)
		}
		if got := readSetting(txCtx, tx, gucInviteTokenSHA256); got != "" {
			t.Fatalf("app.invite_token_sha256 leaked after hit: %q", got)
		}

		_, missInvErr := s.DiscoverTenantInvitationByHash(txCtx, tx, missingDigest[:])
		_ = apperrtest.RequireError(t, missInvErr, apperr.KindNotFound, public.CodeTenantInvitationNotFound)
		if got := readSetting(txCtx, tx, gucInviteTokenSHA256); got != "" {
			t.Fatalf("app.invite_token_sha256 leaked after miss: %q", got)
		}

		foundKey, err := s.GetTenantAPIKeyByHash(txCtx, tx, keyDigest[:])
		mustSucceed(t, err)
		if foundKey.TenantID != tenantID {
			t.Fatalf("resolved API key tenant = %s, want %s", foundKey.TenantID, tenantID)
		}
		if got := readSetting(txCtx, tx, gucTenantKeyDigest); got != "" {
			t.Fatalf("app.api_key_sha256 leaked after hit: %q", got)
		}

		_, missKeyErr := s.GetTenantAPIKeyByHash(txCtx, tx, missingDigest[:])
		_ = apperrtest.RequireError(t, missKeyErr, apperr.KindNotFound, public.CodeKeyNotFound)
		if got := readSetting(txCtx, tx, gucTenantKeyDigest); got != "" {
			t.Fatalf("app.api_key_sha256 leaked after miss: %q", got)
		}

		foundTicket, err := s.ResolveNativeTicketByHash(txCtx, tx, nativeTicketDigest[:])
		mustSucceed(t, err)
		if foundTicket.SessionID != nativeSessID {
			t.Fatalf("resolved native ticket session = %s, want %s", foundTicket.SessionID, nativeSessID)
		}
		if got := readSetting(txCtx, tx, gucNativeTicketDigest); got != "" {
			t.Fatalf("app.native_ticket_sha256 leaked after hit: %q", got)
		}

		_, missTicketErr := s.ResolveNativeTicketByHash(txCtx, tx, missingDigest[:])
		_ = apperrtest.RequireError(t, missTicketErr, apperr.KindNotFound, public.CodeSessionNotFound)
		if got := readSetting(txCtx, tx, gucNativeTicketDigest); got != "" {
			t.Fatalf("app.native_ticket_sha256 leaked after miss: %q", got)
		}
		return nil
	}))

	// 2. TombstoneCustomer preserves caller's outer app.actor_id and clears app.iam_erasure_email.
	mustSucceed(t, pools.App.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return db.WithActorScope(txCtx, tx, outerActorID, func(actorCtx context.Context) error {
			mustSucceed(t, s.TombstoneCustomer(actorCtx, tx, victimUser, at.Add(time.Minute)))
			if got := readSetting(actorCtx, tx, "app.actor_id"); got != outerActorID.String() {
				t.Fatalf("app.actor_id after TombstoneCustomer = %q, want %s", got, outerActorID)
			}
			if got := readSetting(actorCtx, tx, gucIAMErasureEmail); got != "" {
				t.Fatalf("app.iam_erasure_email leaked after TombstoneCustomer: %q", got)
			}
			return nil
		})
	}))
}

package domain_test

import (
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestUserAggregateLifecycleAndAntiLockout(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	uid := public.NewUserID()

	user, evt, err := domain.NewUser(uid, "  Alice@Example.COM ", "Alice", "@Alice", "en-US", now)
	if err != nil {
		t.Fatalf("NewUser failed: %v", err)
	}
	if user.Record.EmailNormalized != "alice@example.com" || user.Record.Handle != "alice" || evt.UserID != uid.UUID() {
		t.Fatalf("unexpected user/event: user=%+v evt=%+v", user.Record, evt)
	}

	if _, _, badErr := domain.NewUser(uid, "not-an-email", "Alice", "alice", "en-US", now); badErr == nil {
		t.Fatal("expected invalid email to fail")
	}
	_, _, blankHandleErr := domain.NewUser(uid, "alice@example.com", "Alice", "  ", "en-US", now)
	_ = apperrtest.RequireViolation(t, blankHandleErr, "handle", apperr.ViolationRequired)

	// UpdateProfile rejects empty or control-char names, updates valid ones, and normalizes handles.
	badName := "bad\nname"
	_ = apperrtest.RequireError(t, user.UpdateProfile(&badName, nil, nil, now.Add(time.Minute)), apperr.KindInvalidInput, public.CodeInvalidInput)
	emptyName := "   "
	_ = apperrtest.RequireError(t, user.UpdateProfile(&emptyName, nil, nil, now.Add(time.Minute)), apperr.KindInvalidInput, public.CodeInvalidInput)
	reservedHandle := "admin"
	_ = apperrtest.RequireError(t, user.UpdateProfile(nil, nil, &reservedHandle, now.Add(time.Minute)), apperr.KindInvalidInput, public.CodeHandleReserved)

	newName := "Alice Lovelace"
	newLoc := "zh-CN"
	newHandle := "@Alice_Lovelace"
	if updateErr := user.UpdateProfile(&newName, &newLoc, &newHandle, now.Add(2*time.Minute)); updateErr != nil {
		t.Fatalf("UpdateProfile failed: %v", updateErr)
	}
	if user.Record.DisplayName != "Alice Lovelace" || user.Record.Locale != "zh-CN" || user.Record.Handle != "alice_lovelace" {
		t.Fatalf("unexpected updated profile: %+v", user.Record)
	}
	// Passing nil handle preserves existing handle; passing blank handle is rejected as required.
	if updateErr := user.UpdateProfile(nil, nil, nil, now.Add(2*time.Minute)); updateErr != nil || user.Record.Handle != "alice_lovelace" {
		t.Fatalf("nil handle unexpectedly changed handle: %q (err=%v)", user.Record.Handle, updateErr)
	}
	clearHandle := "  "
	_ = apperrtest.RequireViolation(t, user.UpdateProfile(nil, nil, &clearHandle, now.Add(2*time.Minute)), "handle", apperr.ViolationRequired)
	if user.Record.Handle != "alice_lovelace" {
		t.Fatalf("rejected blank handle mutated handle to %q", user.Record.Handle)
	}

	// Anti-lockout: no primary email, single passkey -> cannot delete last passkey.
	pk1 := uuid.NewV7()
	pk2 := uuid.NewV7()
	user.Factors = domain.EnrolledFactors{
		PasskeyIDs:                 []uuid.UUID{pk1},
		HasVerifiedTOTP:            true,
		OAuthProviders:             nil,
		PrimaryEmailLoginAvailable: false,
	}
	_ = apperrtest.RequireError(t, user.ValidateFactorRemoval(domain.FactorRef{Kind: domain.FactorPasskey, PasskeyID: pk1}), apperr.KindPrecondition, public.CodeAntiLockout)

	// Passkey-only accounts must keep a spare passkey: dropping from two to one is blocked because
	// recovery codes are unreachable without a primary login.
	user.Factors.PasskeyIDs = []uuid.UUID{pk1, pk2}
	_ = apperrtest.RequireError(t, user.ValidateFactorRemoval(domain.FactorRef{Kind: domain.FactorPasskey, PasskeyID: pk1}), apperr.KindPrecondition, public.CodeAntiLockout)

	// Disabling TOTP never changes primary login reachability, so it stays allowed with a single passkey.
	user.Factors.PasskeyIDs = []uuid.UUID{pk1}
	if removeErr := user.ValidateFactorRemoval(domain.FactorRef{Kind: domain.FactorTOTP}); removeErr != nil {
		t.Fatalf("expected TOTP removal on a single-passkey account to succeed, got %v", removeErr)
	}

	// A third passkey allows removing pk1 while two remain.
	pk3 := uuid.NewV7()
	user.Factors.PasskeyIDs = []uuid.UUID{pk1, pk2, pk3}
	if removeErr := user.ValidateFactorRemoval(domain.FactorRef{Kind: domain.FactorPasskey, PasskeyID: pk1}); removeErr != nil {
		t.Fatalf("expected removal of pk1 when two passkeys remain to succeed, got %v", removeErr)
	}

	// Unlinking the last OAuth provider must not leave a single-passkey-only account.
	user.Factors = domain.EnrolledFactors{
		PasskeyIDs:     []uuid.UUID{pk1},
		OAuthProviders: []string{"github"},
	}
	_ = apperrtest.RequireError(t, user.ValidateFactorRemoval(domain.FactorRef{Kind: domain.FactorOAuth, Provider: "github"}), apperr.KindPrecondition, public.CodeAntiLockout)
	user.Factors.PasskeyIDs = []uuid.UUID{pk1, pk2}
	if unlinkErr := user.ValidateFactorRemoval(domain.FactorRef{Kind: domain.FactorOAuth, Provider: "github"}); unlinkErr != nil {
		t.Fatalf("expected OAuth unlink with two remaining passkeys to succeed, got %v", unlinkErr)
	}

	// Removing OAuth when it is the only login path (email OTP unavailable, no passkeys) -> AntiLockout.
	user.Factors = domain.EnrolledFactors{
		OAuthProviders:             []string{"google"},
		PrimaryEmailLoginAvailable: false,
	}
	_ = apperrtest.RequireError(t, user.ValidateFactorRemoval(domain.FactorRef{Kind: domain.FactorOAuth, Provider: "google"}), apperr.KindPrecondition, public.CodeAntiLockout)

	// Removing OAuth when email login IS available -> succeeds.
	user.Factors.PrimaryEmailLoginAvailable = true
	if unlinkErr := user.ValidateFactorRemoval(domain.FactorRef{Kind: domain.FactorOAuth, Provider: "google"}); unlinkErr != nil {
		t.Fatalf("expected OAuth unlink when email login available to succeed, got %v", unlinkErr)
	}

	// Tombstone email cannot disable TOTP if no passkey remains.
	tombstoneEmailUser := domain.RehydrateUser(public.User{
		ID:              uid,
		EmailNormalized: "erased@tombstone.invalid",
		Status:          public.UserActive,
	}, domain.EnrolledFactors{
		HasVerifiedTOTP: true,
	})
	// NormalizeIdentityEmail allows @tombstone.invalid unless PrimaryEmailLoginAvailable is false.
	// When PrimaryEmailLoginAvailable is false and no passkey/oauth exists, TOTP cannot be disabled.
	_ = apperrtest.RequireError(t, tombstoneEmailUser.ValidateFactorRemoval(domain.FactorRef{Kind: domain.FactorTOTP}), apperr.KindPrecondition, public.CodeAntiLockout)

	// Tombstone blocks when user is sole owner of any tenant.
	soleTenant := public.NewTenantID()
	_, err = user.Tombstone([]public.TenantID{soleTenant}, now.Add(3*time.Minute))
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeSoleOwnerMustTransferOrDeleteTenant)

	delEvt, err := user.Tombstone(nil, now.Add(4*time.Minute))
	if err != nil {
		t.Fatalf("Tombstone failed: %v", err)
	}
	if user.Record.Status != public.UserDeletedTombstone || user.Record.Handle != "" || delEvt.UserID != uid.UUID() {
		t.Fatalf("unexpected tombstone result: status=%s handle=%q evt=%+v", user.Record.Status, user.Record.Handle, delEvt)
	}
	// Inactive user rejects further profile edits.
	_ = apperrtest.RequireError(t, user.UpdateProfile(&newName, nil, nil, now.Add(5*time.Minute)), apperr.KindPermissionDenied, public.CodeUserInactive)

	// Suspend and Unsuspend transitions.
	suspUser, _, err := domain.NewUser(public.NewUserID(), "susp@example.com", "Susp", "susp_user", "en-US", now)
	if err != nil {
		t.Fatalf("NewUser failed: %v", err)
	}
	_ = apperrtest.RequireError(t, suspUser.Unsuspend(now), apperr.KindPrecondition, public.CodeUserInvalidState)
	if err := suspUser.Suspend(now.Add(time.Minute)); err != nil || suspUser.Record.Status != public.UserSuspended {
		t.Fatalf("Suspend failed: status=%s err=%v", suspUser.Record.Status, err)
	}
	_ = apperrtest.RequireError(t, suspUser.Suspend(now.Add(2*time.Minute)), apperr.KindPrecondition, public.CodeUserInvalidState)
	_ = apperrtest.RequireError(t, suspUser.RequireActive(), apperr.KindPermissionDenied, public.CodeUserInactive)
	if err := suspUser.Unsuspend(now.Add(3 * time.Minute)); err != nil || suspUser.Record.Status != public.UserActive {
		t.Fatalf("Unsuspend failed: status=%s err=%v", suspUser.Record.Status, err)
	}
	_ = apperrtest.RequireError(t, user.Suspend(now), apperr.KindPrecondition, public.CodeUserInvalidState)
}

package spi_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

type stubIdentityProvider struct {
	name            string
	displayName     string
	callbackMethod  string
	crossSitePost   bool
	authEmail       bool
	autoLink        bool
	origins         []string
	hints           map[string]string
	authorizeTarget string
}

type roleProviderStub struct {
	set app.RolePermissionSet
}

type stubOutboundMailer struct {
	id string
}

type stubSignupAdmissionProvider struct {
	id string
}

func (p stubIdentityProvider) Name() string                      { return p.name }
func (p stubIdentityProvider) DisplayName() string               { return p.displayName }
func (p stubIdentityProvider) CallbackMethod() string            { return p.callbackMethod }
func (p stubIdentityProvider) AllowsCrossSitePost() bool         { return p.crossSitePost }
func (p stubIdentityProvider) AuthoritativeEmail() bool          { return p.authEmail }
func (p stubIdentityProvider) AllowsAutoLink() bool              { return p.autoLink }
func (p stubIdentityProvider) AllowedAuthorizeOrigins() []string { return p.origins }

func (p stubIdentityProvider) ExtractCallbackHints(params map[string]string) map[string]string {
	if p.hints != nil {
		return p.hints
	}
	if name := params["display_name"]; name != "" {
		return map[string]string{iamspi.CallbackHintDisplayName: name}
	}
	return nil
}

func (p stubIdentityProvider) AuthURL(_ context.Context, _, _, _ string) (string, error) {
	return p.authorizeTarget, nil
}

func (p stubIdentityProvider) Exchange(_ context.Context, _, _, _ string) (iamspi.ExternalAuthIdentity, error) {
	return iamspi.ExternalAuthIdentity{Subject: "sub-1", Email: "user@example.com", EmailVerified: true}, nil
}

func (r roleProviderStub) RolePermissions() app.RolePermissionSet { return r.set }

func (stubSignupAdmissionProvider) EffectivePolicy(_ context.Context, fallback iampub.AdmissionPolicy) iampub.AdmissionPolicy {
	return fallback
}

func (stubSignupAdmissionProvider) EffectivePolicyTx(_ context.Context, _ db.GlobalReader, fallback iampub.AdmissionPolicy) (iampub.AdmissionPolicy, error) {
	return fallback, nil
}

func (stubSignupAdmissionProvider) CheckSignupGrantTx(context.Context, db.WriteTx, iamspi.SignupGrantCheckInput) (iamspi.SignupGrantCheck, error) {
	return iamspi.SignupGrantCheck{}, nil
}

func (stubSignupAdmissionProvider) DecideRestrictedSignupTx(context.Context, db.WriteTx, iamspi.RestrictedSignupInput) (iamspi.RestrictedSignupDecision, error) {
	return iamspi.RestrictedSignupDecision{Outcome: iampub.AuthOutcomeInviteRequired}, nil
}

func (stubSignupAdmissionProvider) ConsumeSignupAdmissionTx(context.Context, db.WriteTx, iamspi.SignupConsumeInput) (iamspi.SignupAdmissionProfile, error) {
	return iamspi.SignupAdmissionProfile{}, nil
}

func (stubSignupAdmissionProvider) IssueAdmissionTicket(context.Context, iamspi.AdmissionTicketInput) (iamspi.IssuedAdmissionTicket, error) {
	return iamspi.IssuedAdmissionTicket{}, nil
}

func (stubSignupAdmissionProvider) EraseCustomerAdmissionTx(context.Context, db.GlobalTx, iampub.UserID, string) error {
	return nil
}

func TestTenantAdmissionMiddlewaresRunSameTxInOrder(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	var scope db.ScopedReader = dbtest.FakeGlobalTx()
	reader := dbtest.FakeReader()
	userID := iampub.NewUserID()
	tenantID := iampub.NewTenantID()
	existingTenantID := iampub.NewTenantID()
	toOwnerID := iampub.NewUserID()
	ownedTenantIDs := []iampub.TenantID{existingTenantID}
	toOwnerTenantIDs := []iampub.TenantID{existingTenantID, tenantID}

	var trace []string
	mws := iamspi.MergeTenantAdmissionMiddlewares(
		iamspi.TenantAdmissionMiddlewares{
			CreateTenant: []iamspi.CreateTenantMiddleware{
				nil,
				func(ctx context.Context, sc db.ScopedReader, owner iampub.UserID, owned []iampub.TenantID, next func(context.Context) error) error {
					if sc != scope || owner != userID || !slices.Equal(owned, ownedTenantIDs) {
						t.Fatalf("unexpected create args: %v %v %v", sc, owner, owned)
					}
					owned[0] = iampub.NewTenantID()
					trace = append(trace, "create-1")
					return next(ctx)
				},
			},
			TransferOwnership: []iamspi.TransferOwnershipMiddleware{
				func(ctx context.Context, sc db.ScopedReader, tid iampub.TenantID, from, to iampub.UserID, toTenants []iampub.TenantID, next func(context.Context) error) error {
					if sc != scope || tid != tenantID || from != userID || to != toOwnerID || !slices.Equal(toTenants, toOwnerTenantIDs) {
						t.Fatalf("unexpected transfer args")
					}
					trace = append(trace, "transfer-1")
					return next(ctx)
				},
			},
			DeleteTenant: []iamspi.DeleteTenantMiddleware{
				func(ctx context.Context, r db.Reader, tid iampub.TenantID, actor iampub.UserID, next func(context.Context) error) error {
					if r != reader || tid != tenantID || actor != userID {
						t.Fatalf("unexpected delete args")
					}
					trace = append(trace, "delete-1")
					return next(ctx)
				},
			},
		},
		iamspi.TenantAdmissionMiddlewares{
			CreateTenant: []iamspi.CreateTenantMiddleware{
				func(ctx context.Context, _ db.ScopedReader, _ iampub.UserID, owned []iampub.TenantID, next func(context.Context) error) error {
					if !slices.Equal(owned, ownedTenantIDs) {
						t.Fatalf("expected isolated ownedTenantIDs slice, got %v want %v", owned, ownedTenantIDs)
					}
					trace = append(trace, "create-2")
					return next(ctx)
				},
			},
		},
	)

	if err := mws.RunCreateTenant(ctx, scope, userID, ownedTenantIDs, func(context.Context) error {
		trace = append(trace, "create-final")
		return nil
	}); err != nil {
		t.Fatalf("RunCreateTenant failed: %v", err)
	}
	if err := mws.RunTransferOwnership(ctx, scope, tenantID, userID, toOwnerID, toOwnerTenantIDs, func(context.Context) error {
		trace = append(trace, "transfer-final")
		return nil
	}); err != nil {
		t.Fatalf("RunTransferOwnership failed: %v", err)
	}
	if err := mws.RunDeleteTenant(ctx, reader, tenantID, userID, func(context.Context) error {
		trace = append(trace, "delete-final")
		return nil
	}); err != nil {
		t.Fatalf("RunDeleteTenant failed: %v", err)
	}

	want := []string{"create-1", "create-2", "create-final", "transfer-1", "transfer-final", "delete-1", "delete-final"}
	if !slices.Equal(trace, want) {
		t.Fatalf("middleware execution order = %v, want %v", trace, want)
	}
}

func TestTenantRolePolicyAndPermissionContributors(t *testing.T) {
	t.Parallel()

	tenantPolicy, err := iamspi.NewTenantRolePolicy(
		iamspi.TenantRoleSpec{Role: iampub.RoleOwner, IsOwner: true, Permissions: iampub.PermissionsForRole(iampub.RoleOwner)},
		iamspi.TenantRoleSpec{Role: iampub.RoleMember, Permissions: iampub.PermissionsForRole(iampub.RoleMember)},
		iamspi.TenantRoleSpec{Role: "AUDITOR", Permissions: []authctx.Permission{iampub.PermTenantRead}},
	)
	if err != nil {
		t.Fatalf("NewTenantRolePolicy failed: %v", err)
	}
	if !tenantPolicy.IsOwnerRole(iampub.RoleOwner) || tenantPolicy.IsOwnerRole("AUDITOR") {
		t.Fatal("unexpected IsOwnerRole behavior")
	}
	if _, err := iamspi.NewTenantRolePolicy(iamspi.TenantRoleSpec{Role: iampub.RoleOwner, IsOwner: false}); !errors.Is(err, iamspi.ErrOwnerRoleInvariant) {
		t.Fatalf("expected ErrOwnerRoleInvariant, got %v", err)
	}

	c1 := iamspi.FromRolePermissionContributor(roleProviderStub{set: app.RolePermissionSet{
		TenantRoles:       map[string][]authctx.Permission{"owner": {"demo:read", "demo:write"}},
		AccountPerms:      []authctx.Permission{"demo:account:read"},
		SuspendedLifeline: []authctx.Permission{"demo:read"},
	}})
	merged := iamspi.MergePermissionContributors(nil, c1)

	if got := merged.ExtraTenantPermissions(iampub.RoleOwner); !slices.Equal(got, []authctx.Permission{"demo:read", "demo:write"}) {
		t.Fatalf("ExtraTenantPermissions = %v", got)
	}
	if got := merged.ExtraAccountPermissions(); !slices.Equal(got, []authctx.Permission{"demo:account:read"}) {
		t.Fatalf("ExtraAccountPermissions = %v", got)
	}
	if got := merged.SuspendedLifelinePermissions(); !slices.Equal(got, []authctx.Permission{"demo:read"}) {
		t.Fatalf("SuspendedLifelinePermissions = %v", got)
	}
}

func TestIdentityProviderRegistryAndExtensionMerge(t *testing.T) {
	t.Parallel()

	google := stubIdentityProvider{
		name: "Google", callbackMethod: http.MethodGet,
		authEmail: true, autoLink: true, origins: []string{"https://accounts.google.com"},
	}
	apple := stubIdentityProvider{
		name: "apple", callbackMethod: http.MethodPost,
		crossSitePost: true, authEmail: true, autoLink: true, origins: []string{"https://appleid.apple.com"},
	}
	github := stubIdentityProvider{
		name: "github", callbackMethod: http.MethodGet,
		authEmail: false, autoLink: false, origins: []string{"https://github.com"},
	}

	reg, err := iamspi.NewIdentityProviderRegistry(google, apple, github)
	if err != nil {
		t.Fatalf("NewIdentityProviderRegistry failed: %v", err)
	}
	if err = reg.Register(google); !errors.Is(err, iamspi.ErrDuplicateIdentityProvider) {
		t.Fatalf("expected ErrDuplicateIdentityProvider, got %v", err)
	}
	if got := reg.Names(); !slices.Equal(got, []string{"apple", "github", "google"}) {
		t.Fatalf("Names() = %v", got)
	}
	if got := reg.AllowedAuthorizeOrigins(); !slices.Equal(got, []string{
		"https://accounts.google.com", "https://appleid.apple.com", "https://github.com",
	}) {
		t.Fatalf("AllowedAuthorizeOrigins = %v", got)
	}
	p, ok := reg.Lookup("github")
	if !ok || p.AllowsAutoLink() || p.AuthoritativeEmail() {
		t.Fatalf("expected github to disallow auto-link and authoritative email")
	}
	a, ok := reg.Lookup("apple")
	if !ok || !a.AllowsCrossSitePost() || a.CallbackMethod() != http.MethodPost {
		t.Fatalf("expected apple to declare cross-site POST callback")
	}

	firstMailer := stubOutboundMailer{id: "first"}
	secondMailer := stubOutboundMailer{id: "second"}
	firstProvider := stubSignupAdmissionProvider{id: "first"}
	secondProvider := stubSignupAdmissionProvider{id: "second"}
	var hookOrder []string
	firstHook := func(_ context.Context, _ db.Tx, _ iampub.TenantID, _ iampub.UserID) error {
		hookOrder = append(hookOrder, "hook-1")
		return nil
	}
	secondHook := func(_ context.Context, _ db.Tx, _ iampub.TenantID, _ iampub.UserID) error {
		hookOrder = append(hookOrder, "hook-2")
		return nil
	}
	ext := iamspi.MergeExtensions(
		iamspi.Extension{
			MemberRemovalHooks:           []iamspi.MemberRemovalHook{nil, firstHook},
			IdentityProviders:            []iamspi.IdentityProvider{google},
			Mailer:                       firstMailer,
			SignupAdmission:              firstProvider,
			RestrictedSignupRedirectPath: "/first-waitlist",
		},
		iamspi.Extension{
			MemberRemovalHooks:           []iamspi.MemberRemovalHook{secondHook, nil},
			IdentityProviders:            []iamspi.IdentityProvider{nil, github},
			Mailer:                       secondMailer,
			SignupAdmission:              secondProvider,
			RestrictedSignupRedirectPath: "  /waitlist  ",
		},
		iamspi.Extension{
			RestrictedSignupRedirectPath: "   ",
		},
	)
	if len(ext.MemberRemovalHooks) != 2 || len(ext.IdentityProviders) != 2 || ext.Mailer != secondMailer || ext.SignupAdmission != secondProvider || ext.RestrictedSignupRedirectPath != "/waitlist" {
		t.Fatalf("unexpected merged extension: %+v", ext)
	}
	for _, h := range ext.MemberRemovalHooks {
		if hookErr := h(t.Context(), db.Tx{}, iampub.NewTenantID(), iampub.NewUserID()); hookErr != nil {
			t.Fatalf("merged MemberRemovalHook failed: %v", hookErr)
		}
	}
	if !slices.Equal(hookOrder, []string{"hook-1", "hook-2"}) {
		t.Fatalf("merged MemberRemovalHooks order = %v, want [hook-1 hook-2]", hookOrder)
	}

	rawGrantCheck, err := json.Marshal(iamspi.SignupGrantCheckInput{SignupInviteCode: "secret-code"})
	if err != nil || strings.Contains(string(rawGrantCheck), "secret-code") {
		t.Fatalf("SignupGrantCheckInput leaked SignupInviteCode: %s (%v)", rawGrantCheck, err)
	}
	rawRestricted, err := json.Marshal(iamspi.RestrictedSignupInput{SignupInviteCode: "secret-code"})
	if err != nil || strings.Contains(string(rawRestricted), "secret-code") {
		t.Fatalf("RestrictedSignupInput leaked SignupInviteCode: %s (%v)", rawRestricted, err)
	}
	rawConsume, err := json.Marshal(iamspi.SignupConsumeInput{SignupInviteCode: "secret-code"})
	if err != nil || strings.Contains(string(rawConsume), "secret-code") {
		t.Fatalf("SignupConsumeInput leaked SignupInviteCode: %s (%v)", rawConsume, err)
	}
}

func TestIdentityProviderRegistryDisplayNames(t *testing.T) {
	t.Parallel()

	var nilReg *iamspi.IdentityProviderRegistry
	if got := nilReg.DisplayNames(); got != nil {
		t.Fatalf("nil registry DisplayNames = %v, want nil", got)
	}

	plainOnly, err := iamspi.NewIdentityProviderRegistry(
		stubIdentityProvider{name: "google", callbackMethod: http.MethodGet},
		stubIdentityProvider{name: "github", displayName: "   ", callbackMethod: http.MethodGet},
	)
	if err != nil {
		t.Fatalf("NewIdentityProviderRegistry(plainOnly) failed: %v", err)
	}
	if got := plainOnly.DisplayNames(); got != nil {
		t.Fatalf("DisplayNames without custom labels = %v, want nil", got)
	}

	reg, err := iamspi.NewIdentityProviderRegistry(
		stubIdentityProvider{name: "OIDC", displayName: "  Authelia  ", callbackMethod: http.MethodGet},
		stubIdentityProvider{name: "Corp_SSO", displayName: "Acme Identity", callbackMethod: http.MethodGet},
		stubIdentityProvider{name: "google", displayName: "", callbackMethod: http.MethodGet},
		stubIdentityProvider{name: "github", displayName: "   ", callbackMethod: http.MethodGet},
	)
	if err != nil {
		t.Fatalf("NewIdentityProviderRegistry failed: %v", err)
	}
	want := map[string]string{
		"oidc":     "Authelia",
		"corp_sso": "Acme Identity",
	}
	if got := reg.DisplayNames(); !maps.Equal(got, want) {
		t.Fatalf("DisplayNames() = %v, want %v", got, want)
	}
}

func (stubOutboundMailer) PrepareAuthOTP(context.Context, iamspi.AuthOTPMail) (jobs.BatchItem, error) {
	return jobs.BatchItem{}, nil
}

func (stubOutboundMailer) PrepareEmailChangeConfirm(context.Context, iamspi.EmailChangeConfirmMail) (jobs.BatchItem, error) {
	return jobs.BatchItem{}, nil
}

func (stubOutboundMailer) PrepareSecurityAlert(context.Context, iamspi.SecurityAlertMail) (jobs.BatchItem, error) {
	return jobs.BatchItem{}, nil
}

func (stubOutboundMailer) PrepareTenantInvitation(context.Context, iamspi.TenantInvitationMail) (jobs.BatchItem, error) {
	return jobs.BatchItem{}, nil
}

func TestOutboundMailerIntentsFailClosedOnPlainJSONMarshal(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	cases := []struct {
		name  string
		value any
	}{
		{
			name: "AuthOTPMail",
			value: iamspi.AuthOTPMail{
				DedupKey:     "otp:1",
				ToEmail:      "user@example.com",
				Locale:       "en-US",
				ExpiresAt:    now,
				Code:         crypto.NewBearer("123456"),
				ValidMinutes: 10,
			},
		},
		{
			name: "EmailChangeConfirmMail",
			value: iamspi.EmailChangeConfirmMail{
				DedupKey:       "ec:1",
				ToEmail:        "new@example.com",
				Locale:         "en-US",
				NewEmailMasked: "n***@example.com",
				ExpiresAt:      now,
				VerifyCode:     crypto.NewBearer("654321"),
				ValidMinutes:   15,
			},
		},
		{
			name: "SecurityAlertMail",
			value: iamspi.SecurityAlertMail{
				DedupKey:      "sec:1",
				ToEmail:       "old@example.com",
				Locale:        "en-US",
				AlertKind:     iampub.SecurityAlertEmailChangeRequested,
				OccurredAtUTC: now.Format(time.RFC3339),
				ExpiresAt:     now,
				CancelURL:     crypto.NewBearer("https://app.example.com/cancel#secret"),
			},
		},
		{
			name: "TenantInvitationMail",
			value: iamspi.TenantInvitationMail{
				DedupKey:      "inv:1",
				ToEmail:       "invitee@example.com",
				Locale:        "en-US",
				TenantName:    "Acme",
				InviterName:   "Alice",
				ScopeTenantID: uuid.NewV7(),
				ActionPath:    crypto.NewBearer("/teams/invites/mc_tinv_secret"),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if raw, err := json.Marshal(tc.value); !errors.Is(err, crypto.ErrBearerNotSerializable) {
				t.Fatalf("plain json.Marshal(%s) = (%q, %v), want ErrBearerNotSerializable", tc.name, string(raw), err)
			}
		})
	}
}

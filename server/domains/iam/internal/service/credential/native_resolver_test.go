package credential

import (
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func TestNativeCredentialPrechecksAndTenantBindingMatrix(t *testing.T) {
	t.Parallel()

	svc := New(Deps{
		Policy: shared.NewPolicy(nil, public.EnvLive),
	})

	liveRoot, _, _, err := crypto.GenerateStructuredToken("mc_ng_live", 32)
	if err != nil {
		t.Fatal(err)
	}
	testRoot, _, _, err := crypto.GenerateStructuredToken("mc_ng_test", 32)
	if err != nil {
		t.Fatal(err)
	}
	liveAPI, _, _, err := crypto.GenerateStructuredToken("mc_nta_live", 32)
	if err != nil {
		t.Fatal(err)
	}
	testAPI, _, _, err := crypto.GenerateStructuredToken("mc_nta_test", 32)
	if err != nil {
		t.Fatal(err)
	}
	liveConn, _, _, err := crypto.GenerateStructuredToken("mc_ntc_live", 32)
	if err != nil {
		t.Fatal(err)
	}
	liveLink, _, _, err := crypto.GenerateStructuredToken("mc_ntl_live", 32)
	if err != nil {
		t.Fatal(err)
	}
	testLink, _, _, err := crypto.GenerateStructuredToken("mc_ntl_test", 32)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Cross-environment and cross-audience zero-I/O rejections (no DB configured).
	_, _, err = svc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token: testRoot, Kind: authctx.CredentialMachine, NativeRootGrant: true,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)

	_, _, err = svc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token: liveAPI, Kind: authctx.CredentialMachine, NativeRootGrant: true,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)

	_, _, err = svc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token: liveRoot, Kind: authctx.CredentialSession, NativeTicketAudience: public.NativeTicketAudienceAPI,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)

	_, _, err = svc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token: liveLink, Kind: authctx.CredentialSession, NativeTicketAudience: public.NativeTicketAudienceLink,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)

	_, _, err = svc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token: liveConn, Kind: authctx.CredentialSession, NativeTicketAudience: public.NativeTicketAudienceAPI,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)

	_, _, err = svc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token: testAPI, Kind: authctx.CredentialSession, NativeTicketAudience: public.NativeTicketAudienceAPI,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)

	// 2. NativeLinkTicketResolver.MatchesNativeLinkTicket enforces prefix, CRC32, and environment.
	if !svc.MatchesNativeLinkTicket(liveLink) {
		t.Fatal("expected live LINK ticket to match MatchesNativeLinkTicket")
	}
	for _, tok := range []string{testLink, liveAPI, liveConn, liveRoot, "mc_wk_live_invalid"} {
		if svc.MatchesNativeLinkTicket(tok) {
			t.Fatalf("unexpected MatchesNativeLinkTicket(%q) = true", tok)
		}
		_, linkErr := svc.ResolveNativeLinkTicket(t.Context(), tok, uuid.Nil())
		_ = apperrtest.RequireError(t, linkErr, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	}

	// 3. Internal ResolveAccess rejects native root grant, LINK, and CONNECTOR tickets without DB I/O.
	for _, tok := range []string{liveRoot, liveLink, liveConn} {
		res, accErr := svc.ResolveAccess(t.Context(), ResolveAccessInput{BearerToken: "Bearer " + tok})
		if accErr != nil || res.Valid || res.Allowed {
			t.Fatalf("ResolveAccess(%q) = (%+v, %v), want unrecognized invalid", tok, res, accErr)
		}
	}

	// 4. Ticket tenant binding matrix: explicit tenant header must match bound tenant;
	// account-only tickets reject explicit headers but allow implicit single-tenant defaults.
	t1 := public.NewTenantID()
	t2 := public.NewTenantID()
	boundRow := store.ResolvedNativeTicket{TenantID: &t1}
	accountOnlyRow := store.ResolvedNativeTicket{TenantID: nil}

	got, err := resolveNativeTicketTenantBinding(public.CredentialRequest{TenantID: t1.UUID(), TenantSupplied: true, TenantHeaderExplicit: true}, boundRow)
	if err != nil || got != t1.UUID() {
		t.Fatalf("matching explicit tenant = (%s, %v), want %s", got, err, t1.UUID())
	}
	_, err = resolveNativeTicketTenantBinding(public.CredentialRequest{TenantID: t2.UUID(), TenantSupplied: true, TenantHeaderExplicit: true}, boundRow)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTenantForbidden)

	_, err = resolveNativeTicketTenantBinding(public.CredentialRequest{TenantID: t1.UUID(), TenantSupplied: true, TenantHeaderExplicit: true}, accountOnlyRow)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTenantForbidden)

	got, err = resolveNativeTicketTenantBinding(public.CredentialRequest{TenantID: t1.UUID(), TenantSupplied: true, TenantHeaderExplicit: false}, accountOnlyRow)
	if err != nil || got != uuid.Nil() {
		t.Fatalf("implicit single-tenant default with account-only ticket = (%s, %v), want nil", got, err)
	}

	got, err = resolveNativeTicketTenantBinding(public.CredentialRequest{TenantSupplied: false}, boundRow)
	if err != nil || got != uuid.Nil() {
		t.Fatalf("omitted tenant header = (%s, %v), want nil", got, err)
	}
}

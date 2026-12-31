package nativesession

import (
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestMissingCheckerFailsClosedOnlyForLink(t *testing.T) {
	t.Parallel()

	svc := New(Deps{})
	ctx, tx := t.Context(), dbtest.FakeGlobalTx()
	err := svc.verifyLinkCredentialTx(ctx, tx, public.NewTenantID(), public.NewSessionID(), uuid.NewV7())
	_ = apperrtest.RequireError(t, err, apperr.KindInternal, public.CodeStoreFailed)

	in := public.IssueNativeTicketInput{Audience: public.NativeTicketAudienceAPI}
	if _, hasTenant, apiErr := svc.resolveTicketTenantTx(ctx, tx, in, domain.NativeSessionRecord{}); apiErr != nil || hasTenant {
		t.Fatalf("tenantless API ticket: hasTenant=%t, err=%v", hasTenant, apiErr)
	}
	in.Audience = public.NativeTicketAudienceConnector
	_, _, err = svc.resolveTicketTenantTx(ctx, tx, in, domain.NativeSessionRecord{})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
}

func TestListNativeSessionAuthSnapshotsInput(t *testing.T) {
	t.Parallel()

	svc := New(Deps{})
	ctx, r := t.Context(), dbtest.FakeReader()
	tenant := public.NewTenantID()
	snaps, err := svc.ListNativeSessionAuthSnapshots(ctx, r, tenant, []public.SessionID{{}})
	if err != nil || len(snaps) != 0 {
		t.Fatalf("empty batch: got %v, %v", snaps, err)
	}
	ids := []public.SessionID{public.NewSessionID()}
	_, err = svc.ListNativeSessionAuthSnapshots(ctx, r, public.TenantID{}, ids)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = svc.ListNativeSessionAuthSnapshots(ctx, r, tenant, ids)
	_ = apperrtest.RequireError(t, err, apperr.KindInternal, public.CodeStoreFailed)
}

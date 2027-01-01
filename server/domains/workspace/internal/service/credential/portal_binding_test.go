package credential

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func TestPortalCompletionRequiresExactActiveRoute(t *testing.T) {
	session, credential := uuid.NewV7(), uuid.NewV7()
	c := spi.PortalCompletion{TenantID: iampub.TenantIDFromUUID(uuid.NewV7()), UserID: iampub.UserIDFromUUID(uuid.NewV7()), SessionID: iampub.SessionIDFromUUID(session), WorkspaceID: uuid.NewV7(), CredentialID: credential}
	row := store.PortalClaimContext{CreatedByActorID: c.UserID.UUID(), NativeSessionID: &session, ReservedWorkspaceID: c.WorkspaceID, WorkspaceCredentialID: &credential, State: "CLAIMED_BOUND"}
	route := shared.Route{Start: 1, Epoch: 1, Credential: domain.NewCredentialID()}
	lookup := func(_ context.Context, tenant uuid.UUID, id public.WorkspaceID) (shared.Route, bool, error) {
		if tenant != c.TenantID.UUID() || id.UUID() != c.WorkspaceID {
			t.Fatal("lookup outside the approved workspace")
		}
		return route, true, nil
	}
	for _, read := range []RouteLookup{nil, lookup} {
		_, err := checkPortalRoute(t.Context(), row, c, read)
		if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindPrecondition {
			t.Fatalf("missing or mismatched route: %v", err)
		}
	}
	route.Credential = domain.CredentialIDFromUUID(credential)
	if _, err := checkPortalRoute(t.Context(), row, c, lookup); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	row.State, row.CompletedAt = "COMPLETE", &now
	if at, err := checkPortalRoute(t.Context(), row, c, nil); err != nil || !at.Equal(now) {
		t.Fatalf("completed retry: %v %v", at, err)
	}
	c.CredentialID = uuid.NewV7()
	if _, err := checkPortalRoute(t.Context(), row, c, nil); err == nil {
		t.Fatal("retry accepted another credential")
	}
}

func TestPortalMoveRequiresExactRevisionAndCredential(t *testing.T) {
	session, workspace, credential := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	revision := int64(0)
	var rows store.PortalBindingRows
	rows.Enrollment.CreatedByActorID = uuid.NewV7()
	rows.Approval = store.PortalApproval{TenantID: uuid.NewV7(), ExpectedReuseSessionID: &session, ExpectedOldWorkspaceID: &workspace, ExpectedOldCredentialID: &credential, ExpectedOldAccessRevision: &revision}
	old := domain.WorkspaceCredential{TenantID: rows.Approval.TenantID, ID: domain.CredentialIDFromUUID(credential), NativeSessionID: session, WorkspaceID: public.WorkspaceIDFromUUID(workspace), CreatedBy: rows.Enrollment.CreatedByActorID, Environment: iampub.EnvLive}
	regs := []domain.Registration{{ID: old.WorkspaceID}}
	if !matchesOldBinding(rows, regs, old, iampub.EnvLive) {
		t.Fatal("initial revision rejected")
	}
	regs[0].AccessRevision++
	if matchesOldBinding(rows, regs, old, iampub.EnvLive) {
		t.Fatal("stale revision accepted")
	}
	regs[0].AccessRevision--
	old.ID = domain.NewCredentialID()
	if matchesOldBinding(rows, regs, old, iampub.EnvLive) {
		t.Fatal("replacement credential accepted")
	}
}

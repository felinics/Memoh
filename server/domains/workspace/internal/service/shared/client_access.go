package shared

import (
	"context"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// ClientWorkspaceAccess binds the actor verified by AgentSession to the first
// active revision. Later checks cannot switch actors or follow a new revision.
func (b *Base) ClientWorkspaceAccess(ctx context.Context, tx db.Tx, workspace public.WorkspaceID, a *ForwardAccess) (domain.Registration, error) {
	if _, login := authctx.FromContext(ctx); login || a == nil || workspace.IsZero() {
		return domain.Registration{}, Forbidden()
	}
	caller := domain.Caller{MemberID: a.Principal, Session: true}
	initial := a.Scope == (domain.Caller{}) && a.Revision == 0
	if !initial && !a.ValidClientScope() {
		return domain.Registration{}, Forbidden()
	}
	record, err := b.VisibleRegistrationTx(ctx, tx, a.Tenant, workspace, caller)
	if err != nil {
		return domain.Registration{}, err
	}
	if !initial && record.AccessRevision != a.Revision {
		return domain.Registration{}, Forbidden()
	}
	if err = record.RequireActive(); err != nil {
		return domain.Registration{}, err
	}
	if initial {
		a.Scope, a.Revision = caller, record.AccessRevision
	}
	return record, nil
}

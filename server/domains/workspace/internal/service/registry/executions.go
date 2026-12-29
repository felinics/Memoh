package registry

import (
	"context"
	"errors"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

const (
	defaultExecutionPageSize = 50
	maxExecutionPageSize     = 200
)

// GetExecution reads one recent execution projection from Redis after checking
// workspace membership and registration in PostgreSQL.
func (s *Service) GetExecution(ctx context.Context, workspace public.WorkspaceID, rawID string) (domain.ExecutionSummary, error) {
	tenant, caller, _, err := s.executionCaller(ctx, workspace)
	if err != nil {
		return domain.ExecutionSummary{}, err
	}
	id, err := public.ParseExecutionID(rawID)
	if err != nil {
		return domain.ExecutionSummary{}, apperr.FieldError(public.CodeInvalidInput, "invalid execution ID", "execution_id", apperr.ViolationInvalidSyntax, "must be a valid execution ID")
	}
	if s.executions == nil || !s.executions.Enabled() {
		return domain.ExecutionSummary{}, apperr.New(apperr.KindPrecondition, public.CodeProtocolUnsupported, "terminal executions require Redis")
	}
	if err = s.checkExecutionWorkspace(ctx, tenant, workspace, caller); err != nil {
		return domain.ExecutionSummary{}, err
	}
	summary, found, err := s.executions.GetSummary(ctx, tenant, workspace, id)
	if err != nil {
		return domain.ExecutionSummary{}, executionStoreError(err)
	}
	if !found || summary.WorkspaceID != workspace || summary.ID != id.String() {
		return domain.ExecutionSummary{}, public.ErrNotFound()
	}
	// Recheck membership and registration after releasing the Redis call.
	if err = s.checkExecutionWorkspace(ctx, tenant, workspace, caller); err != nil {
		return domain.ExecutionSummary{}, err
	}
	return summary, nil
}

// ListExecutions pages recent Redis execution projections for one workspace.
// Membership and registration are verified in PostgreSQL outside Redis I/O.
func (s *Service) ListExecutions(ctx context.Context, workspace public.WorkspaceID, size int32, token string) (pagination.PageResult[domain.ExecutionSummary], error) {
	var page pagination.PageResult[domain.ExecutionSummary]
	tenant, caller, actor, err := s.executionCaller(ctx, workspace)
	if err != nil {
		return page, err
	}
	limit, err := pagination.ValidatePageSize(size, defaultExecutionPageSize, maxExecutionPageSize)
	if err != nil {
		return page, err
	}
	if s.executions == nil || !s.executions.Enabled() {
		return page, apperr.New(apperr.KindPrecondition, public.CodeProtocolUnsupported, "terminal executions require Redis")
	}
	scope, err := executionListScope(tenant, actor, workspace)
	if err != nil {
		return page, err
	}
	cursor, err := s.openExecutionCursor(token, scope)
	if err != nil {
		return page, err
	}
	if err = s.checkExecutionWorkspace(ctx, tenant, workspace, caller); err != nil {
		return page, err
	}
	items, next, err := s.executions.ListSummaries(ctx, tenant, workspace, int(limit), cursor)
	if err != nil {
		return page, executionStoreError(err)
	}
	if err = s.checkExecutionWorkspace(ctx, tenant, workspace, caller); err != nil {
		return page, err
	}
	page.Items = items
	if next != "" {
		nextCur := pagination.StringKeyCursor(next)
		nextCur.Dir = pagination.DirectionForward
		page.NextPageToken, err = s.cursorSealer.Seal(nextCur, scope)
		if err != nil {
			return pagination.PageResult[domain.ExecutionSummary]{}, err
		}
	}
	return page, nil
}

func (s *Service) openExecutionCursor(token string, scope pagination.Scope) (string, error) {
	cur, err := s.cursorSealer.Open(token, scope)
	if err != nil || cur == nil {
		return "", err
	}
	if cur.IsBackward() {
		return "", pagination.InvalidPageTokenError()
	}
	return pagination.ExtractStringKey(cur)
}

func (s *Service) checkExecutionWorkspace(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, caller domain.Caller) error {
	return s.AccessTx(ctx, tenant, func(c context.Context, tx db.Tx) error {
		_, err := s.VisibleRegistrationTx(c, tx, tenant, workspace, caller)
		return err
	})
}

func executionStoreError(err error) error {
	if _, ok := errors.AsType[*apperr.Error](err); ok {
		return err
	}
	return apperr.Wrap(err, apperr.KindDependency, public.CodeDaemonFailed, "execution projection unavailable").WithRetryable(true)
}

func executionListScope(tenant uuid.UUID, actor authctx.TenantAuditActor, workspace public.WorkspaceID) (pagination.Scope, error) {
	filter := pagination.NewFilterHasher().
		UUID("workspace", new(workspace.UUID())).
		UUID("actor", &actor.ActorID).
		String("actor_type", actor.ActorType).
		String("credential_kind", string(actor.CredentialKind)).
		Hex()
	return pagination.BindScope(
		"/memoh.workspace.v1.ExecutionService/ListExecutions",
		pagination.PrincipalTenant(tenant),
		"created_at,id",
		pagination.SortDesc,
		filter,
	)
}

// Check request scope before lookup or pagination. The actor is the credential
// itself for machine callers, not the user who issued or owns it.
func (s *Service) executionCaller(ctx context.Context, workspace public.WorkspaceID) (uuid.UUID, domain.Caller, authctx.TenantAuditActor, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return uuid.Nil(), domain.Caller{}, authctx.TenantAuditActor{}, err
	}
	if err = s.Enabled(ctx, ac.TenantID); err != nil {
		return uuid.Nil(), domain.Caller{}, authctx.TenantAuditActor{}, err
	}
	caller, actor, err := shared.ExecutionActor(ctx, ac.TenantID)
	if err != nil {
		return uuid.Nil(), domain.Caller{}, authctx.TenantAuditActor{}, err
	}
	if workspace.IsZero() {
		return uuid.Nil(), domain.Caller{}, authctx.TenantAuditActor{}, apperr.FieldError(public.CodeInvalidInput, "invalid workspace ID", "workspace_id", apperr.ViolationInvalidSyntax, "must be a valid workspace ID")
	}
	return ac.TenantID, caller, actor, nil
}

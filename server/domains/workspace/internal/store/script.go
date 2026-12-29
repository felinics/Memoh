package store

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// ListWorkspaceScripts lists all custom scripts registered for a single workspace, ordered by name.
func (s *Store) ListWorkspaceScripts(ctx context.Context, r db.Reader, tenantID uuid.UUID, workspaceID public.WorkspaceID, limit int32) ([]domain.WorkspaceScript, error) {
	rows, err := s.q.ListWorkspaceScripts(ctx, raw.UnwrapReader(r), sqlcgen.ListWorkspaceScriptsParams{
		TenantID:    tenantID,
		WorkspaceID: workspaceID.UUID(),
		RowLimit:    limit,
	})
	if err != nil {
		return nil, translateError(err)
	}
	out := make([]domain.WorkspaceScript, len(rows))
	for i, row := range rows {
		out[i] = toWorkspaceScript(row)
	}
	return out, nil
}

// ListTenantWorkspaceScripts loads custom scripts for a batch of workspaces in one query.
func (s *Store) ListTenantWorkspaceScripts(ctx context.Context, r db.Reader, tenantID uuid.UUID, workspaceIDs []uuid.UUID, limit int32) ([]domain.WorkspaceScript, error) {
	if len(workspaceIDs) == 0 {
		return nil, nil
	}
	rows, err := s.q.ListTenantWorkspaceScripts(ctx, raw.UnwrapReader(r), sqlcgen.ListTenantWorkspaceScriptsParams{
		TenantID:     tenantID,
		WorkspaceIds: workspaceIDs,
		RowLimit:     limit,
	})
	if err != nil {
		return nil, translateError(err)
	}
	out := make([]domain.WorkspaceScript, len(rows))
	for i, row := range rows {
		out[i] = toWorkspaceScript(row)
	}
	return out, nil
}

// GetWorkspaceScript loads one custom script by tenant, workspace, and name.
func (s *Store) GetWorkspaceScript(ctx context.Context, r db.Reader, tenantID uuid.UUID, workspaceID public.WorkspaceID, name string) (domain.WorkspaceScript, error) {
	row, err := s.q.GetWorkspaceScript(ctx, raw.UnwrapReader(r), sqlcgen.GetWorkspaceScriptParams{
		TenantID:    tenantID,
		WorkspaceID: workspaceID.UUID(),
		Name:        name,
	})
	if err != nil {
		return domain.WorkspaceScript{}, translateError(err)
	}
	return toWorkspaceScript(row), nil
}

// InsertWorkspaceScript inserts a new custom script row, returning CodeConflict on duplicate name.
func (s *Store) InsertWorkspaceScript(ctx context.Context, tx db.Tx, script domain.WorkspaceScript) (domain.WorkspaceScript, error) {
	row, err := s.q.InsertWorkspaceScript(ctx, raw.UnwrapTx(tx), sqlcgen.InsertWorkspaceScriptParams{
		TenantID:     script.TenantID,
		WorkspaceID:  script.WorkspaceID.UUID(),
		Name:         script.Name,
		BaseExecutor: script.BaseExecutor,
		Script:       script.Script,
		Description:  script.Description,
		CreatedAt:    script.CreatedAt,
		UpdatedAt:    script.UpdatedAt,
	})
	if err != nil {
		return domain.WorkspaceScript{}, translateError(err)
	}
	return toWorkspaceScript(row), nil
}

// UpdateWorkspaceScript updates an existing custom script row, returning CodeNotFound if missing.
func (s *Store) UpdateWorkspaceScript(ctx context.Context, tx db.Tx, script domain.WorkspaceScript) (domain.WorkspaceScript, error) {
	row, err := s.q.UpdateWorkspaceScript(ctx, raw.UnwrapTx(tx), sqlcgen.UpdateWorkspaceScriptParams{
		TenantID:     script.TenantID,
		WorkspaceID:  script.WorkspaceID.UUID(),
		Name:         script.Name,
		BaseExecutor: script.BaseExecutor,
		Script:       script.Script,
		Description:  script.Description,
		UpdatedAt:    script.UpdatedAt,
	})
	if err != nil {
		return domain.WorkspaceScript{}, translateError(err)
	}
	return toWorkspaceScript(row), nil
}

// UpsertWorkspaceScript inserts or replaces a custom script row.
func (s *Store) UpsertWorkspaceScript(ctx context.Context, tx db.Tx, script domain.WorkspaceScript) (domain.WorkspaceScript, error) {
	row, err := s.q.UpsertWorkspaceScript(ctx, raw.UnwrapTx(tx), sqlcgen.UpsertWorkspaceScriptParams{
		TenantID:     script.TenantID,
		WorkspaceID:  script.WorkspaceID.UUID(),
		Name:         script.Name,
		BaseExecutor: script.BaseExecutor,
		Script:       script.Script,
		Description:  script.Description,
		CreatedAt:    script.CreatedAt,
		UpdatedAt:    script.UpdatedAt,
	})
	if err != nil {
		return domain.WorkspaceScript{}, translateError(err)
	}
	return toWorkspaceScript(row), nil
}

// DeleteWorkspaceScript deletes one custom script row, returning CodeNotFound if missing.
func (s *Store) DeleteWorkspaceScript(ctx context.Context, tx db.Tx, tenantID uuid.UUID, workspaceID public.WorkspaceID, name string) error {
	_, err := s.q.DeleteWorkspaceScript(ctx, raw.UnwrapTx(tx), sqlcgen.DeleteWorkspaceScriptParams{
		TenantID:    tenantID,
		WorkspaceID: workspaceID.UUID(),
		Name:        name,
	})
	return translateError(err)
}

func toWorkspaceScript(row sqlcgen.WsWorkspaceScript) domain.WorkspaceScript {
	return domain.WorkspaceScript{
		TenantID:     row.TenantID,
		WorkspaceID:  public.WorkspaceIDFromUUID(row.WorkspaceID),
		Name:         row.Name,
		BaseExecutor: row.BaseExecutor,
		Script:       row.Script,
		Description:  row.Description,
		CreatedAt:    row.CreatedAt,
		UpdatedAt:    row.UpdatedAt,
	}
}

package store

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen"
	mcppub "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// MCPServerView holds the safe, secret-free columns of public.agent_mcp_servers.
type MCPServerView struct {
	ID                 mcppub.ServerID
	TenantID           uuid.UUID
	OwnerScope         mcppub.OwnerScope
	OwnerUserID        *uuid.UUID
	Name               string
	Description        string
	Transport          mcppub.Transport
	ConfigJSON         []byte
	HeaderNames        []string
	Enabled            bool
	Status             mcppub.ServerStatus
	LastError          string
	ServerInstructions string
	ToolsJSON          []byte
	ToolCount          int32
	ToolsSyncedAt      *time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// MCPServerRecord extends MCPServerView with encrypted credential material for write/runtime use.
type MCPServerRecord struct {
	MCPServerView
	SecretCiphertext []byte
}

// CreateMCPServer inserts a new MCP server row and returns its secret-free projection.
func (s *Store) CreateMCPServer(ctx context.Context, tx db.Tx, rec MCPServerRecord) (MCPServerView, error) {
	headerNames := rec.HeaderNames
	if headerNames == nil {
		headerNames = []string{}
	}
	row, err := s.q.CreateMcpServer(ctx, raw.UnwrapTx(tx), sqlcgen.CreateMcpServerParams{
		ID:                 rec.ID.UUID(),
		TenantID:           rec.TenantID,
		OwnerScope:         string(rec.OwnerScope),
		OwnerUserID:        rec.OwnerUserID,
		Name:               rec.Name,
		Description:        rec.Description,
		Transport:          string(rec.Transport),
		ConfigJson:         rec.ConfigJSON,
		SecretCiphertext:   rec.SecretCiphertext,
		HeaderNames:        headerNames,
		Enabled:            rec.Enabled,
		Status:             string(rec.Status),
		LastError:          rec.LastError,
		ServerInstructions: rec.ServerInstructions,
		ToolsJson:          rec.ToolsJSON,
		ToolsSyncedAt:      rec.ToolsSyncedAt,
		CreatedAt:          rec.CreatedAt,
		UpdatedAt:          rec.UpdatedAt,
	})
	if err != nil {
		return MCPServerView{}, mapMCPStoreErr(ctx, err, "failed to create MCP server")
	}
	return mcpViewFromCreate(row), nil
}

// ListVisibleMCPServers lists all team-shared and caller-owned personal MCP servers in tenantID.
func (s *Store) ListVisibleMCPServers(
	ctx context.Context,
	r db.Reader,
	tenantID uuid.UUID,
	actorUserID *uuid.UUID,
	limit int32,
) ([]MCPServerView, error) {
	rows, err := s.q.ListVisibleMcpServers(ctx, raw.UnwrapReader(r), sqlcgen.ListVisibleMcpServersParams{
		TenantID:    tenantID,
		ActorUserID: actorUserID,
		RowLimit:    limit,
	})
	if err != nil {
		return nil, mapMCPStoreErr(ctx, err, "failed to list MCP servers")
	}
	out := make([]MCPServerView, 0, len(rows))
	for _, row := range rows {
		out = append(out, mcpViewFromList(row))
	}
	return out, nil
}

// ListMCPPromptIndex reads only enabled server labels and counts, never schemas or credentials.
func (s *Store) ListMCPPromptIndex(ctx context.Context, r db.Reader, tenant, user uuid.UUID) ([]mcppub.ServerSummary, error) {
	rows, err := s.q.ListMcpPromptIndex(ctx, raw.UnwrapReader(r), sqlcgen.ListMcpPromptIndexParams{
		TenantID: tenant, ActorUserID: user,
	})
	if err != nil {
		return nil, mapMCPStoreErr(ctx, err, "failed to load MCP index")
	}
	out := make([]mcppub.ServerSummary, 0, len(rows))
	for _, row := range rows {
		out = append(out, mcppub.ServerSummary{
			Name: row.Name, Description: row.Description, OwnerScope: mcppub.OwnerScope(row.OwnerScope),
			Transport: mcppub.Transport(row.Transport), Status: mcppub.ServerStatus(row.Status),
			Enabled: true, ToolCount: row.ToolCount,
		})
	}
	return out, nil
}

// GetMCPServerByID loads one MCP server row including secret_ciphertext for resolution/execution.
func (s *Store) GetMCPServerByID(ctx context.Context, r db.Reader, tenantID uuid.UUID, id mcppub.ServerID) (MCPServerRecord, error) {
	row, err := s.q.GetMcpServerByID(ctx, raw.UnwrapReader(r), sqlcgen.GetMcpServerByIDParams{
		TenantID: tenantID,
		ID:       id.UUID(),
	})
	if err != nil {
		return MCPServerRecord{}, mapMCPStoreErr(ctx, err, "failed to load MCP server")
	}
	return mcpRecordFromModel(row), nil
}

// GetMCPServerForUpdate locks and loads one MCP server row for transactional mutation.
func (s *Store) GetMCPServerForUpdate(ctx context.Context, tx db.Tx, tenantID uuid.UUID, id mcppub.ServerID) (MCPServerRecord, error) {
	row, err := s.q.GetMcpServerForUpdate(ctx, raw.UnwrapTx(tx), sqlcgen.GetMcpServerForUpdateParams{
		TenantID: tenantID,
		ID:       id.UUID(),
	})
	if err != nil {
		return MCPServerRecord{}, mapMCPStoreErr(ctx, err, "failed to lock MCP server")
	}
	return mcpRecordFromModel(row), nil
}

// FindVisibleMCPServersByName finds visible personal and/or team servers matching name case-insensitively.
func (s *Store) FindVisibleMCPServersByName(
	ctx context.Context,
	r db.Reader,
	tenantID uuid.UUID,
	actorUserID *uuid.UUID,
	name string,
) ([]MCPServerRecord, error) {
	rows, err := s.q.FindVisibleMcpServersByName(ctx, raw.UnwrapReader(r), sqlcgen.FindVisibleMcpServersByNameParams{
		TenantID:    tenantID,
		Name:        name,
		ActorUserID: actorUserID,
	})
	if err != nil {
		return nil, mapMCPStoreErr(ctx, err, "failed to look up MCP server by name")
	}
	out := make([]MCPServerRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, mcpRecordFromModel(row))
	}
	return out, nil
}

// UpdateMCPServer persists editable metadata, transport config, secrets, and state for one MCP server.
func (s *Store) UpdateMCPServer(ctx context.Context, tx db.Tx, rec MCPServerRecord) (MCPServerView, error) {
	headerNames := rec.HeaderNames
	if headerNames == nil {
		headerNames = []string{}
	}
	row, err := s.q.UpdateMcpServer(ctx, raw.UnwrapTx(tx), sqlcgen.UpdateMcpServerParams{
		TenantID:           rec.TenantID,
		ID:                 rec.ID.UUID(),
		Name:               rec.Name,
		Description:        rec.Description,
		Transport:          string(rec.Transport),
		ConfigJson:         rec.ConfigJSON,
		SecretCiphertext:   rec.SecretCiphertext,
		HeaderNames:        headerNames,
		Enabled:            rec.Enabled,
		Status:             string(rec.Status),
		LastError:          rec.LastError,
		ServerInstructions: rec.ServerInstructions,
		ToolsJson:          rec.ToolsJSON,
		ToolsSyncedAt:      rec.ToolsSyncedAt,
		UpdatedAt:          rec.UpdatedAt,
	})
	if err != nil {
		return MCPServerView{}, mapMCPStoreErr(ctx, err, "failed to update MCP server")
	}
	return mcpViewFromUpdate(row), nil
}

// UpdateMCPServerRuntimeState persists the latest connection status, error, instructions, and discovered tools.
func (s *Store) UpdateMCPServerRuntimeState(
	ctx context.Context,
	tx db.Tx,
	tenantID uuid.UUID,
	id mcppub.ServerID,
	status mcppub.ServerStatus,
	lastError, instructions string,
	toolsJSON []byte,
	syncedAt *time.Time,
	updatedAt time.Time,
) (MCPServerView, error) {
	row, err := s.q.UpdateMcpServerRuntimeState(ctx, raw.UnwrapTx(tx), sqlcgen.UpdateMcpServerRuntimeStateParams{
		TenantID:           tenantID,
		ID:                 id.UUID(),
		Status:             string(status),
		LastError:          lastError,
		ServerInstructions: instructions,
		ToolsJson:          toolsJSON,
		ToolsSyncedAt:      syncedAt,
		UpdatedAt:          updatedAt,
	})
	if err != nil {
		return MCPServerView{}, mapMCPStoreErr(ctx, err, "failed to update MCP server runtime state")
	}
	return mcpViewFromRuntimeUpdate(row), nil
}

// TransferMCPServerScope updates the ownership scope and owner_user_id of one MCP server.
func (s *Store) TransferMCPServerScope(
	ctx context.Context,
	tx db.Tx,
	tenantID uuid.UUID,
	id mcppub.ServerID,
	scope mcppub.OwnerScope,
	ownerUserID *uuid.UUID,
	updatedAt time.Time,
) (MCPServerView, error) {
	row, err := s.q.TransferMcpServerScope(ctx, raw.UnwrapTx(tx), sqlcgen.TransferMcpServerScopeParams{
		TenantID:    tenantID,
		ID:          id.UUID(),
		OwnerScope:  string(scope),
		OwnerUserID: ownerUserID,
		UpdatedAt:   updatedAt,
	})
	if err != nil {
		return MCPServerView{}, mapMCPStoreErr(ctx, err, "failed to transfer MCP server scope")
	}
	return mcpViewFromTransfer(row), nil
}

// DeleteMCPServer removes one MCP server row and reports whether a row was deleted.
func (s *Store) DeleteMCPServer(ctx context.Context, tx db.Tx, tenantID uuid.UUID, id mcppub.ServerID) (bool, error) {
	n, err := s.q.DeleteMcpServer(ctx, raw.UnwrapTx(tx), sqlcgen.DeleteMcpServerParams{
		TenantID: tenantID,
		ID:       id.UUID(),
	})
	if err != nil {
		return false, mapMCPStoreErr(ctx, err, "failed to delete MCP server")
	}
	return n > 0, nil
}

func mapMCPStoreErr(ctx context.Context, err error, msg string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return apperr.New(apperr.KindNotFound, mcppub.CodeServerNotFound, "MCP server not found")
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pgErr.Code {
		case pgerrcode.UniqueViolation:
			return apperr.Wrap(err, apperr.KindConflict, mcppub.CodeServerNameConflict, "an MCP server with that name already exists in this scope")
		case pgerrcode.CheckViolation:
			return apperr.WrapFieldError(err, mcppub.CodeInvalidInput, "MCP server violates storage constraints", "server", apperr.ViolationInvalidFormat, "MCP server violates storage constraints")
		case pgerrcode.QueryCanceled:
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
	}
	return apperr.Wrap(err, apperr.KindInternal, mcppub.CodeStoreFailed, msg)
}

func mcpRecordFromModel(r sqlcgen.AgentMcpServer) MCPServerRecord {
	view := MCPServerView{
		ID:                 mcppub.ServerIDFromUUID(r.ID),
		TenantID:           r.TenantID,
		OwnerScope:         mcppub.OwnerScope(r.OwnerScope),
		OwnerUserID:        r.OwnerUserID,
		Name:               r.Name,
		Description:        r.Description,
		Transport:          mcppub.Transport(r.Transport),
		ConfigJSON:         r.ConfigJson,
		HeaderNames:        r.HeaderNames,
		Enabled:            r.Enabled,
		Status:             mcppub.ServerStatus(r.Status),
		LastError:          r.LastError,
		ServerInstructions: r.ServerInstructions,
		ToolsJSON:          r.ToolsJson,
		ToolsSyncedAt:      r.ToolsSyncedAt,
		CreatedAt:          r.CreatedAt.UTC(),
		UpdatedAt:          r.UpdatedAt.UTC(),
	}
	return MCPServerRecord{MCPServerView: view, SecretCiphertext: r.SecretCiphertext}
}

func mcpViewFromCreate(r sqlcgen.CreateMcpServerRow) MCPServerView {
	return MCPServerView{
		ID: mcppub.ServerIDFromUUID(r.ID), TenantID: r.TenantID, OwnerScope: mcppub.OwnerScope(r.OwnerScope),
		OwnerUserID: r.OwnerUserID, Name: r.Name, Description: r.Description, Transport: mcppub.Transport(r.Transport),
		ConfigJSON: r.ConfigJson, HeaderNames: r.HeaderNames, Enabled: r.Enabled, Status: mcppub.ServerStatus(r.Status),
		LastError: r.LastError, ServerInstructions: r.ServerInstructions, ToolsJSON: r.ToolsJson,
		ToolsSyncedAt: r.ToolsSyncedAt, CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC(),
	}
}

func mcpViewFromList(r sqlcgen.ListVisibleMcpServersRow) MCPServerView {
	return MCPServerView{
		ID: mcppub.ServerIDFromUUID(r.ID), TenantID: r.TenantID, OwnerScope: mcppub.OwnerScope(r.OwnerScope),
		OwnerUserID: r.OwnerUserID, Name: r.Name, Description: r.Description, Transport: mcppub.Transport(r.Transport),
		ConfigJSON: r.ConfigJson, HeaderNames: r.HeaderNames, Enabled: r.Enabled, Status: mcppub.ServerStatus(r.Status),
		LastError: r.LastError, ServerInstructions: r.ServerInstructions, ToolCount: r.ToolCount,
		ToolsSyncedAt: r.ToolsSyncedAt, CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC(),
	}
}

func mcpViewFromUpdate(r sqlcgen.UpdateMcpServerRow) MCPServerView {
	return MCPServerView{
		ID: mcppub.ServerIDFromUUID(r.ID), TenantID: r.TenantID, OwnerScope: mcppub.OwnerScope(r.OwnerScope),
		OwnerUserID: r.OwnerUserID, Name: r.Name, Description: r.Description, Transport: mcppub.Transport(r.Transport),
		ConfigJSON: r.ConfigJson, HeaderNames: r.HeaderNames, Enabled: r.Enabled, Status: mcppub.ServerStatus(r.Status),
		LastError: r.LastError, ServerInstructions: r.ServerInstructions, ToolsJSON: r.ToolsJson,
		ToolsSyncedAt: r.ToolsSyncedAt, CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC(),
	}
}

func mcpViewFromRuntimeUpdate(r sqlcgen.UpdateMcpServerRuntimeStateRow) MCPServerView {
	return MCPServerView{
		ID: mcppub.ServerIDFromUUID(r.ID), TenantID: r.TenantID, OwnerScope: mcppub.OwnerScope(r.OwnerScope),
		OwnerUserID: r.OwnerUserID, Name: r.Name, Description: r.Description, Transport: mcppub.Transport(r.Transport),
		ConfigJSON: r.ConfigJson, HeaderNames: r.HeaderNames, Enabled: r.Enabled, Status: mcppub.ServerStatus(r.Status),
		LastError: r.LastError, ServerInstructions: r.ServerInstructions, ToolsJSON: r.ToolsJson,
		ToolsSyncedAt: r.ToolsSyncedAt, CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC(),
	}
}

func mcpViewFromTransfer(r sqlcgen.TransferMcpServerScopeRow) MCPServerView {
	return MCPServerView{
		ID: mcppub.ServerIDFromUUID(r.ID), TenantID: r.TenantID, OwnerScope: mcppub.OwnerScope(r.OwnerScope),
		OwnerUserID: r.OwnerUserID, Name: r.Name, Description: r.Description, Transport: mcppub.Transport(r.Transport),
		ConfigJSON: r.ConfigJson, HeaderNames: r.HeaderNames, Enabled: r.Enabled, Status: mcppub.ServerStatus(r.Status),
		LastError: r.LastError, ServerInstructions: r.ServerInstructions, ToolsJSON: r.ToolsJson,
		ToolsSyncedAt: r.ToolsSyncedAt, CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC(),
	}
}

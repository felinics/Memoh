// Package registry manages Workspace records.
package registry

import (
	"context"
	"errors"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// CreateWorkspaceInput carries Workspace creation parameters.
type CreateWorkspaceInput struct {
	Ownership string
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// Name is the requested display name.
	Name string
}

// GetWorkspaceInput identifies a Workspace within a tenant.
type GetWorkspaceInput struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// WorkspaceID identifies the Workspace.
	WorkspaceID public.WorkspaceID
}

// AccessInput carries a member grant override request on a team workspace.
type AccessInput struct {
	RestrictTeam bool
	WorkspaceID  public.WorkspaceID
	User         uuid.UUID
	Access       string
}

// Dependencies carries the registry feature collaborators.
type Dependencies struct {
	*shared.Base
	Credentials  *credential.Service
	Machines     shared.MachineReader
	CursorSealer *pagination.Sealer
}

// Service creates and reads Workspace records.
type Service struct {
	*shared.Base
	credentials  *credential.Service
	machines     shared.MachineReader
	cursorSealer *pagination.Sealer
}

// New returns a registry service.
func New(deps Dependencies) *Service {
	return &Service{
		Base:         deps.Base,
		credentials:  deps.Credentials,
		machines:     deps.Machines,
		cursorSealer: deps.CursorSealer,
	}
}

// CreateWorkspace creates a Workspace.
func (s *Service) CreateWorkspace(ctx context.Context, in CreateWorkspaceInput) (domain.WorkspaceInfo, error) {
	if err := s.Enabled(ctx, in.TenantID); err != nil {
		return domain.WorkspaceInfo{}, err
	}
	candidate, err := domain.NewRegistration(in.TenantID, in.Name, s.Now())
	if err != nil {
		return domain.WorkspaceInfo{}, err
	}
	v, err := shared.Visibility(ctx, in.TenantID, public.PermManage)
	if err != nil {
		return domain.WorkspaceInfo{}, err
	}
	var created domain.Registration
	if err := s.WriteTx(ctx, in.TenantID, func(txCtx context.Context, tx db.Tx) error {
		if e := s.LockActor(txCtx, tx, in.TenantID); e != nil {
			return e
		}
		current, e := s.CurrentVisibility(txCtx, tx, in.TenantID, v, public.PermManage)
		if e != nil {
			return e
		}
		if e = assignOwner(&candidate, in.Ownership, current); e != nil {
			return e
		}
		var insertErr error
		created, insertErr = s.Store.InsertWorkspace(txCtx, tx, candidate)
		return insertErr
	}); err != nil {
		return domain.WorkspaceInfo{}, err
	}
	return s.describe(ctx, created), nil
}

// GetWorkspace returns one visible Workspace.
func (s *Service) GetWorkspace(ctx context.Context, in GetWorkspaceInput) (domain.WorkspaceInfo, error) {
	if err := s.Enabled(ctx, in.TenantID); err != nil {
		return domain.WorkspaceInfo{}, err
	}
	var workspace domain.Registration
	err := s.AccessTx(ctx, in.TenantID, func(readCtx context.Context, r db.Tx) error {
		var getErr error
		workspace, getErr = s.Accessible(readCtx, r, in.TenantID, in.WorkspaceID, public.PermRead)
		return getErr
	})
	if err != nil {
		return domain.WorkspaceInfo{}, err
	}
	return s.describe(ctx, workspace), nil
}

// ListWorkspaces pages over registrations, not the changing set of online machines.
func (s *Service) ListWorkspaces(ctx context.Context, size int32, token string) (pagination.PageResult[domain.WorkspaceInfo], error) {
	var page pagination.PageResult[domain.WorkspaceInfo]
	registrations, err := s.listRegistrations(ctx, size, token)
	if err != nil {
		return page, err
	}
	// Only observe the visible page, after releasing the database transaction.
	page.NextPageToken, page.PrevPageToken = registrations.NextPageToken, registrations.PrevPageToken
	page.NeedsFirstPageFallback = registrations.NeedsFirstPageFallback
	page.Items = s.describePage(ctx, registrations.Items)
	return page, nil
}

func (s *Service) listRegistrations(ctx context.Context, size int32, token string) (pagination.PageResult[domain.Registration], error) {
	var page pagination.PageResult[domain.Registration]
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return page, err
	}
	if err = s.Enabled(ctx, ac.TenantID); err != nil {
		return page, err
	}
	size, err = pagination.ValidatePageSize(size, pagination.DefaultPageSize, pagination.MaxPageSize)
	if err != nil {
		return page, err
	}
	v, err := shared.Visibility(ctx, ac.TenantID, public.PermRead)
	if err != nil {
		return page, err
	}
	err = s.AccessTx(ctx, ac.TenantID, func(c context.Context, r db.Tx) error {
		current, e := s.CurrentVisibility(c, r, ac.TenantID, v, public.PermRead)
		if e != nil {
			return e
		}
		page, e = s.visiblePage(c, r, ac, current, size, token)
		return e
	})
	return page, err
}

// Bind both directions to the effective scope, not the original session snapshot.
func (s *Service) visiblePage(ctx context.Context, r db.Reader, ac authctx.AuthContext, v domain.Visibility, size int32, token string) (pagination.PageResult[domain.Registration], error) {
	var page pagination.PageResult[domain.Registration]
	principal := authctx.ResolveTenantAuditActor(ctx, ac.ActorID).ActorID
	filter := pagination.NewFilterHasher().UUID("actor", &principal).UUID("viewer", v.Viewer).Bool("team", v.Team).UUID("team_subject", v.TeamSubject).Hex()
	scope, err := pagination.BindScope("/memoh.workspace.v1.WorkspaceService/ListWorkspaces", pagination.PrincipalTenant(ac.TenantID), "id", pagination.SortDesc, filter)
	if err != nil {
		return page, err
	}
	cursor, err := s.cursorSealer.Open(token, scope)
	if err != nil {
		return page, err
	}
	if err = cursor.RequireNoPrimaryValue(); err != nil {
		return page, err
	}
	if err = cursor.RequireUUID(); err != nil {
		return page, err
	}
	rows, listErr := s.Store.ListWorkspaces(ctx, r, ac.TenantID, v, cursor.UUIDParam(), cursor.IsBackward(), size+1)
	if listErr != nil {
		return page, listErr
	}
	return pagination.FinalizePageWithFallback(ctx, s.cursorSealer, scope, cursor, rows, size,
		func(w domain.Registration) pagination.Cursor { return pagination.UUIDKeyCursor(w.ID.UUID()) },
		func(fbCtx context.Context) ([]domain.Registration, error) {
			return s.Store.ListWorkspaces(fbCtx, r, ac.TenantID, v, nil, false, size+1)
		})
}

func (s *Service) describe(ctx context.Context, record domain.Registration) domain.WorkspaceInfo {
	return s.describePage(ctx, []domain.Registration{record})[0]
}

// An access revision fences users, not machines. A route survives a pause,
// but a revoked credential may linger locally while its close notice is in flight.
func (s *Service) describePage(ctx context.Context, records []domain.Registration) []domain.WorkspaceInfo {
	items := make([]domain.WorkspaceInfo, len(records))
	targets := make(map[int]shared.Machine)
	var ids []uuid.UUID
	for i, record := range records {
		items[i] = domain.WorkspaceInfo{Registration: record, Environment: public.EnvironmentInfo{Availability: public.UnknownAvailability}}
		if record.Lifecycle != domain.Registered || record.Provider != domain.UserMachine || s.machines == nil {
			continue
		}
		target, err := s.machines.Machine(record.TenantID, record.ID)
		if errors.Is(err, public.ErrWorkspaceOffline) {
			items[i].Environment.Availability = public.Offline
			continue
		}
		if err != nil || target.Tenant != record.TenantID || target.Workspace != record.ID || target.Credential.IsZero() {
			continue
		}
		targets[i] = target
		ids = append(ids, record.ID.UUID())
	}
	if len(ids) == 0 {
		return items
	}
	tenant := records[0].TenantID
	var active map[public.WorkspaceID]domain.CredentialID
	err := s.ReadTx(ctx, tenant, func(c context.Context, r db.Reader) error {
		var e error
		active, e = s.Store.ActiveRoutes(c, r, tenant, ids)
		return e
	})
	if err != nil {
		return items
	}
	for i, target := range targets {
		if active[target.Workspace] != target.Credential {
			items[i].Environment.Availability = public.Offline
			continue
		}
		items[i].Environment = target.Environment
	}
	return items
}

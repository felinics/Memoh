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
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// RegisterMachineInput names a machine in the caller's tenant.
type RegisterMachineInput struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// Name is the requested display name.
	Name string
	// OwnerScope selects user-private (default) or tenant-shared ownership.
	OwnerScope domain.OwnerScope
}

// GetWorkspaceInput identifies a Workspace within a tenant.
type GetWorkspaceInput struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// WorkspaceID identifies the Workspace.
	WorkspaceID public.WorkspaceID
}

// ExecutionReader serves recent execution projections from Redis.
type ExecutionReader interface {
	Enabled() bool
	GetSummary(context.Context, uuid.UUID, public.WorkspaceID, domain.ExecutionID) (domain.ExecutionSummary, bool, error)
	ListSummaries(context.Context, uuid.UUID, public.WorkspaceID, int, string) ([]domain.ExecutionSummary, string, error)
}

// Dependencies carries the registry feature collaborators.
type Dependencies struct {
	*shared.Base
	Credentials  *credential.Service
	Machines     shared.MachineDiscovery
	CursorSealer *pagination.Sealer
	Executions   ExecutionReader
}

// Service creates and reads Workspace records.
type Service struct {
	*shared.Base
	credentials  *credential.Service
	machines     shared.MachineDiscovery
	cursorSealer *pagination.Sealer
	executions   ExecutionReader
}

// Only the source query is optional when returning a committed change.
type routeLookupError struct{ error }

func (e *routeLookupError) Unwrap() error { return e.error }

// New returns a registry service.
func New(deps Dependencies) *Service {
	return &Service{
		Base:         deps.Base,
		credentials:  deps.Credentials,
		machines:     deps.Machines,
		cursorSealer: deps.CursorSealer,
		executions:   deps.Executions,
	}
}

// RegisterMachine creates a registration for a user machine.
func (s *Service) RegisterMachine(ctx context.Context, in RegisterMachineInput) (domain.WorkspaceInfo, error) {
	caller, err := shared.Caller(ctx, in.TenantID)
	if err != nil {
		return domain.WorkspaceInfo{}, err
	}
	requiredPerm, err := shared.RequireCreateScope(ctx, caller, in.OwnerScope)
	if err != nil {
		return domain.WorkspaceInfo{}, err
	}
	candidate, err := domain.NewRegistration(in.TenantID, in.Name, in.OwnerScope, caller.MemberID, s.Now())
	if err != nil {
		return domain.WorkspaceInfo{}, err
	}
	var created domain.Registration
	if err := s.MemberPermissionTx(ctx, in.TenantID, caller, requiredPerm, func(txCtx context.Context, tx db.Tx) error {
		var e error
		created, e = s.Store.InsertWorkspace(txCtx, tx, candidate)
		return e
	}); err != nil {
		return domain.WorkspaceInfo{}, err
	}
	// At commit the new ID has no native binding yet.
	// A failed probe must not turn a committed creation into an error.
	info := workspaceInfo(created)
	if s.canObserve(created) {
		info.Environment.Availability = public.Offline
	}
	return info, nil
}

// GetWorkspace returns one visible Workspace.
func (s *Service) GetWorkspace(ctx context.Context, in GetWorkspaceInput) (domain.WorkspaceInfo, error) {
	workspace, err := s.readWorkspace(ctx, in)
	if err != nil {
		return domain.WorkspaceInfo{}, err
	}
	return s.describe(ctx, workspace)
}

// CheckWorkspaceBinding requires an active registration, not a live machine.
func (s *Service) CheckWorkspaceBinding(ctx context.Context, id public.WorkspaceID) error {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return err
	}
	workspace, err := s.readWorkspace(ctx, GetWorkspaceInput{TenantID: ac.TenantID, WorkspaceID: id})
	if err != nil {
		return err
	}
	return workspace.RequireActive()
}

// CheckMemberWorkspaceBinding validates an active workspace registration for an explicit tenant member
// (used by server-verified managed subagent spawns executing under a machine tool credential).
func (s *Service) CheckMemberWorkspaceBinding(ctx context.Context, tenantID, memberID uuid.UUID, id public.WorkspaceID) error {
	if tenantID == uuid.Nil() || memberID == uuid.Nil() || id.IsZero() {
		return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace access denied")
	}
	var reg domain.Registration
	err := s.AccessTx(ctx, tenantID, func(readCtx context.Context, r db.Tx) error {
		var getErr error
		reg, getErr = s.VisibleRegistrationTx(readCtx, r, tenantID, id, domain.Caller{MemberID: memberID})
		return getErr
	})
	if err != nil {
		return err
	}
	return reg.RequireActive()
}

// ListWorkspaces pages over registrations, not the changing set of online machines.
func (s *Service) ListWorkspaces(ctx context.Context, size int32, token string) (pagination.PageResult[domain.WorkspaceInfo], error) {
	var page pagination.PageResult[domain.WorkspaceInfo]
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return page, err
	}
	size, err = pagination.ValidatePageSize(size, pagination.DefaultPageSize, pagination.MaxPageSize)
	if err != nil {
		return page, err
	}
	caller, actor, err := shared.ExecutionActor(ctx, ac.TenantID)
	if err != nil {
		return page, err
	}
	// Bind both directions to the acting credential and its member, not just the tenant.
	filter := pagination.NewFilterHasher().UUID("actor", &actor.ActorID).
		String("credential_kind", string(actor.CredentialKind)).UUID("member", &caller.MemberID).Hex()
	var registrations pagination.PageResult[domain.Registration]
	err = s.AccessTx(ctx, ac.TenantID, func(c context.Context, tx db.Tx) error {
		if e := s.CheckMember(c, tx, ac.TenantID, caller); e != nil {
			return e
		}
		var e error
		registrations, e = s.registrationPage(c, tx, ac.TenantID, caller, filter, size, token)
		return e
	})
	if err != nil {
		return page, err
	}
	var observe []public.WorkspaceID
	for _, w := range registrations.Items {
		if s.canObserve(w) {
			observe = append(observe, w.ID)
		}
	}
	if len(observe) == 0 {
		// Without discovery the selection snapshot is also the delivery snapshot.
		page.Items = make([]domain.WorkspaceInfo, len(registrations.Items))
		for i, w := range registrations.Items {
			page.Items[i] = workspaceInfo(w)
		}
	} else {
		targets := s.machines.Machines(ctx, ac.TenantID, observe)
		page.Items, err = s.describePage(ctx, ac.TenantID, registrations.Items, targets)
		if err != nil {
			return pagination.PageResult[domain.WorkspaceInfo]{}, err
		}
	}
	page.NextPageToken, page.PrevPageToken = registrations.NextPageToken, registrations.PrevPageToken
	page.NeedsFirstPageFallback = registrations.NeedsFirstPageFallback
	return page, nil
}

// ListMemberWorkspaces returns one page of workspaces visible to an explicit
// verified tenant member without requiring a customer session on ctx.
func (s *Service) ListMemberWorkspaces(
	ctx context.Context,
	tenantID, memberID uuid.UUID,
	size int32,
	token string,
) (pagination.PageResult[domain.WorkspaceInfo], error) {
	var page pagination.PageResult[domain.WorkspaceInfo]
	if tenantID == uuid.Nil() || memberID == uuid.Nil() {
		return page, shared.Forbidden()
	}
	size, err := pagination.ValidatePageSize(size, pagination.DefaultPageSize, pagination.MaxPageSize)
	if err != nil {
		return page, err
	}
	caller := domain.Caller{MemberID: memberID}
	filter := pagination.NewFilterHasher().UUID("member", &caller.MemberID).Hex()
	var registrations pagination.PageResult[domain.Registration]
	err = s.AccessTx(ctx, tenantID, func(c context.Context, tx db.Tx) error {
		if e := s.CheckMember(c, tx, tenantID, caller); e != nil {
			return e
		}
		var e error
		registrations, e = s.registrationPage(c, tx, tenantID, caller, filter, size, token)
		return e
	})
	if err != nil {
		return page, err
	}
	var observe []public.WorkspaceID
	for _, w := range registrations.Items {
		if s.canObserve(w) {
			observe = append(observe, w.ID)
		}
	}
	if len(observe) == 0 {
		page.Items = make([]domain.WorkspaceInfo, len(registrations.Items))
		for i, w := range registrations.Items {
			page.Items[i] = workspaceInfo(w)
		}
	} else {
		targets := s.machines.Machines(ctx, tenantID, observe)
		page.Items, err = s.describePageForCaller(ctx, tenantID, caller, registrations.Items, targets)
		if err != nil {
			return pagination.PageResult[domain.WorkspaceInfo]{}, err
		}
	}
	page.NextPageToken, page.PrevPageToken = registrations.NextPageToken, registrations.PrevPageToken
	page.NeedsFirstPageFallback = registrations.NeedsFirstPageFallback
	return page, nil
}

func (s *Service) readWorkspace(ctx context.Context, in GetWorkspaceInput) (domain.Registration, error) {
	caller, err := shared.Caller(ctx, in.TenantID)
	if err != nil {
		return domain.Registration{}, err
	}
	var workspace domain.Registration
	err = s.AccessTx(ctx, in.TenantID, func(readCtx context.Context, r db.Tx) error {
		var getErr error
		workspace, getErr = s.VisibleRegistrationTx(readCtx, r, in.TenantID, in.WorkspaceID, caller)
		return getErr
	})
	if err != nil {
		return domain.Registration{}, err
	}
	return workspace, nil
}

func (s *Service) registrationPage(ctx context.Context, r db.Reader, tenant uuid.UUID, caller domain.Caller, filter string, size int32, token string) (pagination.PageResult[domain.Registration], error) {
	var page pagination.PageResult[domain.Registration]
	scope, err := pagination.BindScope("/memoh.workspace.v1.WorkspaceService/ListWorkspaces", pagination.PrincipalTenant(tenant), "id", pagination.SortDesc, filter)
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
	rows, listErr := s.Store.ListWorkspaces(ctx, r, tenant, caller, cursor.UUIDParam(), cursor.IsBackward(), size+1)
	if listErr != nil {
		return page, listErr
	}
	return pagination.FinalizePageWithFallback(ctx, s.cursorSealer, scope, cursor, rows, size,
		func(w domain.Registration) pagination.Cursor { return pagination.UUIDKeyCursor(w.ID.UUID()) },
		func(fbCtx context.Context) ([]domain.Registration, error) {
			return s.Store.ListWorkspaces(fbCtx, r, tenant, caller, nil, false, size+1)
		})
}

func workspaceInfo(record domain.Registration) domain.WorkspaceInfo {
	return domain.WorkspaceInfo{Registration: record, Environment: public.EnvironmentInfo{Availability: public.UnknownAvailability}}
}

func (s *Service) describe(ctx context.Context, record domain.Registration) (domain.WorkspaceInfo, error) {
	if !s.canObserve(record) {
		return workspaceInfo(record), nil
	}
	target, err := s.machines.Machine(ctx, record.TenantID, record.ID)
	if errors.Is(err, public.ErrWorkspaceOffline) {
		target = shared.Machine{Tenant: record.TenantID, Workspace: record.ID, Environment: public.EnvironmentInfo{Availability: public.Offline}}
	} else if err != nil {
		// Discovery reports unavailable observations as unknown. A forwarded
		// probe can also fail while authorizing the caller.
		return domain.WorkspaceInfo{}, err
	}
	items, err := s.describePage(ctx, record.TenantID, []domain.Registration{record}, map[public.WorkspaceID]shared.Machine{record.ID: target})
	if err != nil {
		return domain.WorkspaceInfo{}, err
	}
	if len(items) == 0 {
		return domain.WorkspaceInfo{}, public.ErrNotFound()
	}
	return items[0], nil
}

func (s *Service) canObserve(record domain.Registration) bool {
	return s.machines != nil && record.Lifecycle == domain.Registered
}

// Discovery runs outside both transactions. Even a failed or empty observation
// must not deliver a stale registration or cursor after membership is revoked.
func (s *Service) describePage(ctx context.Context, tenant uuid.UUID, records []domain.Registration, targets map[public.WorkspaceID]shared.Machine) ([]domain.WorkspaceInfo, error) {
	caller, err := shared.Caller(ctx, tenant)
	if err != nil {
		return nil, err
	}
	return s.describePageForCaller(ctx, tenant, caller, records, targets)
}

func (s *Service) describePageForCaller(ctx context.Context, tenant uuid.UUID, caller domain.Caller, records []domain.Registration, targets map[public.WorkspaceID]shared.Machine) ([]domain.WorkspaceInfo, error) {
	ids := make([]uuid.UUID, len(records))
	for i, w := range records {
		ids[i] = w.ID.UUID()
	}
	items := make([]domain.WorkspaceInfo, 0, len(records))
	var visible []int
	err := s.AccessTx(ctx, tenant, func(c context.Context, tx db.Tx) error {
		items = items[:0]
		visible = visible[:0]
		if e := s.CheckMember(c, tx, tenant, caller); e != nil {
			return e
		}
		page, e := s.Store.RecheckWorkspacePage(c, tx, tenant, ids)
		if e != nil {
			return e
		}
		for _, prior := range records {
			w, ok := page[prior.ID]
			if !ok || !w.VisibleTo(caller) {
				continue
			}
			items = append(items, workspaceInfo(w))
			if prior.AccessRevision == w.AccessRevision && s.canObserve(w) {
				visible = append(visible, len(items)-1)
			}
		}
		return s.verifyMachines(c, tx, tenant, items, visible, targets)
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

// A route can outlive its credential. Verify the visible candidates together
// before exposing any capabilities.
func (s *Service) verifyMachines(ctx context.Context, r db.Reader, tenant uuid.UUID, items []domain.WorkspaceInfo, visible []int, targets map[public.WorkspaceID]shared.Machine) error {
	ids := make([]uuid.UUID, 0, len(visible))
	candidates := make([]int, 0, len(visible))
	for _, idx := range visible {
		item := &items[idx]
		target, ok := targets[item.ID]
		if !ok || target.Tenant != tenant || target.Workspace != item.ID {
			continue
		}
		if target.Environment.Availability == public.Offline {
			item.Environment.Availability = public.Offline
		} else if target.Environment.Availability == public.Online && target.Matches(item.Registration) {
			ids = append(ids, item.ID.UUID())
			candidates = append(candidates, idx)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	active, err := s.ActiveVerifiedRoutes(ctx, r, tenant, ids)
	if err != nil {
		return &routeLookupError{err}
	}
	for _, idx := range candidates {
		item := &items[idx]
		target := targets[item.ID]
		if !active[item.ID].Matches(target.Credential, target.Start, target.Epoch) {
			item.Environment.Availability = public.Offline
			continue
		}
		item.Environment = target.Environment
		item.SupportsACP = target.ACP
	}
	return nil
}

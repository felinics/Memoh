package registry

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// ScriptCatalog reports detected builtin executors and registered custom scripts for one workspace.
type ScriptCatalog struct {
	BuiltinExecutors []string
	CustomScripts    []domain.WorkspaceScript
}

// UpsertScriptInput creates or updates a custom script derived from one builtin executor.
type UpsertScriptInput struct {
	TenantID     uuid.UUID
	WorkspaceID  public.WorkspaceID
	Name         string
	BaseExecutor string
	Script       string
	Description  string
	CreateOnly   bool
	UpdateOnly   bool
}

// ListWorkspaceScripts returns auto-detected builtin executors (when online) and
// persisted custom scripts for a visible workspace.
func (s *Service) ListWorkspaceScripts(ctx context.Context, tenantID uuid.UUID, workspaceID public.WorkspaceID) (ScriptCatalog, error) {
	ws, err := s.readWorkspace(ctx, GetWorkspaceInput{TenantID: tenantID, WorkspaceID: workspaceID})
	if err != nil {
		return ScriptCatalog{}, err
	}
	var scripts []domain.WorkspaceScript
	if readErr := s.readScripts(ctx, ws, func(rCtx context.Context, r db.Reader) error {
		var listErr error
		scripts, listErr = s.Store.ListWorkspaceScripts(rCtx, r, tenantID, ws.ID, domain.MaxWorkspaceScripts)
		return listErr
	}); readErr != nil {
		return ScriptCatalog{}, readErr
	}
	info, err := s.describe(ctx, ws)
	if err != nil {
		return ScriptCatalog{}, err
	}
	var builtins []string
	if info.Environment.Availability == public.Online {
		builtins = info.Environment.InterpreterList()
	}
	return ScriptCatalog{
		BuiltinExecutors: builtins,
		CustomScripts:    scripts,
	}, nil
}

// UpsertWorkspaceScript registers or updates a derived custom script on an active online workspace.
// BaseExecutor must match an available builtin executor, and Name must not collide with any builtin.
func (s *Service) UpsertWorkspaceScript(ctx context.Context, in UpsertScriptInput) (domain.WorkspaceScript, error) {
	if in.CreateOnly && in.UpdateOnly {
		return domain.WorkspaceScript{}, apperr.FieldError(
			public.CodeInvalidInput,
			"create_only and update_only are mutually exclusive",
			"create_only",
			apperr.ViolationInvalidFormat,
			"specify at most one of create_only or update_only",
		)
	}
	name, err := domain.ValidateScriptName(in.Name)
	if err != nil {
		return domain.WorkspaceScript{}, err
	}
	ws, err := s.readWorkspace(ctx, GetWorkspaceInput{TenantID: in.TenantID, WorkspaceID: in.WorkspaceID})
	if err != nil {
		return domain.WorkspaceScript{}, err
	}
	if activeErr := ws.RequireActive(); activeErr != nil {
		return domain.WorkspaceScript{}, activeErr
	}
	info, err := s.describe(ctx, ws)
	if err != nil {
		return domain.WorkspaceScript{}, err
	}
	if info.Environment.Availability != public.Online {
		return domain.WorkspaceScript{}, apperr.New(apperr.KindPrecondition, public.CodeWorkspaceOffline, "workspace must be online to validate builtin base executor")
	}
	builtins := info.Environment.InterpreterList()
	if hasExecutorCaseInsensitive(builtins, name) {
		return domain.WorkspaceScript{}, apperr.New(apperr.KindConflict, public.CodeConflict, "custom script name conflicts with a builtin executor")
	}
	caller, err := shared.Caller(ctx, in.TenantID)
	if err != nil {
		return domain.WorkspaceScript{}, err
	}
	now := s.Now().UTC()
	var saved domain.WorkspaceScript
	err = s.MemberTx(ctx, in.TenantID, caller, func(txCtx context.Context, tx db.Tx) error {
		var txErr error
		saved, txErr = s.upsertScriptTx(txCtx, tx, caller, ws.ID, name, builtins, in, now)
		return txErr
	})
	return saved, err
}

func (s *Service) upsertScriptTx(
	txCtx context.Context,
	tx db.Tx,
	caller domain.Caller,
	wsID public.WorkspaceID,
	name string,
	builtins []string,
	in UpsertScriptInput,
	now time.Time,
) (domain.WorkspaceScript, error) {
	locked, err := s.LockForManage(txCtx, tx, in.TenantID, wsID, caller)
	if err != nil {
		return domain.WorkspaceScript{}, err
	}
	if err = locked.RequireActive(); err != nil {
		return domain.WorkspaceScript{}, err
	}
	candidate, err := s.buildScriptCandidate(txCtx, tx, wsID, name, builtins, in, now)
	if err != nil {
		return domain.WorkspaceScript{}, err
	}
	switch {
	case in.CreateOnly:
		existing, listErr := s.Store.ListWorkspaceScripts(txCtx, tx, in.TenantID, wsID, domain.MaxWorkspaceScripts)
		if listErr != nil {
			return domain.WorkspaceScript{}, listErr
		}
		if len(existing) >= domain.MaxWorkspaceScripts {
			return domain.WorkspaceScript{}, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "maximum number of custom scripts per workspace reached")
		}
		return s.Store.InsertWorkspaceScript(txCtx, tx, candidate)
	case in.UpdateOnly:
		return s.Store.UpdateWorkspaceScript(txCtx, tx, candidate)
	default:
		return s.Store.UpsertWorkspaceScript(txCtx, tx, candidate)
	}
}

func (s *Service) buildScriptCandidate(
	txCtx context.Context,
	tx db.Tx,
	wsID public.WorkspaceID,
	name string,
	builtins []string,
	in UpsertScriptInput,
	now time.Time,
) (domain.WorkspaceScript, error) {
	baseRaw, scriptRaw, descRaw := in.BaseExecutor, in.Script, in.Description
	if in.UpdateOnly {
		existing, err := s.Store.GetWorkspaceScript(txCtx, tx, in.TenantID, wsID, name)
		if err != nil {
			return domain.WorkspaceScript{}, err
		}
		if strings.TrimSpace(baseRaw) == "" {
			baseRaw = existing.BaseExecutor
		}
		if strings.TrimSpace(scriptRaw) == "" {
			scriptRaw = existing.Script
		}
		if descRaw == "" {
			descRaw = existing.Description
		}
	}
	base, err := domain.ValidateBaseExecutor(baseRaw)
	if err != nil {
		return domain.WorkspaceScript{}, err
	}
	resolvedBase, ok := matchBuiltinExecutor(builtins, base)
	if !ok {
		return domain.WorkspaceScript{}, apperr.FieldError(
			public.CodeInvalidInput,
			"base executor is not an available builtin on this workspace",
			"base_executor",
			apperr.ViolationInvalidEnum,
			"base_executor must be a currently available builtin executor (not a custom script)",
		)
	}
	body, err := domain.ValidateScriptBody(scriptRaw)
	if err != nil {
		return domain.WorkspaceScript{}, err
	}
	desc, err := domain.ValidateScriptDescription(descRaw)
	if err != nil {
		return domain.WorkspaceScript{}, err
	}
	return domain.WorkspaceScript{
		TenantID:     in.TenantID,
		WorkspaceID:  wsID,
		Name:         name,
		BaseExecutor: resolvedBase,
		Script:       body,
		Description:  desc,
		CreatedAt:    now,
		UpdatedAt:    now,
	}, nil
}

// DeleteWorkspaceScript removes one registered custom script from an active workspace.
func (s *Service) DeleteWorkspaceScript(ctx context.Context, tenantID uuid.UUID, workspaceID public.WorkspaceID, rawName string) error {
	name, err := domain.ValidateScriptName(rawName)
	if err != nil {
		return err
	}
	caller, err := shared.Caller(ctx, tenantID)
	if err != nil {
		return err
	}
	return s.MemberTx(ctx, tenantID, caller, func(txCtx context.Context, tx db.Tx) error {
		locked, lockErr := s.LockForManage(txCtx, tx, tenantID, workspaceID, caller)
		if lockErr != nil {
			return lockErr
		}
		if activeErr := locked.RequireActive(); activeErr != nil {
			return activeErr
		}
		return s.Store.DeleteWorkspaceScript(txCtx, tx, tenantID, workspaceID, name)
	})
}

// RefreshWorkspaceExecutors asks an online workspace daemon to re-probe its builtin
// executors and returns the refreshed builtin and custom script catalog.
func (s *Service) RefreshWorkspaceExecutors(ctx context.Context, tenantID uuid.UUID, workspaceID public.WorkspaceID) (ScriptCatalog, error) {
	ws, err := s.readWorkspace(ctx, GetWorkspaceInput{TenantID: tenantID, WorkspaceID: workspaceID})
	if err != nil {
		return ScriptCatalog{}, err
	}
	if activeErr := ws.RequireActive(); activeErr != nil {
		return ScriptCatalog{}, activeErr
	}
	if s.machines == nil {
		return ScriptCatalog{}, apperr.New(apperr.KindPrecondition, public.CodeWorkspaceOffline, "workspace is offline")
	}
	var target shared.Machine
	if refresher, ok := s.machines.(shared.ExecutorRefresher); ok {
		target, err = refresher.RefreshExecutors(ctx, tenantID, ws.ID)
	} else {
		target, err = s.machines.Machine(ctx, tenantID, ws.ID)
	}
	if errors.Is(err, public.ErrWorkspaceOffline) {
		return ScriptCatalog{}, apperr.New(apperr.KindPrecondition, public.CodeWorkspaceOffline, "workspace is offline")
	}
	if err != nil {
		return ScriptCatalog{}, err
	}
	items, err := s.describePage(ctx, tenantID, []domain.Registration{ws}, map[public.WorkspaceID]shared.Machine{ws.ID: target})
	if err != nil {
		return ScriptCatalog{}, err
	}
	if len(items) == 0 {
		return ScriptCatalog{}, public.ErrNotFound()
	}
	if items[0].Environment.Availability != public.Online {
		return ScriptCatalog{}, apperr.New(apperr.KindPrecondition, public.CodeWorkspaceOffline, "workspace is offline")
	}
	var scripts []domain.WorkspaceScript
	if err := s.readScripts(ctx, ws, func(rCtx context.Context, r db.Reader) error {
		var listErr error
		scripts, listErr = s.Store.ListWorkspaceScripts(rCtx, r, tenantID, ws.ID, domain.MaxWorkspaceScripts)
		return listErr
	}); err != nil {
		return ScriptCatalog{}, err
	}
	return ScriptCatalog{
		BuiltinExecutors: items[0].Environment.InterpreterList(),
		CustomScripts:    scripts,
	}, nil
}

func (s *Service) readScripts(ctx context.Context, ws domain.Registration, fn func(context.Context, db.Reader) error) error {
	caller, err := shared.Caller(ctx, ws.TenantID)
	if err != nil {
		return err
	}
	return s.AccessTx(ctx, ws.TenantID, func(c context.Context, tx db.Tx) error {
		current, e := s.VisibleRegistrationTx(c, tx, ws.TenantID, ws.ID, caller)
		if e != nil {
			return e
		}
		if current.AccessRevision != ws.AccessRevision {
			return public.ErrNotFound()
		}
		return fn(c, tx)
	})
}

func hasExecutorCaseInsensitive(list []string, target string) bool {
	return slices.ContainsFunc(list, func(item string) bool {
		return strings.EqualFold(item, target)
	})
}

func matchBuiltinExecutor(builtins []string, requested string) (string, bool) {
	for _, b := range builtins {
		if strings.EqualFold(b, requested) {
			return b, true
		}
	}
	return "", false
}

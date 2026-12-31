package clientops

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const maxCatalogWorkspaces = 64

type capabilityObservation struct {
	caps     sessionpub.WorkspaceCapabilities
	rejected shared.Route
	access   shared.ForwardAccess
	verify   func(context.Context) error
}

// WorkspaceCapabilities observes a binding, not a pending action. No dispatch
// is claimed and none of the returned hints authorize a later operation.
func (h *Handler) WorkspaceCapabilities(ctx context.Context, req sessionpub.BindingRequest) (sessionpub.WorkspaceCapabilities, error) {
	var empty sessionpub.WorkspaceCapabilities
	ctx, cancel, err := h.begin(ctx, req.Valid())
	if err != nil {
		return empty, err
	}
	defer cancel()
	obs, err := h.observeCapabilitiesOnce(ctx, req)
	if !errors.Is(err, public.ErrWorkspaceOffline) || !obs.rejected.Valid() {
		return obs.caps, err
	}
	// The connection was online when selected and rotated before confirmation;
	// wait briefly for the replacement generation and re-observe once.
	ready, waitErr := h.waitForReplacement(ctx, req.WorkspaceID, obs.access, obs.rejected, false, obs.verify)
	if waitErr != nil {
		return empty, waitErr
	}
	if !ready {
		return empty, err
	}
	obs, err = h.observeCapabilitiesOnce(ctx, req)
	return obs.caps, err
}

func (h *Handler) observeCapabilitiesOnce(ctx context.Context, req sessionpub.BindingRequest) (capabilityObservation, error) {
	intent, check, err := h.authority.ResolveBinding(ctx, req)
	verify, err := h.guard(intent.ActorID, check, err)
	if err != nil {
		return capabilityObservation{}, err
	}
	access := shared.ForwardAccess{Tenant: req.TenantID, Principal: intent.ActorID}
	record, err := h.authorize(ctx, req.WorkspaceID, &access)
	if err != nil {
		return capabilityObservation{access: access, verify: verify}, err
	}
	if err = verify(ctx); err != nil {
		return capabilityObservation{access: access, verify: verify}, err
	}
	target, err := h.files.ClientMachine(ctx, req.WorkspaceID, access)
	if err != nil {
		return capabilityObservation{access: access, verify: verify}, err
	}
	if target.Workspace != req.WorkspaceID || target.Tenant != req.TenantID || target.Environment.Availability != public.Online {
		return capabilityObservation{access: access, verify: verify}, public.ErrWorkspaceOffline
	}
	caps, err := h.finishCapabilities(ctx, req, intent, record, access, target, verify)
	return capabilityObservation{caps: caps, rejected: target.Route(), access: access, verify: verify}, err
}

func (h *Handler) finishCapabilities(
	ctx context.Context,
	req sessionpub.BindingRequest,
	intent sessionpub.BindingIntent,
	record domain.Registration,
	access shared.ForwardAccess,
	target shared.Machine,
	verify func(context.Context) error,
) (sessionpub.WorkspaceCapabilities, error) {
	var empty sessionpub.WorkspaceCapabilities
	caps, err := h.observeContext(ctx, req.IncludeContext, intent, record, access, target, verify)
	if err != nil {
		return empty, err
	}
	h.commandCapabilities(ctx, &caps, target.CLI, req.TenantID, intent.ActorID)
	caps.Catalog = h.observeWorkspaceCatalog(ctx, access.Tenant, access.Scope, record, target, caps.CustomScriptList())
	if err = h.checkTarget(ctx, target, access); err != nil {
		return empty, err
	}
	if err = verify(ctx); err != nil {
		return empty, err
	}
	return caps, nil
}

// These hints are scoped to this inference. ToolService also verifies the
// actual terminal, client version and original execution on each invocation.
func (h *Handler) commandCapabilities(ctx context.Context, caps *sessionpub.WorkspaceCapabilities, cli bool, tenant, actor uuid.UUID) {
	caps.CLI = cli && h.processes.ToolsEnabled() && caps.CanStart && caps.CanInspect && caps.CanReadOutput
	if !caps.CLI || !h.ManagedAsksEnabled && !h.ManagedCommandsEnabled {
		return
	}
	if h.processes.CheckAgentChat(ctx, tenant, actor) != nil {
		return
	}
	caps.CanAsk = h.ManagedAsksEnabled
	if !h.ManagedCommandsEnabled {
		return
	}
	caps.CanAgent = true
	read, write, err := h.processes.AgentProviderPermissions(ctx, tenant, actor)
	if err == nil {
		caps.CanReadProviders, caps.CanWriteProviders = read, write
	}
}

func (h *Handler) observeContext(ctx context.Context, include bool, intent sessionpub.BindingIntent, record domain.Registration, access shared.ForwardAccess, target shared.Machine, verify func(context.Context) error) (sessionpub.WorkspaceCapabilities, error) {
	caps := capabilities(target.Environment)
	caps.Directory, caps.Name = intent.Directory, record.Name
	caps.Source = fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%d:%s:%d:%d", record.AccessRevision, target.Credential, target.Start, target.Epoch)))
	if names := h.availableCustomScriptNames(ctx, access.Tenant, record.ID, target.Environment.InterpreterList()); len(names) > 0 {
		caps.CustomScripts = strings.Join(names, ",")
	}

	if !include || !target.Environment.Files {
		return caps, nil
	}
	if err := verify(ctx); err != nil {
		return sessionpub.WorkspaceCapabilities{}, err
	}
	files := filesystem.ContextFiles(h.files, target, access, intent.Directory)
	scan, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	// A failed scan must not disable an otherwise available terminal.
	if project, err := scanContext(scan, files); err == nil {
		caps.Project = project
	}
	return caps, nil
}

func (h *Handler) availableCustomScriptNames(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, builtins []string) []string {
	if h.base == nil || h.base.Store == nil || h.base.Tx == nil {
		return nil
	}
	var scripts []domain.WorkspaceScript
	err := h.base.ReadTx(ctx, tenant, func(rCtx context.Context, r db.Reader) error {
		var listErr error
		scripts, listErr = h.base.Store.ListWorkspaceScripts(rCtx, r, tenant, ws, domain.MaxWorkspaceScripts)
		return listErr
	})
	if err != nil || len(scripts) == 0 {
		return nil
	}
	return filterAvailableCustomScriptNames(scripts, builtins)
}

func filterAvailableCustomScriptNames(scripts []domain.WorkspaceScript, builtins []string) []string {
	if len(scripts) == 0 {
		return nil
	}
	names := make([]string, 0, len(scripts))
	for _, s := range scripts {
		if len(builtins) > 0 && !slices.Contains(builtins, s.BaseExecutor) {
			continue
		}
		names = append(names, s.Name)
	}
	if len(names) == 0 {
		return nil
	}
	return names
}

func (h *Handler) observeWorkspaceCatalog(
	ctx context.Context,
	tenant uuid.UUID,
	caller domain.Caller,
	current domain.Registration,
	currentTarget shared.Machine,
	currentCustom []string,
) *sessionpub.WorkspaceCatalog {
	if h.base == nil || h.base.Store == nil || h.base.Tx == nil {
		return nil
	}
	activeRegs, scriptsByWS, ok := h.loadWorkspaceCatalogRows(ctx, tenant, caller)
	if !ok || len(activeRegs) == 0 {
		return nil
	}
	observeIDs := make([]public.WorkspaceID, 0, len(activeRegs))
	for _, reg := range activeRegs {
		if reg.ID != current.ID {
			observeIDs = append(observeIDs, reg.ID)
		}
	}
	var targets map[public.WorkspaceID]shared.Machine
	if discovery, ok := h.files.(shared.MachineDiscovery); ok && len(observeIDs) > 0 {
		targets = discovery.Machines(ctx, tenant, observeIDs)
	}
	activeRoutes := h.verifyCatalogRoutes(ctx, tenant, current.ID, activeRegs, targets)
	activeRegs = h.recheckCatalog(ctx, tenant, caller, activeRegs)
	if len(activeRegs) == 0 {
		return nil
	}
	entries := buildWorkspaceCatalogEntries(activeRegs, current.ID, currentTarget, currentCustom, scriptsByWS, targets, activeRoutes)
	return &sessionpub.WorkspaceCatalog{Workspaces: entries}
}

func (h *Handler) loadWorkspaceCatalogRows(ctx context.Context, tenant uuid.UUID, caller domain.Caller) ([]domain.Registration, map[public.WorkspaceID][]domain.WorkspaceScript, bool) {
	var regs []domain.Registration
	var allScripts []domain.WorkspaceScript
	err := h.base.AccessTx(ctx, tenant, func(rCtx context.Context, r db.Tx) error {
		if memberErr := h.base.CheckMember(rCtx, r, tenant, caller); memberErr != nil {
			return memberErr
		}
		var listErr error
		regs, listErr = h.base.Store.ListWorkspaces(rCtx, r, tenant, caller, nil, false, maxCatalogWorkspaces)
		if listErr != nil {
			return listErr
		}
		ids := make([]uuid.UUID, 0, len(regs))
		for _, reg := range regs {
			if reg.Lifecycle == domain.Registered && reg.VisibleTo(caller) {
				ids = append(ids, reg.ID.UUID())
			}
		}
		if len(ids) == 0 {
			return nil
		}
		allScripts, listErr = h.base.Store.ListTenantWorkspaceScripts(rCtx, r, tenant, ids, maxCatalogWorkspaces*domain.MaxWorkspaceScripts)
		return listErr
	})
	if err != nil {
		return nil, nil, false
	}
	activeRegs := make([]domain.Registration, 0, len(regs))
	for _, reg := range regs {
		if reg.Lifecycle == domain.Registered && reg.VisibleTo(caller) {
			activeRegs = append(activeRegs, reg)
		}
	}
	scriptsByWS := make(map[public.WorkspaceID][]domain.WorkspaceScript, len(activeRegs))
	for _, sc := range allScripts {
		scriptsByWS[sc.WorkspaceID] = append(scriptsByWS[sc.WorkspaceID], sc)
	}
	return activeRegs, scriptsByWS, true
}

func (h *Handler) verifyCatalogRoutes(
	ctx context.Context,
	tenant uuid.UUID,
	currentID public.WorkspaceID,
	activeRegs []domain.Registration,
	targets map[public.WorkspaceID]shared.Machine,
) map[public.WorkspaceID]store.RouteSource {
	var verifyIDs []uuid.UUID
	for _, reg := range activeRegs {
		if reg.ID == currentID {
			continue
		}
		if m, ok := targets[reg.ID]; ok && m.Environment.Availability == public.Online && m.Matches(reg) {
			verifyIDs = append(verifyIDs, reg.ID.UUID())
		}
	}
	if len(verifyIDs) == 0 {
		return nil
	}
	var activeRoutes map[public.WorkspaceID]store.RouteSource
	err := h.base.ReadTx(ctx, tenant, func(rCtx context.Context, r db.Reader) error {
		var routeErr error
		activeRoutes, routeErr = h.base.ActiveVerifiedRoutes(rCtx, r, tenant, verifyIDs)
		return routeErr
	})
	if err != nil {
		return nil
	}
	return activeRoutes
}

func buildWorkspaceCatalogEntries(
	activeRegs []domain.Registration,
	currentID public.WorkspaceID,
	currentTarget shared.Machine,
	currentCustom []string,
	scriptsByWS map[public.WorkspaceID][]domain.WorkspaceScript,
	targets map[public.WorkspaceID]shared.Machine,
	activeRoutes map[public.WorkspaceID]store.RouteSource,
) []sessionpub.WorkspaceCatalogEntry {
	entries := make([]sessionpub.WorkspaceCatalogEntry, 0, len(activeRegs))
	for _, reg := range activeRegs {
		entry := sessionpub.WorkspaceCatalogEntry{
			ID:           reg.ID.String(),
			Name:         reg.Name,
			Availability: string(public.Offline),
			Current:      reg.ID == currentID,
		}
		if reg.ID == currentID {
			entry.Availability = string(currentTarget.Environment.Availability)
			entry.Executors = currentTarget.Environment.InterpreterList()
			entry.CustomScripts = filterAvailableCustomScriptNames(scriptsByWS[reg.ID], entry.Executors)
			if len(entry.CustomScripts) == 0 && len(currentCustom) > 0 {
				entry.CustomScripts = slices.Clone(currentCustom)
			}
		} else if m, ok := targets[reg.ID]; ok {
			if m.Environment.Availability == public.Online && m.Matches(reg) && activeRoutes[reg.ID].Matches(m.Credential, m.Start, m.Epoch) {
				entry.Availability = string(public.Online)
				entry.Executors = m.Environment.InterpreterList()
				entry.CustomScripts = filterAvailableCustomScriptNames(scriptsByWS[reg.ID], entry.Executors)
			} else if m.Environment.Availability == public.UnknownAvailability {
				entry.Availability = string(public.UnknownAvailability)
			}
		}
		entries = append(entries, entry)
	}
	slices.SortStableFunc(entries, func(a, b sessionpub.WorkspaceCatalogEntry) int {
		if a.Current != b.Current {
			if a.Current {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return entries
}

// Check membership and registration before probing any connection.
func (h *Handler) authorize(ctx context.Context, workspace public.WorkspaceID, access *shared.ForwardAccess) (domain.Registration, error) {
	var record domain.Registration
	if h.files == nil || h.base == nil {
		return record, public.ErrUnsupported
	}
	base := h.base
	err := base.AccessTx(ctx, access.Tenant, func(c context.Context, tx db.Tx) error {
		var err error
		record, err = base.ClientWorkspaceAccess(c, tx, workspace, access)
		return err
	})
	if err != nil {
		return record, err
	}
	return record, nil
}

// The probe may have waited on another holder. Verify the original member,
// registration and connection again before returning any capabilities.
func (h *Handler) checkTarget(ctx context.Context, target shared.Machine, access shared.ForwardAccess) error {
	base := h.base
	return base.WithLockedActiveWorkspace(ctx, access.Tenant, target.Workspace, access.Scope, func(c context.Context, tx db.Tx, record domain.Registration) error {
		active, err := base.LockMachineTarget(c, tx, record, target, access)
		if err != nil {
			return err
		}
		if !active {
			return public.ErrWorkspaceOffline
		}
		return nil
	})
}

func capabilities(env public.EnvironmentInfo) sessionpub.WorkspaceCapabilities {
	canExec := process.SupportsAgentShell(env)
	var shell string
	var interpreters string
	if canExec {
		if list := env.InterpreterList(); len(list) > 0 {
			shell = list[0]
			interpreters = env.Interpreters
		} else {
			switch env.OS {
			case "linux", "darwin":
				shell = "/bin/sh"
			case "windows":
				shell = "cmd.exe"
			}
		}
	}
	return sessionpub.WorkspaceCapabilities{
		Shell:         shell,
		Interpreters:  interpreters,
		CanStart:      canExec,
		CanInspect:    env.Process && env.ProcessInspection,
		CanReadOutput: env.Process && env.OutputHistory,
		CanStop:       env.Process,
		CanWriteStdin: canExec,
		CanPatch:      env.Files,
	}
}

func (h *Handler) recheckCatalog(ctx context.Context, tenant uuid.UUID, caller domain.Caller, activeRegs []domain.Registration) []domain.Registration {
	// Recheck after discovery, including offline entries and their script names.
	ids := make([]uuid.UUID, 0, len(activeRegs))
	for _, reg := range activeRegs {
		ids = append(ids, reg.ID.UUID())
	}
	var page map[public.WorkspaceID]domain.Registration
	if err := h.base.AccessTx(ctx, tenant, func(c context.Context, tx db.Tx) error {
		if e := h.base.CheckMember(c, tx, tenant, caller); e != nil {
			return e
		}
		var e error
		page, e = h.base.Store.RecheckWorkspacePage(c, tx, tenant, ids)
		return e
	}); err != nil {
		return nil
	}
	activeRegs = slices.DeleteFunc(activeRegs, func(old domain.Registration) bool {
		reg, ok := page[old.ID]
		return !ok || !reg.VisibleTo(caller) || reg.Lifecycle != domain.Registered || old.AccessRevision != reg.AccessRevision
	})
	return activeRegs
}

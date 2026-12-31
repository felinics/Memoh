package process

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"slices"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// workspaceHandle binds a workspace to a verified caller, never to a bearer token.
type workspaceHandle struct {
	service           *Service
	run               *domain.Run
	id                public.WorkspaceID
	revision          int64
	tenant, principal uuid.UUID
	principalType     string
	directories       []string
}

// A handle may outlive membership. Authorize each caller at use time.
type authorizedProcess struct {
	public.Process
	workspace *workspaceHandle
}

// Open checks the tenant record. It does not require an active connection:
// existing results remain available when the daemon is offline.
func (s *Service) Open(ctx context.Context, id public.WorkspaceID) (public.Workspace, error) {
	w, err := s.callerWorkspace(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err = w.observe(ctx); err != nil {
		return nil, err
	}
	return w, nil
}

// Bind the caller and access revision from the authorized registration.
// Looking up an existing process must not require an online route.
func (s *Service) callerWorkspace(ctx context.Context, id public.WorkspaceID) (*workspaceHandle, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	caller, actor, err := shared.ExecutionActor(ctx, ac.TenantID)
	if err != nil {
		return nil, err
	}
	record, err := s.ActiveRegistration(ctx, ac.TenantID, id, caller)
	if err != nil {
		return nil, err
	}
	return s.bindWorkspace(record, actor)
}

func (s *Service) bindWorkspace(record domain.Registration, actor authctx.TenantAuditActor) (*workspaceHandle, error) {
	w := &workspaceHandle{
		service: s, run: &domain.Run{}, id: record.ID, revision: record.AccessRevision,
		tenant: record.TenantID, principal: actor.ActorID, principalType: actor.ActorType,
	}
	if err := w.run.BindRegistration(w.revision); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *workspaceHandle) Environment(ctx context.Context) (public.EnvironmentInfo, error) {
	if err := w.authorize(ctx); err != nil {
		return public.EnvironmentInfo{}, err
	}
	return w.observe(ctx)
}

func (w *workspaceHandle) ID() public.WorkspaceID { return w.id }

func (w *workspaceHandle) WithDir(ctx context.Context, dir string) (public.Workspace, error) {
	if err := w.authorize(ctx); err != nil {
		return nil, err
	}
	if dir == "" || !validText(dir) || len(dir) > maxDirectoryBytes || len(w.directories) >= maxDirectories {
		return nil, fs.ErrInvalid
	}
	next := *w
	next.directories = append(slices.Clone(w.directories), dir)
	return &next, nil
}

func (w *workspaceHandle) Files() public.FileSystem {
	link, _ := w.service.daemon.(filesystem.Link)
	return filesystem.New(w.service.Base, link, w.tenant, w.id, w.directories, w.run, w.authorize)
}

func (w *workspaceHandle) Command(script string) *public.Command {
	return public.NewCommand(w, script)
}

// AuthorizeCommandResult checks a cached command outcome for the caller of Wait.
func (w *workspaceHandle) AuthorizeCommandResult(ctx context.Context) error {
	return w.authorize(ctx)
}

// Spawn stores the original identity before sending. The caller can recover a
// committed but unconfirmed attempt using the execution ID on the error.
func (w *workspaceHandle) Spawn(ctx context.Context, spec public.CommandSpec) (public.Process, error) {
	if err := w.authorize(ctx); err != nil {
		return nil, err
	}
	rec, err := w.start(ctx, spec)
	if err != nil {
		return nil, err
	}
	return w.bind(rec.Execution, 0)
}

func (w *workspaceHandle) Attach(ctx context.Context, id public.ExecutionID, offset int64) (public.Process, error) {
	if offset < 0 {
		return nil, fs.ErrInvalid
	}
	t, err := w.lookup(ctx, id)
	if err != nil {
		return nil, err
	}
	if t.Result == nil {
		if err = w.run.Bind(t.BootSequence, t.CredentialID); err != nil {
			return nil, err
		}
	}
	return w.bind(t, offset)
}

// ProcessResult makes one authorized observation without waiting or consuming output.
func (w *workspaceHandle) ProcessResult(ctx context.Context, id public.ExecutionID) (*public.ProcessState, error) {
	t, err := w.lookup(ctx, id)
	if err != nil || t.Result == nil {
		return nil, err
	}
	return processState(t.Result)
}

func (w *workspaceHandle) observe(ctx context.Context) (public.EnvironmentInfo, error) {
	link, ok := w.service.daemon.(shared.MachineReader)
	if !ok {
		return public.EnvironmentInfo{Availability: public.UnknownAvailability}, nil
	}
	target, err := w.probeMachine(ctx, link)
	if errors.Is(err, public.ErrWorkspaceOffline) {
		return public.EnvironmentInfo{Availability: public.Offline}, nil
	}
	return target.Environment, err
}

// Only an online observation can bind the handle.
func (w *workspaceHandle) probeMachine(ctx context.Context, link shared.MachineReader) (shared.Machine, error) {
	target, err := link.Machine(ctx, w.tenant, w.id)
	if errors.Is(err, public.ErrWorkspaceOffline) {
		target = shared.Machine{Tenant: w.tenant, Workspace: w.id, Environment: public.EnvironmentInfo{Availability: public.Offline}}
	} else if err != nil {
		return shared.Machine{}, err
	}
	if target.Workspace != w.id || target.Tenant != w.tenant {
		return shared.Machine{}, shared.Forbidden()
	}
	err = w.service.AccessTx(ctx, w.tenant, func(c context.Context, r db.Tx) error {
		if e := w.authorizeTx(c, r); e != nil {
			return e
		}
		if target.Environment.Availability != public.Online {
			return nil
		}
		if !target.Route().Valid() {
			return public.ErrWorkspaceOffline
		}
		active, e := w.service.ActiveVerifiedRoutes(c, r, w.tenant, []uuid.UUID{w.id.UUID()})
		if e != nil {
			return e
		}
		if !active[w.id].Matches(target.Credential, target.Start, target.Epoch) {
			return public.ErrWorkspaceOffline
		}
		return nil
	})
	if err != nil {
		return shared.Machine{}, err
	}
	if status := target.Environment.Availability; status != public.Online {
		return shared.Machine{Tenant: w.tenant, Workspace: w.id, Environment: public.EnvironmentInfo{Availability: status}}, nil
	}
	if err = w.run.Bind(target.Start, target.Credential); err != nil {
		return shared.Machine{}, err
	}
	return target, nil
}

func (w *workspaceHandle) start(ctx context.Context, spec public.CommandSpec) (TerminalRecord, error) {
	if err := w.service.requireTerminals(); err != nil {
		return TerminalRecord{}, err
	}
	in := LaunchInput{
		Run: w.run, TenantID: w.tenant, WorkspaceID: w.id, ExecutionID: domain.NewExecutionID(),
		Script: spec.Script, Interpreter: spec.Interpreter, TTY: spec.TTY, Timeout: spec.Timeout, Directories: w.directories, Dir: spec.Dir, Env: spec.Env,
		DisplayName: spec.DisplayName,
	}
	if err := in.prepare(); err != nil {
		return TerminalRecord{}, startError(err)
	}
	scope, initiator, err := shared.ExecutionActor(ctx, in.TenantID)
	if err != nil {
		return TerminalRecord{}, err
	}
	boot, err := w.service.connectedBoot(ctx, in)
	if err != nil {
		return TerminalRecord{}, startError(err)
	}
	rec, err := w.service.launch(ctx, in, scope, initiator, boot, nil, nil)
	if err == nil {
		return rec, nil
	}
	if hasCode(err, public.CodeOutcomeUnknown) {
		if !rec.ID.IsZero() {
			return rec, &public.StartUncertainError{ExecutionID: rec.ID}
		}
		return TerminalRecord{}, public.ErrOutcomeUnknown
	}
	return TerminalRecord{}, startError(err)
}

func (w *workspaceHandle) lookup(ctx context.Context, id public.ExecutionID) (domain.Execution, error) {
	rec, err := w.lookupRecord(ctx, id)
	return rec.Execution, err
}

func (w *workspaceHandle) lookupRecord(ctx context.Context, id public.ExecutionID) (TerminalRecord, error) {
	caller, err := w.checkCaller(ctx)
	if err != nil {
		return TerminalRecord{}, err
	}
	record, rec, err := w.service.processSnapshot(ctx, w.tenant, caller, spi.ProcessKey{WorkspaceID: w.id, ExecutionID: id})
	if err != nil {
		return TerminalRecord{}, err
	}
	if err = w.run.BindRegistration(record.AccessRevision); err != nil {
		return TerminalRecord{}, err
	}
	if rec.AccessRevokedAt != nil {
		return TerminalRecord{}, public.ErrAccessRevoked
	}
	return rec, nil
}

func (w *workspaceHandle) checkCaller(ctx context.Context) (domain.Caller, error) {
	caller, actor, err := shared.ExecutionActor(ctx, w.tenant)
	if err != nil {
		return domain.Caller{}, err
	}
	if actor.ActorID != w.principal || actor.ActorType != w.principalType {
		return domain.Caller{}, shared.Forbidden()
	}
	return caller, context.Cause(ctx)
}

func (w *workspaceHandle) authorize(ctx context.Context) error {
	caller, err := w.checkCaller(ctx)
	if err != nil {
		return err
	}
	record, err := w.service.ActiveRegistration(ctx, w.tenant, w.id, caller)
	if err != nil {
		return err
	}
	return w.run.BindRegistration(record.AccessRevision)
}

func (w *workspaceHandle) authorizeTx(ctx context.Context, r db.Tx) error {
	caller, err := w.checkCaller(ctx)
	if err != nil {
		return err
	}
	record, err := w.service.ActiveRegistrationTx(ctx, r, w.tenant, w.id, caller)
	if err != nil {
		return err
	}
	return w.run.BindRegistration(record.AccessRevision)
}

func (p *authorizedProcess) Output(ctx context.Context) iter.Seq2[public.Output, error] {
	return func(yield func(public.Output, error) bool) {
		if err := p.workspace.authorize(ctx); err != nil {
			yield(public.Output{}, err)
			return
		}
		for chunk, err := range p.Process.Output(ctx) {
			if err != nil && ctx.Err() == nil {
				if check := p.workspace.authorize(ctx); check != nil {
					yield(public.Output{}, check)
					return
				}
			}
			if !yield(chunk, err) {
				return
			}
		}
	}
}

func (p *authorizedProcess) Wait(ctx context.Context) (*public.ProcessState, error) {
	if err := p.workspace.authorize(ctx); err != nil {
		return nil, err
	}
	state, err := p.Process.Wait(ctx)
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	if check := p.workspace.authorize(ctx); check != nil {
		return nil, check
	}
	return state, err
}

func (p *authorizedProcess) Kill(ctx context.Context) error {
	if err := p.workspace.authorize(ctx); err != nil {
		return err
	}
	return p.Process.Kill(ctx)
}

func (p *authorizedProcess) SendInput(ctx context.Context, data []byte) error {
	if err := p.workspace.authorize(ctx); err != nil {
		return err
	}
	return p.Process.SendInput(ctx, data)
}

func (p *authorizedProcess) CloseInput(ctx context.Context) error {
	if err := p.workspace.authorize(ctx); err != nil {
		return err
	}
	return p.Process.CloseInput(ctx)
}

func startError(err error) error {
	switch {
	case errors.Is(err, public.ErrWorkspaceRestarted):
		return public.ErrWorkspaceRestarted
	case errors.Is(err, public.ErrStartFailed):
		return public.ErrStartFailed
	case errors.Is(err, ErrNotSent), errors.Is(err, ErrNotConnected), errors.Is(err, public.ErrWorkspaceOffline), hasCode(err, public.CodeCredentialRequired):
		return public.ErrWorkspaceOffline
	case errors.Is(err, public.ErrUnsupported), hasCode(err, public.CodeProtocolUnsupported):
		return public.ErrUnsupported
	case hasCode(err, public.CodeInvalidInput):
		return fmt.Errorf("%w: %w", public.ErrStartFailed, err)
	case hasCode(err, authctx.CodeForbidden), hasCode(err, public.CodeWorkspaceDisabled), hasCode(err, public.CodeNotFound):
		return err
	default:
		return errors.Join(public.ErrOutcomeUnknown, err)
	}
}

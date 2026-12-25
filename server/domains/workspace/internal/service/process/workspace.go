package process

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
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
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const refPurpose = "workspace.user.process.v1"

// userWorkspace binds a handle to a verified caller, never to a bearer token.
type userWorkspace struct {
	service           *Service
	run               *domain.Run
	id                public.WorkspaceID
	tenant, principal uuid.UUID
	directories       []string
}

// Include the creation instant because an old record may eventually be
// deleted. A matching ID alone must not authorize a replacement execution.
type target struct {
	Stdin   bool   `json:"stdin"`
	ID      string `json:"id"`
	Created int64  `json:"created"`
}

// A handle may survive a permission change. Authorize each caller at use time.
type authorizedProcess struct {
	public.Process
	workspace *userWorkspace
}

// Open checks the tenant record. It does not require an active connection:
// existing results remain available when the machine is offline.
func (s *Service) Open(ctx context.Context, id public.WorkspaceID) (public.Workspace, error) {
	w, err := s.open(ctx, id, public.PermRead)
	if err != nil {
		return nil, err
	}
	return w, nil
}

func (s *Service) open(ctx context.Context, id public.WorkspaceID, permission authctx.Permission) (*userWorkspace, error) {
	if err := authctx.AuthorizeTenant(ctx, true, permission); err != nil {
		return nil, err
	}
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	principal := authctx.ResolveTenantAuditActor(ctx, ac.ActorID).ActorID
	if principal == uuid.Nil() {
		return nil, shared.Forbidden()
	}
	w := &userWorkspace{service: s, id: id, tenant: ac.TenantID, principal: principal, run: &domain.Run{}}
	if err = w.authorize(ctx, permission); err != nil {
		return nil, err
	}
	if _, err = w.observe(ctx); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *userWorkspace) Environment(ctx context.Context) (public.EnvironmentInfo, error) {
	if err := w.authorize(ctx, public.PermRead); err != nil {
		return public.EnvironmentInfo{}, err
	}
	return w.observe(ctx)
}

func (w *userWorkspace) ID() public.WorkspaceID { return w.id }

func (w *userWorkspace) WithDir(ctx context.Context, dir string) (public.Workspace, error) {
	if err := w.authorize(ctx, public.PermRead); err != nil {
		return nil, err
	}
	if dir == "" || !validText(dir) || len(dir) > maxDirectoryBytes || len(w.directories) >= maxDirectories {
		return nil, fs.ErrInvalid
	}
	next := *w
	next.directories = append(slices.Clone(w.directories), dir)
	return &next, nil
}

func (w *userWorkspace) Files() public.FileSystem {
	link, _ := w.service.daemon.(filesystem.Link)
	return filesystem.New(w.service.Base, link, w.tenant, w.id, w.directories, w.run, w.authorize)
}

func (w *userWorkspace) Command(name string, args ...string) *public.Command {
	return public.NewCommand(w, name, args...)
}

// AuthorizeCommandResult checks a cached command outcome for the caller of Wait.
func (w *userWorkspace) AuthorizeCommandResult(ctx context.Context) error {
	return w.authorize(ctx, public.PermExecute)
}

// Spawn stores the original identity before sending. The caller can recover a
// committed but unconfirmed attempt through the reference on the error.
func (w *userWorkspace) Spawn(ctx context.Context, spec public.CommandSpec) (public.Process, error) {
	t, err := w.start(ctx, spec)
	if err != nil {
		if t.Ref != "" && hasCode(err, public.CodeOutcomeUnknown) {
			return nil, &public.StartUncertainError{Ref: t.Ref}
		}
		return nil, err
	}
	return w.bind(t, nil)
}

func initialSize(spec public.CommandSpec) (domain.PTYSize, error) {
	size := spec.Terminal
	if size.Rows < 0 || size.Columns < 0 || size.Rows > domain.MaxPTYDimension || size.Columns > domain.MaxPTYDimension || (size.Rows == 0) != (size.Columns == 0) {
		return domain.PTYSize{}, public.ErrStartFailed
	}
	return domain.PTYSize{Rows: int32(size.Rows), Cols: int32(size.Columns)}, nil
}

func (w *userWorkspace) Attach(ctx context.Context, ref public.ProcessRef, from public.Offsets) (public.Process, error) {
	t, err := w.lookup(ctx, ref)
	if err != nil {
		return nil, err
	}
	if t.AccessRevokedAt != nil {
		return nil, public.ErrAccessRevoked
	}
	if t.Result == nil {
		if err = w.run.Bind(t.BootSequence, t.CredentialID); err != nil {
			return nil, err
		}
	}
	return w.bind(t, from)
}

// ProcessResult makes one authorized observation. It never acquires a viewer,
// waits for the daemon or consumes output.
func (w *userWorkspace) ProcessResult(ctx context.Context, ref public.ProcessRef) (*public.ProcessState, error) {
	t, err := w.lookup(ctx, ref)
	if err == nil && t.AccessRevokedAt != nil {
		return nil, public.ErrAccessRevoked
	}
	if err != nil || t.Result == nil {
		return nil, err
	}
	return userProcessState(t.Result)
}

func (w *userWorkspace) observe(ctx context.Context) (public.EnvironmentInfo, error) {
	link, ok := w.service.daemon.(shared.MachineReader)
	if !ok {
		return public.EnvironmentInfo{Availability: public.UnknownAvailability}, nil
	}
	target, err := link.Machine(w.tenant, w.id)
	if err == nil {
		if target.Workspace != w.id || target.Tenant != w.tenant {
			return public.EnvironmentInfo{}, shared.Forbidden()
		}
		err = w.service.ReadTx(ctx, w.tenant, func(c context.Context, r db.Reader) error {
			if e := w.service.CheckRegistration(c, r, w.tenant, w.id, w.run); e != nil {
				return e
			}
			active, e := w.service.Store.GetActiveCredential(c, r, w.tenant, w.id)
			if hasCode(e, public.CodeNotFound) || (e == nil && active.ID != target.Credential) {
				return public.ErrWorkspaceOffline
			}
			return e
		})
	}
	if errors.Is(err, public.ErrWorkspaceOffline) {
		availability := public.Offline
		if w.service.forwarder != nil {
			availability = public.UnknownAvailability
		}
		return public.EnvironmentInfo{Availability: availability}, nil
	}
	if err != nil {
		return public.EnvironmentInfo{}, err
	}
	if err = w.run.Bind(target.Start, target.Credential); err != nil {
		return public.EnvironmentInfo{}, err
	}
	return target.Environment, nil
}

func (w *userWorkspace) start(ctx context.Context, spec public.CommandSpec) (domain.Terminal, error) {
	if err := w.authorize(ctx, public.PermExecute); err != nil {
		return domain.Terminal{}, err
	}
	size, err := initialSize(spec)
	if err != nil {
		return domain.Terminal{}, err
	}
	if w.service.keyring == nil {
		return domain.Terminal{}, public.ErrUnsupported
	}
	t, err := w.service.Launch(ctx, domain.LaunchInput{
		Run:      w.run,
		TenantID: w.tenant, WorkspaceID: w.id, TerminalID: domain.NewTerminalID(), Argv: spec.Args, PTY: size,
		Timeout: spec.Timeout, Stdin: spec.Stdin, Directories: w.directories, Dir: spec.Dir, Env: spec.Env,
	})
	if err != nil && !hasCode(err, public.CodeOutcomeUnknown) {
		return domain.Terminal{}, startError(err)
	}
	return t, err
}

func (w *userWorkspace) lookup(ctx context.Context, ref public.ProcessRef) (domain.Terminal, error) {
	if err := w.authorize(ctx, public.PermExecute); err != nil {
		return domain.Terminal{}, err
	}
	original, err := w.resolve(ref)
	if err != nil {
		return domain.Terminal{}, err
	}
	id, err := domain.ParseTerminalID(original.ID)
	if err != nil {
		return domain.Terminal{}, public.ErrProcessNotFound
	}
	t, err := w.service.GetTerminal(ctx, domain.GetTerminalInput{TenantID: w.tenant, TerminalID: id})
	if hasCode(err, public.CodeNotFound) {
		return domain.Terminal{}, public.ErrProcessNotFound
	}
	if err != nil {
		return domain.Terminal{}, err
	}
	if t.Ref != ref || t.WorkspaceID != w.id || t.CreatedAt.UnixMicro() != original.Created {
		return domain.Terminal{}, public.ErrProcessNotFound
	}
	t.Stdin = original.Stdin
	return t, nil
}

func (w *userWorkspace) authorize(ctx context.Context, permission authctx.Permission) error {
	if err := authctx.AuthorizeTenant(ctx, true, permission); err != nil {
		return err
	}
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return err
	}
	if ac.TenantID != w.tenant || authctx.ResolveTenantAuditActor(ctx, ac.ActorID).ActorID != w.principal {
		return shared.Forbidden()
	}
	return w.service.AuthorizeExecution(ctx, w.tenant, w.id, permission, w.run)
}

func scope(tenant uuid.UUID, id public.WorkspaceID) string {
	return tenant.String() + ":" + id.String()
}

func (s *Service) reference(t domain.Terminal) (public.ProcessRef, error) {
	body, err := json.Marshal(target{Stdin: t.Stdin, ID: t.ID.String(), Created: t.CreatedAt.UnixMicro()})
	if err != nil {
		return "", err
	}
	env, err := s.keyring.Encrypt(refPurpose, body, scope(t.TenantID, t.WorkspaceID))
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(env)
	if err != nil {
		return "", err
	}
	return public.ProcessRef(base64.RawURLEncoding.EncodeToString(data)), nil
}

func (w *userWorkspace) resolve(ref public.ProcessRef) (target, error) {
	if ref == "" || len(ref) > 2048 {
		return target{}, public.ErrProcessNotFound
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(string(ref))
	var env crypto.SealedEnvelope
	if err != nil || json.Unmarshal(data, &env) != nil {
		return target{}, public.ErrProcessNotFound
	}
	body, err := w.service.keyring.Decrypt(refPurpose, env, scope(w.tenant, w.id))
	var original target
	if err != nil || json.Unmarshal(body, &original) != nil {
		return target{}, public.ErrProcessNotFound
	}
	return original, nil
}

func (w *userWorkspace) bind(t domain.Terminal, from public.Offsets) (public.Process, error) {
	p, err := w.service.bindProcess(t, from, w.principal, w)
	if err != nil {
		return nil, err
	}
	return &authorizedProcess{Process: p, workspace: w}, nil
}

func (p *authorizedProcess) Output(ctx context.Context) iter.Seq2[public.Output, error] {
	return func(yield func(public.Output, error) bool) {
		if err := p.workspace.authorize(ctx, public.PermExecute); err != nil {
			yield(public.Output{}, err)
			return
		}
		for chunk, err := range p.Process.Output(ctx) {
			if err != nil && ctx.Err() == nil {
				if check := p.workspace.authorize(ctx, public.PermExecute); check != nil {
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
	if err := p.workspace.authorize(ctx, public.PermExecute); err != nil {
		return nil, err
	}
	state, err := p.Process.Wait(ctx)
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	// Lost and failed starts are persisted outcomes too.
	if check := p.workspace.authorize(ctx, public.PermExecute); check != nil {
		return nil, check
	}
	return state, err
}

func (p *authorizedProcess) Kill(ctx context.Context) error {
	if err := p.workspace.authorize(ctx, public.PermExecute); err != nil {
		return err
	}
	return p.Process.Kill(ctx)
}

func (p *authorizedProcess) SendInput(ctx context.Context, data []byte) error {
	if err := p.workspace.authorize(ctx, public.PermExecute); err != nil {
		return err
	}
	return p.Process.SendInput(ctx, data)
}

func (p *authorizedProcess) CloseStdin(ctx context.Context) error {
	if err := p.workspace.authorize(ctx, public.PermExecute); err != nil {
		return err
	}
	return p.Process.CloseStdin(ctx)
}

func (p *authorizedProcess) Resize(ctx context.Context, size public.TerminalSize) error {
	if err := p.workspace.authorize(ctx, public.PermExecute); err != nil {
		return err
	}
	return p.Process.Resize(ctx, size)
}

func startError(err error) error {
	switch {
	case errors.Is(err, public.ErrWorkspaceRestarted):
		return public.ErrWorkspaceRestarted
	case errors.Is(err, public.ErrStartFailed):
		return public.ErrStartFailed
	case errors.Is(err, ErrNotSent), errors.Is(err, ErrNotConnected), hasCode(err, public.CodeCredentialRequired):
		return public.ErrWorkspaceOffline
	case hasCode(err, public.CodeProtocolUnsupported):
		return public.ErrUnsupported
	case hasCode(err, public.CodeInvalidInput):
		return fmt.Errorf("%w: %w", public.ErrStartFailed, err)
	case hasCode(err, public.CodeFeatureBlocked), hasCode(err, authctx.CodeForbidden), hasCode(err, public.CodeWorkspaceDisabled), hasCode(err, public.CodeNotFound):
		return err
	default:
		return errors.Join(public.ErrOutcomeUnknown, err)
	}
}

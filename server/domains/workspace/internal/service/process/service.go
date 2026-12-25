// Package process manages pipe and PTY executions on user machines.
package process

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

const (
	maxDirectories    = 32
	maxDirectoryBytes = 4096
)

// LaunchInput carries terminal creation and spawn parameters.
type LaunchInput struct {
	// Run binds live operations on an opened workspace.
	Run *domain.Run
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// TerminalID is generated inside the user machine adapter.
	TerminalID domain.TerminalID
	// WorkspaceID identifies the bound Workspace.
	WorkspaceID public.WorkspaceID
	// PTY is the initial interactive size, or zero for a pipe-based command.
	PTY domain.PTYSize
	// Timeout bounds the lifetime after release. Zero disables the limit.
	Timeout time.Duration
	// Stdin opens a writable input pipe for a non-interactive command.
	Stdin bool
	// Argv is the executable and argument vector without shell interpretation.
	Argv []string
	// Directories lists the working directory bindings, in order, for the target to resolve.
	Directories []string
	// Dir selects a directory relative to those bindings, or an absolute path.
	Dir string
	// Env adds to or overrides the inherited environment for this command only.
	// MEMOHD_* names are reserved. An empty value sets an empty variable.
	// Windows resolves the program using the daemon's original PATH.
	Env map[string]string
}

// GetTerminalInput identifies a terminal within a tenant.
type GetTerminalInput struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// TerminalID identifies the terminal.
	TerminalID domain.TerminalID
}

// RecordExitInput carries one exit event received from a daemon.
type RecordExitInput struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// CredentialID identifies the credential the daemon authenticated with. It must be active,
	// and the terminal must belong to the Workspace it is bound to.
	CredentialID domain.CredentialID
	// TerminalID identifies the terminal.
	TerminalID domain.TerminalID
	// EventID identifies the daemon event that carries the result. It is stored with the result.
	EventID string
	// Result is the candidate final result; only the first stored result wins.
	Result domain.TerminalResult
}

// Dependencies carries the terminal feature collaborators.
type Dependencies struct {
	*shared.Base
	Daemon    Daemon
	Forwarder Forwarder
	Viewers   ViewerLink
	Events    events.Publisher
	// System reads the finished terminals of all tenants. Only DeleteExpired needs it.
	System db.SystemReadRunner
	// Keyring protects references and transient forwarding requests.
	Keyring *crypto.Keyring
	Timing  Timing
}

// Service launches processes and records their first confirmed outcome.
type Service struct {
	*shared.Base
	daemon      Daemon
	forwarder   Forwarder
	viewers     ViewerLink
	viewerSlots chan viewerSlot
	events      events.Publisher
	system      db.SystemReadRunner
	keyring     *crypto.Keyring
	timing      Timing
}

// New returns a process service.
func New(deps Dependencies) *Service {
	return &Service{Base: deps.Base, viewerSlots: make(chan viewerSlot, 256), daemon: deps.Daemon, forwarder: deps.Forwarder, viewers: deps.Viewers, events: deps.Events, system: deps.System, keyring: deps.Keyring, timing: deps.Timing.withDefaults()}
}

// Launch registers a single provider-allocated attempt. A collision fails
// before dispatch and never exposes the original reference.
func (s *Service) Launch(ctx context.Context, in LaunchInput) (domain.Terminal, error) {
	if err := s.Enabled(ctx, in.TenantID); err != nil {
		return domain.Terminal{}, err
	}
	if err := validateLaunch(in); err != nil {
		return domain.Terminal{}, err
	}
	scope, err := shared.Visibility(ctx, in.TenantID, public.PermExecute)
	if err != nil {
		return domain.Terminal{}, err
	}
	boot, err := s.connectedBoot(ctx, in)
	if err != nil {
		return domain.Terminal{}, err
	}
	command := shared.SpawnCommand{TimeoutNanos: int64(in.Timeout), Stdin: in.Stdin, Argv: slices.Clone(in.Argv), Dir: in.Dir, Directories: slices.Clone(in.Directories), Env: maps.Clone(in.Env)}
	command.Scope = scope
	created, err := s.insertTerminal(ctx, in, boot, &command)
	if err != nil {
		return domain.Terminal{}, err
	}
	sent, err := s.dispatch(ctx, created, boot, command)
	if errors.Is(err, ErrNotSent) {
		cause := err
		sent, err = s.finishNotSent(ctx, sent)
		if errors.Is(err, ErrNotSent) {
			if failure, ok := errors.AsType[*apperr.Error](cause); ok {
				return domain.Terminal{}, failure
			}
			return sent, apperr.Wrap(err, apperr.KindPrecondition, public.CodeWorkspaceOffline, "no connection available for startup")
		}
	}
	sent.Stdin = command.Stdin
	if errors.Is(err, public.ErrStartFailed) {
		return sent, apperr.Wrap(err, apperr.KindPrecondition, public.CodeStartFailed, "command failed to start")
	}
	if err != nil {
		return sent, apperr.Wrap(err, apperr.KindPrecondition, public.CodeOutcomeUnknown, "the terminal exists but startup could not be confirmed")
	}
	return sent, nil
}

// GetTerminal returns one tenant-owned terminal record.
func (s *Service) GetTerminal(ctx context.Context, in GetTerminalInput) (domain.Terminal, error) {
	if err := s.Enabled(ctx, in.TenantID); err != nil {
		return domain.Terminal{}, err
	}
	var terminal domain.Terminal
	err := s.ReadTx(ctx, in.TenantID, func(readCtx context.Context, r db.Reader) error {
		var getErr error
		terminal, getErr = s.Store.GetTerminal(readCtx, r, in.TenantID, in.TerminalID)
		return getErr
	})
	return terminal, err
}

// RecordExit latches the first result of a terminal in the Workspace the credential is bound to and publishes a process result notification in the same transaction.
func (s *Service) RecordExit(ctx context.Context, in RecordExitInput) (domain.Terminal, error) {
	if err := s.Enabled(ctx, in.TenantID); err != nil {
		return domain.Terminal{}, err
	}
	if err := domain.ValidateResult(in.Result); err != nil {
		return domain.Terminal{}, err
	}
	if in.Result.FinishedAt.IsZero() {
		in.Result.FinishedAt = s.Now()
	}
	var terminal domain.Terminal
	err := s.WriteTx(ctx, in.TenantID, func(txCtx context.Context, tx db.Tx) error {
		workspaceID, err := s.Store.LockCredential(txCtx, tx, in.TenantID, in.CredentialID)
		if err != nil {
			return err
		}
		final, changed, err := s.Store.FinalizeTerminal(txCtx, tx, in.TenantID, workspaceID, in.TerminalID, in.EventID, in.Result)
		if err != nil {
			return err
		}
		// A credential rotation must not accept results for an old execution,
		// even if the daemon reports the same workspace and boot.
		if changed && final.CredentialID != in.CredentialID {
			return public.ErrNotFound()
		}
		terminal = final
		if !changed {
			return nil
		}
		return shared.PublishResult(txCtx, tx, s.events, final)
	})
	return terminal, err
}

func (s *Service) sendKill(ctx context.Context, terminal domain.Terminal) error {
	if s.daemon == nil {
		return ErrNotConnected
	}
	// The request is stored, so a caller that goes away does not stop it.
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.timing.Reply)
	defer cancel()
	return s.daemon.Kill(sendCtx, KillRequest{
		TenantID: terminal.TenantID, WorkspaceID: terminal.WorkspaceID, TerminalID: terminal.ID, BootSequence: terminal.BootSequence,
	})
}

// connectedBoot returns the daemon run a new terminal is bound to.
func (s *Service) connectedBoot(ctx context.Context, in LaunchInput) (Boot, error) {
	if s.daemon == nil {
		return Boot{}, apperr.New(apperr.KindInternal, public.CodeDaemonFailed, "daemon port is not configured")
	}
	boot, err := s.daemon.CurrentBoot(ctx, in.TenantID, in.WorkspaceID)
	if errors.Is(err, ErrNotConnected) && s.forwarder != nil {
		var target shared.Route
		target, err = s.forwarder.Resolve(ctx, in.TenantID, in.WorkspaceID)
		boot = Boot{Holder: target.Holder, Sequence: target.Start, CredentialID: target.Credential, Epoch: target.Epoch}
	}
	if errors.Is(err, ErrNotConnected) {
		return Boot{}, apperr.Wrap(err, apperr.KindPrecondition, public.CodeWorkspaceOffline, "workspace is offline")
	}
	if err != nil {
		return Boot{}, apperr.Wrap(err, apperr.KindPrecondition, public.CodeDaemonFailed, "failed to resolve the current daemon boot")
	}
	if boot.Epoch == 0 || boot.Sequence == 0 || boot.Sequence > domain.MaxBootSequence {
		return Boot{}, apperr.New(apperr.KindDependency, public.CodeDaemonFailed, "daemon returned an invalid boot sequence")
	}
	if in.PTY.Enabled() && !boot.SupportsPTY {
		return Boot{}, apperr.New(apperr.KindPrecondition, public.CodeProtocolUnsupported, "the connected daemon does not support interactive terminals")
	}
	return boot, nil
}

// insertTerminal records only the execution identity. Arguments never enter storage.
func (s *Service) insertTerminal(ctx context.Context, in LaunchInput, boot Boot, command *shared.SpawnCommand) (domain.Terminal, error) {
	if s.keyring == nil {
		return domain.Terminal{}, public.ErrUnsupported
	}
	candidate := domain.Terminal{CredentialID: boot.CredentialID, ID: in.TerminalID, TenantID: in.TenantID, WorkspaceID: in.WorkspaceID, PTY: in.PTY, Stdin: in.Stdin, BootSequence: boot.Sequence, CreatedAt: s.Now().Truncate(time.Microsecond)}
	ref, refErr := s.reference(candidate)
	if refErr != nil {
		return domain.Terminal{}, refErr
	}
	candidate.Ref = ref
	var created domain.Terminal

	err := s.AccessTx(ctx, in.TenantID, func(txCtx context.Context, tx db.Tx) error {
		bound, lockErr := s.Store.LockCredential(txCtx, tx, in.TenantID, boot.CredentialID)
		if lockErr != nil {
			return routeCredentialError(lockErr)
		}
		if bound != in.WorkspaceID {
			return apperr.Wrap(ErrNotSent, apperr.KindPrecondition, public.CodeDaemonFailed, "connection does not belong to workspace")
		}
		record, err := s.Store.GetWorkspace(txCtx, tx, in.TenantID, in.WorkspaceID)
		if err != nil {
			return err
		}
		if err = record.RequireActive(); err != nil {
			return err
		}
		if record.Provider != domain.UserMachine {
			return public.ErrUnsupported
		}
		command.AccessRevision = record.AccessRevision
		if err = s.CheckDispatch(txCtx, tx, record, *command); err != nil {
			return err
		}
		if in.Run != nil {
			if err = in.Run.BindRegistration(record.AccessRevision); err != nil {
				return err
			}
			if err = in.Run.Bind(boot.Sequence, boot.CredentialID); err != nil {
				return err
			}
		}
		var insertErr error
		created, insertErr = s.Store.InsertTerminal(txCtx, tx, candidate)
		return insertErr
	})
	return created, err
}

// routeCredentialError reports a revoked credential of the daemon's connection to the customer as a
// missing one: the customer's own credential is not the one that was revoked.
func routeCredentialError(err error) error {
	if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == public.CodeCredentialRevoked {
		return apperr.Wrap(err, apperr.KindPrecondition, public.CodeCredentialRequired, "Workspace daemon is not connected with an active credential")
	}
	return err
}

func validateLaunch(in LaunchInput) error {
	if in.Timeout < 0 {
		return apperr.FieldError(public.CodeInvalidInput, "negative execution timeout", "timeout_nanos", apperr.ViolationMinValue, "timeout must be nonnegative")
	}
	if in.Stdin && in.PTY.Enabled() {
		return apperr.FieldError(public.CodeInvalidInput, "separate input pipe on a PTY", "stdin", apperr.ViolationInvalidFormat, "request an input pipe only for an ordinary command")
	}
	if in.PTY.Enabled() && !in.PTY.Valid() {
		return apperr.FieldError(public.CodeInvalidInput, "invalid terminal size", "pty_size", apperr.ViolationInvalidFormat, "rows and columns must be between 1 and 32767")
	}
	if in.TenantID == uuid.Nil() || in.TerminalID.IsZero() || in.WorkspaceID.IsZero() {
		return apperr.FieldError(public.CodeInvalidInput, "terminal and Workspace IDs are required", "terminal_id", apperr.ViolationRequired, "valid tenant, terminal, and Workspace IDs are required")
	}
	if len(in.Argv) == 0 || strings.TrimSpace(in.Argv[0]) == "" {
		return apperr.FieldError(public.CodeInvalidInput, "argv is required", "argv", apperr.ViolationRequired, "argv must contain an executable")
	}
	for _, arg := range in.Argv {
		if !validText(arg) {
			return apperr.FieldError(public.CodeInvalidInput, "invalid command argument", "argv", apperr.ViolationInvalidFormat, "use UTF-8 without NUL")
		}
	}
	if !validDirectory(in.Dir, in.Directories) {
		return apperr.FieldError(public.CodeInvalidInput, "invalid working directory", "dir", apperr.ViolationInvalidFormat, "use UTF-8 without NUL")
	}
	if !validEnvironment(in.Env) {
		return apperr.FieldError(public.CodeInvalidInput, "invalid environment", "env", apperr.ViolationInvalidFormat, "use distinct, non-reserved variable names and UTF-8 values without NUL")
	}
	return nil
}

func (s *Service) killBound(ctx context.Context, in GetTerminalInput, binding binding) (domain.Terminal, error) {
	if err := s.Enabled(ctx, in.TenantID); err != nil {
		return domain.Terminal{}, err
	}
	var terminal domain.Terminal
	err := s.WriteTx(ctx, in.TenantID, func(txCtx context.Context, tx db.Tx) error {
		var err error
		terminal, err = s.Store.LockTerminal(txCtx, tx, in.TenantID, in.TerminalID)
		if err == nil && !binding.matches(terminal) {
			return public.ErrNotFound()
		}
		if err == nil && terminal.AccessRevokedAt != nil {
			return public.ErrAccessRevoked
		}
		if err != nil || terminal.Result != nil {
			return err
		}
		if terminal, err = s.Store.RequestKill(txCtx, tx, in.TenantID, in.TerminalID); err != nil || terminal.SpawnMayHaveBeenSent || terminal.UnresolvedReported {
			return err
		}
		terminal, err = s.finalizeUnsent(txCtx, tx, terminal, domain.TerminalResult{Result: domain.ResultCanceled})
		return err
	})
	if err != nil || terminal.Result != nil || !terminal.SpawnMayHaveBeenSent {
		return terminal, err
	}
	if err := s.sendKill(ctx, terminal); err != nil {
		s.Logger.WarnContext(ctx, "terminal_kill_not_confirmed", slog.String("terminal_id", terminal.ID.String()), slog.Any("error", err))
	}
	return terminal, nil
}

func validText(value string) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

// Reject case collisions before storage. The daemon may be on Windows,
// where the environment is case insensitive.
func validEnvironment(env map[string]string) bool {
	seen := make(map[string]bool, len(env))
	for name, value := range env {
		key := strings.ToUpper(name)
		if name == "" || strings.Contains(name, "=") || !validText(name) || !validText(value) || seen[key] || strings.HasPrefix(key, "MEMOHD_") {
			return false
		}
		seen[key] = true
	}
	return true
}

func validDirectory(dir string, bases []string) bool {
	if len(bases) > maxDirectories || len(dir) > maxDirectoryBytes || !validText(dir) {
		return false
	}
	for _, base := range bases {
		if base == "" || !validText(base) || len(base) > maxDirectoryBytes {
			return false
		}
	}
	return true
}

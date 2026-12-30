// Package process manages command executions over Redis and the daemon link.
package process

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

const (
	maxDirectories    = 32
	maxDirectoryBytes = 4096
	toolIndexTTL      = 60 * time.Second
)

// LaunchInput carries execution registration and spawn parameters.
type LaunchInput struct {
	// Run binds live operations on an opened workspace.
	Run *domain.Run
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// ExecutionID identifies the attempt on the daemon link.
	ExecutionID domain.ExecutionID
	// WorkspaceID identifies the bound Workspace.
	WorkspaceID public.WorkspaceID
	// DisplayName is for execution projections only, not the daemon command.
	DisplayName string
	// Timeout bounds the lifetime after release. Zero disables the limit.
	Timeout time.Duration
	// Script is the script text passed to the executor.
	Script string
	// TTY runs the command inside a PTY at the fixed initial 24x80 size instead
	// of separate standard streams.
	TTY bool
	// Interpreter optionally selects a host interpreter (e.g. bash, python, node) or a
	// custom script registered for the workspace.
	Interpreter string
	// Directories lists the working directory bindings, in order, for the target to resolve.
	Directories []string
	// Dir selects a directory relative to those bindings, or an absolute path.
	Dir string
	// Env adds to or overrides the inherited environment for this command only.
	// Daemon and login settings are reserved. An empty value sets an empty variable.
	Env map[string]string
}

// GetExecutionRecordInput locates one attempt by tenant, workspace, and execution ID.
type GetExecutionRecordInput struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// WorkspaceID identifies the bound workspace.
	WorkspaceID public.WorkspaceID
	// ExecutionID identifies the attempt.
	ExecutionID domain.ExecutionID
}

// RecordExitInput supplies the daemon evidence for one execution report.
type RecordExitInput struct {
	TenantID     uuid.UUID
	WorkspaceID  public.WorkspaceID
	CredentialID domain.CredentialID
	ExecutionID  domain.ExecutionID
	BootSequence uint64
	EventID      string
	Result       domain.ExecutionResult
}

// RouteLookupFunc returns the current active route for a workspace (local first, then shared routing).
type RouteLookupFunc func(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID) (shared.Route, bool, error)

// Dependencies supplies the process service's collaborators.
type Dependencies struct {
	*shared.Base
	Credentials iampub.MemberCredentialChecker
	Daemon      Daemon
	Events      events.Publisher
	Terminals   TerminalStore
	ToolIndex   ToolIndex
	Routes      RouteLookupFunc
	Timing      Timing
}

// Service launches terminal processes and tracks their short-lived state in Redis.
type Service struct {
	*shared.Base
	credentials iampub.MemberCredentialChecker
	daemon      Daemon
	events      events.Publisher
	terminals   TerminalStore
	toolIndex   ToolIndex
	routes      RouteLookupFunc
	timing      Timing
}

// New returns a process service.
func New(deps Dependencies) *Service {
	return &Service{
		Base:        deps.Base,
		credentials: deps.Credentials,
		daemon:      deps.Daemon,
		events:      deps.Events,
		terminals:   deps.Terminals,
		toolIndex:   deps.ToolIndex,
		routes:      deps.Routes,
		timing:      deps.Timing.withDefaults(),
	}
}

// TerminalsEnabled reports whether Redis-backed terminal execution is available.
func (s *Service) TerminalsEnabled() bool {
	return s != nil && s.terminals != nil && s.terminals.Enabled()
}

// Launch registers one attempt in Redis and dispatches it once.
// An ID collision fails before dispatch without returning the existing execution.
func (s *Service) Launch(ctx context.Context, in LaunchInput) (domain.Execution, error) {
	if err := s.requireTerminals(); err != nil {
		return domain.Execution{}, err
	}
	if err := in.prepare(); err != nil {
		return domain.Execution{}, err
	}
	scope, initiator, err := shared.ExecutionActor(ctx, in.TenantID)
	if err != nil {
		return domain.Execution{}, err
	}
	boot, err := s.connectedBoot(ctx, in)
	if err != nil {
		return domain.Execution{}, err
	}
	rec, err := s.launch(ctx, in, scope, initiator, boot, nil, nil)
	return rec.Execution, err
}

// GetTerminalRecord reads one terminal record from Redis within tenant and workspace scope.
func (s *Service) GetTerminalRecord(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID) (TerminalRecord, error) {
	if err := s.requireTerminals(); err != nil {
		return TerminalRecord{}, err
	}
	if tenant == uuid.Nil() || ws.IsZero() || id.IsZero() {
		return TerminalRecord{}, public.ErrProcessNotFound
	}
	rec, found, err := s.terminals.Get(ctx, tenant, ws, id)
	if err != nil {
		return TerminalRecord{}, terminalStoreError(err)
	}
	if !found {
		return TerminalRecord{}, public.ErrNotFound()
	}
	return rec, nil
}

// GetExecutionRecord returns the domain execution view for a tenant, workspace, and execution ID.
func (s *Service) GetExecutionRecord(ctx context.Context, in GetExecutionRecordInput) (domain.Execution, error) {
	rec, err := s.GetTerminalRecord(ctx, in.TenantID, in.WorkspaceID, in.ExecutionID)
	if err != nil {
		return domain.Execution{}, err
	}
	return rec.Execution, nil
}

// RecordExit records one single-shot daemon FinalEvent in Redis and publishes
// its stable notification through PG PublishTx without holding locks across domains.
func (s *Service) RecordExit(ctx context.Context, in RecordExitInput) (domain.Execution, error) {
	if err := s.requireTerminals(); err != nil {
		return domain.Execution{}, err
	}
	if in.Result.Result == domain.ResultLost {
		return domain.Execution{}, apperr.FieldError(public.CodeInvalidInput, "only watchdog can establish loss", "result", apperr.ViolationInvalidEnum, "lost is not a daemon result")
	}
	if err := domain.ValidateResult(in.Result); err != nil {
		return domain.Execution{}, err
	}
	// Verify daemon credential authority in PostgreSQL before mutating Redis.
	var workspace public.WorkspaceID
	if err := s.WriteTx(ctx, in.TenantID, func(txCtx context.Context, tx db.Tx) error {
		var err error
		workspace, err = connection.LockDaemon(txCtx, tx, s.Base, in.TenantID, in.CredentialID)
		return err
	}); err != nil {
		return domain.Execution{}, err
	}
	if !in.WorkspaceID.IsZero() && workspace != in.WorkspaceID {
		return domain.Execution{}, public.ErrNotFound()
	}
	// Read proof hash before Finish clears it so we can remove the tool index hint promptly.
	var proofHash [sha256.Size]byte
	if prior, found, getErr := s.terminals.Get(ctx, in.TenantID, workspace, in.ExecutionID); getErr == nil && found {
		proofHash = prior.ToolOrigin.ProofHash
	}
	in.WorkspaceID = workspace
	rec, _, notif, err := s.terminals.Finish(ctx, in, false)
	if err != nil {
		return domain.Execution{}, terminalStoreError(err)
	}
	s.deleteToolIndex(ctx, proofHash)
	if notif != nil {
		_ = s.PublishAndAck(ctx, *notif)
	}
	return rec.Execution, nil
}

// ConfirmStarted promotes a dispatched record to running after a positive
// spawn acknowledgement without overwriting an already terminal outcome.
func (s *Service) ConfirmStarted(ctx context.Context, rec TerminalRecord, route shared.Route) TerminalRecord {
	if !s.TerminalsEnabled() || rec.State != TerminalDispatched || rec.Result != nil || !route.Valid() {
		return rec
	}
	renewCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalizeNotSentTimeout)
	defer cancel()
	t := rec.Execution
	renewed, _, err := s.terminals.Renew(renewCtx, t.TenantID, t.WorkspaceID, route.Credential, route.Start, route.Epoch, []domain.ExecutionID{t.ID})
	if err != nil {
		s.Logger.WarnContext(renewCtx, "workspace_terminal_start_confirm_failed",
			slog.String("execution_id", t.ID.String()), slog.Any("error", err))
		return rec
	}
	if cur, found, getErr := s.terminals.Get(renewCtx, t.TenantID, t.WorkspaceID, t.ID); getErr == nil && found && t.SameAttempt(cur.Execution) {
		return cur
	}
	if len(renewed) == 1 && renewed[0] == t.ID {
		rec.State = TerminalRunning
		rec.StartConfirmed = true
		rec.SpawnMayHaveBeenSent = true
	}
	return rec
}

// RenewExecutions extends liveness deadlines and refreshes or restores tool index
// hints in a single batch from the digests returned by RenewWithTools.
func (s *Service) RenewExecutions(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, cred domain.CredentialID, boot, epoch uint64, liveIDs []domain.ExecutionID) error {
	if len(liveIDs) == 0 || !s.TerminalsEnabled() {
		return nil
	}
	renewer, ok := s.terminals.(toolBatchRenewer)
	if !ok {
		_, _, err := s.terminals.Renew(ctx, tenant, ws, cred, boot, epoch, liveIDs)
		return err
	}
	_, _, tools, err := renewer.RenewWithTools(ctx, tenant, ws, cred, boot, epoch, liveIDs)
	if err != nil || s.toolIndex == nil || len(tools) == 0 {
		return err
	}
	s.refreshToolIndexes(ctx, tenant, ws, tools)
	return nil
}

func (s *Service) refreshToolIndexes(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, tools []RenewedTool) {
	writes := make([]ToolIndexWrite, len(tools))
	for i, tool := range tools {
		writes[i] = ToolIndexWrite{
			ProofHash: tool.ProofHash,
			Entry:     ToolIndexEntry{TenantID: tenant, WorkspaceID: ws, ExecutionID: tool.ExecutionID},
		}
	}
	if batch, ok := s.toolIndex.(toolBatchWriter); ok {
		if putErr := batch.PutBatch(ctx, writes, toolIndexTTL); putErr != nil {
			s.Logger.WarnContext(ctx, "workspace_tool_index_put_batch_failed",
				slog.Int("count", len(writes)), slog.Any("error", putErr))
		}
		return
	}
	for _, w := range writes {
		if putErr := s.toolIndex.Put(ctx, w.ProofHash, w.Entry, toolIndexTTL); putErr != nil {
			s.Logger.WarnContext(ctx, "workspace_tool_index_put_failed",
				slog.String("execution_id", w.Entry.ExecutionID.String()), slog.Any("error", putErr))
		}
	}
}

// launch registers and dispatches a prepared command on its selected connection.
// claimClient (agent starts only) runs once after registration/route checks and
// immediately before registering and sending.
func (s *Service) launch(
	ctx context.Context,
	in LaunchInput,
	scope domain.Caller,
	initiator authctx.TenantAuditActor,
	boot Boot,
	start *sessionpub.ExecutionRequest,
	claimClient func(context.Context) error,
) (TerminalRecord, error) {
	command := shared.SpawnCommand{
		Initiator: initiator.ActorID, InitiatorType: initiator.ActorType,
		TimeoutNanos: int64(in.Timeout), Scope: scope,
		Script: in.Script, Interpreter: in.Interpreter, TTY: in.TTY, Dir: in.Dir, Directories: slices.Clone(in.Directories), Env: maps.Clone(in.Env),
	}
	created, err := s.registerExecution(ctx, in, boot, &command, start, claimClient)
	if err != nil {
		return TerminalRecord{}, err
	}
	defer clear(command.ToolProof)
	sent, err := s.dispatch(ctx, created, boot, command, start)
	if errors.Is(err, ErrNotSent) {
		cause := err
		sent, err = s.finishNotSent(ctx, sent)
		if errors.Is(err, ErrNotSent) {
			return notSentError(sent, cause, err)
		}
	}
	if errors.Is(err, public.ErrStartFailed) {
		s.finishStartFailed(ctx, sent, "command failed to start")
		return sent, apperr.Wrap(err, apperr.KindPrecondition, public.CodeStartFailed, "command failed to start")
	}
	if err != nil {
		return sent, apperr.Wrap(err, apperr.KindPrecondition, public.CodeOutcomeUnknown, "the execution was registered but startup could not be confirmed")
	}
	return sent, nil
}

func notSentError(sent TerminalRecord, cause, finishErr error) (TerminalRecord, error) {
	if errors.Is(cause, public.ErrWorkspaceRestarted) {
		return sent, public.ErrWorkspaceRestarted
	}
	if failure, ok := errors.AsType[*apperr.Error](cause); ok {
		return TerminalRecord{}, failure
	}
	return sent, apperr.Wrap(finishErr, apperr.KindPrecondition, public.CodeWorkspaceOffline, "no connection available for startup")
}

func (s *Service) sendKill(ctx context.Context, req KillRequest, access *shared.ForwardAccess) error {
	if s.daemon == nil {
		return ErrNotConnected
	}
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.timing.Reply)
	defer cancel()
	if access != nil {
		req = req.WithClientAccess(sendCtx, *access)
	}
	return s.daemon.Kill(sendCtx, req)
}

// connectedBoot returns the daemon run for a new execution.
func (s *Service) connectedBoot(ctx context.Context, in LaunchInput) (Boot, error) {
	if s.daemon == nil {
		return Boot{}, apperr.New(apperr.KindInternal, public.CodeDaemonFailed, "daemon port is not configured")
	}
	boot, err := s.daemon.CurrentBoot(ctx, in.TenantID, in.WorkspaceID)
	if errors.Is(err, ErrNotConnected) {
		return Boot{}, apperr.Wrap(err, apperr.KindPrecondition, public.CodeWorkspaceOffline, "workspace is offline")
	}
	if err != nil {
		return Boot{}, apperr.Wrap(err, apperr.KindPrecondition, public.CodeDaemonFailed, "failed to resolve the current daemon boot")
	}
	if err := checkBoot(boot, in.TTY); err != nil {
		return Boot{}, err
	}
	return boot, nil
}

// checkBoot refuses a daemon that cannot run the requested mode.
func checkBoot(boot Boot, tty bool) error {
	if boot.Epoch == 0 || boot.Sequence == 0 || boot.Sequence > domain.MaxBootSequence {
		return apperr.New(apperr.KindDependency, public.CodeDaemonFailed, "daemon returned an invalid boot sequence")
	}
	if !boot.Route().Valid() {
		return public.ErrWorkspaceOffline
	}
	if !boot.supportsMode(tty) {
		message := "the connected daemon does not support command execution"
		if boot.SupportsExec {
			message = "the connected daemon does not support PTY execution"
		}
		return apperr.New(apperr.KindPrecondition, public.CodeProtocolUnsupported, message)
	}
	return nil
}

// registerExecution validates authority in PostgreSQL (without touching Redis),
// consumes any agent start dispatch once, then registers the attempt in Redis.
func (s *Service) registerExecution(
	ctx context.Context,
	in LaunchInput,
	boot Boot,
	command *shared.SpawnCommand,
	start *sessionpub.ExecutionRequest,
	claimClient func(context.Context) error,
) (TerminalRecord, error) {
	candidate := domain.Execution{
		ID: in.ExecutionID, TenantID: in.TenantID, WorkspaceID: in.WorkspaceID,
		Initiator: command.Initiator, InitiatorType: command.InitiatorType, DisplayName: in.DisplayName,
		CredentialID: boot.CredentialID, BootSequence: boot.Sequence,
	}
	err := s.WithLockedActiveWorkspace(ctx, in.TenantID, in.WorkspaceID, command.Scope, func(txCtx context.Context, tx db.Tx, record domain.Registration) error {
		return s.authorizeLaunchTx(txCtx, tx, record, in, boot, command, &candidate, start)
	})
	if err != nil {
		return TerminalRecord{}, err
	}
	// Agent starts consume the session dispatch ticket once, strictly outside PG locks
	// and before registering in Redis or sending to any holder.
	if claimClient != nil {
		if err = claimClient(ctx); err != nil {
			clear(command.ToolProof)
			return TerminalRecord{}, err
		}
	}
	expiresAt := s.Now().Add(max(s.timing.Reply, 10*time.Second))
	rec, err := s.terminals.Register(ctx, candidate, boot.Epoch, command.AccessRevision, expiresAt)
	if err != nil {
		clear(command.ToolProof)
		return TerminalRecord{}, terminalStoreError(err)
	}
	s.storeToolIndex(ctx, candidate, command.ToolProof)
	return rec, nil
}

func (s *Service) authorizeLaunchTx(
	txCtx context.Context,
	tx db.Tx,
	record domain.Registration,
	in LaunchInput,
	boot Boot,
	command *shared.SpawnCommand,
	candidate *domain.Execution,
	start *sessionpub.ExecutionRequest,
) error {
	if err := s.lockSource(txCtx, tx, record, boot.CredentialID); err != nil {
		return routeCredentialError(err)
	}
	if err := s.lockRoute(txCtx, tx, record, boot.Sequence, boot.Epoch); err != nil {
		return err
	}
	command.AccessRevision = record.AccessRevision
	if err := s.expandCustomScriptTx(txCtx, tx, record, boot, command); err != nil {
		return err
	}
	if err := s.CheckDispatch(txCtx, tx, record, *command); err != nil {
		return err
	}
	if in.Run != nil {
		if err := in.Run.BindRegistration(record.AccessRevision); err != nil {
			return err
		}
		if err := in.Run.Bind(boot.Sequence, boot.CredentialID); err != nil {
			return err
		}
	}
	// Forwarded probes do not carry CLI capability; always mint the proof here
	// and let the holder gate ToolCredential on its local negotiated capability.
	candidate.ToolOrigin, command.ToolProof = s.newToolOrigin(txCtx, *candidate, command.Scope, record.AccessRevision, start)
	if candidate.ToolOrigin.Kind != "" {
		candidate.ToolOrigin.WorkingDir = command.Dir
	}
	candidate.CreatedAt = s.Now().Truncate(time.Microsecond)
	return nil
}

// expandCustomScriptTx resolves a workspace custom script name into its base builtin
// executor and wrapper script, injecting the original invocation script into MEMOH_CMD.
func (s *Service) expandCustomScriptTx(
	txCtx context.Context,
	tx db.Tx,
	record domain.Registration,
	boot Boot,
	command *shared.SpawnCommand,
) error {
	requested := strings.TrimSpace(command.Interpreter)
	if requested == "" {
		return nil
	}
	custom, err := s.Store.GetWorkspaceScript(txCtx, tx, record.TenantID, record.ID, requested)
	if err != nil {
		if hasCode(err, public.CodeNotFound) {
			return nil
		}
		return err
	}
	if builtins := boot.InterpreterList(); len(builtins) > 0 && !slices.Contains(builtins, custom.BaseExecutor) {
		return apperr.New(
			apperr.KindPrecondition,
			public.CodeStartFailed,
			fmt.Sprintf("custom script %q requires unavailable builtin executor %q", custom.Name, custom.BaseExecutor),
		)
	}
	command.Interpreter, command.Script, command.Env = domain.ApplyDerivedScript(custom, command.Script, command.Env)
	return nil
}

func (s *Service) storeToolIndex(ctx context.Context, candidate domain.Execution, proof []byte) {
	var zero [sha256.Size]byte
	if s.toolIndex == nil || len(proof) != sha256.Size || candidate.ToolOrigin.ProofHash == zero {
		return
	}
	entry := ToolIndexEntry{TenantID: candidate.TenantID, WorkspaceID: candidate.WorkspaceID, ExecutionID: candidate.ID}
	if putErr := s.toolIndex.Put(ctx, candidate.ToolOrigin.ProofHash, entry, toolIndexTTL); putErr != nil {
		s.Logger.WarnContext(ctx, "workspace_tool_index_put_failed",
			slog.String("execution_id", candidate.ID.String()), slog.Any("error", putErr))
	}
}

func (s *Service) deleteToolIndex(ctx context.Context, proofHash [sha256.Size]byte) {
	var zero [sha256.Size]byte
	if s.toolIndex == nil || proofHash == zero {
		return
	}
	delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	_ = s.toolIndex.Delete(delCtx, proofHash)
}

func terminalStoreError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrTerminalNotConfigured):
		return public.ErrUnsupported
	case errors.Is(err, ErrTerminalNotFound):
		return public.ErrNotFound()
	case errors.Is(err, ErrTerminalCollision):
		return apperr.Wrap(err, apperr.KindConflict, public.CodeConflict, "execution ID already exists")
	case errors.Is(err, ErrTerminalExpired), errors.Is(err, ErrTerminalBindingMismatch):
		return public.ErrWorkspaceRestarted
	case errors.Is(err, ErrTerminalAlreadyClaimed), errors.Is(err, ErrTerminalState):
		return public.ErrOutcomeUnknown
	case errors.Is(err, ErrTerminalUnavailable):
		return apperr.Wrap(err, apperr.KindDependency, public.CodeDaemonFailed, "terminal store unavailable").WithRetryable(true)
	default:
		return err
	}
}

// routeCredentialError reports a revoked credential of the daemon's connection to the customer as a
// missing one: the customer's own credential is not the one that was revoked.
func routeCredentialError(err error) error {
	if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == public.CodeCredentialRevoked {
		return apperr.Wrap(err, apperr.KindPrecondition, public.CodeCredentialRequired, "Workspace daemon is not connected with an active credential")
	}
	return err
}

func (in *LaunchInput) prepare() error {
	if err := validateLaunch(*in); err != nil {
		return err
	}
	var err error
	in.DisplayName, err = domain.ExecutionDisplayName(in.DisplayName)
	return err
}

func validateLaunch(in LaunchInput) error {
	if in.Timeout < 0 {
		return apperr.FieldError(public.CodeInvalidInput, "negative execution timeout", "timeout_nanos", apperr.ViolationMinValue, "timeout must be nonnegative")
	}
	if in.TenantID == uuid.Nil() || in.ExecutionID.IsZero() || in.WorkspaceID.IsZero() {
		return apperr.FieldError(public.CodeInvalidInput, "execution and workspace IDs are required", "execution_id", apperr.ViolationRequired, "valid tenant, execution, and workspace IDs are required")
	}
	if strings.TrimSpace(in.Script) == "" || !validText(in.Script) {
		return apperr.FieldError(public.CodeInvalidInput, "script is required", "script", apperr.ViolationRequired, "script must be valid UTF-8 without NUL")
	}
	if !validDirectory(in.Dir, in.Directories) {
		return apperr.FieldError(public.CodeInvalidInput, "invalid working directory", "dir", apperr.ViolationInvalidFormat, "use UTF-8 without NUL")
	}
	if !validEnvironment(in.Env) {
		return apperr.FieldError(public.CodeInvalidInput, "invalid environment", "env", apperr.ViolationInvalidFormat, "use distinct, non-reserved variable names and UTF-8 values without NUL")
	}
	return nil
}

func validText(value string) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

// Reject case collisions before launch. The daemon may be on Windows,
// where the environment is case insensitive.
func validEnvironment(env map[string]string) bool {
	seen := make(map[string]bool, len(env))
	for name, value := range env {
		key := strings.ToUpper(name)
		if name == "" || strings.Contains(name, "=") || !validText(name) || !validText(value) || seen[key] || toolipc.ReservedEnv(key) {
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

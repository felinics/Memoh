package process

import (
	"context"
	"strings"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// A client operation keeps its original access ceiling through delivery. Only
// a start needs the worker's invocation at the selected connection holder.
type clientExecution struct {
	workspace public.WorkspaceID
	id        public.ExecutionID
	access    shared.ForwardAccess
}

func newClientExecution(req sessionpub.ExecutionRequest, actor uuid.UUID) clientExecution {
	return clientExecution{
		workspace: req.WorkspaceID, id: req.ExecutionID,
		access: shared.ForwardAccess{Tenant: req.TenantID, Principal: actor},
	}
}

// StartClientExecution registers the reserved attempt and dispatches it once.
// claimClient runs exactly once after authorization checks and before Redis registration/send.
func (s *Service) StartClientExecution(
	ctx context.Context,
	req sessionpub.ExecutionRequest,
	intent sessionpub.StartIntent,
	verify func(context.Context) error,
	claimClient func(context.Context) error,
) (sessionpub.ExecutionResult, error) {
	execution := newClientExecution(req, intent.ActorID)
	if err := s.startClient(ctx, &execution, req, intent, verify, claimClient); err != nil {
		return sessionpub.ExecutionResult{}, err
	}
	return s.clientSummary(ctx, execution, verify)
}

// InspectClientExecution reads only the original actor's execution evidence.
func (s *Service) InspectClientExecution(ctx context.Context, req sessionpub.ExecutionRequest, actor uuid.UUID, verify func(context.Context) error) (sessionpub.ExecutionResult, error) {
	return s.clientSummary(ctx, newClientExecution(req, actor), verify)
}

func (s *Service) clientSummary(ctx context.Context, execution clientExecution, verify func(context.Context) error) (sessionpub.ExecutionResult, error) {
	var rec TerminalRecord
	if err := s.inspectClient(ctx, &execution, &rec); err != nil {
		return sessionpub.ExecutionResult{}, err
	}
	return s.deliverClientSummary(ctx, execution, rec, verify)
}

func (s *Service) deliverClientSummary(ctx context.Context, execution clientExecution, rec TerminalRecord, verify func(context.Context) error) (sessionpub.ExecutionResult, error) {
	var empty sessionpub.ExecutionResult
	if err := verify(ctx); err != nil {
		return empty, err
	}
	if err := s.inspectClient(ctx, &execution, &rec); err != nil {
		return empty, err
	}
	if err := verify(ctx); err != nil {
		return empty, err
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	summary := rec.Summary()
	result := sessionpub.ExecutionResult{
		ExecutionID: rec.ID, Phase: summary.Phase, ExitCode: summary.ExitCode, Signal: summary.Signal,
	}
	if !result.HasValidExitEvidence() {
		return empty, shared.Forbidden()
	}
	return result, nil
}

func (s *Service) startClient(
	ctx context.Context,
	execution *clientExecution,
	req sessionpub.ExecutionRequest,
	intent sessionpub.StartIntent,
	verify func(context.Context) error,
	claimClient func(context.Context) error,
) error {
	if strings.TrimSpace(intent.Script) == "" || strings.TrimSpace(intent.Directory) == "" {
		return shared.Forbidden()
	}
	if err := s.requireTerminals(); err != nil {
		return err
	}
	in := LaunchInput{
		TenantID: execution.access.Tenant, WorkspaceID: execution.workspace, ExecutionID: execution.id,
		Script: intent.Script, Env: intent.Env, Dir: intent.Directory, DisplayName: intent.DisplayName, Run: &domain.Run{},
	}
	if err := in.prepare(); err != nil {
		return err
	}
	if err := s.Enabled(ctx, in.TenantID); err != nil {
		return err
	}
	var record domain.Registration
	err := s.AccessTx(ctx, in.TenantID, func(txCtx context.Context, tx db.Tx) error {
		var e error
		record, e = s.ClientWorkspaceAccess(txCtx, tx, execution.workspace, &execution.access)
		return e
	})
	if err != nil {
		return err
	}
	if err = in.Run.BindRegistration(record.AccessRevision); err != nil {
		return err
	}
	boot, err := s.clientBoot(ctx, record, execution.access)
	if err != nil {
		return err
	}
	if err = checkBoot(boot); err != nil {
		return err
	}
	if err = verify(ctx); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	actor := authctx.TenantAuditActor{ActorID: intent.ActorID, ActorType: string(authctx.PlaneCustomer)}
	attempt, err := s.launch(ctx, in, execution.access.Scope, actor, boot, &req, claimClient)
	if hasCode(err, public.CodeOutcomeUnknown) && attempt.ID == in.ExecutionID {
		return nil
	}
	return err
}

// SupportsAgentShell reports whether the daemon supports single-script PTY execution.
func SupportsAgentShell(env public.EnvironmentInfo) bool {
	return env.Process && env.PTY
}

func (s *Service) clientBoot(ctx context.Context, record domain.Registration, access shared.ForwardAccess) (Boot, error) {
	reader, ok := s.daemon.(shared.ClientMachineReader)
	if !ok {
		return Boot{}, public.ErrUnsupported
	}
	machine, err := reader.ClientMachine(ctx, record.ID, access)
	if err != nil {
		return Boot{}, err
	}
	if !machine.Matches(record) || machine.Environment.Availability != public.Online {
		return Boot{}, public.ErrWorkspaceOffline
	}
	if !SupportsAgentShell(machine.Environment) {
		return Boot{}, public.ErrUnsupported
	}
	return Boot{
		Holder: machine.Holder, CredentialID: machine.Credential,
		Sequence: machine.Start, Epoch: machine.Epoch,
		SupportsPTY: machine.Environment.PTY, SupportsCLI: machine.CLI,
	}, nil
}

func (s *Service) inspectClient(ctx context.Context, execution *clientExecution, rec *TerminalRecord) error {
	if err := s.Enabled(ctx, execution.access.Tenant); err != nil {
		return err
	}
	if err := s.requireTerminals(); err != nil {
		return err
	}
	current, found, err := s.terminals.Get(ctx, execution.access.Tenant, execution.workspace, execution.id)
	if err != nil {
		return terminalStoreError(err)
	}
	if !found || !matchesClientRecord(execution, current) {
		return shared.Forbidden()
	}
	if !rec.ID.IsZero() && !rec.SameAttempt(current.Execution) {
		return shared.Forbidden()
	}
	if err = s.checkClientWorkspaceAndSource(ctx, execution, current.CredentialID); err != nil {
		return err
	}
	*rec = current
	return nil
}

func (s *Service) checkClientWorkspaceAndSource(ctx context.Context, execution *clientExecution, credential domain.CredentialID) error {
	if credential.IsZero() {
		return shared.Forbidden()
	}
	caller := domain.Caller{MemberID: execution.access.Principal, Session: true}
	return s.MemberTx(ctx, execution.access.Tenant, caller, func(c context.Context, tx db.Tx) error {
		record, err := s.ClientWorkspaceAccess(c, tx, execution.workspace, &execution.access)
		if err != nil {
			return err
		}
		sourceErr := s.Store.LockSource(c, tx, record.TenantID, record.ID, credential)
		if hasCode(sourceErr, public.CodeCredentialRevoked) {
			return shared.Forbidden()
		}
		if sourceErr != nil {
			return sourceErr
		}
		return s.CheckForwardAccess(c, tx, record, execution.access)
	})
}

func matchesClientRecord(execution *clientExecution, rec TerminalRecord) bool {
	t := rec.Execution
	return t.ID == execution.id && t.TenantID == execution.access.Tenant && t.WorkspaceID == execution.workspace &&
		t.AccessRevokedAt == nil && t.Initiator == execution.access.Principal &&
		t.InitiatorType == string(authctx.PlaneCustomer)
}

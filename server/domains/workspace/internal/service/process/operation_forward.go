package process

import (
	"context"
	"errors"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// CheckForwardTarget checks PostgreSQL authority and, for process operations,
// the Redis terminal record outside the PostgreSQL transaction.
func (s *Service) CheckForwardTarget(ctx context.Context, access shared.ForwardAccess, workspace public.WorkspaceID, route shared.Route, id domain.ExecutionID, processBoot uint64) (domain.Execution, error) {
	if !route.ValidForward() {
		return domain.Execution{}, ErrNotConnected
	}
	return s.CheckLinkTarget(ctx, access, shared.OperationTarget{Workspace: workspace, Route: route, Execution: id, ProcessBoot: processBoot})
}

// CheckLinkTarget verifies PG membership/registration/credential/route and then
// matches the Redis terminal record without nesting Redis inside a PG transaction.
func (s *Service) CheckLinkTarget(ctx context.Context, access shared.ForwardAccess, target shared.OperationTarget) (domain.Execution, error) {
	rec, err := s.checkLinkRecord(ctx, access, target)
	if err != nil {
		return domain.Execution{}, err
	}
	return rec.Execution, nil
}

func (s *Service) checkLinkRecord(ctx context.Context, access shared.ForwardAccess, target shared.OperationTarget) (TerminalRecord, error) {
	var first TerminalRecord
	if !target.Execution.IsZero() {
		var err error
		first, err = s.GetTerminalRecord(ctx, access.Tenant, target.Workspace, target.Execution)
		if err != nil {
			return TerminalRecord{}, err
		}
		if !matchesOperationRecord(first, target) {
			return TerminalRecord{}, ErrBootChanged
		}
	}
	if err := s.CheckOperation(ctx, access, target); err != nil {
		if errors.Is(err, public.ErrWorkspaceRestarted) || hasCode(err, public.CodeSuperseded) {
			return TerminalRecord{}, ErrBootChanged
		}
		return TerminalRecord{}, err
	}
	if target.Execution.IsZero() {
		return TerminalRecord{}, nil
	}
	current, err := s.GetTerminalRecord(ctx, access.Tenant, target.Workspace, target.Execution)
	if err != nil {
		return TerminalRecord{}, err
	}
	if !first.SameAttempt(current.Execution) || !matchesOperationRecord(current, target) {
		return TerminalRecord{}, ErrBootChanged
	}
	return current, nil
}

func matchesOperationRecord(rec TerminalRecord, target shared.OperationTarget) bool {
	e := rec.Execution
	return e.WorkspaceID == target.Workspace && e.ID == target.Execution && e.BootSequence == target.ProcessBoot &&
		target.Route.MatchesRun(e.CredentialID, target.ProcessBoot) &&
		e.AccessRevokedAt == nil && e.SpawnMayHaveBeenSent
}

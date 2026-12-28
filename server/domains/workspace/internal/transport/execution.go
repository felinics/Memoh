package transport

import (
	"context"

	"google.golang.org/protobuf/types/known/timestamppb"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// Phase is required. Missing optional exit facts map to UNSPECIFIED.
var (
	executionPhases = map[public.ExecutionPhase]workspacev1.ExecutionPhase{
		public.ExecutionPhaseRegistered:       workspacev1.ExecutionPhase_EXECUTION_PHASE_REGISTERED,
		public.ExecutionPhaseStartUnconfirmed: workspacev1.ExecutionPhase_EXECUTION_PHASE_START_UNCONFIRMED,
		public.ExecutionPhaseRunning:          workspacev1.ExecutionPhase_EXECUTION_PHASE_RUNNING,
		public.ExecutionPhaseFinished:         workspacev1.ExecutionPhase_EXECUTION_PHASE_FINISHED,
		public.ExecutionPhaseOutcomeUnknown:   workspacev1.ExecutionPhase_EXECUTION_PHASE_OUTCOME_UNKNOWN,
	}
	executionExitKinds = map[string]workspacev1.ExecutionExitKind{
		"exit":        workspacev1.ExecutionExitKind_EXECUTION_EXIT_KIND_EXIT,
		"signal":      workspacev1.ExecutionExitKind_EXECUTION_EXIT_KIND_SIGNAL,
		"not_started": workspacev1.ExecutionExitKind_EXECUTION_EXIT_KIND_NOT_STARTED,
		"died":        workspacev1.ExecutionExitKind_EXECUTION_EXIT_KIND_DIED,
		"unknown":     workspacev1.ExecutionExitKind_EXECUTION_EXIT_KIND_UNKNOWN,
	}
	executionTerminationReasons = map[string]workspacev1.ExecutionTerminationReason{
		"kill":         workspacev1.ExecutionTerminationReason_EXECUTION_TERMINATION_REASON_KILL,
		"timeout":      workspacev1.ExecutionTerminationReason_EXECUTION_TERMINATION_REASON_TIMEOUT,
		"canceled":     workspacev1.ExecutionTerminationReason_EXECUTION_TERMINATION_REASON_CANCELED,
		"start_failed": workspacev1.ExecutionTerminationReason_EXECUTION_TERMINATION_REASON_START_FAILED,
	}
)

func (h *Handler) ListExecutions(ctx context.Context, req *workspacev1.ListExecutionsRequest) (*workspacev1.ListExecutionsResponse, error) {
	id, err := executionWorkspace(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	page, err := h.svc.ListExecutions(ctx, id, req.GetPageSize(), req.GetPageToken())
	if err != nil {
		return nil, err
	}
	items := make([]*workspacev1.Execution, len(page.Items))
	for i, item := range page.Items {
		if _, parseErr := public.ParseExecutionID(item.ID); parseErr != nil || item.WorkspaceID != id {
			return nil, public.ErrNotFound()
		}
		items[i], err = toProtoExecution(item)
		if err != nil {
			return nil, err
		}
	}
	return &workspacev1.ListExecutionsResponse{Items: items, NextPageToken: page.NextPageToken, PrevPageToken: page.PrevPageToken}, nil
}

func (h *Handler) GetExecution(ctx context.Context, req *workspacev1.GetExecutionRequest) (*workspacev1.GetExecutionResponse, error) {
	id, err := executionWorkspace(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if _, err = public.ParseExecutionID(req.GetExecutionId()); err != nil {
		return nil, invalidID("execution_id")
	}
	item, err := h.svc.GetExecution(ctx, id, req.GetExecutionId())
	if err != nil {
		return nil, err
	}
	if item.WorkspaceID != id || item.ID != req.GetExecutionId() {
		return nil, public.ErrNotFound()
	}
	execution, err := toProtoExecution(item)
	if err != nil {
		return nil, err
	}
	return &workspacev1.GetExecutionResponse{Execution: execution}, nil
}

func executionWorkspace(ctx context.Context, raw string) (public.WorkspaceID, error) {
	if _, err := authctx.RequireTenant(ctx); err != nil {
		return public.WorkspaceID{}, err
	}
	id, err := public.ParseWorkspaceID(raw)
	if err != nil {
		return public.WorkspaceID{}, invalidID("workspace_id")
	}
	return id, nil
}

func toProtoExecution(item domain.ExecutionSummary) (*workspacev1.Execution, error) {
	phase, ok := executionPhases[item.Phase]
	if !ok {
		return nil, public.ErrNotFound()
	}
	out := &workspacev1.Execution{
		ExecutionId: item.ID, WorkspaceId: item.WorkspaceID.String(),
		CreatedAt:     timestamppb.New(item.CreatedAt),
		Phase:         phase,
		AccessRevoked: item.AccessRevoked,
		ExitCode:      item.ExitCode, ExitKind: executionExitKinds[item.ExitKind],
		TerminationReason: executionTerminationReasons[item.TerminationReason],
	}
	if item.DisplayName != "" {
		out.DisplayName = new(item.DisplayName)
	}
	if item.InitiatorID != "" {
		out.InitiatorId = new(item.InitiatorID)
	}
	if item.FinishedAt != nil {
		out.FinishedAt = timestamppb.New(*item.FinishedAt)
	}
	if item.Signal != "" {
		out.Signal = new(item.Signal)
	}
	return out, nil
}

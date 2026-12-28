// Package wiring adapts Redis-backed terminal storage and tool index helpers
// to workspace service and job ports.
package wiring

import (
	"context"
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	wsjobs "github.com/felinics/memoh/v2/server/domains/workspace/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

var (
	_ process.TerminalStore    = (*TerminalStoreAdapter)(nil)
	_ registry.ExecutionReader = (*TerminalStoreAdapter)(nil)
	_ wsjobs.WatchdogSweeper   = (*TerminalStoreAdapter)(nil)
)

// TerminalStoreAdapter adapts terminals.Store to process, registry, and watchdog interfaces.
type TerminalStoreAdapter struct {
	store   *terminals.Store
	enabled bool
}

// NewTerminalStoreAdapter returns an adapter backed by store when enabled is true and store is non-nil.
func NewTerminalStoreAdapter(store *terminals.Store, enabled bool) *TerminalStoreAdapter {
	return &TerminalStoreAdapter{store: store, enabled: enabled && store != nil}
}

func (a *TerminalStoreAdapter) Enabled() bool {
	return a != nil && a.enabled && a.store != nil
}

func (a *TerminalStoreAdapter) Register(ctx context.Context, execution domain.Execution, connEpoch uint64, accessRev int64, expiresAt time.Time) (process.TerminalRecord, error) {
	rec, err := a.store.Register(ctx, terminals.RegisterRequest{
		Execution:       execution,
		ConnectionEpoch: connEpoch,
		AccessRevision:  accessRev,
		ExpiresAt:       expiresAt,
	})
	if err != nil {
		return process.TerminalRecord{}, mapTerminalErr(err)
	}
	return toProcessRecord(rec), nil
}

func (a *TerminalStoreAdapter) Claim(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID, cred domain.CredentialID, boot, epoch uint64, accessRev int64) (process.TerminalRecord, error) {
	rec, err := a.store.Claim(ctx, terminals.ClaimRequest{
		TenantID:        tenant,
		WorkspaceID:     ws,
		ExecutionID:     id,
		CredentialID:    cred,
		BootSequence:    boot,
		ConnectionEpoch: epoch,
		AccessRevision:  accessRev,
	})
	if err != nil {
		return process.TerminalRecord{}, mapTerminalErr(err)
	}
	return toProcessRecord(rec), nil
}

func (a *TerminalStoreAdapter) Get(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID) (process.TerminalRecord, bool, error) {
	rec, found, err := a.store.Get(ctx, tenant, ws, id)
	if err != nil {
		return process.TerminalRecord{}, false, mapTerminalErr(err)
	}
	if !found {
		return process.TerminalRecord{}, false, nil
	}
	return toProcessRecord(rec), true, nil
}

func (a *TerminalStoreAdapter) Renew(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, cred domain.CredentialID, boot, epoch uint64, liveIDs []domain.ExecutionID) ([]domain.ExecutionID, []domain.ExecutionID, error) {
	renewed, missed, _, err := a.RenewWithTools(ctx, tenant, ws, cred, boot, epoch, liveIDs)
	return renewed, missed, err
}

func (a *TerminalStoreAdapter) RenewWithTools(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, cred domain.CredentialID, boot, epoch uint64, liveIDs []domain.ExecutionID) ([]domain.ExecutionID, []domain.ExecutionID, []process.RenewedTool, error) {
	res, err := a.store.Renew(ctx, terminals.RenewRequest{
		TenantID:        tenant,
		WorkspaceID:     ws,
		CredentialID:    cred,
		BootSequence:    boot,
		ConnectionEpoch: epoch,
		LiveIDs:         liveIDs,
	})
	if err != nil {
		return nil, nil, nil, mapTerminalErr(err)
	}
	var tools []process.RenewedTool
	if len(res.RenewedTools) > 0 {
		tools = make([]process.RenewedTool, len(res.RenewedTools))
		for i, tool := range res.RenewedTools {
			tools[i] = process.RenewedTool{
				ExecutionID: tool.ExecutionID,
				ProofHash:   tool.ProofHash,
			}
		}
	}
	return res.Renewed, res.Missed, tools, nil
}

func (a *TerminalStoreAdapter) Finish(ctx context.Context, in process.RecordExitInput, onlyUnclaimed bool) (process.TerminalRecord, process.TerminalFinishOutcome, *process.TerminalNotification, error) {
	res, err := a.store.Finish(ctx, terminals.FinishRequest{
		TenantID: in.TenantID, WorkspaceID: in.WorkspaceID, ExecutionID: in.ExecutionID,
		CredentialID: in.CredentialID, BootSequence: in.BootSequence, EventID: in.EventID,
		Result: in.Result, OnlyUnclaimed: onlyUnclaimed,
	})
	if err != nil {
		return process.TerminalRecord{}, 0, nil, mapTerminalErr(err)
	}
	return toProcessRecord(res.Record), toFinishOutcome(res.Outcome), toProcessNotifPtr(res.Notification), nil
}

func (a *TerminalStoreAdapter) Stop(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID, stopID string) (process.TerminalRecord, process.TerminalStopOutcome, bool, *process.TerminalNotification, error) {
	res, err := a.store.Stop(ctx, terminals.StopRequest{
		TenantID:    tenant,
		WorkspaceID: ws,
		ExecutionID: id,
		StopID:      stopID,
	})
	if err != nil {
		return process.TerminalRecord{}, 0, false, nil, mapTerminalErr(err)
	}
	return toProcessRecord(res.Record), toStopOutcome(res.Outcome), res.ShouldSend, toProcessNotifPtr(res.Notification), nil
}

func (a *TerminalStoreAdapter) Ack(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID, eventID uuid.UUID) (bool, error) {
	acked, err := a.store.Ack(ctx, tenant, ws, id, eventID)
	if err != nil {
		return false, mapTerminalErr(err)
	}
	return acked, nil
}

func (a *TerminalStoreAdapter) GetSummary(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID) (domain.ExecutionSummary, bool, error) {
	rec, found, err := a.store.Get(ctx, tenant, ws, id)
	if err != nil {
		return domain.ExecutionSummary{}, false, mapTerminalErr(err)
	}
	if !found {
		return domain.ExecutionSummary{}, false, nil
	}
	return toProcessRecord(rec).Summary(), true, nil
}

func (a *TerminalStoreAdapter) ListSummaries(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, limit int, cursor string) ([]domain.ExecutionSummary, string, error) {
	page, err := a.store.List(ctx, terminals.ListQuery{
		TenantID:    tenant,
		WorkspaceID: ws,
		Limit:       limit,
		Cursor:      cursor,
	})
	if err != nil {
		return nil, "", mapTerminalErr(err)
	}
	items := make([]domain.ExecutionSummary, len(page.Items))
	for i, rec := range page.Items {
		items[i] = toProcessRecord(rec).Summary()
	}
	return items, page.NextCursor, nil
}

func (a *TerminalStoreAdapter) BucketCount() int {
	if a == nil || a.store == nil {
		return 0
	}
	return a.store.BucketCount()
}

func (a *TerminalStoreAdapter) Sweep(ctx context.Context, bucket, limit int) ([]process.TerminalNotification, []process.TerminalNotification, error) {
	res, err := a.store.Sweep(ctx, bucket, limit)
	if err != nil {
		return nil, nil, mapTerminalErr(err)
	}
	lost := make([]process.TerminalNotification, len(res.Lost))
	for i, n := range res.Lost {
		lost[i] = toProcessNotif(n)
	}
	pending := make([]process.TerminalNotification, len(res.Notifications))
	for i, n := range res.Notifications {
		pending[i] = toProcessNotif(n)
	}
	return lost, pending, nil
}

func toProcessRecord(r terminals.Record) process.TerminalRecord {
	return process.TerminalRecord{
		Execution:       r.Execution,
		State:           process.TerminalState(r.State),
		ConnectionEpoch: r.ConnectionEpoch,
		LastEpoch:       r.LastEpoch,
		AccessRevision:  r.AccessRevision,
		ClaimExpiresAt:  r.ClaimExpiresAt,
		StartConfirmed:  r.StartConfirmed,
		StartedAt:       r.StartedAt,
		DueAt:           r.DueAt,
		NotifyEventID:   r.NotifyEventID,
		NotifyAcked:     r.NotifyAcked,
		RetainUntil:     r.RetainUntil,
	}
}

func toProcessNotif(n terminals.PendingNotification) process.TerminalNotification {
	return process.TerminalNotification{
		TenantID:    n.TenantID,
		WorkspaceID: n.WorkspaceID,
		ExecutionID: n.ExecutionID,
		EventID:     n.EventID,
		RecordedAt:  n.RecordedAt,
		Attempts:    n.Attempts,
	}
}

func toProcessNotifPtr(n *terminals.PendingNotification) *process.TerminalNotification {
	if n == nil {
		return nil
	}
	out := toProcessNotif(*n)
	return &out
}

func toFinishOutcome(o terminals.FinishOutcome) process.TerminalFinishOutcome {
	switch o {
	case terminals.FinishRecorded:
		return process.FinishRecorded
	case terminals.FinishCorrectedLoss:
		return process.FinishCorrectedLoss
	case terminals.FinishDuplicate:
		return process.FinishDuplicate
	case terminals.FinishAlreadyFinished:
		return process.FinishAlreadyFinished
	default:
		return 0
	}
}

func toStopOutcome(o terminals.StopOutcome) process.TerminalStopOutcome {
	switch o {
	case terminals.StopCanceled:
		return process.StopCanceled
	case terminals.StopDispatched:
		return process.StopDispatched
	case terminals.StopDuplicate:
		return process.StopDuplicate
	case terminals.StopAlreadyTerminal:
		return process.StopAlreadyTerminal
	default:
		return 0
	}
}

func mapTerminalErr(err error) error {
	switch {
	case errors.Is(err, terminals.ErrNotConfigured):
		return process.ErrTerminalNotConfigured
	case errors.Is(err, terminals.ErrNotFound):
		return process.ErrTerminalNotFound
	case errors.Is(err, terminals.ErrCollision):
		return process.ErrTerminalCollision
	case errors.Is(err, terminals.ErrBindingMismatch):
		return process.ErrTerminalBindingMismatch
	case errors.Is(err, terminals.ErrAlreadyClaimed):
		return process.ErrTerminalAlreadyClaimed
	case errors.Is(err, terminals.ErrExpired):
		return process.ErrTerminalExpired
	case errors.Is(err, terminals.ErrTerminal):
		return process.ErrTerminalState
	case errors.Is(err, terminals.ErrUnavailable), errors.Is(err, terminals.ErrCorrupt):
		return fmt.Errorf("%w: %w", process.ErrTerminalUnavailable, err)
	default:
		return err
	}
}

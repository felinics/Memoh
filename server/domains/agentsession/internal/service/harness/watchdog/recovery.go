package watchdog

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
)

// Only a successful claim on a due index entry permits a session lookup.
func (w *Watchdog) reconcile(parent context.Context, key store.TurnKey, report *SweepReport) {
	ctx, cancel := context.WithTimeout(parent, w.cfg.ProbeTimeout)
	defer cancel()
	result, err := w.store.ClaimDueRecovery(ctx, key, store.RecoveryClaimOptions{
		Now: w.overrideNow(), ClaimTTL: w.cfg.ClaimTTL,
		BaseBackoff: w.cfg.BaseBackoff, MaxBackoff: w.cfg.MaxBackoff,
	})
	switch {
	case err != nil:
		w.probeError(ctx, key, "claim", err, report)
		return
	case result.LeaseActive || result.Corrupt:
		report.Deferred++
		w.metrics.recordEntry(ctx, "deferred")
		if result.Corrupt {
			w.cfg.Logger.WarnContext(ctx, "watchdog deferred malformed stop", slog.String("session_id", key.SessionID.String()))
		}
		return
	case result.Claim == nil:
		report.Skipped++
		w.metrics.recordEntry(ctx, "skipped")
		return
	}
	claim := *result.Claim
	snap, err := w.inspect(ctx, claim)
	if err != nil {
		w.inspectionFailed(parent, claim, err, report)
		return
	}
	w.settle(ctx, claim, snap, report)
}

func (w *Watchdog) inspectionFailed(ctx context.Context, claim store.RecoveryClaim, err error, report *SweepReport) {
	if errors.Is(err, store.ErrTurnLeaseLost) {
		w.recordStale(ctx, report)
		return
	}
	w.probeError(ctx, claim.TurnKey, "inspect", err, report)
	if ctx.Err() == nil {
		// The probe may already have timed out. Keep its receipts alive
		// only if we still own the claim.
		retry, stop := context.WithTimeout(ctx, backoffFallbackTimeout)
		defer stop()
		_, _ = w.apply(retry, claim, store.RecoveryDecision{Action: store.RecoveryActionBackoff})
	}
}

func (w *Watchdog) settle(ctx context.Context, claim store.RecoveryClaim, snap RecoverySnapshot, report *SweepReport) {
	key := claim.TurnKey
	decision, err := decideRecovery(claim, snap)
	if err != nil {
		w.probeError(ctx, key, "decide", err, report)
		return
	}
	res, err := w.apply(ctx, claim, decision)
	switch {
	case err != nil:
		w.probeError(ctx, key, "apply", err, report)
	case res.Stale:
		w.recordStale(ctx, report)
	case res.Removed:
		report.Removed++
		w.metrics.recordEntry(ctx, "removed")
	case res.BackedOff:
		report.Deferred++
		w.metrics.recordEntry(ctx, "deferred")
	case res.Wake:
		w.dispatchWakeup(ctx, key, res, report)
	default:
		report.Skipped++
		w.metrics.recordEntry(ctx, "skipped")
	}
}

func (w *Watchdog) apply(ctx context.Context, claim store.RecoveryClaim, decision store.RecoveryDecision) (store.RecoveryApplyResult, error) {
	decision.Now = w.overrideNow()
	decision.BaseBackoff = w.cfg.BaseBackoff
	decision.MaxBackoff = w.cfg.MaxBackoff
	res, err := w.store.ApplyRecoveryClaim(ctx, claim, decision)
	if errors.Is(err, store.ErrTurnQueueFull) && decision.EnqueueControl != nil && (claim.Current != "" || len(claim.Pending) > 0) {
		// A full queue already gives the runner a way to acquire the turn.
		decision.EnqueueControl = nil
		return w.store.ApplyRecoveryClaim(ctx, claim, decision)
	}
	return res, err
}

// Only the runner can publish a deferred completion, or register listeners and
// schedule every deadline before parking. Neither a pending snapshot nor a Redis
// close seal proves that it did. An execution wait with its own deadline needs no
// close: its notice or timer resumes the open turn.
func needsRunnerClose(session domain.Session, state domain.AgentState) bool {
	if !session.TurnOpen || slices.ContainsFunc(state.PendingCalls, domain.PendingToolCall.HasExecutionDeadline) {
		return false
	}
	return session.CompletionResetPending ||
		state.Stage == domain.StateStageAwaitPending && len(state.PendingCalls) != 0
}

func decideRecovery(claim store.RecoveryClaim, snap RecoverySnapshot) (store.RecoveryDecision, error) {
	if claim.Cancel != nil || !snap.Exists {
		return decideSettlement(claim, snap), nil
	}
	phase := turncontrol.ProjectPhase(snap.State)
	if phase != turncontrol.PhaseParked {
		return wakeContinuation(claim, snap.Session, phase)
	}
	if !needsRunnerClose(snap.Session, snap.State) {
		return decideSettlement(claim, snap), nil
	}
	// An existing delivery is sufficient to acquire the lease, including
	// a recovery still at the head after a crash before acknowledgment.
	if claim.Current != "" || len(claim.Pending) != 0 {
		return store.RecoveryDecision{Action: store.RecoveryActionWake}, nil
	}
	return wakeContinuation(claim, snap.Session, turncontrol.PhaseNeedsResume)
}

func decideSettlement(claim store.RecoveryClaim, snap RecoverySnapshot) store.RecoveryDecision {
	session := snap.Session
	wake := store.RecoveryDecision{Action: store.RecoveryActionWake}
	settle := store.RecoveryDecision{
		Action: store.RecoveryActionRemove, SettledRevertClock: session.RevertClock, SettledTurnClock: session.TurnClock,
	}
	clientOwner := claim.Current != "" && claim.CurrentScope != store.ScopeSystem
	if claim.Cancel != nil {
		if !snap.StopPersisted || clientOwner || claim.Current == "" && turncontrol.CancelTargetsQueuedHead(claim.Cancel, claim.Pending) {
			return wake
		}
		settle.Action = store.RecoveryActionClearCancel
		return settle
	}
	if clientOwner || len(claim.Pending) > 0 {
		return wake
	}
	if snap.Exists && session.TurnOpen {
		if !turncontrol.HasExecutionWait(snap.State) {
			return store.RecoveryDecision{Action: store.RecoveryActionBackoff}
		}
		// A parked wait leaves the index, so an owner here may have been lost before
		// its first inspection. A vacant open wait relies on a notice or deadline,
		// so drop the index without advancing settlement clocks.
		if claim.Current != "" {
			return wake
		}
		return store.RecoveryDecision{Action: store.RecoveryActionRemove}
	}
	return settle
}

func wakeContinuation(claim store.RecoveryClaim, session domain.Session, phase turncontrol.WatchdogAgentPhase) (store.RecoveryDecision, error) {
	wake := store.RecoveryDecision{Action: store.RecoveryActionWake}
	if phase == turncontrol.PhaseResuming && (claim.Current != "" || len(claim.Pending) > 0) {
		return wake, nil
	}
	if phase == turncontrol.PhaseNeedsResume && turncontrol.HasRunnableInput(claim.Pending, session) {
		return wake, nil
	}
	// Pending tools need an explicit recovery even behind a user follow-up.
	// An existing resume only needs work in Redis to allow lease acquisition.
	ctrl, err := turncontrol.NewRecoveryResumeControl(session.RevertClock, session.TurnClock, session.MainTrackCommitIndex)
	if err != nil {
		return store.RecoveryDecision{}, err
	}
	encoded, _, err := turncontrol.EncodeSystemControl(ctrl)
	if err != nil {
		return store.RecoveryDecision{}, err
	}
	if claim.CurrentScope == store.ScopeSystem && claim.Current == encoded.MessageID {
		return wake, nil
	}
	for _, pending := range claim.Pending {
		if pending.Scope == store.ScopeSystem && pending.MessageID == encoded.MessageID {
			return wake, nil
		}
	}
	wake.EnqueueControl = &encoded
	return wake, nil
}

func (w *Watchdog) removeMalformed(parent context.Context, entry store.RecoveryDueEntry, report *SweepReport) {
	ctx, cancel := context.WithTimeout(parent, w.cfg.ProbeTimeout)
	defer cancel()
	if err := w.store.RemoveRecoveryMember(ctx, entry.Bucket, entry.Member); err != nil {
		report.ProbeErrors++
		w.metrics.recordEntry(ctx, "probe_error")
		w.cfg.Logger.WarnContext(ctx, "watchdog malformed member removal failed", slog.Int("bucket", int(entry.Bucket)), slog.Any("error", err))
		return
	}
	report.MalformedRemoved++
	w.metrics.recordEntry(ctx, "malformed")
}

func (w *Watchdog) probeError(ctx context.Context, key store.TurnKey, step string, err error, report *SweepReport) {
	report.ProbeErrors++
	if step == "inspect" {
		report.InspectErrors++
		w.metrics.recordEntry(ctx, "inspect_error")
	} else {
		w.metrics.recordEntry(ctx, "probe_error")
	}
	w.cfg.Logger.WarnContext(ctx, "watchdog recovery failed", slog.String("step", step),
		slog.String("tenant_id", key.TenantID.String()), slog.String("session_id", key.SessionID.String()), slog.Any("error", err))
}

func (w *Watchdog) recordStale(ctx context.Context, report *SweepReport) {
	report.Stale++
	report.Skipped++
	w.metrics.recordEntry(ctx, "stale")
}

func (w *Watchdog) dispatchWakeup(ctx context.Context, key store.TurnKey, res store.RecoveryApplyResult, report *SweepReport) {
	req := domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonRecovery}
	err := w.enqueue(ctx, req)
	level := slog.LevelWarn
	outcome := "unprogressed"
	if err == nil {
		report.Woken++
		w.metrics.recordEntry(ctx, "woken")
		if res.Attempts < highAttemptsWarnThreshold {
			return
		}
	} else {
		permanent := IsPermanentRejection(err)
		w.metrics.recordWakeupFailure(ctx, permanent)
		if permanent {
			report.PermanentRejections++
			level, outcome = slog.LevelError, "permanent"
		} else {
			report.TransientErrors++
			outcome = "transient"
		}
	}
	w.cfg.Logger.LogAttrs(ctx, level, "watchdog wakeup requires another probe", slog.String("outcome", outcome), slog.String("tenant_id", key.TenantID.String()),
		slog.String("session_id", key.SessionID.String()), slog.Int64("attempts", res.Attempts),
		slog.Int64("next_probe_delay_ms", res.Delay.Milliseconds()), slog.Any("error", err))
}

func (w *Watchdog) recordSweepOutcome(ctx context.Context, scanErr error, report SweepReport) {
	outcome := "ok"
	switch {
	case scanErr != nil && report.Scanned == 0:
		outcome = "error"
	case scanErr != nil || report.ProbeErrors > 0 || report.TransientErrors > 0 || report.PermanentRejections > 0:
		outcome = "partial"
	}
	w.metrics.recordSweep(ctx, outcome)
}

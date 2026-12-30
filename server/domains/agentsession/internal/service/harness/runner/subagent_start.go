package runner

import (
	"context"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	subagentStartCancelledCode = "cancelled"
	subagentStartFailedCode    = "failed"
)

func (t *turn) loadSubagentStartForUpdate(ctx context.Context, tx db.Tx, session domain.Session) (store.SubagentStart, bool, error) {
	if session.SessionType != domain.SessionTypeSubagent || session.ParentSessionID == nil || session.ParentSessionID.IsZero() {
		return store.SubagentStart{}, false, nil
	}
	return t.store.GetSubagentStartByChildForUpdate(ctx, tx, session.TenantID, session.ID)
}

func isExactOpeningSubagentInput(session domain.Session, messageID string, first turncontrol.Input, start store.SubagentStart) bool {
	return session.SessionType == domain.SessionTypeSubagent &&
		session.ParentSessionID != nil &&
		!session.TurnOpen &&
		session.RevertClock == 0 &&
		session.TurnClock == 1 &&
		session.HeadCommitIndex == 1 &&
		first.System == nil &&
		first.Command == nil &&
		first.Answer == nil &&
		first.IsInput() &&
		len(first.Attachments) == 0 &&
		messageID == start.RequestID.String() &&
		first.Text == start.OpeningText
}

func (t *turn) checkSubagentStartForOpenLocked(
	ctx context.Context,
	tx db.Tx,
	locked store.LockedSession,
	first turncontrol.Input,
	view store.TurnSnapshot,
	baseline store.SessionBaseline,
	rejected *error,
) (bool, bool, error) {
	start, hasStart, err := t.loadSubagentStartForUpdate(ctx, tx, locked.Session)
	if err != nil || !hasStart {
		return false, false, err
	}
	switch start.State {
	case store.SubagentStartStatePending:
		return t.checkPendingSubagentStartLocked(ctx, tx, locked.Session, start, first, view, baseline, rejected)
	case store.SubagentStartStateFailed:
		return t.checkFailedSubagentStartLocked(ctx, tx, locked.Session, start, view, baseline, rejected)
	default:
		return true, false, nil
	}
}

func (t *turn) checkPendingSubagentStartLocked(
	ctx context.Context,
	tx db.Tx,
	session domain.Session,
	start store.SubagentStart,
	first turncontrol.Input,
	view store.TurnSnapshot,
	baseline store.SessionBaseline,
	rejected *error,
) (bool, bool, error) {
	if !isExactOpeningSubagentInput(session, t.messageID, first, start) {
		return true, true, t.handleOpenRejection(ctx, tx, session, view, baseline, turncontrol.Conflict(), rejected)
	}
	if view.Cancel != nil {
		return true, true, t.cancelPendingSubagentStartLocked(ctx, tx, session, start, *view.Cancel)
	}
	t.openingSubagentStart = &start
	return true, false, nil
}

func (t *turn) checkFailedSubagentStartLocked(
	ctx context.Context,
	tx db.Tx,
	session domain.Session,
	start store.SubagentStart,
	view store.TurnSnapshot,
	baseline store.SessionBaseline,
	rejected *error,
) (bool, bool, error) {
	if t.messageID != start.RequestID.String() {
		return true, false, nil
	}
	_, found, err := t.store.FindInput(ctx, tx, session.TenantID, session.ID, t.messageID)
	if err != nil || found {
		return true, err != nil, err
	}
	code := start.FailureCode
	if code == "" {
		code = public.CodeClockConflict
	}
	cause := apperr.New(apperr.KindPrecondition, code, "subagent opening task failed")
	return true, true, t.handleOpenRejection(ctx, tx, session, view, baseline, cause, rejected)
}

func (t *turn) tryCancelPendingSubagentStartLocked(
	ctx context.Context,
	tx db.Tx,
	session domain.Session,
	cancel store.TurnCancel,
) (bool, error) {
	start, hasStart, err := t.loadSubagentStartForUpdate(ctx, tx, session)
	if err != nil || !hasStart || start.State != store.SubagentStartStatePending {
		return false, err
	}
	return true, t.cancelPendingSubagentStartLocked(ctx, tx, session, start, cancel)
}

func (t *turn) cancelPendingSubagentStartLocked(
	ctx context.Context,
	tx db.Tx,
	session domain.Session,
	start store.SubagentStart,
	cancel store.TurnCancel,
) error {
	code := subagentStartCancelledCode
	if cancel.Reason.Kind == domain.FailureKindFailed {
		code = subagentStartFailedCode
	}
	failure := cancel.Reason
	if failure.Kind == "" {
		failure.Kind = domain.FailureKindCancelled
	}
	stopID := turncontrol.ResolveCancelStopID(cancel, session)
	failure.CancelID = stopID
	failure.StopCommandID = stopID
	return t.failPendingSubagentStartLocked(ctx, tx, session, start, code, failure)
}

func (t *turn) settleOpeningSubagentStartLocked(ctx context.Context, tx db.Tx, session domain.Session) error {
	if t.openingSubagentStart == nil {
		return nil
	}
	if err := t.store.SettleSubagentStartStartedLocked(ctx, tx, session.TenantID, session.ID, t.openingSubagentStart.RequestID, time.Time{}); err != nil {
		return err
	}
	t.openingSubagentStart = nil
	return nil
}

func (t *turn) failPendingSubagentStartLocked(
	ctx context.Context,
	tx db.Tx,
	current domain.Session,
	start store.SubagentStart,
	failureCode string,
	failure domain.CompletedFailurePayload,
) error {
	claimed, err := t.store.ClaimSessionLeaseLocked(ctx, tx, current)
	if err != nil {
		return err
	}
	if failure.Kind == "" {
		failure.Kind = domain.FailureKindFailed
	}
	if failure.Kind == domain.FailureKindFailed && failure.AbortReason == "" {
		failure.AbortReason = domain.AbortReasonFailed
	}
	notice := strings.TrimSpace(failure.Message)
	baseSource := "subagent_start_failed:" + start.RequestID.String()
	commits := make([]store.CommitInput, 0, 2)
	if notice != "" {
		commits = append(commits, store.CommitInput{
			SourceEventID: baseSource + ":notice",
			Payload:       domain.FailureNoticePayload{Message: notice},
		})
	}
	commits = append(commits, store.CommitInput{
		SourceEventID: baseSource,
		Payload:       failure,
	})
	now := time.Now().UTC()
	res, err := t.store.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
		TenantID:        claimed.TenantID,
		SessionID:       claimed.ID,
		Fence:           claimed.Fence(),
		AllowClosedTurn: !claimed.TurnOpen,
		Commits:         commits,
		Now:             now,
	})
	if err != nil {
		return err
	}
	if err = t.store.SettleSubagentStartFailedLocked(ctx, tx, claimed.TenantID, claimed.ID, failureCode, now); err != nil {
		return err
	}
	claimed.HeadCommitIndex = max(claimed.HeadCommitIndex, res.CommitIndex)
	claimed.MainTrackCommitIndex = max(claimed.MainTrackCommitIndex, res.CommitIndex)
	t.session = claimed
	t.openingSubagentStart = nil
	t.setFailure(failure, notice)
	return nil
}

func (t *turn) checkQueuedChildInput(
	ctx context.Context,
	r db.Reader,
	current domain.Session,
	hasManagedStart bool,
) (bool, error) {
	if hasManagedStart {
		if t.openingSubagentStart == nil {
			return false, nil
		}
		return true, turncontrol.CheckTargetLocked(ctx, t.store, r, current)
	}
	if isInitialChildInput(current) {
		return true, turncontrol.CheckTargetLocked(ctx, t.store, r, current)
	}
	return false, nil
}

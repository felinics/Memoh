package turncontrol

import (
	"context"
	"strconv"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// StopPersistenceReader is the narrow read-only store surface needed to verify
// whether a specific stop intent has been committed to session history.
type StopPersistenceReader interface {
	FindInput(ctx context.Context, r db.Reader, tenant uuid.UUID, id public.SessionID, sourceEventID string) (*domain.CommitRecord, bool, error)
	GetLatestCommitByType(ctx context.Context, r db.Reader, params store.GetLatestCommitByTypeParams) (domain.CommitRecord, bool, error)
}

// ResolveCancelStopID returns the stable stop identity bound to cancel, falling back
// to a deterministic session clock key only when no explicit ID was recorded.
func ResolveCancelStopID(cancel store.TurnCancel, session domain.Session) string {
	if cancel.StopID != "" {
		return cancel.StopID
	}
	if cancel.Reason.StopCommandID != "" {
		return cancel.Reason.StopCommandID
	}
	return "cancel:" + strconv.FormatInt(session.RevertClock, 10) + ":" + strconv.FormatInt(session.TurnClock, 10)
}

// ResolveCommitStopCommandID keys an interrupted summary by its command, not
// by the enclosing stream. CancelID independently identifies the user's stop.
func ResolveCommitStopCommandID(
	cancelCommandID string,
	currentOwner string,
	messageID string,
	isInternalTarget bool,
	stopID string,
) string {
	switch {
	case cancelCommandID != "":
		return cancelCommandID
	case currentOwner == "" && messageID != "" && !isInternalTarget:
		return "control:" + messageID
	case stopID != "":
		return stopID
	default:
		return "chat:" + messageID
	}
}

// CancelTargetsQueuedHead identifies an unacknowledged client submission.
// A system control with the same ID must not inherit its cancellation.
func CancelTargetsQueuedHead(cancel *store.TurnCancel, pending []store.TurnControl) bool {
	return cancel != nil && cancel.TargetMessageID != "" && cancel.TargetScope != store.ScopeSystem &&
		len(pending) > 0 && pending[0].Scope != store.ScopeSystem && pending[0].MessageID == cancel.TargetMessageID
}

// ResolveStopRecordLocked reports whether the latest failure matches. Read the session,
// state and stop under the same row lock or in one repeatable-read snapshot.
// Writers must hold the lock through turn closure.
func ResolveStopRecordLocked(
	ctx context.Context,
	st StopPersistenceReader,
	r db.Reader,
	session domain.Session,
	state domain.AgentState,
	cancel *store.TurnCancel,
) (domain.CommitRecord, bool, error) {
	if cancel == nil || cancel.StopID == "" || state.AtSafePoint().Stage != domain.StateStageCompletedFailure {
		return domain.CommitRecord{}, false, nil
	}
	record, found, err := st.GetLatestCommitByType(ctx, r, store.GetLatestCommitByTypeParams{
		TenantID:        session.TenantID,
		SessionID:       session.ID,
		CommitType:      domain.CommitTypeCompletedFailure,
		UpToCommitIndex: &session.HeadCommitIndex,
	})
	if err != nil || !found {
		return domain.CommitRecord{}, false, err
	}
	failure, ok := record.Payload.(domain.CompletedFailurePayload)
	if !ok {
		return domain.CommitRecord{}, false, nil
	}
	matched, err := matchesStopRecord(ctx, st, r, session, record, failure, *cancel)
	if err != nil || !matched {
		return domain.CommitRecord{}, false, err
	}
	return record, true, nil
}

func matchesStopRecord(
	ctx context.Context,
	st StopPersistenceReader,
	r db.Reader,
	session domain.Session,
	record domain.CommitRecord,
	failure domain.CompletedFailurePayload,
	cancel store.TurnCancel,
) (bool, error) {
	const prefix = "stop:" + string(domain.CommitTypeCompletedFailure) + ":"
	if cancel.CommandID != "" {
		if failure.CancelID != cancel.StopID || failure.StopCommandID != cancel.CommandID || record.SourceEventID != prefix+cancel.CommandID {
			return false, nil
		}
	} else if failure.CancelID != cancel.StopID && failure.StopCommandID != cancel.StopID && record.SourceEventID != prefix+cancel.StopID {
		return false, nil
	}
	if failure.Kind != cancel.Reason.Kind || failure.Message != cancel.Reason.Message {
		return false, nil
	}
	if cancel.Reason.AbortReason != "" && failure.AbortReason != cancel.Reason.AbortReason {
		return false, nil
	}
	if cancel.TargetMessageID == "" || cancel.TargetScope == store.ScopeSystem {
		return true, nil
	}
	return matchesMessageStopOwnership(ctx, st, r, session, record, cancel.TargetMessageID)
}

func matchesMessageStopOwnership(
	ctx context.Context,
	st StopPersistenceReader,
	r db.Reader,
	session domain.Session,
	record domain.CommitRecord,
	targetMessageID string,
) (bool, error) {
	ctrlStopKey := "stop:" + string(domain.CommitTypeCompletedFailure) + ":control:" + targetMessageID
	if record.SourceEventID == ctrlStopKey {
		return true, nil
	}
	input, found, err := st.FindInput(ctx, r, session.TenantID, session.ID, targetMessageID)
	if err != nil {
		return false, err
	}
	if !found {
		input, found, err = st.FindInput(ctx, r, session.TenantID, session.ID, "control:"+targetMessageID)
		if err != nil {
			return false, err
		}
	}
	if !found {
		return true, nil
	}
	return record.CommitIndex >= input.CommitIndex, nil
}

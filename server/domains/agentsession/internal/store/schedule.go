package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

const ScheduleTopic = "agentsession.schedule"

var (
	ErrScheduleConflict       = errors.New("schedule request already used for a different change")
	ErrScheduleNotFound       = errors.New("schedule or target not found")
	errScheduleSubagentTarget = apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "schedules are only supported on root conversations")
	sessionTimers             = jobs.ScheduleService{Topic: ScheduleTopic}
)

type ScheduleTarget struct {
	Tenant, Owner, Conversation uuid.UUID
	Session                     public.SessionID
	// Managed requests bind the execution and the revision that authorized it.
	// Customer schedules themselves survive subsequent history reverts.
	ExecutionID         string
	ExpectedRevertClock *int64
	ExpectedTurnClock   *int64
}

type ScheduleCandidate struct {
	Target    ScheduleTarget
	ID        uuid.UUID
	TriggerAt time.Time
}

type ScheduleDelivery struct {
	Session              public.SessionID
	ID                   uuid.UUID
	Sequence             int64
	TargetRevertClock    int64
	DueAt                time.Time
	Description, Message string
}

type PendingScheduleDeliveryKey struct {
	TenantID   uuid.UUID
	Session    public.SessionID
	ScheduleID uuid.UUID
	FireSeq    int64
	DueAt      time.Time
}

func (d ScheduleDelivery) SourceID() string {
	return fmt.Sprintf("schedule:%s:fire:%d", d.ID, d.Sequence)
}

func (target ScheduleTarget) scope() jobs.ScheduleScope {
	return jobs.ScheduleScope{TenantID: target.Tenant, ResourceID: target.Session.UUID(), DirectoryID: target.Owner}
}

func (s *Store) lockScheduleTarget(ctx context.Context, tx db.Tx, target ScheduleTarget) (int64, bool, domain.SessionType, error) {
	row, err := s.q.LockScheduleTarget(ctx, raw.UnwrapTx(tx), sqlcgen.LockScheduleTargetParams{
		TenantID: target.Tenant, AgentSessionID: target.Session.UUID(), OwnerID: target.Owner, Conversation: target.Conversation,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, "", ErrScheduleNotFound
	}
	if err != nil {
		return 0, false, "", err
	}
	if target.ExpectedRevertClock != nil && row.RevertClock != *target.ExpectedRevertClock {
		return 0, false, "", ErrTurnConflict
	}
	sessionType := domain.SessionType(row.SessionType)
	if sessionType == "" {
		sessionType = domain.SessionTypeRoot
	}
	return row.RevertClock, row.ArchivedAt != nil, sessionType, nil
}

func scheduleRecord(timer jobs.Timer, target ScheduleTarget, description, message string) domain.Schedule {
	return domain.Schedule{
		ID: timer.ID, ConversationID: target.Conversation, CreatedAt: timer.CreatedAt,
		Time: timer.Time, Description: description, Message: message,
	}
}

// Keep customer receipt bytes unchanged. A managed intent includes the original
// optional turn precondition, not the turn observed on a later retry.
func (target ScheduleTarget) changeIntent(change domain.ScheduleChange) ([]byte, error) {
	if target.ExecutionID == "" {
		return json.Marshal(change)
	}
	return json.Marshal(struct {
		ExecutionID       string
		RevertClock       *int64
		ExpectedTurnClock *int64
		Change            domain.ScheduleChange
	}{target.ExecutionID, target.ExpectedRevertClock, target.ExpectedTurnClock, change})
}

// ChangeSchedule serializes receipts and occurrences on the target row. Consult the
// receipt before the mutable definition, including on a replay after deletion.
func (s *Store) ChangeSchedule(ctx context.Context, tx db.Tx, target ScheduleTarget, request uuid.UUID, change domain.ScheduleChange) (domain.Schedule, error) {
	var result domain.Schedule
	if request == uuid.Nil() || change.Validate() != nil {
		return result, domain.ErrScheduleChange
	}
	intent, err := target.changeIntent(change)
	if err != nil {
		return result, domain.ErrScheduleChange
	}
	digest := sha256.Sum256(intent)
	_, archived, sessionType, err := s.lockScheduleTarget(ctx, tx, target)
	if err != nil {
		return result, err
	}
	conn := raw.UnwrapTx(tx)
	receipt, err := s.q.GetScheduleReceipt(ctx, conn, sqlcgen.GetScheduleReceiptParams{
		TenantID: target.Tenant, AgentSessionID: target.Session.UUID(), RequestID: request,
	})
	if err == nil {
		if !bytes.Equal(receipt.IntentDigest, digest[:]) {
			return result, ErrScheduleConflict
		}
		err = json.Unmarshal(receipt.Result, &result)
		return result, err
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return result, err
	}
	result, err = s.applySchedule(ctx, tx, target, change, archived, sessionType)
	if errors.Is(err, jobs.ErrScheduleMissing) || errors.Is(err, pgx.ErrNoRows) {
		return domain.Schedule{}, ErrScheduleNotFound
	}
	if err != nil {
		return domain.Schedule{}, err
	}
	data, err := json.Marshal(result)
	if err != nil {
		return domain.Schedule{}, err
	}
	err = s.q.RecordScheduleReceipt(ctx, conn, sqlcgen.RecordScheduleReceiptParams{
		TenantID: target.Tenant, AgentSessionID: target.Session.UUID(), RequestID: request, IntentDigest: digest[:], Result: data,
	})
	return result, err
}

func (s *Store) applySchedule(ctx context.Context, tx db.Tx, target ScheduleTarget, change domain.ScheduleChange, archived bool, sessionType domain.SessionType) (domain.Schedule, error) {
	if sessionType == domain.SessionTypeSubagent && change.Action != domain.ScheduleDelete {
		return domain.Schedule{}, errScheduleSubagentTarget
	}
	// The target remains locked. Only a new mutation depends on the live turn.
	if target.ExpectedTurnClock != nil {
		if err := s.checkScheduleClocks(ctx, tx, target); err != nil {
			return domain.Schedule{}, err
		}
	}
	conn := raw.UnwrapTx(tx)
	scope := target.scope()
	switch change.Action {
	case domain.ScheduleCreate:
		if archived {
			return domain.Schedule{}, apperr.New(
				apperr.KindPrecondition,
				public.CodeScheduleArchiveConflict,
				"cannot create a schedule on an archived conversation; unarchive it first",
			)
		}
		// The timer ID is the reference. Never copy prompts into scheduler or queue payloads.
		timer, err := sessionTimers.ScheduleTx(ctx, tx, scope, *change.Trigger, nil)
		if err != nil {
			return domain.Schedule{}, err
		}
		err = s.q.InsertSchedule(ctx, conn, sqlcgen.InsertScheduleParams{
			ID: timer.ID, TenantID: target.Tenant, AgentSessionID: scope.ResourceID,
			Description: *change.Description, Message: *change.Message,
		})
		return scheduleRecord(timer, target, *change.Description, *change.Message), err
	case domain.ScheduleDelete:
		timer, err := sessionTimers.CancelTx(ctx, tx, scope, change.ID)
		if err != nil {
			return domain.Schedule{}, err
		}
		row, err := s.q.DeleteSchedule(ctx, conn, sqlcgen.DeleteScheduleParams{
			ID: change.ID, TenantID: target.Tenant, AgentSessionID: scope.ResourceID,
		})
		return scheduleRecord(timer, target, row.Description, row.Message), err
	default:
		timer, err := sessionTimers.UpdateTx(ctx, tx, scope, change.ID, jobs.ScheduleEdit{
			Trigger: change.Trigger, Enabled: change.Enabled,
		})
		if err != nil {
			return domain.Schedule{}, err
		}
		row, err := s.q.ChangeScheduleContent(ctx, conn, sqlcgen.ChangeScheduleContentParams{
			ID: change.ID, TenantID: target.Tenant, AgentSessionID: scope.ResourceID,
			Description: change.Description, Message: change.Message,
		})
		return scheduleRecord(timer, target, row.Description, row.Message), err
	}
}

func (s *Store) checkScheduleClocks(ctx context.Context, r db.Reader, target ScheduleTarget) error {
	current, err := s.GetSessionBaseline(ctx, r, target.Tenant, target.Session)
	if err != nil {
		return err
	}
	if !current.Exists || target.ExpectedRevertClock != nil && current.RevertClock != *target.ExpectedRevertClock {
		return ErrTurnConflict
	}
	if target.ExpectedTurnClock != nil && current.TurnClock != *target.ExpectedTurnClock {
		return apperr.New(apperr.KindConflict, public.CodeClockConflict, "agent session turn clock conflict")
	}
	return nil
}

func (s *Store) ListSchedules(ctx context.Context, r db.Reader, target ScheduleTarget, after *domain.ScheduleCursor, size int32) ([]domain.Schedule, error) {
	limit, err := s.normalizePageLimit(size)
	if err != nil {
		return nil, err
	}
	if size == s.maxPageSize+1 {
		limit = size
	}
	if target.ExpectedRevertClock != nil || target.ExpectedTurnClock != nil {
		if err = s.checkScheduleClocks(ctx, r, target); err != nil {
			return nil, err
		}
	}
	page, err := sessionTimers.List(ctx, r, target.scope(), (*jobs.TimerCursor)(after), limit)
	if err != nil || len(page) == 0 {
		return nil, err
	}
	ids := make([]uuid.UUID, len(page))
	for i, timer := range page {
		ids[i] = timer.ID
	}
	rows, err := s.q.ListScheduleContent(ctx, raw.UnwrapReader(r), sqlcgen.ListScheduleContentParams{
		TenantID: target.Tenant, AgentSessionID: target.Session.UUID(), OwnerID: target.Owner, Conversation: target.Conversation, Ids: ids,
	})
	if err != nil {
		return nil, err
	}
	content := make(map[uuid.UUID]sqlcgen.ListScheduleContentRow, len(rows))
	for _, row := range rows {
		content[row.ID] = row
	}
	items := make([]domain.Schedule, 0, len(page))
	for _, timer := range page {
		if row, found := content[timer.ID]; found {
			items = append(items, scheduleRecord(timer, target, row.Description, row.Message))
		}
	}
	return items, nil
}

// DueSchedules resolves owners in one tenant-scoped read, never from queue payloads.
func (s *Store) DueSchedules(ctx context.Context, r db.Reader, tenant uuid.UUID, after *ScheduleCandidate) ([]ScheduleCandidate, error) {
	var cursor *jobs.TimerCursor
	if after != nil {
		cursor = &jobs.TimerCursor{TriggerAt: after.TriggerAt, ID: after.ID}
	}
	keys, err := sessionTimers.Due(ctx, r, tenant, cursor, s.defaultPageSize)
	if err != nil || len(keys) == 0 {
		return nil, err
	}
	return s.ScheduleCandidates(ctx, r, tenant, keys)
}

// ScheduleCandidates resolves only routing keys within the current tenant.
// Recheck the owner again under the resource lock at fire time.
func (s *Store) ScheduleCandidates(ctx context.Context, r db.Reader, tenant uuid.UUID, keys []jobs.DueTimer) ([]ScheduleCandidate, error) {
	ids := make([]uuid.UUID, len(keys))
	for i, key := range keys {
		if key.TenantID != tenant {
			return nil, ErrScheduleNotFound
		}
		ids[i] = key.ResourceID
	}
	rows, err := s.q.ScheduleTargets(ctx, raw.UnwrapReader(r), sqlcgen.ScheduleTargetsParams{TenantID: tenant, Ids: ids})
	if err != nil {
		return nil, err
	}
	targets := make(map[uuid.UUID]ScheduleTarget, len(rows))
	for _, row := range rows {
		if row.ActorID != nil && row.ConversationID != nil {
			targets[row.ID] = ScheduleTarget{
				Tenant: tenant, Session: public.SessionIDFromUUID(row.ID), Owner: *row.ActorID, Conversation: *row.ConversationID,
			}
		}
	}
	items := make([]ScheduleCandidate, len(keys))
	for i, key := range keys {
		target, ok := targets[key.ResourceID]
		if !ok {
			// Let the worker recheck a deleted owner under the creation lock.
			// A stale resource must not block the rest of the page.
			target = ScheduleTarget{Tenant: tenant, Session: public.SessionIDFromUUID(key.ResourceID)}
		}
		items[i] = ScheduleCandidate{ID: key.ID, TriggerAt: key.TriggerAt, Target: target}
	}
	return items, nil
}

// FireSchedule must run in an authorized worker transaction. Keep the same
// resource-before-timer lock order as management writes.
func (s *Store) FireSchedule(ctx context.Context, tx db.Tx, key ScheduleCandidate) (bool, error) {
	_, fired, err := s.FireScheduleDelivery(ctx, tx, key)
	return fired, err
}

// FireScheduleDelivery fires a due schedule and returns the durably recorded
// occurrence so the worker can deliver it immediately after commit.
func (s *Store) FireScheduleDelivery(ctx context.Context, tx db.Tx, key ScheduleCandidate) (*ScheduleDelivery, bool, error) {
	clock, _, sessionType, err := s.lockScheduleTarget(ctx, tx, key.Target)
	if errors.Is(err, ErrScheduleNotFound) {
		if absentErr := s.ConfirmSessionAbsent(ctx, tx, key.Target.Tenant, key.Target.Session); absentErr != nil {
			return nil, false, absentErr
		}
		return nil, false, sessionTimers.CancelScopeTx(ctx, tx, key.Target.scope())
	}
	if err != nil {
		return nil, false, err
	}
	if sessionType == domain.SessionTypeSubagent {
		return nil, false, pauseSubagentScheduleTimer(ctx, tx, key)
	}
	cursor := jobs.TimerCursor{ID: key.ID, TriggerAt: key.TriggerAt}
	due := jobs.DueTimer{ScheduleScope: key.Target.scope(), TimerCursor: cursor}
	var recorded *ScheduleDelivery
	fired, err := sessionTimers.FireTx(ctx, tx, due, func(ctx context.Context, tx db.Tx, event jobs.Occurrence) error {
		conn := raw.UnwrapTx(tx)
		params := sqlcgen.ScheduleContentParams{TenantID: event.TenantID, AgentSessionID: event.ResourceID, ID: event.ID}
		content, found, readErr := s.loadFiredScheduleContent(ctx, tx, params, event)
		if readErr != nil || !found {
			return readErr
		}
		if recordErr := s.q.RecordScheduleDelivery(ctx, conn, sqlcgen.RecordScheduleDeliveryParams{
			TenantID: event.TenantID, AgentSessionID: event.ResourceID, ScheduleID: event.ID,
			FireSeq: event.Sequence, TargetRevertClock: clock, DueAt: event.TriggerAt,
			Description: content.Description, Message: content.Message,
		}); recordErr != nil {
			return recordErr
		}
		recorded = &ScheduleDelivery{
			Session:           public.SessionIDFromUUID(event.ResourceID),
			ID:                event.ID,
			Sequence:          event.Sequence,
			TargetRevertClock: clock,
			DueAt:             event.TriggerAt.UTC(),
			Description:       content.Description,
			Message:           content.Message,
		}
		return nil
	})
	if err != nil || !fired {
		return nil, fired, err
	}
	return recorded, true, nil
}

// pauseSubagentScheduleTimer stops a legacy subagent timer without removing its definition
// so authorized owners can still list or delete it later.
func pauseSubagentScheduleTimer(ctx context.Context, tx db.Tx, key ScheduleCandidate) error {
	_, err := sessionTimers.UpdateTx(ctx, tx, key.Target.scope(), key.ID, jobs.ScheduleEdit{Enabled: new(false)})
	if errors.Is(err, jobs.ErrScheduleMissing) {
		return nil
	}
	return err
}

func (s *Store) loadFiredScheduleContent(
	ctx context.Context,
	tx db.Tx,
	params sqlcgen.ScheduleContentParams,
	event jobs.Occurrence,
) (sqlcgen.ScheduleContentRow, bool, error) {
	conn := raw.UnwrapTx(tx)
	var (
		content sqlcgen.ScheduleContentRow
		readErr error
	)
	if event.OneShot {
		row, deleteErr := s.q.DeleteSchedule(ctx, conn, sqlcgen.DeleteScheduleParams(params))
		content, readErr = sqlcgen.ScheduleContentRow(row), deleteErr
	} else {
		content, readErr = s.q.ScheduleContent(ctx, conn, params)
	}
	if errors.Is(readErr, pgx.ErrNoRows) {
		if event.OneShot {
			return sqlcgen.ScheduleContentRow{}, false, nil
		}
		_, cancelErr := sessionTimers.CancelTx(ctx, tx, event.ScheduleScope, event.ID)
		return sqlcgen.ScheduleContentRow{}, false, cancelErr
	}
	if readErr != nil {
		return sqlcgen.ScheduleContentRow{}, false, readErr
	}
	return content, true, nil
}

func (s *Store) GetScheduleDelivery(ctx context.Context, r db.Reader, tenant uuid.UUID, session public.SessionID, scheduleID uuid.UUID, fireSeq int64) (ScheduleDelivery, bool, error) {
	row, err := s.q.GetScheduleDelivery(ctx, raw.UnwrapReader(r), sqlcgen.GetScheduleDeliveryParams{
		TenantID: tenant, AgentSessionID: session.UUID(), ScheduleID: scheduleID, FireSeq: fireSeq,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ScheduleDelivery{}, false, nil
	}
	if err != nil {
		return ScheduleDelivery{}, false, err
	}
	return ScheduleDelivery{
		Session:           public.SessionIDFromUUID(row.AgentSessionID),
		ID:                row.ScheduleID,
		Sequence:          row.FireSeq,
		TargetRevertClock: row.TargetRevertClock,
		DueAt:             row.DueAt.UTC(),
		Description:       row.Description,
		Message:           row.Message,
	}, true, nil
}

func (s *Store) DeleteScheduleDelivery(ctx context.Context, tx db.Tx, tenant uuid.UUID, session public.SessionID, scheduleID uuid.UUID, fireSeq int64) error {
	return s.q.DeleteScheduleDelivery(ctx, raw.UnwrapTx(tx), sqlcgen.DeleteScheduleDeliveryParams{
		TenantID: tenant, AgentSessionID: session.UUID(), ScheduleID: scheduleID, FireSeq: fireSeq,
	})
}

// ScanPendingScheduleDeliveries reads only routing metadata across tenants under
// role_system_ro, never schedule descriptions or messages.
func (s *Store) ScanPendingScheduleDeliveries(ctx context.Context, reader db.SystemReadRunner, after *PendingScheduleDeliveryKey, limit int32) ([]PendingScheduleDeliveryKey, error) {
	if limit < 1 {
		limit = s.defaultPageSize
	}
	var items []PendingScheduleDeliveryKey
	err := reader.WithinSystemRead(ctx, func(ctx context.Context, r db.GlobalReader) error {
		conn := raw.UnwrapGlobalReader(r)
		if after == nil || after.TenantID == uuid.Nil() {
			rows, readErr := s.q.ScanPendingScheduleDeliveriesFirst(ctx, conn, limit)
			if readErr != nil {
				return readErr
			}
			items = make([]PendingScheduleDeliveryKey, len(rows))
			for i, row := range rows {
				items[i] = PendingScheduleDeliveryKey{
					TenantID:   row.TenantID,
					Session:    public.SessionIDFromUUID(row.AgentSessionID),
					ScheduleID: row.ScheduleID,
					FireSeq:    row.FireSeq,
					DueAt:      row.DueAt.UTC(),
				}
			}
			return nil
		}
		rows, readErr := s.q.ScanPendingScheduleDeliveriesSeek(ctx, conn, sqlcgen.ScanPendingScheduleDeliveriesSeekParams{
			TenantID:       after.TenantID,
			AgentSessionID: after.Session.UUID(),
			ScheduleID:     after.ScheduleID,
			FireSeq:        after.FireSeq,
			PageLimit:      limit,
		})
		if readErr != nil {
			return readErr
		}
		items = make([]PendingScheduleDeliveryKey, len(rows))
		for i, row := range rows {
			items[i] = PendingScheduleDeliveryKey{
				TenantID:   row.TenantID,
				Session:    public.SessionIDFromUUID(row.AgentSessionID),
				ScheduleID: row.ScheduleID,
				FireSeq:    row.FireSeq,
				DueAt:      row.DueAt.UTC(),
			}
		}
		return nil
	})
	return items, err
}

func (s *Store) PendingScheduleDeliveries(ctx context.Context, r db.Reader, tenant uuid.UUID, after *ScheduleDelivery) ([]ScheduleDelivery, error) {
	var rows []sqlcgen.AgentSessionScheduleDelivery
	var err error
	if after == nil {
		rows, err = s.q.PendingScheduleDeliveriesFirst(ctx, raw.UnwrapReader(r), sqlcgen.PendingScheduleDeliveriesFirstParams{
			TenantID: tenant, PageLimit: s.defaultPageSize,
		})
	} else {
		rows, err = s.q.PendingScheduleDeliveriesSeek(ctx, raw.UnwrapReader(r), sqlcgen.PendingScheduleDeliveriesSeekParams{
			TenantID: tenant, PageLimit: s.defaultPageSize, AgentSessionID: after.Session.UUID(), ScheduleID: after.ID, FireSeq: after.Sequence,
		})
	}
	if err != nil {
		return nil, err
	}
	items := make([]ScheduleDelivery, len(rows))
	for i, row := range rows {
		items[i] = ScheduleDelivery{
			Session: public.SessionIDFromUUID(row.AgentSessionID), ID: row.ScheduleID, Sequence: row.FireSeq,
			TargetRevertClock: row.TargetRevertClock, DueAt: row.DueAt.UTC(), Description: row.Description, Message: row.Message,
		}
	}
	return items, nil
}

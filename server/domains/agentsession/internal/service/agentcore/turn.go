// Package agentcore owns the fenced history shared by turn controls and model operations.
package agentcore

import (
	"context"
	"fmt"
	"sync"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// PendingToolsHandler runs in the model reply transaction with the persisted snapshot clock.
type PendingToolsHandler func(context.Context, db.WriteTx, time.Time, []domain.PendingToolCall) error

// Turn shares the owner's scoped store and prefix cache across steps.
// Each dispatch needs its own single-use model binding.
type Turn struct {
	Spec      domain.ProviderTurn
	Tx        db.TenantTransactor
	Store     *store.Store
	Models    llm.ModelResolver
	OnPending PendingToolsHandler
	prefixMu  sync.Mutex
	prefix    *string
	prefixCwd *domain.WorkspaceCwd
	stateMu   sync.Mutex
	lastIndex int64
	lastState domain.AgentState
	hasState  bool
	cacheMu   sync.Mutex
	cache     turnCache
}

// Snapshot fixes the history and write fences for one operation. Only a model
// operation or a proposed target needs the additional replay anchors.
type Snapshot struct {
	Owner        *Turn
	Session      domain.Session
	State        domain.AgentState
	Settings     domain.LlmSettingsSnapshotPayload
	Continuation domain.CommitRecord
	SettingsAt   int64
	Checkpoint   domain.CommitRecord
	Usage        domain.CommitRecord
}

// NewTurn binds only the store supplied by the owner, including its control receipt.
func NewTurn(turn domain.ProviderTurn, tx db.TenantTransactor, owned *store.Store, models llm.ModelResolver) (*Turn, error) {
	if turn.TenantID == uuid.Nil() || turn.SessionID.IsZero() || turn.Fence.TurnClock <= 0 || turn.Fence.RevertClock < 0 {
		return nil, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "an active session fence is required")
	}
	t := &Turn{Spec: turn, Tx: tx, Store: owned, Models: models}
	t.initCache()
	return t, nil
}

// SameCwd compares workspace bindings by value, not loader argument identity.
func SameCwd(a, b *domain.WorkspaceCwd) bool {
	return a == b || a != nil && b != nil && *a == *b
}

// ContextPrefix caches instructions only while the workspace directory still matches.
func (r *Turn) ContextPrefix(ctx context.Context, cwd *domain.WorkspaceCwd) (string, error) {
	if r.Spec.LoadPrefix == nil {
		return "", nil
	}
	r.prefixMu.Lock()
	defer r.prefixMu.Unlock()
	if r.prefix != nil && SameCwd(r.prefixCwd, cwd) {
		return *r.prefix, nil
	}
	// A concurrent step can still hold an older settings snapshot. Cache
	// the directory by value, independently of the pointer given to the loader.
	var key *domain.WorkspaceCwd
	if cwd != nil {
		key = new(*cwd)
		cwd = new(*cwd)
	}
	value, err := r.Spec.LoadPrefix(ctx, cwd)
	if err != nil {
		return "", err
	}
	r.prefixCwd, r.prefix = key, &value
	return value, nil
}

// RecordState saves the authoritative post-commit state returned by PostgreSQL so the runner
// can advance directly to the next step without an extra ReadSnapshot round trip.
func (r *Turn) RecordState(commitIndex int64, state domain.AgentState) {
	r.stateMu.Lock()
	r.lastIndex = commitIndex
	r.lastState = state
	r.hasState = true
	r.stateMu.Unlock()
}

// ClearRecordedState discards any cached post-commit state.
func (r *Turn) ClearRecordedState() {
	r.stateMu.Lock()
	r.lastIndex = 0
	r.lastState = domain.AgentState{}
	r.hasState = false
	r.stateMu.Unlock()
}

// ConsumeRecordedState returns and clears the most recently committed state, if present.
func (r *Turn) ConsumeRecordedState() (int64, domain.AgentState, bool) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if !r.hasState {
		return 0, domain.AgentState{}, false
	}
	idx, st := r.lastIndex, r.lastState
	r.lastIndex = 0
	r.lastState = domain.AgentState{}
	r.hasState = false
	return idx, st, true
}

// ProjectCommittedGroup derives the post-commit AgentState directly from PostgreSQL RETURNING rows.
func ProjectCommittedGroup(res store.AppendCommitGroupResult) domain.AgentState {
	var (
		pending    domain.PendingToolsSnapshotPayload
		pendingIdx int64
	)
	for _, rec := range res.Records {
		if snap, ok := rec.Payload.(domain.PendingToolsSnapshotPayload); ok {
			pending = snap
			pendingIdx = rec.CommitIndex
		}
	}
	return domain.ProjectStateFromGroup(pending, pendingIdx, res.Records)
}

// ReadSnapshot checks the open turn before reading state at its exact head.
// Binding, media resolution and dispatch run after this transaction returns.
func (r *Turn) ReadSnapshot(ctx context.Context, withSettings bool) (*Snapshot, error) {
	s := &Snapshot{Owner: r}
	err := db.SingleTenantRead(ctx, r.Tx, r.Spec.TenantID, func(ctx context.Context, reader db.Reader) error {
		snap, err := r.Store.GetTurnSnapshot(ctx, reader, store.TurnSnapshotParams{
			TenantID:          r.Spec.TenantID,
			SessionID:         r.Spec.SessionID,
			IncludeSettings:   withSettings,
			IncludeCompaction: withSettings,
		})
		if err != nil {
			return err
		}
		if !snap.Session.TurnOpen || snap.Session.Fence() != r.Spec.Fence {
			return apperr.New(apperr.KindConflict, public.CodeClockConflict, "provider turn is closed or superseded")
		}
		s.Session = snap.Session
		s.State = snap.State
		if withSettings {
			settings, ok := snap.Settings.Payload.(domain.LlmSettingsSnapshotPayload)
			if !snap.HasSettings || !ok {
				return apperr.New(apperr.KindPrecondition, public.CodeInvalidPayload, "missing effective LLM settings")
			}
			s.Settings = settings
			s.SettingsAt = snap.Settings.CommitIndex
			s.Checkpoint = snap.Compaction
			s.Continuation = snap.Continuation
			s.Usage = snap.Usage
		}
		return nil
	})
	return s, err
}

// Latest reads a replay anchor at a bounded head and the original revert clock.
func (s *Snapshot) Latest(ctx context.Context, reader db.Reader, kind domain.CommitType, head int64) (domain.CommitRecord, error) {
	rec, _, err := s.Owner.Store.GetLatestCommitByType(ctx, reader, store.GetLatestCommitByTypeParams{
		TenantID: s.Session.TenantID, SessionID: s.Session.ID, CommitType: kind,
		UpToCommitIndex: &head, ExpectedRevertClock: &s.Session.RevertClock,
	})
	return rec, err
}

// LatestInSnapshot reads a replay anchor at a bounded head inside an already revert-checked REPEATABLE READ snapshot.
func (s *Snapshot) LatestInSnapshot(ctx context.Context, reader db.Reader, kind domain.CommitType, head int64) (domain.CommitRecord, error) {
	rec, _, err := s.Owner.Store.GetLatestCommitByType(ctx, reader, store.GetLatestCommitByTypeParams{
		TenantID: s.Session.TenantID, SessionID: s.Session.ID, CommitType: kind,
		UpToCommitIndex: &head,
	})
	return rec, err
}

// Append fences the new group against the observed turn and main history.
func (s *Snapshot) Append(ctx context.Context, inputs []store.CommitInput, retentionReadThrough *int64) (int64, error) {
	res, err := s.AppendGroup(ctx, inputs, retentionReadThrough)
	return res.CommitIndex, err
}

// AppendGroup checks the observed main history and returns the committed group records.
func (s *Snapshot) AppendGroup(ctx context.Context, inputs []store.CommitInput, retentionReadThrough *int64) (store.AppendCommitGroupResult, error) {
	return s.AppendGroupWithClose(ctx, inputs, retentionReadThrough, false)
}

// AppendGroupWithClose appends inputs and, when closeTurn is true, atomically closes turn_open
// in the same PostgreSQL transaction (using an unwrapped transactor because the caller already
// sealed and verified the Redis lease via BeforeTerminalCommit).
func (s *Snapshot) AppendGroupWithClose(ctx context.Context, inputs []store.CommitInput, retentionReadThrough *int64, closeTurn bool) (store.AppendCommitGroupResult, error) {
	txPool := s.Owner.Tx
	if closeTurn {
		if unwrapper, ok := txPool.(interface{ UnwrapTenantRead() db.TenantTransactor }); ok {
			txPool = unwrapper.UnwrapTenantRead()
		}
	}
	var result store.AppendCommitGroupResult
	expectedHead := s.Session.HeadCommitIndex
	expectedCommitSeq := s.Session.CommitSeq
	err := txPool.WithinTenantTx(ctx, s.Session.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		var txErr error
		result, txErr = s.Owner.Store.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID:               s.Session.TenantID,
			SessionID:              s.Session.ID,
			Fence:                  s.Session.Fence(),
			ExpectedMainTrackIndex: &s.Session.MainTrackCommitIndex,
			ExpectedHeadIndex:      &expectedHead,
			ExpectedCommitSeq:      &expectedCommitSeq,
			RetentionReadThrough:   retentionReadThrough,
			CloseTurn:              closeTurn,
			Commits:                inputs,
		})
		if txErr != nil || result.AlreadyCommitted || s.Owner.OnPending == nil {
			return txErr
		}
		for _, record := range result.Records {
			if snapshot, ok := record.Payload.(domain.PendingToolsSnapshotPayload); ok {
				return s.Owner.OnPending(ctx, tx, record.CreatedAt, snapshot.Calls)
			}
		}
		return nil
	})
	if err != nil {
		s.Owner.InvalidateCache()
		return store.AppendCommitGroupResult{}, err
	}
	if closeTurn && s.Owner.Spec.OnTurnClosed != nil {
		s.Owner.Spec.OnTurnClosed()
	}
	return result, nil
}

// ReadRange pages by whole groups up to the requested inclusive head.
func (s *Snapshot) ReadRange(ctx context.Context, reader db.Reader, after, head int64, kinds ...domain.CommitType) ([]domain.CommitRecord, error) {
	return s.readRange(ctx, reader, after, head, &s.Session.RevertClock, kinds...)
}

// ReadRangeInSnapshot pages by whole groups inside a REPEATABLE READ snapshot whose revert_clock was already verified.
func (s *Snapshot) ReadRangeInSnapshot(ctx context.Context, reader db.Reader, after, head int64, kinds ...domain.CommitType) ([]domain.CommitRecord, error) {
	return s.readRange(ctx, reader, after, head, nil, kinds...)
}

// HasContinuation checks that a continuation survived the most recent checkpoint.
func (s *Snapshot) HasContinuation() bool {
	_, invalid := s.Continuation.Payload.(domain.ContinuationInvalidPayload)
	return !invalid && s.Continuation.CommitIndex > 0 && s.Continuation.Pos().After(s.Checkpoint.Pos())
}

// ReadRetentionDelta collects progress added during a slow operation without changing its main history.
func (s *Snapshot) ReadRetentionDelta(ctx context.Context, readThrough int64) ([]domain.CommitRecord, int64, error) {
	var records []domain.CommitRecord
	var nextHead int64
	err := db.WithinTenantReadOpts(ctx, s.Owner.Tx, s.Session.TenantID, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, reader db.Reader) error {
		records = nil
		session, err := s.Owner.Store.GetSession(ctx, reader, s.Session.TenantID, s.Session.ID)
		if err != nil {
			return err
		}
		if !session.TurnOpen || session.Fence() != s.Session.Fence() || session.MainTrackCommitIndex != s.Session.MainTrackCommitIndex {
			return apperr.New(apperr.KindConflict, public.CodeClockConflict, "session changed during compaction")
		}
		if session.HeadCommitIndex <= readThrough {
			return apperr.New(apperr.KindConflict, public.CodeClockConflict, "session head did not advance after retention conflict")
		}
		nextHead = session.HeadCommitIndex
		records, err = s.ReadRangeInSnapshot(ctx, reader, readThrough, nextHead, domain.CommitTypeIndexEventNoSteer)
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	return records, nextHead, nil
}

func (s *Snapshot) readRange(ctx context.Context, reader db.Reader, after, head int64, expectedRevertClock *int64, kinds ...domain.CommitType) ([]domain.CommitRecord, error) {
	var records []domain.CommitRecord
	for after < head {
		page, err := s.Owner.Store.ListCommitsRange(ctx, reader, store.ListCommitsRangeParams{
			TenantID: s.Session.TenantID, SessionID: s.Session.ID, ExpectedRevertClock: expectedRevertClock,
			Range: store.CommitRange{AfterCommitIndex: after, UpToCommitIndex: &head, CommitTypes: kinds}, GroupLimit: 128,
		})
		if err != nil {
			return nil, err
		}
		if len(page) == 0 && len(kinds) != 0 {
			break
		}
		if len(page) == 0 || page[len(page)-1].CommitIndex <= after {
			return nil, fmt.Errorf("session history stopped at %d before head %d", after, head)
		}
		after = page[len(page)-1].CommitIndex
		records = append(records, page...)
	}
	return records, nil
}

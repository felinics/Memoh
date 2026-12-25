// Package agentcore owns the fenced history shared by turn controls and model operations.
package agentcore

import (
	"context"
	"fmt"
	"sync"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// Turn shares the owner's scoped store and prefix cache across steps.
// Each dispatch needs its own model binding and request reservation.
type Turn struct {
	Spec      domain.ProviderTurn
	Tx        db.TenantTransactor
	Store     *store.Store
	Models    llm.ModelResolver
	prefixMu  sync.Mutex
	prefix    *string
	prefixCwd *domain.WorkspaceCwd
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
	return &Turn{Spec: turn, Tx: tx, Store: owned, Models: models}, nil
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

// ReadSnapshot checks the open turn before reading state at its exact head.
// Binding, media resolution and dispatch run after this transaction returns.
func (r *Turn) ReadSnapshot(ctx context.Context, withSettings bool) (*Snapshot, error) {
	s := &Snapshot{Owner: r}
	err := r.Tx.WithinTenantRead(ctx, r.Spec.TenantID, func(ctx context.Context, reader db.Reader) error {
		session, err := r.Store.GetSession(ctx, reader, r.Spec.TenantID, r.Spec.SessionID)
		if err != nil {
			return err
		}
		if !session.TurnOpen || session.Fence() != r.Spec.Fence {
			return apperr.New(apperr.KindConflict, public.CodeClockConflict, "provider turn is closed or superseded")
		}
		s.Session = session
		if withSettings {
			if err = s.loadSettings(ctx, reader); err != nil {
				return err
			}
		}
		s.State, err = r.Store.GetStateAt(ctx, reader, store.GetStateAtParams{
			TenantID: session.TenantID, SessionID: session.ID,
			UpToCommitIndex: &session.HeadCommitIndex, ExpectedRevertClock: &session.RevertClock,
		})
		return err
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

// Append checks the observed main history. Only a dispatched result settles a reservation.
func (s *Snapshot) Append(ctx context.Context, inputs []store.CommitInput, retentionReadThrough *int64, reserved bool) (int64, error) {
	var result store.AppendCommitGroupResult
	err := s.Owner.Tx.WithinTenantTx(ctx, s.Session.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		var txErr error
		result, txErr = s.Owner.Store.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID:               s.Session.TenantID,
			SessionID:              s.Session.ID,
			Fence:                  s.Session.Fence(),
			ExpectedMainTrackIndex: &s.Session.MainTrackCommitIndex,
			RetentionReadThrough:   retentionReadThrough,
			RequestResult:          reserved,
			Commits:                inputs,
		})
		return txErr
	})
	if err != nil {
		return 0, err
	}
	return result.CommitIndex, nil
}

// ReadRange pages by whole groups up to the requested inclusive head.
func (s *Snapshot) ReadRange(ctx context.Context, reader db.Reader, after, head int64, kinds ...domain.CommitType) ([]domain.CommitRecord, error) {
	var records []domain.CommitRecord
	for after < head {
		page, err := s.Owner.Store.ListCommitsRange(ctx, reader, store.ListCommitsRangeParams{
			TenantID: s.Session.TenantID, SessionID: s.Session.ID, ExpectedRevertClock: &s.Session.RevertClock,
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

// HasContinuation checks that a continuation survived the most recent checkpoint.
func (s *Snapshot) HasContinuation() bool {
	_, invalid := s.Continuation.Payload.(domain.ContinuationInvalidPayload)
	return !invalid && s.Continuation.CommitIndex > 0 && s.Continuation.Pos().After(s.Checkpoint.Pos())
}

// ReadRetentionDelta collects progress added during a slow operation without changing its main history.
func (s *Snapshot) ReadRetentionDelta(ctx context.Context, readThrough int64) ([]domain.CommitRecord, int64, error) {
	var records []domain.CommitRecord
	var nextHead int64
	err := s.Owner.Tx.WithinTenantRead(ctx, s.Session.TenantID, func(ctx context.Context, reader db.Reader) error {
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
		records, err = s.ReadRange(ctx, reader, readThrough, nextHead, domain.CommitTypeIndexEventNoSteer)
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	return records, nextHead, nil
}

func (s *Snapshot) loadSettings(ctx context.Context, reader db.Reader) error {
	head := s.Session.HeadCommitIndex
	cfg, err := s.Latest(ctx, reader, domain.CommitTypeSnapshotLlmSettings, head)
	if err != nil {
		return err
	}
	var ok bool
	s.Settings, ok = cfg.Payload.(domain.LlmSettingsSnapshotPayload)
	if !ok {
		return apperr.New(apperr.KindPrecondition, public.CodeInvalidPayload, "missing effective LLM settings")
	}
	s.SettingsAt = cfg.CommitIndex
	s.Checkpoint, err = s.Latest(ctx, reader, domain.CommitTypeCompactionPoint, head)
	if err != nil {
		return err
	}
	if s.Settings.Protocol == llm.ProtocolGeminiInteractions || s.Settings.Protocol == llm.ProtocolACP {
		s.Continuation, err = s.Latest(ctx, reader, domain.CommitTypeContinuation, head)
		if err != nil {
			return err
		}
	}
	s.Usage, err = s.Latest(ctx, reader, domain.CommitTypeLogProviderRequest, head)
	return err
}

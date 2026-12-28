package agentcore

import (
	"context"
	"slices"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
)

type turnCache struct {
	valid          bool
	session        domain.Session
	state          domain.AgentState
	stateGroup     []domain.CommitRecord
	pendingSnap    domain.PendingToolsSnapshotPayload
	pendingIdx     int64
	settings       domain.LlmSettingsSnapshotPayload
	settingsAt     int64
	hasSettings    bool
	checkpoint     domain.CommitRecord
	continuation   domain.CommitRecord
	usage          domain.CommitRecord
	hasHistory     bool
	historyRecords []domain.CommitRecord
}

func (r *Turn) initCache() {
	if !r.Spec.EnableTurnCache || r.Spec.InitialSession == nil || len(r.Spec.InitialCommits) == 0 {
		return
	}
	sess := *r.Spec.InitialSession
	if !sess.TurnOpen || sess.Fence() != r.Spec.Fence || sess.HeadCommitIndex != 1 {
		return
	}
	records := cloneCommitRecords(r.Spec.InitialCommits)
	c := turnCache{
		valid:          true,
		session:        sess,
		hasHistory:     true,
		historyRecords: records,
	}
	if !applyRecordsToCache(&c, records) {
		return
	}
	r.cacheMu.Lock()
	r.cache = c
	r.cacheMu.Unlock()
}

// InvalidateCache drops any cached turn snapshot, history window, and post-commit state.
func (r *Turn) InvalidateCache() {
	r.cacheMu.Lock()
	r.cache = turnCache{}
	r.cacheMu.Unlock()
	r.ClearRecordedState()
}

// ReadSnapshotCached returns the cached turn snapshot when enabled and valid, otherwise
// falling back to PostgreSQL via ReadSnapshot.
func (r *Turn) ReadSnapshotCached(ctx context.Context, withSettings bool) (*Snapshot, bool, error) {
	if r.Spec.EnableTurnCache {
		r.cacheMu.Lock()
		if r.cache.valid && (!withSettings || r.cache.hasSettings) {
			snap := &Snapshot{
				Owner:        r,
				Session:      r.cache.session,
				State:        cloneAgentState(r.cache.state),
				Settings:     r.cache.settings,
				SettingsAt:   r.cache.settingsAt,
				Checkpoint:   r.cache.checkpoint,
				Continuation: r.cache.continuation,
				Usage:        r.cache.usage,
			}
			r.cacheMu.Unlock()
			return snap, true, nil
		}
		r.cacheMu.Unlock()
	}
	snap, err := r.ReadSnapshot(ctx, withSettings)
	return snap, false, err
}

// CachedHistory returns a mutation-safe copy of the full cached commit window when the cache
// matches head and has no preceding compaction checkpoint boundary.
func (r *Turn) CachedHistory(head int64, boundary public.CommitPos) ([]domain.CommitRecord, bool) {
	if !r.Spec.EnableTurnCache || boundary.CommitIndex != 0 {
		return nil, false
	}
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if !r.cache.valid || !r.cache.hasHistory || r.cache.checkpoint.CommitIndex != 0 || r.cache.session.HeadCommitIndex != head {
		return nil, false
	}
	return cloneCommitRecords(r.cache.historyRecords), true
}

// SeedFromHistoryRead populates the turn cache after a fresh full-window PostgreSQL history read
// on an uncompacted open turn so subsequent tool iterations reuse snapshot and history in memory.
func (r *Turn) SeedFromHistoryRead(snap Snapshot, rows []domain.CommitRecord) {
	if !r.Spec.EnableTurnCache || !snap.Session.TurnOpen || snap.Session.Fence() != r.Spec.Fence || snap.Checkpoint.CommitIndex != 0 {
		return
	}
	cloned := cloneCommitRecords(rows)
	c := turnCache{
		valid:          true,
		session:        snap.Session,
		state:          cloneAgentState(snap.State),
		settings:       snap.Settings,
		settingsAt:     snap.SettingsAt,
		hasSettings:    true,
		checkpoint:     snap.Checkpoint,
		continuation:   snap.Continuation,
		usage:          snap.Usage,
		hasHistory:     true,
		historyRecords: cloned,
	}
	c.pendingSnap, c.pendingIdx, c.stateGroup = extractSeedAnchors(cloned)
	r.cacheMu.Lock()
	r.cache = c
	r.cacheMu.Unlock()
}

func extractSeedAnchors(records []domain.CommitRecord) (domain.PendingToolsSnapshotPayload, int64, []domain.CommitRecord) {
	var (
		pendingSnap domain.PendingToolsSnapshotPayload
		pendingIdx  int64
		stateGroup  []domain.CommitRecord
	)
	for i, rec := range slices.Backward(records) {
		if pendingIdx == 0 {
			if p, ok := rec.Payload.(domain.PendingToolsSnapshotPayload); ok {
				pendingSnap = domain.PendingToolsSnapshotPayload{Calls: slices.Clone(p.Calls)}
				pendingIdx = rec.CommitIndex
			}
		}
		if len(stateGroup) == 0 && recordHasStateHistory(rec) {
			stateGroup = sliceCommitGroup(records, i)
		}
		if pendingIdx != 0 && len(stateGroup) != 0 {
			break
		}
	}
	return pendingSnap, pendingIdx, stateGroup
}

func sliceCommitGroup(records []domain.CommitRecord, anchor int) []domain.CommitRecord {
	ci := records[anchor].CommitIndex
	start := anchor
	for start > 0 && records[start-1].CommitIndex == ci {
		start--
	}
	end := anchor + 1
	for end < len(records) && records[end].CommitIndex == ci {
		end++
	}
	return slices.Clone(records[start:end])
}

// RecordCommittedGroup updates both the runner's next-step state cache and the in-memory turn
// snapshot/history cache after a leased commit succeeds in PostgreSQL.
func (r *Turn) RecordCommittedGroup(res store.AppendCommitGroupResult, closeTurn bool) {
	r.RecordState(res.CommitIndex, ProjectCommittedGroup(res))
	if !r.Spec.EnableTurnCache {
		return
	}
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if closeTurn || res.AlreadyCommitted || !r.cache.valid || res.CommitIndex != r.cache.session.HeadCommitIndex+1 {
		r.cache = turnCache{}
		return
	}
	records := cloneCommitRecords(res.Records)
	r.cache.session.HeadCommitIndex = res.CommitIndex
	r.cache.session.CommitSeq++
	for _, rec := range records {
		if !rec.CommitType.IsNonMainTrack() {
			r.cache.session.MainTrackCommitIndex = res.CommitIndex
			break
		}
	}
	if !applyRecordsToCache(&r.cache, records) {
		r.cache = turnCache{}
		return
	}
	if r.cache.hasHistory {
		r.cache.historyRecords = append(r.cache.historyRecords, records...)
	}
}

// CachedPendingFence returns the cached head, commit_seq, and latest Snapshot.PendingTools
// needed for the single-statement fenced tool settlement path.
func (r *Turn) CachedPendingFence() (int64, int64, []domain.PendingToolCall, bool) {
	if !r.Spec.EnableTurnCache {
		return 0, 0, nil, false
	}
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if !r.cache.valid || r.cache.session.CommitSeq <= 0 || r.cache.pendingIdx <= 0 || len(r.cache.pendingSnap.Calls) == 0 {
		return 0, 0, nil, false
	}
	return r.cache.session.HeadCommitIndex, r.cache.session.CommitSeq, slices.Clone(r.cache.pendingSnap.Calls), true
}

func applyRecordsToCache(c *turnCache, records []domain.CommitRecord) bool {
	hasState := false
	for _, rec := range records {
		switch rec.CommitType {
		case domain.CommitTypeCompactionPoint:
			return false
		case domain.CommitTypeSnapshotPendingTools:
			if p, ok := rec.Payload.(domain.PendingToolsSnapshotPayload); ok {
				c.pendingSnap = domain.PendingToolsSnapshotPayload{Calls: slices.Clone(p.Calls)}
				c.pendingIdx = rec.CommitIndex
			}
		case domain.CommitTypeSnapshotLlmSettings:
			if p, ok := rec.Payload.(domain.LlmSettingsSnapshotPayload); ok {
				c.settings = p
				c.settingsAt = rec.CommitIndex
				c.hasSettings = true
			}
		case domain.CommitTypeContinuation:
			c.continuation = rec
		case domain.CommitTypeLogProviderRequest:
			c.usage = rec
		default:
		}
		if recordHasStateHistory(rec) {
			hasState = true
		}
	}
	if hasState {
		c.stateGroup = slices.Clone(records)
	}
	c.state = domain.ProjectStateFromGroup(c.pendingSnap, c.pendingIdx, c.stateGroup)
	return true
}

func recordHasStateHistory(rec domain.CommitRecord) bool {
	if domain.IsTransparentSwitchCheckpoint(rec.Payload) {
		return false
	}
	if rec.CommitType.IsIndexEventSteer() || rec.CommitType.IsWorkEvent() {
		return true
	}
	switch rec.CommitType {
	case domain.CommitTypeAssistantMessageCommentary,
		domain.CommitTypeAssistantMessageFinal,
		domain.CommitTypeCompactionPoint,
		domain.CommitTypeCompletedSuccess,
		domain.CommitTypeCompletedFailure,
		domain.CommitTypeResume,
		domain.CommitTypeWorkCompletedTool,
		domain.CommitTypeWorkReasoning,
		domain.CommitTypeWorkUnknown:
		return true
	default:
		return false
	}
}

func cloneAgentState(st domain.AgentState) domain.AgentState {
	if len(st.PendingCalls) > 0 {
		st.PendingCalls = slices.Clone(st.PendingCalls)
	}
	return st
}

func cloneCommitRecords(records []domain.CommitRecord) []domain.CommitRecord {
	if len(records) == 0 {
		return nil
	}
	out := make([]domain.CommitRecord, len(records))
	for i, rec := range records {
		rec.Payload = cloneCommitPayload(rec.Payload)
		out[i] = rec
	}
	return out
}

func cloneCommitPayload(p domain.CommitPayload) domain.CommitPayload {
	switch v := p.(type) {
	case domain.UserMessagePayload:
		v.Parts = slices.Clone(v.Parts)
		return v
	case domain.ImEventPayload:
		v.Parts = slices.Clone(v.Parts)
		return v
	case domain.CompletedToolPayload:
		v.Result.Parts = slices.Clone(v.Result.Parts)
		return v
	case domain.AssistantCommentaryPayload:
		v.Parts = slices.Clone(v.Parts)
		return v
	case domain.AssistantFinalPayload:
		v.Parts = slices.Clone(v.Parts)
		return v
	case domain.PendingToolsSnapshotPayload:
		v.Calls = slices.Clone(v.Calls)
		return v
	default:
		return p
	}
}

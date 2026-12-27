package llmprovider

import (
	"context"
	"encoding/json/jsontext"
	"errors"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
)

// Retain the local suffix in history order, not grouped by event kind.
type retainedTail struct {
	items []jsontext.Value
	domain.PendingSuffix
}

func encodeTail(window replayWindow, consumed int, media *mediaKeys) (retainedTail, error) {
	// A switch consumes nothing and preserves a parked failure. A successful
	// summary releases the failed turn, but must still protect unread input.
	if consumed > 0 && window.afterFailure {
		window.unansweredAt = window.pendingUserAt
		window.afterFailure = false
	}
	if err := window.remove(0, consumed); err != nil {
		return retainedTail{}, err
	}
	media.portableTools = window.portableTools
	encoded, err := media.encodeRetained(window.items[consumed:], consumed)
	if err != nil {
		return retainedTail{}, err
	}
	tail := retainedTail{
		items:        encoded,
		PendingItems: window.pending(),
		UnansweredAt: new(window.unansweredAt),
		AfterFailure: window.afterFailure && window.unansweredAt != 0,
	}
	if window.pendingUserAt != window.unansweredAt {
		tail.PendingUserAt = window.pendingUserAt
	}
	for _, i := range window.progress {
		tail.ProgressOffsets = append(tail.ProgressOffsets, i-window.processed)
	}
	return tail, nil
}

func (t *retainedTail) appendProgress(items []jsontext.Value) {
	if t.PendingItems > 0 {
		for range items {
			t.ProgressOffsets = append(t.ProgressOffsets, t.Span())
		}
	}
	t.items = append(t.items, items...)
}

// commitCompaction commits a completed summary without re-sending the remote call.
// On store.ErrRetentionChanged it reads only newly appended non-system ProgressNote and
// SubagentCreated records under the same turn fence and main-track index, appends
// them in commit order, advances RetentionReadThrough, and retries the append.
func (s *step) commitCompaction(
	ctx context.Context,
	point domain.CompactionSummaryPayload,
	tail retainedTail,
	decision domain.CommitPayload,
	log domain.ProviderRequestLogPayload,
) (int64, error) {
	readThrough := s.Session.HeadCommitIndex
	for {
		point.RetainedItems = tail.items
		point.PendingSuffix = tail.PendingSuffix
		index, err := s.appendGroupAt(ctx, []domain.CommitPayload{point, decision, log}, &readThrough)
		if !errors.Is(err, store.ErrRetentionChanged) {
			return index, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, ctxErr
		}
		records, nextHead, err := s.ReadRetentionDelta(ctx, readThrough)
		if err != nil {
			return 0, err
		}
		readThrough = nextHead
		if len(records) == 0 {
			continue
		}
		projected, err := s.project(replayInput{records: records}, true, nil)
		if err != nil {
			return 0, err
		}
		encoded, err := new(mediaKeys).encodeRetained(projected.items, 0)
		if err != nil {
			return 0, err
		}
		tail.appendProgress(encoded)
	}
}

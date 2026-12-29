package sessionoperator

import (
	"context"
	"strconv"
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// WatchTurn resumes a read only. An expired stream requires a history refresh,
// never a new submission or a second provider call.
func (s *Operator) WatchTurn(ctx context.Context, tenant, actor uuid.UUID, conversation, message, after string, emit func(op.Event) error) (op.Settlement, error) {
	key, id, err := s.target(ctx, tenant, actor, conversation, message)
	if err != nil {
		return op.Settlement{}, err
	}
	if emit == nil {
		return op.Settlement{}, missingEmitter()
	}
	if after != "" {
		ms, seq, found := strings.Cut(after, "-")
		_, msErr := strconv.ParseUint(ms, 10, 64)
		_, seqErr := strconv.ParseUint(seq, 10, 64)
		if !found || msErr != nil || seqErr != nil {
			return op.Settlement{}, turncontrol.Invalid("after_offset", apperr.ViolationInvalidFormat, "invalid stream position")
		}
	}
	return s.watch(ctx, key, id, after, emit)
}

func (s *Operator) watch(ctx context.Context, key store.TurnKey, messageID, after string, emit func(op.Event) error) (op.Settlement, error) {
	ctx, cancel := s.observationContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return op.Settlement{}, err
	}
	if after == "" {
		return s.watchShared(ctx, key, messageID, emit)
	}
	return s.watchDirect(ctx, key, messageID, after, emit)
}

func (s *Operator) watchDirect(ctx context.Context, key store.TurnKey, messageID, after string, emit func(op.Event) error) (op.Settlement, error) {
	sub, err := s.turns.Subscribe(ctx, key)
	if err != nil {
		return op.Settlement{}, err
	}
	defer turncontrol.CloseSubscription(ctx, s.logger, sub)
	streamID := messageID
	for {
		page, readErr := s.turns.Read(ctx, key, streamID, after)
		if readErr != nil {
			return op.Settlement{}, readErr
		}
		streamID = page.StreamID
		for _, frame := range page.Frames {
			if err = turnview.EmitFrame(frame, emit); err != nil {
				return op.Settlement{}, err
			}
			after = frame.Offset
		}
		if page.Result != nil {
			return emitResult(messageID, *page.Result, emit)
		}
		// Only a full page can leave unread frames or a deferred receipt behind;
		// short pages already checked the receipt atomically inside readFrames.
		if len(page.Frames) >= store.FramePageSize {
			continue
		}
		signal, nextErr := sub.Next(ctx)
		if nextErr != nil {
			return op.Settlement{}, subscriptionError(nextErr)
		}
		if signal.Reconnected {
			streamID = messageID
		}
	}
}

func emitResult(messageID string, result store.TurnResult, emit func(op.Event) error) (op.Settlement, error) {
	// Older receipts duplicated these structured outcomes in English.
	switch result.Code {
	case turnview.ErrorCode(op.OutcomeMaxTokens), turnview.ErrorCode(op.OutcomeContentFilter),
		turnview.ErrorCode(op.OutcomeIncomplete):
		result.Notice = ""
	case turnview.ErrorCode(op.OutcomeUpstreamFailed):
		if result.Notice == "The provider could not complete the request." {
			result.Notice = ""
		}
	}
	if result.Notice != "" {
		if err := emit(op.Event{Content: op.FailureNotice(result.Notice)}); err != nil {
			return op.Settlement{}, err
		}
	}
	kind := apperr.KindPrecondition
	switch result.Code {
	case "":
		if result.Clock < 0 {
			return op.Settlement{}, apperr.New(apperr.KindInternal, public.CodeInvalidPayload, "invalid completed turn clock")
		}
		if result.Clock == 0 {
			return op.Settlement{}, nil
		}
		return op.Settlement{CompletedTurnClock: &result.Clock}, nil
	case public.CodeClockConflict:
		kind = apperr.KindConflict
	case apperr.CodeRPCCanceled:
		kind = apperr.KindCanceled
	case apperr.CodeRPCDeadlineExceeded:
		kind = apperr.KindTimeout
	case public.CodeToolLimit, public.CodeRequestLimit:
		kind = apperr.KindResourceExhausted
	case llm.CodeUpstreamFailed:
		kind = apperr.KindDependency
	case public.CodeSessionNotFound, llm.CodeProviderNotFound:
		kind = apperr.KindNotFound
	}
	// A failed delivery or a drained observation has no settlement. For a joined
	// command this receipt belongs to the watched ID, not the stream owner.
	return op.Settlement{}, apperr.New(kind, result.Code, "turn did not complete; refresh conversation history").
		WithField("settled_message_id", messageID)
}

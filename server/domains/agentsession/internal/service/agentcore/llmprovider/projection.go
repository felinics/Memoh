package llmprovider

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/client"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// Replay checks one proposed target against a fixed history. It cannot
// dispatch a request, commit settings or choose another provider.
type Replay struct {
	target  step
	history windowHistory
}

// BindReplay validates the proposed request with the same binding and prefix
// rules as inference. The proposal owns no historical summary tail.
func BindReplay(ctx context.Context, s *agentcore.Snapshot, settings domain.LlmSettingsSnapshotPayload, state domain.AgentState) (*Replay, error) {
	r := &Replay{target: step{Snapshot: *s}}
	t := &r.target
	t.Settings, t.SettingsAt, t.State = settings, 0, state
	if _, err := t.bind(ctx, settings.Model); err != nil {
		return nil, err
	}
	if err := t.loadPrefix(ctx, s.Settings.Cwd, true); err != nil {
		return nil, err
	}
	req := t.streamRequest(nil, "")
	if err := client.EnforceStreamModelCapabilities(t.profile.Protocol, t.profile.Model, &req); err != nil {
		return nil, err
	}
	return r, nil
}

// CanContinue uses the same origin and exact suffix checks as inference.
func (r *Replay) CanContinue(ctx context.Context) (bool, error) {
	s := &r.target
	id := s.continuationID()
	if id == "" {
		return false, nil
	}
	w, err := s.restoreWindow(ctx, id, nil)
	if errors.Is(err, errFullReplay) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return s.checkSwitchWindow(w) == nil, nil
}

// Checkpoint returns a zero CommitInput when no history boundary is needed.
// A retention retry reuses the resolved history and adds only new progress.
func (r *Replay) Checkpoint(ctx context.Context, retainProgress bool, delta []domain.CommitRecord) (store.CommitInput, error) {
	s := &r.target
	if err := s.loadHistory(ctx, &r.history); err != nil {
		return store.CommitInput{}, err
	}
	r.history.records = append(r.history.records, delta...)
	if len(r.history.records) == 0 {
		return store.CommitInput{}, nil
	}
	media := r.history.media
	media.origin = s.replayOrigin()
	return s.projectCheckpoint(r.history.records, &media, retainProgress)
}

// A switch checkpoint has no provider request log. Only native items need
// provenance; ordinary text stays usable even if the endpoint changes again.
func (s *step) replayOrigin() string {
	if s.profile.EndpointDigest == "" {
		return ""
	}
	return fmt.Sprintf("%s/%s/%q/%q", s.Settings.ProviderID, s.Settings.Protocol, s.Settings.Model, s.profile.EndpointDigest)
}

func nativeItem(item llm.InputItem) bool {
	if msg, ok := item.(llm.MessageItem); ok {
		return msg.Signature != "" || msg.ID != ""
	}
	return true
}

func (s *step) projectCheckpoint(records []domain.CommitRecord, media *mediaKeys, retainProgress bool) (store.CommitInput, error) {
	if _, unknown := s.Checkpoint.Payload.(domain.RawPayload); unknown {
		return store.CommitInput{}, apperr.New(apperr.KindPrecondition, public.CodeInvalidPayload, "cannot switch from an unknown history checkpoint")
	}
	input := replayInput{records: records}
	w, err := s.assemble(input, false, media)
	if err != nil {
		return store.CommitInput{}, err
	}
	if w.lostCheckpoint {
		return store.CommitInput{}, apperr.New(apperr.KindPrecondition, public.CodeInvalidPayload, "cannot replay the history checkpoint on the target model")
	}
	notes := slices.ContainsFunc(records, func(r domain.CommitRecord) bool {
		return domain.IsRetainedNoSteerEvent(r.Payload)
	})
	// A portable projection of older records can already be part of the
	// measured request. Do not hide its log behind a redundant checkpoint.
	_, measured := s.validUsageBase(w)
	if (!w.repaired || measured) && (!retainProgress || !notes) && s.checkSwitchWindow(w) == nil {
		return store.CommitInput{}, nil
	}
	// Preserve non-steering progress in its original position when replacing
	// the window, without ever treating it as unanswered input.
	if notes {
		media.byIndex = nil
		w, err = s.assemble(input, true, media)
		if err != nil {
			return store.CommitInput{}, err
		}
	}
	payload, err := s.rewriteWindow(&w, media)
	return store.CommitInput{Payload: payload}, err
}

func (s *step) rewriteWindow(w *replayWindow, media *mediaKeys) (domain.CommitPayload, error) {
	if err := w.rewriteItems(media, false, s.repairItem); err != nil {
		return nil, err
	}
	before := len(w.items)
	if rejection := s.checkSwitchWindow(*w); rejection != nil {
		if err := w.rewriteItems(media, true, w.pruneProcessedTool); err != nil {
			return nil, err
		}
		// Only removing consumed exchanges invalidates the measured prefix.
		if len(w.items) == before {
			return nil, rejection
		}
		w.responseIndex = 0
		if err := s.checkSwitchWindow(*w); err != nil {
			return nil, err
		}
	}
	if len(w.items) == 0 {
		return nil, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "no replayable history remains for the target model")
	}
	tail, err := encodeTail(*w, 0, media)
	if err != nil {
		return nil, err
	}
	// The legacy prune format has no marker for an existing summary.
	if len(w.items) < before && w.compacted == 0 {
		return domain.CompactionSwitchPrunePayload{Protocol: s.Settings.Protocol, Items: tail.items, PendingSuffix: tail.PendingSuffix}, nil
	}
	return domain.CompactionSwitchRepairPayload{
		Protocol: s.Settings.Protocol, Items: tail.items, PendingSuffix: tail.PendingSuffix, HasSummary: w.compacted != 0,
	}, nil
}

func (w *replayWindow) pruneProcessedTool(i int, item llm.InputItem) llm.InputItem {
	if i >= w.compactable() {
		return item
	}
	if _, portable := w.portableTools[i]; portable {
		return nil
	}
	switch item.(type) {
	case llm.ToolCallItem, llm.ToolResultItem:
		return nil
	default:
		return item
	}
}

func (s *step) checkSwitchWindow(w replayWindow) error {
	if checkReplay(w.items, s.Settings, s.profile.Capabilities) != nil || !s.acceptsInput(w.items) {
		return apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "target model cannot replay the retained input")
	}
	fits, err := s.fitsWindow(s.withResumePrompt(w))
	if err != nil {
		return err
	}
	if !fits {
		return apperr.New(apperr.KindPrecondition, llm.CodeContextWindowExceeded, "retained input exceeds the target model context window")
	}
	return nil
}

func (s *step) acceptsInput(items []llm.InputItem) bool {
	model := s.profile.Model
	req := s.streamRequest(items, "")
	if client.EnforceStreamModelCapabilities(s.profile.Protocol, model, &req) != nil {
		return false
	}
	for _, item := range items {
		switch item.(type) {
		case llm.ReasoningItem:
			if model.SupportsReasoning != nil && !*model.SupportsReasoning {
				return false
			}
		case llm.ToolCallItem, llm.ToolResultItem:
			if model.SupportsTools != nil && !*model.SupportsTools {
				return false
			}
		}
	}
	return true
}

func (s *step) repairItem(_ int, item llm.InputItem) llm.InputItem {
	caps := s.profile.Capabilities
	if s.Settings.Protocol.IsResponses() {
		item = portableResponsesItem(item, caps)
	}
	switch v := item.(type) {
	case llm.ReasoningItem:
		if supported := s.profile.Model.SupportsReasoning; supported != nil && !*supported {
			return nil
		}
		if checkReasoning(v, s.Settings.Protocol, caps) != nil {
			if v.Text == "" {
				return nil
			}
			return llm.ReasoningItem{Text: v.Text}
		}
	case llm.MessageItem:
		if checkPartSignature(v.Signature, s.Settings.Protocol) != nil {
			if v.Text == "" && len(v.Parts) == 0 {
				return nil
			}
			v.Signature = ""
			return v
		}
	case llm.ToolCallItem:
		if checkPartSignature(v.Signature, s.Settings.Protocol) != nil {
			v.Signature = ""
			return v
		}
	case llm.UnknownItem:
		if v.Protocol != s.Settings.Protocol {
			return nil
		}
	}
	return item
}

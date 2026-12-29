package llmprovider

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/client"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// Replay evaluates a proposed target without dispatching or saving settings.
type Replay struct {
	target  step
	history windowHistory
}

// BindReplay freezes the proposed lifecycle decision and actual model profile.
func BindReplay(ctx context.Context, s *agentcore.Snapshot, settings domain.LlmSettingsSnapshotPayload, state domain.AgentState) (*Replay, error) {
	r := &Replay{target: step{Snapshot: *s}}
	t := &r.target
	t.Settings, t.SettingsAt, t.State = settings, 0, state
	if _, err := t.bind(ctx); err != nil {
		return nil, err
	}
	if err := t.loadPrefix(ctx, s.Settings.Cwd); err != nil {
		return nil, err
	}
	req := t.streamRequest(nil, "")
	if err := client.EnforceStreamModelCapabilities(t.profile.Protocol, t.profile.Model, &req); err != nil {
		return nil, err
	}
	return r, nil
}

// CanContinue requires both a valid delta and a complete local fallback.
func (r *Replay) CanContinue(ctx context.Context) (bool, error) {
	s := &r.target
	id := s.continuationID()
	if id == "" {
		return false, nil
	}
	w, err := s.restoreWindow(ctx, id)
	if errors.Is(err, errFullReplay) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	usable := s.checkSwitchWindow(w) == nil
	if !usable {
		return false, nil
	}
	point, err := r.Checkpoint(ctx, false, nil, s.Session.HeadCommitIndex)
	return err == nil && point.Payload == nil, err
}

// Checkpoint returns no point only when ordinary replay preserves all work.
func (r *Replay) Checkpoint(ctx context.Context, retainProgress bool, delta []domain.CommitRecord, head int64) (store.CommitInput, error) {
	s := &r.target
	if _, unknown := s.Checkpoint.Payload.(domain.RawPayload); unknown {
		return store.CommitInput{}, apperr.New(apperr.KindPrecondition, public.CodeInvalidPayload, "cannot switch from an unknown history checkpoint")
	}
	if isLostLegacyCheckpoint(s.Checkpoint.Payload) {
		return store.CommitInput{}, apperr.New(apperr.KindPrecondition, public.CodeInvalidPayload, "cannot replay the history checkpoint on the target model")
	}
	if err := s.loadHistory(ctx, &r.history); err != nil {
		return store.CommitInput{}, err
	}
	s.Session.HeadCommitIndex = head
	r.history.records = append(r.history.records, delta...)
	rows := r.history.records
	if len(rows) == 0 {
		return store.CommitInput{}, nil
	}
	s.markACP(rows, r.history.startProtocol, retainProgress)
	var replayErr error
	if !retainProgress {
		replayErr = s.checkReplayRecords(ctx, rows)
		if replayErr == nil {
			return store.CommitInput{}, nil
		}
		if ae, ok := errors.AsType[*apperr.Error](replayErr); !ok || ae.Kind != apperr.KindPrecondition {
			return store.CommitInput{}, replayErr
		}
	}
	plan, err := s.planTrim(ctx, rows)
	if err != nil {
		return store.CommitInput{}, err
	}
	return s.switchPoint(ctx, rows, plan, retainProgress, replayErr)
}

func (s *step) switchPoint(ctx context.Context, rows []domain.CommitRecord, plan trimPlan, retainProgress bool, replayErr error) (store.CommitInput, error) {
	if !plan.hasBusiness {
		if retainProgress {
			return store.CommitInput{}, s.checkReplayRecords(ctx, rows)
		}
		return store.CommitInput{}, replayErr
	}
	if plan.point.ThroughCommitIndex <= 0 {
		return store.CommitInput{}, errNoCompactableHistory
	}
	point, err := s.fitReplacement(ctx, &plan, replaceRule{})
	if err != nil {
		return store.CommitInput{}, err
	}
	return store.CommitInput{Payload: point}, nil
}

func isLostLegacyCheckpoint(payload domain.CommitPayload) bool {
	p, ok := payload.(domain.CompactionHandoffPayload)
	return ok && p.Prefix == nil && strings.TrimSpace(p.Summary) == "" && len(p.RetainedItems) == 0
}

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

func (s *step) projectSwitch(rows []domain.CommitRecord) (replayWindow, mediaKeys, error) {
	w, media, err := s.assembleWindow(replayInput{records: rows})
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok {
			return replayWindow{}, mediaKeys{}, ae
		}
		return replayWindow{}, mediaKeys{}, apperr.Wrap(err, apperr.KindPrecondition, public.CodeInvalidInput, "target model cannot replay the active input")
	}
	if w.lostCheckpoint {
		return replayWindow{}, mediaKeys{}, apperr.New(apperr.KindPrecondition, public.CodeInvalidPayload, "cannot replay the history checkpoint on the target model")
	}
	w = s.withResumePrompt(w)
	if err = s.checkSwitchInput(w.items); err != nil {
		return replayWindow{}, mediaKeys{}, err
	}
	return w, media, nil
}

func (s *step) finalizeSwitch(ctx context.Context, w *replayWindow, media *mediaKeys) error {
	if len(media.byIndex) == 0 {
		return nil
	}
	if err := s.resolveMedia(ctx, w, media); err != nil {
		return err
	}
	return s.checkSwitchInput(w.items)
}

func (s *step) checkReplayRecords(ctx context.Context, rows []domain.CommitRecord) error {
	w, media, err := s.projectSwitch(rows)
	if err != nil {
		return err
	}
	// Do not issue URLs for a window we already know must be replaced.
	if err = s.checkWindowBudget(w); err != nil {
		return err
	}
	return s.finalizeSwitch(ctx, &w, &media)
}

func (s *step) checkSwitchInput(items []llm.InputItem) error {
	if checkReplay(items, s.Settings, s.profile.Capabilities) != nil || !s.acceptsInput(items) {
		return apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "target model cannot replay the retained input")
	}
	return nil
}

func (s *step) checkWindowBudget(w replayWindow) error {
	fits, err := s.fitsWindow(w)
	if err != nil {
		return err
	}
	if !fits {
		return apperr.New(apperr.KindPrecondition, llm.CodeContextWindowExceeded, "retained input exceeds the target model context window")
	}
	return nil
}

func (s *step) checkSwitchWindow(w replayWindow) error {
	w = s.withResumePrompt(w)
	if err := s.checkSwitchInput(w.items); err != nil {
		return err
	}
	return s.checkWindowBudget(w)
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

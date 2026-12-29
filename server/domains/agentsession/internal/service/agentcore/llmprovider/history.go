package llmprovider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var errFullReplay = errors.New("continuation no longer covers the model output")

// The frozen records never contain URLs issued for this request.
type windowHistory struct {
	records       []domain.CommitRecord
	startProtocol llm.Protocol
}

type replayInput struct {
	records        []domain.CommitRecord
	manifest       []domain.PendingToolCall
	continuationID string
}

func (s *step) matchesEndpoint(digest string) bool {
	return digest != "" && digest == s.profile.EndpointDigest
}

func (s *step) matchesOrigin(log domain.ProviderRequestLogPayload) bool {
	return s.matchesEndpoint(log.EndpointDigest) && log.ProviderID == s.Settings.ProviderID &&
		log.Protocol == s.Settings.Protocol && log.Model == s.Settings.Model
}

func (s *step) matchesGroup(group []domain.CommitRecord) bool {
	if len(group) == 0 || group[0].CommitIndex <= s.portableThrough {
		return false
	}
	for _, r := range group {
		if r.CommitIndex != group[0].CommitIndex {
			break
		}
		if log, ok := r.Payload.(domain.ProviderRequestLogPayload); ok {
			return s.matchesOrigin(log)
		}
	}
	return false
}

// A later continuation or invalidation does not restore rejected ciphertext.
func rejectedPrefix(rows []domain.CommitRecord) int64 {
	var through int64
	for _, row := range rows {
		if invalid, ok := row.Payload.(domain.ContinuationInvalidPayload); ok {
			through = max(through, min(invalid.PortableThrough, row.CommitIndex-1))
		}
	}
	return through
}

func (s *step) fromCheckpoint(ctx context.Context, reader db.Reader, rows []domain.CommitRecord) ([]domain.CommitRecord, error) {
	cp := s.Checkpoint
	if cp.CommitIndex == 0 {
		return rows, nil
	}
	start := slices.IndexFunc(rows, func(r domain.CommitRecord) bool { return r.Pos() == cp.Pos() })
	if start < 0 {
		return nil, errors.New("session history missing its compaction point")
	}
	// Keep the sibling log even when its part precedes the checkpoint.
	for _, r := range rows[:start] {
		if _, ok := r.Payload.(domain.ProviderRequestLogPayload); ok {
			prefix := rows[:start]
			copy(prefix[len(prefix)-1:], []domain.CommitRecord{r})
			start--
			break
		}
	}
	rows = rows[start:]
	p, ok := cp.Payload.(domain.CompactionSummaryPayload)
	if !ok || len(p.RetainedItems) == 0 {
		return rows, nil
	}
	return rows, s.restoreSummaryOrigin(ctx, reader, rows, p)
}

func (s *step) restoreSummaryOrigin(ctx context.Context, reader db.Reader, rows []domain.CommitRecord, p domain.CompactionSummaryPayload) error {
	// Only legacy native items need the model at the checkpoint. The
	// sibling log bills the summarizer, not the retained conversation.
	cfg := s.Settings
	if s.SettingsAt == 0 || s.SettingsAt > s.Checkpoint.CommitIndex {
		if !slices.ContainsFunc(p.RetainedItems, needsCheckpointOrigin) {
			return nil
		}
		rec, err := s.LatestInSnapshot(ctx, reader, domain.CommitTypeSnapshotLlmSettings, s.Checkpoint.CommitIndex)
		if err != nil {
			return err
		}
		cfg, _ = rec.Payload.(domain.LlmSettingsSnapshotPayload)
	}
	for i, r := range rows {
		if r.CommitIndex != s.Checkpoint.CommitIndex {
			break
		}
		if log, ok := r.Payload.(domain.ProviderRequestLogPayload); ok {
			log.Model = cfg.Model
			if log.ProviderID != cfg.ProviderID || log.Protocol != cfg.Protocol {
				log.EndpointDigest = ""
			}
			rows[i].Payload = log
			break
		}
	}
	return nil
}

func needsCheckpointOrigin(raw jsontext.Value) bool {
	ref, err := domain.DecodeRetained(raw)
	return err == nil && ref.Origin == "" && nativeItem(ref.Item)
}

func (s *step) loadHistory(ctx context.Context, history *windowHistory) error {
	if history.records != nil {
		return nil
	}
	input, previous, err := s.readWindow(ctx, "")
	if err != nil {
		return err
	}
	history.records = input.records
	history.startProtocol = previous
	return nil
}

func (s *step) readWindow(ctx context.Context, id string) (replayInput, llm.Protocol, error) {
	boundary := s.Checkpoint.Pos()
	if id != "" {
		boundary = s.Continuation.Pos()
	} else if cached, ok := s.Owner.CachedHistory(s.Session.HeadCommitIndex, boundary); ok {
		s.portableThrough = max(s.portableThrough, rejectedPrefix(cached))
		s.markACP(cached, "", false)
		return replayInput{records: cached}, "", nil
	}
	var input replayInput
	var previous llm.Protocol
	err := db.WithinTenantReadOpts(ctx, s.Owner.Tx, s.Session.TenantID, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, reader db.Reader) error {
		if err := s.Owner.Store.VerifyRevertClock(ctx, reader, s.Session.TenantID, s.Session.ID, s.Session.RevertClock); err != nil {
			return err
		}
		rows, err := s.ReadRangeInSnapshot(ctx, reader, max(boundary.CommitIndex-1, 0), s.Session.HeadCommitIndex)
		if err != nil {
			return err
		}
		s.portableThrough = max(s.portableThrough, rejectedPrefix(rows))
		if id == "" {
			previous, err = s.previousProtocol(ctx, reader, rows)
			if err != nil {
				return err
			}
			input.records, err = s.fromCheckpoint(ctx, reader, rows)
			return err
		}
		if !s.matchesGroup(rows) {
			return errFullReplay
		}
		s.recordUnmeteredOutput(rows)
		input, err = continuationInput(rows, boundary, id)
		return err
	})
	if err != nil {
		return replayInput{}, "", err
	}
	if id == "" {
		s.markACP(input.records, previous, false)
		s.Owner.SeedFromHistoryRead(s.Snapshot, input.records)
	}
	return input, previous, nil
}

// Settings before the checkpoint are not part of the replay slice. Keep their
// protocol even when the next transition is only proposed, not yet committed.
func (s *step) previousProtocol(ctx context.Context, reader db.Reader, rows []domain.CommitRecord) (llm.Protocol, error) {
	if s.Checkpoint.CommitIndex == 0 {
		return "", nil
	}
	var previous llm.Protocol
	for _, r := range rows {
		if r.Pos().After(s.Checkpoint.Pos()) {
			break
		}
		if cfg, ok := r.Payload.(domain.LlmSettingsSnapshotPayload); ok {
			previous = cfg.Protocol
		}
	}
	if previous != "" || s.Checkpoint.CommitIndex == 1 {
		return previous, nil
	}
	prior, err := s.LatestInSnapshot(ctx, reader, domain.CommitTypeSnapshotLlmSettings, s.Checkpoint.CommitIndex-1)
	if err != nil {
		return "", err
	}
	settings, _ := prior.Payload.(domain.LlmSettingsSnapshotPayload)
	return settings.Protocol, nil
}

// Only a transition to HTTP exposes progress from the preceding device segment.
func (s *step) markACP(rows []domain.CommitRecord, previous llm.Protocol, proposed bool) {
	s.acpProgress = nil
	start := 0
	for i, row := range rows {
		cfg, ok := row.Payload.(domain.LlmSettingsSnapshotPayload)
		if !ok {
			continue
		}
		if previous == llm.ProtocolACP && cfg.Protocol != llm.ProtocolACP {
			s.markProgressRange(rows[start:i])
		}
		if cfg.Protocol != llm.ProtocolACP || previous != llm.ProtocolACP {
			start = i + 1
		}
		previous = cfg.Protocol
	}
	if proposed && previous == llm.ProtocolACP {
		s.markProgressRange(rows[start:])
	}
}

func (s *step) markProgressRange(rows []domain.CommitRecord) {
	for _, row := range rows {
		if domain.IsRetainedNoSteerEvent(row.Payload) {
			if s.acpProgress == nil {
				s.acpProgress = make(map[public.CommitPos]bool)
			}
			s.acpProgress[row.Pos()] = true
		}
	}
}

// Keep only the first tool call manifest from before the continuation in its
// commit group, ordered using the group's model output count, plus every record
// strictly after the continuation position. Any later model output, unmatched
// tool batch, or invalid manifest shape forces a full replay.
func continuationInput(records []domain.CommitRecord, boundary public.CommitPos, id string) (replayInput, error) {
	cut := slices.IndexFunc(records, func(r domain.CommitRecord) bool { return r.Pos() == boundary })
	if cut < 0 {
		return replayInput{}, errFullReplay
	}
	var calls []domain.PendingToolCall
	var outputs domain.BatchOutputs
	for _, r := range records[:cut] {
		if r.CommitIndex != boundary.CommitIndex {
			continue
		}
		outputs.Add(r.Payload, len(calls) != 0)
		if p, ok := r.Payload.(domain.PendingToolsSnapshotPayload); ok && len(calls) == 0 {
			calls = p.Calls
		}
	}
	input := replayInput{records: records[cut+1:], continuationID: id}
	for _, r := range input.records {
		if domain.IsModelOutput(r.Payload) || (len(calls) == 0 && hasPendingCalls(r.Payload)) {
			return replayInput{}, errFullReplay
		}
	}
	if len(calls) != 0 {
		ordered, err := orderedManifest(calls, outputs.Count)
		if err != nil {
			return replayInput{}, errFullReplay
		}
		input.manifest = ordered
	}
	return input, nil
}

func hasPendingCalls(payload domain.CommitPayload) bool {
	p, ok := payload.(domain.PendingToolsSnapshotPayload)
	return ok && len(p.Calls) != 0
}

func (s *step) assembleWindow(input replayInput) (replayWindow, mediaKeys, error) {
	if input.continuationID == "" {
		s.recordUnmeteredOutput(input.records)
	}
	var media mediaKeys
	w, err := s.assemble(input, false, &media)
	if err != nil {
		return replayWindow{}, mediaKeys{}, err
	}
	return w, media, nil
}

func (s *step) finishWindow(ctx context.Context, w replayWindow, media *mediaKeys) (replayWindow, error) {
	if err := checkReplay(w.items, s.Settings, s.profile.Capabilities); err != nil {
		return replayWindow{}, err
	}
	// Keep the original projection for the same cost comparison on rejection.
	// mapMedia copies individual parts; only the item slice is shared here.
	if len(media.byIndex) != 0 {
		w.items = slices.Clone(w.items)
	}
	if err := s.resolveMedia(ctx, &w, media); err != nil {
		return replayWindow{}, err
	}
	return w, nil
}

func (s *step) projectResolved(ctx context.Context, input replayInput) (replayWindow, error) {
	w, media, err := s.assembleWindow(input)
	if err != nil {
		return replayWindow{}, err
	}
	return s.finishWindow(ctx, w, &media)
}

// Resolve only the final projection. mapMedia copies parts before replacing URLs.
func (s *step) resolveMedia(ctx context.Context, w *replayWindow, media *mediaKeys) error {
	if len(media.byIndex) == 0 {
		return nil
	}
	unique := make(map[string]struct{})
	for i, refs := range media.byIndex {
		if i < 0 || i >= len(w.items) {
			return errors.New("invalid projected media position")
		}
		for _, key := range refs {
			unique[key] = struct{}{}
		}
	}
	urls, err := s.mediaURLs(ctx, slices.Sorted(maps.Keys(unique)))
	if err != nil {
		return err
	}
	for i, refs := range media.byIndex {
		seen := 0
		w.items[i], err = mapMedia(w.items[i], func(part int, url string) (string, error) {
			if key, ok := refs[part]; ok {
				seen++
				return urls[key], nil
			}
			return url, nil
		})
		if err != nil {
			return err
		}
		if seen != len(refs) {
			return errors.New("unmatched projected media reference")
		}
		if i < w.prefixEnd {
			w.items[i] = s.downgradeHistoryItem(w.items[i])
			continue
		}
		if err = checkReplayItem(w.items[i], s.Settings.Protocol, s.profile.Capabilities); err != nil {
			return apperr.Wrap(fmt.Errorf("replay item %d: %w", i, err), apperr.KindPrecondition, public.CodeInvalidInput, "target model cannot replay the resolved media item")
		}
	}
	return nil
}

func (s *step) downgradeHistoryItem(item llm.InputItem) llm.InputItem {
	msg, ok := item.(llm.MessageItem)
	if !ok || len(msg.Parts) == 0 {
		return item
	}
	var out []llm.ContentPart
	for i, part := range msg.Parts {
		kind := omittedHistoryMediaKind(part, s.Settings.Protocol, s.profile.Model.SupportsVision, false)
		if kind == "" {
			continue
		}
		if out == nil {
			out = slices.Clone(msg.Parts)
		}
		out[i] = omittedMediaPart(kind)
	}
	if out != nil {
		msg.Parts = out
	}
	return msg
}

func (s *step) mediaURLs(ctx context.Context, keys []string) (map[string]string, error) {
	if s.Owner.Spec.ResolveMedia == nil {
		return nil, errors.New("history contains stored media but no media resolver is configured")
	}
	urls, err := s.Owner.Spec.ResolveMedia(ctx, s.Session.TenantID, keys)
	if err != nil {
		return nil, fmt.Errorf("resolve session media: %w", err)
	}
	for _, key := range keys {
		url := urls[key]
		if strings.TrimSpace(url) == "" {
			return nil, errors.New("media resolver did not return a URL for every storage key")
		}
	}
	return urls, nil
}

func prefixDigest(prompt string, tools []llm.ToolDefinition) string {
	// Lengths separate arbitrary instructions and tool schemas from adjacent fields.
	h := sha256.New()
	write := func(text string) {
		h.Write(fmt.Appendf(nil, "%d:", len(text)))
		h.Write([]byte(text))
	}
	write(prompt)
	for _, tool := range tools {
		write(tool.Name)
		write(tool.Description)
		write(string(tool.Parameters))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *step) supportsContinuation() bool {
	return s.profile.Protocol == llm.ProtocolGeminiInteractions && s.profile.EndpointDigest != "" &&
		s.profile.Stateful && s.profile.Capabilities.SupportsContinuation
}

func (s *step) continuationID() string {
	p, ok := s.Continuation.Payload.(domain.ContinuationGeminiPayload)
	if !ok || !s.supportsContinuation() || !s.HasContinuation() ||
		p.ProviderID != s.Settings.ProviderID || p.Model != s.Settings.Model || p.PrefixDigest != s.digest {
		return ""
	}
	return p.InteractionID
}

func (s *step) nextContinuation(id string) domain.CommitPayload {
	if s.supportsContinuation() && strings.TrimSpace(id) != "" {
		return domain.ContinuationGeminiPayload{
			ProviderID: s.Settings.ProviderID, Model: s.Settings.Model,
			InteractionID: id, PrefixDigest: s.digest,
		}
	}
	// An explicit rejection has already invalidated the previous continuation.
	if s.HasContinuation() {
		return domain.ContinuationInvalidPayload{Reason: "no successor continuation"}
	}
	return nil
}

func (s *step) prepareInput(ctx context.Context, id string, history *windowHistory) (replayWindow, mediaKeys, error) {
	var input replayInput
	var err error
	if id != "" || s.profile.Compaction.Mode == llm.CompactionStrategyDisabled {
		input, _, err = s.readWindow(ctx, id)
	} else if err = s.loadHistory(ctx, history); err == nil {
		input = replayInput{records: history.records}
	}
	if err != nil {
		return replayWindow{}, mediaKeys{}, err
	}
	w, media, err := s.assembleWindow(input)
	if err != nil {
		return replayWindow{}, mediaKeys{}, err
	}
	return s.withResumePrompt(w), media, nil
}

func (s *step) withResumePrompt(window replayWindow) replayWindow {
	// A continuation can already cover all assistant output, leaving no
	// incremental input even without an explicit Resume commit.
	if n := len(window.items); n != 0 {
		last, _ := window.items[n-1].(llm.MessageItem)
		needsInput := n == window.compacted || last.Role == llm.RoleDeveloper || (s.Settings.Protocol == llm.ProtocolMessages && startsWithAssistant(window.items[n-1]))
		if !needsInput && (s.State.Stage != domain.StateStageResuming || window.pending() > 0) {
			return window
		}
	}
	text := "Continue the current task from where you left off."
	switch s.State.ResumeReason {
	case domain.ResumeReasonRecovery:
		text = "Resume the interrupted task from the last recorded progress. Do not repeat completed actions."
	case domain.ResumeReasonHandoff:
		text = "Continue the current task without repeating completed actions."
	case domain.ResumeReasonUserRequest:
		text = "Please continue the previous task."
	}
	window.items = append(slices.Clip(window.items), llm.MessageItem{Role: llm.RoleUser, Text: text})
	return window
}

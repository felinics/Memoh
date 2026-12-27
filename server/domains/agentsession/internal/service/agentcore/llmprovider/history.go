package llmprovider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var errFullReplay = errors.New("continuation no longer covers the model output")

// The full history belongs to one fixed head. Only compaction projects
// non-steering progress and maps source media keys to retained positions.
type windowHistory struct {
	records []domain.CommitRecord
	media   mediaKeys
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
	var ref retainedMedia
	if err := json.Unmarshal(raw, &ref); err != nil || ref.Origin != "" {
		return false
	}
	if len(ref.Item) != 0 {
		raw = ref.Item
	}
	item, err := domain.DecodeRetainedItem(raw)
	return err == nil && nativeItem(item)
}

func (s *step) loadHistory(ctx context.Context, history *windowHistory) error {
	if history.records != nil {
		return nil
	}
	input, err := s.readHistory(ctx, "", &history.media)
	if err != nil {
		return err
	}
	history.records = input.records
	return nil
}

func (s *step) readHistory(ctx context.Context, id string, media *mediaKeys) (replayInput, error) {
	boundary := s.Checkpoint.Pos()
	if id != "" {
		boundary = s.Continuation.Pos()
	} else if cached, ok := s.Owner.CachedHistory(s.Session.HeadCommitIndex, boundary); ok {
		if s.Settings.Protocol == llm.ProtocolResponses {
			s.portableThrough = rejectedPrefix(cached)
		}
		if err := s.resolveMedia(ctx, cached, media); err != nil {
			return replayInput{}, err
		}
		return replayInput{records: cached}, nil
	}
	var input replayInput
	err := db.WithinTenantReadOpts(ctx, s.Owner.Tx, s.Session.TenantID, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, reader db.Reader) error {
		if err := s.Owner.Store.VerifyRevertClock(ctx, reader, s.Session.TenantID, s.Session.ID, s.Session.RevertClock); err != nil {
			return err
		}
		rows, err := s.ReadRangeInSnapshot(ctx, reader, max(boundary.CommitIndex-1, 0), s.Session.HeadCommitIndex)
		if err != nil {
			return err
		}
		if s.Settings.Protocol == llm.ProtocolResponses {
			s.portableThrough = rejectedPrefix(rows)
		}
		if id == "" {
			input.records, err = s.fromCheckpoint(ctx, reader, rows)
			return err
		}
		if !s.matchesGroup(rows) {
			return errFullReplay
		}
		input, err = continuationSuffix(rows, boundary, id)
		return err
	})
	if err != nil {
		return replayInput{}, err
	}
	if id == "" {
		s.Owner.SeedFromHistoryRead(s.Snapshot, input.records)
	}
	if err := s.resolveMedia(ctx, input.records, media); err != nil {
		return replayInput{}, err
	}
	return input, nil
}

// Keep only the first tool call manifest from before the continuation in its
// commit group, ordered using the group's model output count, plus every record
// strictly after the continuation position. Any later model output, unmatched
// tool batch, or invalid manifest shape forces a full replay.
func continuationSuffix(records []domain.CommitRecord, boundary public.CommitPos, id string) (replayInput, error) {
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

func messageParts(payload domain.CommitPayload) []domain.MessagePart {
	switch p := payload.(type) {
	case domain.UserMessagePayload:
		return p.Parts
	case domain.ImEventPayload:
		return p.Parts
	case domain.CompletedToolPayload:
		return p.Result.Parts
	case domain.AssistantCommentaryPayload:
		return p.Parts
	case domain.AssistantFinalPayload:
		return p.Parts
	default:
		return nil
	}
}

// Only the freshly decoded window receives transient URLs, never stored history.
func (s *step) resolveMedia(ctx context.Context, records []domain.CommitRecord, media *mediaKeys) error {
	if len(records) == 0 {
		return nil
	}
	var retained []retainedMedia
	for _, record := range records {
		refs, err := storedMedia(record)
		if err != nil {
			return err
		}
		retained = append(retained, refs...)
	}
	keys, refs := mediaReferences(records, retained, media)
	if len(keys) == 0 {
		return nil
	}
	urls, err := s.mediaURLs(ctx, keys, media)
	if err != nil {
		return err
	}
	for key, parts := range refs {
		for _, part := range parts {
			part.URL = urls[key]
		}
	}
	for _, item := range retained {
		if err := item.restore(urls); err != nil {
			return err
		}
	}
	return nil
}

func mediaReferences(records []domain.CommitRecord, retained []retainedMedia, media *mediaKeys) ([]string, map[string][]*domain.MessagePart) {
	var keys []string
	refs := make(map[string][]*domain.MessagePart)
	add := func(key string) {
		if _, seen := refs[key]; !seen {
			keys = append(keys, key)
			refs[key] = nil
		}
	}
	for _, item := range retained {
		for partIdx, key := range item.Keys {
			add(key)
			if media != nil {
				media.recordSource(item.pos, item.item, partIdx, key)
			}
		}
	}
	for _, record := range records {
		parts := messageParts(record.Payload)
		partIdx := 0
		if _, isIM := record.Payload.(domain.ImEventPayload); isIM {
			// IM events prepend a synthesized header text part at index 0.
			partIdx = 1
		}
		for i := range parts {
			part := &parts[i]
			if part.Text != "" {
				partIdx++
			}
			if part.Type == domain.MessagePartTypeText {
				continue
			}
			if part.StorageKey != "" && strings.TrimSpace(part.URL) == "" {
				add(part.StorageKey)
				refs[part.StorageKey] = append(refs[part.StorageKey], part)
				if media != nil {
					media.recordSource(record.Pos(), 0, partIdx, part.StorageKey)
				}
			}
			partIdx++
		}
	}
	return keys, refs
}

func (s *step) mediaURLs(ctx context.Context, keys []string, media *mediaKeys) (map[string]string, error) {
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
		if media != nil {
			if media.urls == nil {
				media.urls = make(map[string]string, len(keys))
			}
			media.urls[key] = url
		}
	}
	return urls, nil
}

// Re-key media provenance from source commit coordinates to absolute window
// indices once replay projects the record into added.
func (m *mediaKeys) capture(r domain.CommitRecord, start int, added []llm.InputItem) error {
	if m == nil || len(m.bySource) == 0 {
		return nil
	}
	src := m.bySource[r.Pos()]
	if len(src) == 0 {
		return nil
	}
	for offset := range src {
		if offset < 0 || offset >= len(added) {
			return fmt.Errorf("media reference item %d out of range for commit %d:%d", offset, r.CommitIndex, r.PartIndex)
		}
		if err := m.captureItem(r.Pos(), offset, start+offset, added[offset], nil); err != nil {
			return err
		}
	}
	return nil
}

func (m *mediaKeys) captureItem(pos public.CommitPos, srcItem, dstItem int, item llm.InputItem, partMap map[int]int) error {
	if m == nil || len(m.bySource) == 0 {
		return nil
	}
	partKeys := m.bySource[pos][srcItem]
	if len(partKeys) == 0 {
		return nil
	}
	if item == nil {
		return fmt.Errorf("dropped retained item %d had unresolved media reference", srcItem)
	}
	mappedKeys := partKeys
	if partMap != nil {
		mappedKeys = make(map[int]string, len(partKeys))
		for oldIdx, key := range partKeys {
			newIdx, ok := partMap[oldIdx]
			if !ok {
				return fmt.Errorf("dropped media reference at commit %d:%d item %d part %d", pos.CommitIndex, pos.PartIndex, srcItem, oldIdx)
			}
			mappedKeys[newIdx] = key
		}
	}
	visited := 0
	if _, err := mapMedia(item, func(partIdx int, url string) (string, error) {
		key, ok := mappedKeys[partIdx]
		if !ok {
			return url, nil
		}
		visited++
		if m.urls[key] != "" && url != m.urls[key] {
			return "", fmt.Errorf("media reference mismatch at commit %d:%d item %d part %d", pos.CommitIndex, pos.PartIndex, srcItem, partIdx)
		}
		return url, nil
	}); err != nil {
		return err
	}
	if visited != len(mappedKeys) {
		return fmt.Errorf("unmatched media reference at commit %d:%d item %d", pos.CommitIndex, pos.PartIndex, srcItem)
	}
	if m.byIndex == nil {
		m.byIndex = make(map[int]map[int]string)
	}
	dst := m.byIndex[dstItem]
	if dst == nil {
		dst = make(map[int]string, len(mappedKeys))
		m.byIndex[dstItem] = dst
	}
	maps.Copy(dst, mappedKeys)
	return nil
}

func (s *step) prefixDigest() string {
	// Lengths separate arbitrary instructions and tool schemas from adjacent fields.
	h := sha256.New()
	write := func(text string) {
		h.Write(fmt.Appendf(nil, "%d:", len(text)))
		h.Write([]byte(text))
	}
	write(s.prompt)
	if cwd := s.Settings.Cwd; cwd != nil {
		write(cwd.EnvironmentID)
		write(cwd.Path)
	}
	for _, tool := range s.Owner.Spec.Tools {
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

func (s *step) requestInput(ctx context.Context, history *windowHistory) (replayWindow, error) {
	id := s.continuationID()
	window, err := s.inferenceInput(ctx, id, history)
	if id != "" && errors.Is(err, errFullReplay) {
		return s.inferenceInput(ctx, "", history)
	}
	return window, err
}

func (s *step) inferenceInput(ctx context.Context, id string, history *windowHistory) (replayWindow, error) {
	var window replayWindow
	var err error
	if id != "" || s.profile.Compaction.Mode == llm.CompactionStrategyDisabled {
		window, err = s.restoreWindow(ctx, id, nil)
	} else if err = s.loadHistory(ctx, history); err == nil {
		window, err = s.projectWindow(replayInput{records: history.records}, nil)
	}
	if err != nil {
		return replayWindow{}, err
	}
	return s.withResumePrompt(window), nil
}

func (s *step) withResumePrompt(window replayWindow) replayWindow {
	// A continuation can already cover all assistant output, leaving no
	// incremental input even without an explicit Resume commit.
	_, handoff := s.Checkpoint.Payload.(domain.CompactionHandoffPayload)
	if len(window.items) != 0 && (s.State.Stage != domain.StateStageResuming || window.pending() > 0 || (handoff && window.responseIndex == 0)) {
		return window
	}
	text := "Continue the current task from where you left off."
	switch s.State.ResumeReason {
	case domain.ResumeReasonRecovery:
		text = "Resume the interrupted task from the last recorded progress. Do not repeat completed actions."
	case domain.ResumeReasonHandoff:
		text = "Use the memoh CLI to read earlier session history as needed, then continue the task."
	case domain.ResumeReasonUserRequest:
		text = "Please continue the previous task."
	}
	window.items = append(slices.Clip(window.items), llm.MessageItem{Role: llm.RoleUser, Text: text})
	return window
}

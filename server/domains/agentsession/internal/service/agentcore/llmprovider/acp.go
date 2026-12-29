package llmprovider

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/acp"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type acpStreamCollector struct {
	start       time.Time
	headIdx     int64
	onDelta     domain.DeltaHandler
	mu          sync.Mutex
	textBuf     strings.Builder
	reasonBuf   strings.Builder
	toolNotes   []string
	firstDelta  time.Duration
	hasFirst    bool
	latestUsage acp.PromptUsage
}

func (r *Provider) tryRequestACP(ctx context.Context, onDelta domain.DeltaHandler) (bool, int64, error) {
	current, fromCache, err := r.ReadSnapshotCached(ctx, true)
	if err != nil {
		return true, 0, err
	}
	if current.Settings.Protocol != llm.ProtocolACP {
		return false, 0, nil
	}
	if !current.State.CanRequestLLM() {
		if fromCache {
			r.InvalidateCache()
			fresh, freshErr := r.ReadSnapshot(ctx, true)
			if freshErr != nil {
				return true, 0, freshErr
			}
			current = fresh
		}
		if !current.State.CanRequestLLM() {
			return true, 0, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "provider operation is not allowed at this execution position")
		}
	}
	if r.Spec.ACPBridge == nil {
		return true, 0, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "no ACP bridge configured for this provider")
	}
	idx, err := r.executeACP(ctx, current, onDelta)
	return true, idx, err
}

func (r *Provider) executeACP(ctx context.Context, current *agentcore.Snapshot, onDelta domain.DeltaHandler) (int64, error) {
	start := time.Now()
	client, acpCfg, dir, err := r.openACPClient(ctx, current)
	if err != nil {
		return 0, err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = client.Close(closeCtx)
	}()

	resumed, extSessionID, lastDispatched, err := r.openOrResumeACPSession(ctx, client, current, dir)
	if err != nil {
		return 0, apperr.Wrap(err, apperr.KindDependency, llm.CodeUpstreamFailed, "failed to initialize ACP session")
	}

	if cfgErr := applyACPConfigOverrides(ctx, client, extSessionID, acpCfg, current.Settings); cfgErr != nil {
		return 0, apperr.Wrap(cfgErr, apperr.KindDependency, llm.CodeUpstreamFailed, "failed to apply ACP session configuration")
	}

	parts, err := r.buildACPPromptParts(ctx, current, resumed, lastDispatched)
	if err != nil {
		return 0, err
	}

	collector := &acpStreamCollector{
		start:   start,
		headIdx: current.Session.HeadCommitIndex,
		onDelta: onDelta,
	}
	client.SetUpdateHandler(collector.handleUpdate)

	promptRes, promptErr := client.Prompt(ctx, extSessionID, parts)
	if promptErr != nil {
		if errors.Is(promptErr, context.Canceled) {
			return 0, promptErr
		}
		return 0, apperr.Wrap(promptErr, apperr.KindDependency, llm.CodeUpstreamFailed, "ACP prompt execution failed")
	}
	payloads, terminalSuccess := collector.buildPayloads(current, extSessionID, promptRes)
	return r.commitACPResult(ctx, current, payloads, terminalSuccess)
}

func (r *Provider) commitACPResult(
	ctx context.Context,
	current *agentcore.Snapshot,
	payloads []domain.CommitPayload,
	terminalSuccess bool,
) (int64, error) {
	closeTurn := false
	if terminalSuccess && r.Spec.BeforeTerminalCommit != nil {
		var err error
		closeTurn, err = r.Spec.BeforeTerminalCommit(ctx)
		if err != nil {
			return 0, err
		}
	}
	res, err := current.AppendGroupWithClose(ctx, commitInputs(payloads), nil, closeTurn)
	if err != nil {
		return 0, err
	}
	r.RecordCommittedGroup(res, closeTurn)
	return res.CommitIndex, nil
}

func (r *Provider) openACPClient(ctx context.Context, current *agentcore.Snapshot) (*acp.Client, llm.ACPConfig, string, error) {
	acpCfg, actorID, err := r.loadACPTarget(ctx, current)
	if err != nil {
		return nil, llm.ACPConfig{}, "", err
	}
	wsID, err := workspace.ParseWorkspaceID(acpCfg.EnvironmentID)
	if err != nil {
		return nil, llm.ACPConfig{}, "", apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "ACP provider environment_id must be a valid workspace ID")
	}
	dir := "."
	if current.Settings.Cwd != nil && strings.TrimSpace(current.Settings.Cwd.Path) != "" {
		dir = current.Settings.Cwd.Path
	}
	sess, err := r.Spec.ACPBridge.OpenACP(ctx, public.ACPOpenRequest{
		TenantID:    current.Session.TenantID,
		ActorID:     actorID,
		WorkspaceID: wsID,
		Directory:   dir,
		Command:     acpCfg.Command,
		Args:        acpCfg.Args,
	})
	if err != nil {
		return nil, llm.ACPConfig{}, "", apperr.Wrap(err, apperr.KindDependency, llm.CodeUpstreamFailed, "failed to open ACP bridge")
	}
	return acp.NewClient(ctx, sess), acpCfg, dir, nil
}

func (c *acpStreamCollector) handleUpdate(u acp.SessionUpdate) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch u.UpdateType {
	case "agent_message_chunk":
		return c.appendChunk(acp.ExtractUpdateText(u.Raw), false)
	case "agent_thought_chunk":
		return c.appendChunk(acp.ExtractUpdateText(u.Raw), true)
	case "tool_call", "tool_call_update":
		c.recordToolNote(u.Raw)
	case "usage_update":
		if used, ok := u.Raw["used"].(float64); ok && used >= 0 {
			n := int64(used)
			c.latestUsage.TotalTokens = &n
		}
	}
	return nil
}

func (c *acpStreamCollector) appendChunk(text string, reasoning bool) error {
	if text == "" {
		return nil
	}
	if !c.hasFirst {
		c.hasFirst = true
		c.firstDelta = time.Since(c.start)
	}
	if reasoning {
		c.reasonBuf.WriteString(text)
		if c.onDelta != nil {
			return c.onDelta(c.headIdx, llm.ReasoningDeltaEvent{OutputIndex: 0, Text: text})
		}
		return nil
	}
	c.textBuf.WriteString(text)
	if c.onDelta != nil {
		return c.onDelta(c.headIdx, llm.TextDeltaEvent{OutputIndex: 0, Text: text})
	}
	return nil
}

func (c *acpStreamCollector) recordToolNote(raw map[string]any) {
	callID, title, status, _ := acp.ExtractToolCallSummary(raw)
	label := title
	if label == "" {
		label = callID
	}
	if label == "" {
		return
	}
	if status != "" {
		c.toolNotes = append(c.toolNotes, fmt.Sprintf("[%s: %s]", label, status))
		return
	}
	c.toolNotes = append(c.toolNotes, fmt.Sprintf("[%s]", label))
}

func (c *acpStreamCollector) buildPayloads(
	current *agentcore.Snapshot,
	extSessionID string,
	promptRes acp.PromptResult,
) ([]domain.CommitPayload, bool) {
	c.mu.Lock()
	finalText := c.textBuf.String()
	reasoningText := c.reasonBuf.String()
	ttft := c.firstDelta
	usage := promptRes.Usage
	if usage.TotalTokens == nil {
		usage.TotalTokens = c.latestUsage.TotalTokens
	}
	if strings.TrimSpace(finalText) == "" && len(c.toolNotes) > 0 {
		finalText = strings.Join(c.toolNotes, "\n")
	}
	c.mu.Unlock()

	var payloads []domain.CommitPayload
	if strings.TrimSpace(reasoningText) != "" {
		payloads = append(payloads, domain.ReasoningPayload{
			Protocol:    llm.ProtocolACP,
			VisibleText: reasoningText,
		})
	}
	if strings.TrimSpace(finalText) != "" {
		payloads = append(payloads, domain.AssistantFinalPayload{
			Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: finalText}},
		})
	}
	terminalSuccess := promptRes.StopReason != "cancelled" && promptRes.StopReason != "refusal"
	if terminalSuccess {
		payloads = append(payloads, domain.CompletedSuccessPayload{})
	} else {
		payloads = append(payloads, domain.CompletedFailurePayload{
			Kind:        domain.FailureKindCancelled,
			AbortReason: domain.AbortReasonCancelled,
		})
	}
	dispatched := current.Session.HeadCommitIndex
	payloads = append(payloads, domain.ContinuationACPPayload{
		ProviderID:                current.Settings.ProviderID,
		ExternalSessionID:         extSessionID,
		Cwd:                       current.Settings.Cwd,
		LastDispatchedCommitIndex: &dispatched,
	})
	payloads = append(payloads, domain.ProviderRequestLogPayload{
		ProviderID:   current.Settings.ProviderID,
		Protocol:     llm.ProtocolACP,
		Model:        current.Settings.Model,
		InputTokens:  usage.InputTokens,
		OutputTokens: usage.OutputTokens,
		TotalTokens:  usage.TotalTokens,
		DurationMS:   time.Since(c.start).Milliseconds(),
		TTFTMS:       ttft.Milliseconds(),
	})
	return payloads, terminalSuccess
}

func (r *Provider) loadACPTarget(ctx context.Context, current *agentcore.Snapshot) (llm.ACPConfig, uuid.UUID, error) {
	var (
		view    store.ProviderView
		actorID uuid.UUID
	)
	err := r.Tx.WithinTenantRead(ctx, current.Session.TenantID, func(txCtx context.Context, reader db.Reader) error {
		var loadErr error
		view, loadErr = r.Store.GetProvider(txCtx, reader, current.Session.TenantID, current.Settings.ProviderID)
		if loadErr != nil {
			return loadErr
		}
		actorID, loadErr = r.Store.GetSessionOwner(txCtx, reader, current.Session.TenantID, current.Session.ID)
		return loadErr
	})
	if err != nil {
		return llm.ACPConfig{}, uuid.Nil(), err
	}
	if !view.Enabled {
		return llm.ACPConfig{}, uuid.Nil(), apperr.New(apperr.KindPrecondition, llm.CodeProviderDisabled, "ACP provider is disabled")
	}
	cfg, err := domain.UnmarshalProtocolConfig(view.Protocol, view.ConfigJSON)
	if err != nil {
		return llm.ACPConfig{}, uuid.Nil(), err
	}
	acpCfg, ok := cfg.(llm.ACPConfig)
	if !ok {
		return llm.ACPConfig{}, uuid.Nil(), apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "selected provider is not an ACP provider")
	}
	return acpCfg, actorID, nil
}

func (r *Provider) openOrResumeACPSession(
	ctx context.Context,
	client *acp.Client,
	current *agentcore.Snapshot,
	dir string,
) (bool, string, int64, error) {
	if cont, ok := matchingACPContinuation(current); ok {
		if res, resErr := client.ResumeSession(ctx, cont.ExternalSessionID, dir, r.Spec.SystemPrompt); resErr == nil {
			var dispatched int64
			if cont.LastDispatchedCommitIndex != nil {
				dispatched = *cont.LastDispatchedCommitIndex
			}
			return true, res.ExternalSessionID, dispatched, nil
		}
	}
	opened, err := client.NewSession(ctx, dir, r.Spec.SystemPrompt)
	if err != nil {
		return false, "", 0, err
	}
	return false, opened.ExternalSessionID, 0, nil
}

func matchingACPContinuation(current *agentcore.Snapshot) (domain.ContinuationACPPayload, bool) {
	if !current.HasContinuation() {
		return domain.ContinuationACPPayload{}, false
	}
	cont, ok := current.Continuation.Payload.(domain.ContinuationACPPayload)
	if !ok || cont.ProviderID != current.Settings.ProviderID ||
		!agentcore.SameCwd(cont.Cwd, current.Settings.Cwd) ||
		strings.TrimSpace(cont.ExternalSessionID) == "" {
		return domain.ContinuationACPPayload{}, false
	}
	return cont, true
}

func applyACPConfigOverrides(
	ctx context.Context,
	client *acp.Client,
	externalSessionID string,
	cfg llm.ACPConfig,
	settings domain.LlmSettingsSnapshotPayload,
) error {
	merged := maps.Clone(cfg.DefaultConfigOverrides)
	if merged == nil {
		merged = make(map[string]string)
	}
	maps.Copy(merged, settings.ACPConfigOverrides)
	if strings.TrimSpace(settings.Model) != "" {
		merged["model"] = strings.TrimSpace(settings.Model)
	}
	for _, key := range slices.Sorted(maps.Keys(merged)) {
		val := merged[key]
		if _, err := client.SetConfigOption(ctx, externalSessionID, key, val); err != nil {
			if rpcErr, ok := errors.AsType[*acp.RPCError](err); ok && rpcErr.Code == acp.RPCMethodNotFound {
				continue
			}
			return err
		}
	}
	return nil
}

func (r *Provider) buildACPPromptParts(
	ctx context.Context,
	current *agentcore.Snapshot,
	resumed bool,
	lastDispatched int64,
) ([]acp.PromptPart, error) {
	after := int64(0)
	if resumed && lastDispatched > 0 {
		after = lastDispatched
	}
	var rows []domain.CommitRecord
	err := r.Tx.WithinTenantRead(ctx, current.Session.TenantID, func(txCtx context.Context, reader db.Reader) error {
		var readErr error
		rows, readErr = current.ReadRange(txCtx, reader, after, current.Session.HeadCommitIndex)
		return readErr
	})
	if err != nil {
		return nil, err
	}

	var parts []acp.PromptPart
	for _, rec := range rows {
		if text, ok := promptTextForCommit(rec.Payload, resumed); ok {
			parts = append(parts, acp.PromptPart{Type: textPartKind, Text: text})
		}
	}
	if len(parts) == 0 {
		parts = append(parts, acp.PromptPart{Type: textPartKind, Text: "Continue the task in the conversation's language."})
	}
	return parts, nil
}

func promptTextForCommit(payload domain.CommitPayload, resumed bool) (string, bool) {
	switch p := payload.(type) {
	case domain.UserMessagePayload:
		text := joinTextParts(p.Parts)
		return text, text != ""
	case domain.SchedulePayload:
		return p.Message, strings.TrimSpace(p.Message) != ""
	case domain.AssistantFinalPayload:
		if resumed {
			return "", false
		}
		text := joinTextParts(p.Parts)
		if text == "" {
			return "", false
		}
		return "[Previous assistant reply]\n" + text, true
	default:
		return "", false
	}
}

func joinTextParts(parts []domain.MessagePart) string {
	var sb strings.Builder
	for _, part := range parts {
		if part.Type == domain.MessagePartTypeText && part.Text != "" {
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString(part.Text)
		}
	}
	return sb.String()
}

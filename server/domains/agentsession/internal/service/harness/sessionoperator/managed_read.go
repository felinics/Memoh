package sessionoperator

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/cli/clikit/readbody"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

const (
	managedList      = "session list"
	managedSQL       = "session sql"
	managedRead      = "agent read"
	managedStatus    = "agent status"
	managedConfigGet = "agent config get"
	managedIndex     = "agent index"
	managedUsage     = "agent usage"

	managedMaxFieldBytes = readbody.MaxBytes
	managedMaxReplyBytes = 56 << 10
)

type managedHead struct {
	RevertClock     int64 `json:"revert_clock"`
	HeadCommitIndex int64 `json:"head_commit_index"`
}

type managedPosition struct {
	CommitIndex int64 `json:"commit_index"`
	PartIndex   int32 `json:"part_index"`
}

type managedRecord struct {
	Pos          *managedPosition    `json:"pos,omitzero"`
	CommitType   op.HistoryKind      `json:"commit_type,omitzero"`
	CreatedAt    time.Time           `json:"created_at,omitzero"`
	MessageID    string              `json:"message_id,omitzero"`
	AskID        string              `json:"ask_id,omitzero"`
	Role         string              `json:"role,omitzero"`
	Text         string              `json:"text,omitzero"`
	Reasoning    string              `json:"reasoning,omitzero"`
	NextBody     string              `json:"next_body,omitzero"`
	Outcome      string              `json:"outcome,omitzero"`
	ResumeReason string              `json:"resume_reason,omitzero"`
	AskForm      *op.AskForm         `json:"ask_form,omitzero"`
	AskResponse  *op.AskResponse     `json:"ask_response,omitzero"`
	Tool         *managedTool        `json:"tool,omitzero"`
	Tools        []managedTool       `json:"tools,omitzero"`
	Settings     *managedSettings    `json:"settings,omitzero"`
	Usage        *managedUsageRecord `json:"usage,omitzero"`
	Event        *managedEvent       `json:"event,omitzero"`
	Work         *managedWork        `json:"work,omitzero"`
	Truncated    bool                `json:"truncated,omitzero"`
}

type managedTool struct {
	InstanceID string `json:"instance_id"`
	Name       string `json:"name"`
	Arguments  string `json:"arguments,omitzero"`
	Result     string `json:"result,omitzero"`
	IsError    bool   `json:"is_error,omitzero"`
	Settlement string `json:"settlement,omitzero"`
}

type managedSettings struct {
	ProviderID         string            `json:"provider_id"`
	Protocol           string            `json:"protocol"`
	Model              string            `json:"model,omitzero"`
	ReasoningEffort    string            `json:"reasoning_effort,omitzero"`
	ServiceTier        string            `json:"service_tier,omitzero"`
	ThinkingBudget     int               `json:"thinking_budget_tokens,omitzero"`
	ACPConfigOverrides map[string]string `json:"acp_config_overrides,omitzero"`
}

type managedUsageRecord struct {
	ProviderID          string `json:"provider_id,omitzero"`
	Protocol            string `json:"protocol,omitzero"`
	Model               string `json:"model,omitzero"`
	InputTokens         *int64 `json:"input_tokens,omitzero"`
	OutputTokens        *int64 `json:"output_tokens,omitzero"`
	CachedTokens        *int64 `json:"cached_tokens,omitzero"`
	CacheCreationTokens *int64 `json:"cache_creation_tokens,omitzero"`
	ReasoningTokens     *int64 `json:"reasoning_tokens,omitzero"`
	TotalTokens         *int64 `json:"total_tokens,omitzero"`
	ContextWindowTokens *int64 `json:"context_window_tokens,omitzero"`
	DurationMS          int64  `json:"duration_ms,omitzero"`
	TTFTMS              int64  `json:"ttft_ms,omitzero"`
	Retries             int32  `json:"retries,omitzero"`
}

type managedEvent struct {
	Kind                string         `json:"kind"`
	ScheduleID          string         `json:"schedule_id,omitzero"`
	EventID             string         `json:"event_id,omitzero"`
	EventIDs            []string       `json:"event_ids,omitzero"`
	Source              string         `json:"source,omitzero"`
	Status              string         `json:"status,omitzero"`
	ExitCode            *int32         `json:"exit_code,omitzero"`
	Reason              string         `json:"reason,omitzero"`
	Message             string         `json:"message,omitzero"`
	Payload             jsontext.Value `json:"payload,omitzero"`
	SubagentID          string         `json:"subagent_id,omitzero"`
	ChildConversationID string         `json:"child_conversation_id,omitzero"`
	ChildName           string         `json:"child_name,omitzero"`
	Role                string         `json:"role,omitzero"`
	AskID               string         `json:"ask_id,omitzero"`
	ExpectedRevertClock *int64         `json:"expected_revert_clock,omitzero"`
	Outcome             string         `json:"outcome,omitzero"`
	Summary             string         `json:"summary,omitzero"`
	CompletionEventID   string         `json:"completion_event_id,omitzero"`
}

type managedContextWindow struct {
	ContextWindowTokens *int64 `json:"context_window_tokens,omitzero"`
	UsedTokens          *int64 `json:"used_tokens,omitzero"`
	RemainingTokens     *int64 `json:"remaining_tokens,omitzero"`
	RemainingPercent    *int   `json:"remaining_percent,omitzero"`
}

type managedWork struct {
	First         *managedPosition `json:"first"`
	Last          *managedPosition `json:"last"`
	WorkCount     int64            `json:"work_count"`
	ProgressCount int64            `json:"progress_count"`
}

func (o *observer) managedRead(ctx context.Context, view managedAskView, req op.ManagedRequest) ([]byte, error) {
	switch req.Path {
	case managedSQL:
		return store.SessionSQL(ctx, o.svc.pool, o.tenant, o.actor, req.Schema, req.Query)
	case managedList, managedAgentList:
		return o.managedDirectory(ctx, view, req)
	case managedStatus, managedConfigGet:
		return o.managedStatus(ctx, view, req)
	case managedIndex:
		return o.managedIndexPage(ctx, view, req)
	case managedRead, managedUsage:
		if req.Path == managedRead && req.Body != "" {
			return o.managedBody(ctx, view, req)
		}
		data, err := o.managedRange(ctx, view, req)
		return boundedManagedRead(data, err)
	default:
		return nil, managedAskDenied()
	}
}

func (o *observer) managedDirectory(ctx context.Context, origin managedAskView, req op.ManagedRequest) ([]byte, error) {
	var (
		parentSessionID *public.SessionID
		parentKey       string
	)
	if req.Path == managedList && req.Parent == "self" {
		parentSessionID = &origin.session.ID
		parentKey = origin.conversation.String()
	} else if req.Parent != "" {
		view, err := o.svc.readOwnedManagedSession(ctx, op.ManagedAskCaller{TenantID: o.tenant, ActorID: o.actor}, req.Parent, nil)
		if err != nil {
			return nil, err
		}
		parentSessionID = &view.session.ID
		parentKey = view.conversation.String()
	}
	page, err := o.listConversations(ctx, req.Limit, req.PageToken, false, req.IncludeArchived, parentSessionID, parentKey)
	if err != nil {
		return nil, err
	}
	if req.Path == managedList && req.Parent == "" && !req.IncludeArchived {
		type summary struct {
			ConversationID string `json:"conversation_id"`
			TurnClock      int64  `json:"turn_clock"`
			TurnOpen       bool   `json:"turn_open"`
			Waiting        bool   `json:"waiting"`
		}
		items := make([]summary, len(page.Items))
		for i, row := range page.Items {
			items[i] = summary{row.ConversationID, row.TurnClock, row.TurnOpen, row.Waiting}
		}
		return json.Marshal(struct {
			Items         []summary `json:"items"`
			NextPageToken string    `json:"next_page_token,omitzero"`
			PrevPageToken string    `json:"prev_page_token,omitzero"`
		}{items, page.NextPageToken, page.PrevPageToken})
	}
	return marshalManagedAgents(page)
}

func marshalManagedAgents(page op.ConversationPage) ([]byte, error) {
	type summary struct {
		AgentID              string     `json:"agent_id"`
		ConversationID       string     `json:"conversation_id"`
		Title                string     `json:"title,omitzero"`
		ArchivedAt           *time.Time `json:"archived_at,omitzero"`
		SessionType          string     `json:"session_type"`
		ParentConversationID string     `json:"parent_conversation_id,omitzero"`
		RootConversationID   string     `json:"root_conversation_id,omitzero"`
		TurnClock            int64      `json:"turn_clock"`
		TurnOpen             bool       `json:"turn_open"`
		Waiting              bool       `json:"waiting"`
		ChildCount           int32      `json:"child_count,omitzero"`
		ActiveChildCount     int32      `json:"active_child_count,omitzero"`
		LatestOutcome        string     `json:"latest_outcome,omitzero"`
		HasPendingAsk        bool       `json:"has_pending_ask,omitzero"`
	}
	items := make([]summary, len(page.Items))
	for i, row := range page.Items {
		items[i] = summary{
			AgentID:              row.ConversationID,
			ConversationID:       row.ConversationID,
			Title:                row.Title,
			ArchivedAt:           row.ArchivedAt,
			SessionType:          row.SessionType,
			ParentConversationID: row.ParentConversationID,
			RootConversationID:   row.RootConversationID,
			TurnClock:            row.TurnClock,
			TurnOpen:             row.TurnOpen,
			Waiting:              row.Waiting,
			ChildCount:           row.ChildCount,
			ActiveChildCount:     row.ActiveChildCount,
			LatestOutcome:        managedOutcomeName(row.LatestOutcome),
			HasPendingAsk:        row.HasPendingAsk,
		}
	}
	return json.Marshal(struct {
		Items         []summary `json:"items"`
		NextPageToken string    `json:"next_page_token,omitzero"`
		PrevPageToken string    `json:"prev_page_token,omitzero"`
	}{items, page.NextPageToken, page.PrevPageToken})
}

func (o *observer) managedStatus(ctx context.Context, view managedAskView, req op.ManagedRequest) ([]byte, error) {
	kind, id := turncontrol.CommandConfig, req.CommandID
	if req.CompactCommand != "" {
		kind, id = turncontrol.CommandCompact, req.CompactCommand
	}
	if req.RevertCommand != "" {
		kind, id = turncontrol.CommandRevert, req.RevertCommand
	}
	if id != "" {
		if (req.Path == managedConfigGet) != (kind == turncontrol.CommandConfig) {
			return nil, turncontrol.Conflict()
		}
		result, err := o.svc.controlResult(ctx, store.TurnKey{TenantID: o.tenant, SessionID: view.session.ID}, kind, id, req.RevertClock)
		if err != nil {
			return nil, managedWriteError(err)
		}
		return json.Marshal(result)
	}
	ids := req.CheckMessageIDs
	if len(ids) == 0 && req.CheckMessageID != "" {
		ids = []string{req.CheckMessageID}
	}
	q := op.ConversationRequest{
		ConversationID: view.conversation.String(), ExpectedRevertClock: &view.session.RevertClock, CheckMessageIDs: ids,
	}
	if err := validate(q); err != nil {
		return nil, err
	}
	key := store.TurnKey{TenantID: o.tenant, SessionID: view.session.ID}
	page, err := o.conversation(ctx, key, q, false)
	if err != nil {
		return nil, err
	}
	if req.Path == managedConfigGet {
		return managedConfigJSON(page.State)
	}
	fallbackWindow := o.lookupModelContextWindow(ctx, page.State)
	return managedStatusJSON(view.session.ID, page.State, page.RecordedMessageIDs, fallbackWindow)
}

func (o *observer) lookupModelContextWindow(ctx context.Context, state op.Observation) *int64 {
	if state.LatestUsage != nil && state.LatestUsage.ContextWindowTokens != nil && *state.LatestUsage.ContextWindowTokens > 0 {
		return nil
	}
	if o.svc == nil || o.svc.pool == nil || o.svc.store == nil || state.Settings.ProviderID.IsZero() || state.Settings.Model == "" {
		return nil
	}
	var window *int64
	_ = db.SingleTenantActorRead(ctx, o.svc.pool, o.tenant, o.actor, func(ctx context.Context, r db.Reader) error {
		prov, err := o.svc.store.GetProvider(ctx, r, o.tenant, state.Settings.ProviderID)
		if err != nil {
			return err
		}
		window = modelContextWindowFromView(prov, state.Settings.Model)
		return nil
	})
	return window
}

func modelContextWindowFromView(prov store.ProviderView, modelID string) *int64 {
	if prov.Protocol == llm.ProtocolACP || modelID == "" {
		return nil
	}
	proj, err := turncontrol.ProjectProviderCatalog(prov)
	if err != nil {
		return nil
	}
	spec, err := proj.Resolve(modelID)
	if err != nil || spec.ContextWindow == nil || *spec.ContextWindow <= 0 {
		return nil
	}
	return new(*spec.ContextWindow)
}

func managedStatusJSON(sessionID public.SessionID, state op.Observation, recorded []string, fallbackWindow *int64) ([]byte, error) {
	var completionEventID string
	if ev, err := eventbuspub.SessionCompleted(sessionID); err == nil {
		completionEventID = ev.String()
	}
	outcome, errorCode := managedTurnResult(state)
	return json.Marshal(struct {
		managedHead
		Now                       time.Time             `json:"now"`
		ConversationID            string                `json:"conversation_id,omitzero"`
		Title                     string                `json:"title,omitzero"`
		SessionType               string                `json:"session_type,omitzero"`
		ParentConversationID      string                `json:"parent_conversation_id,omitzero"`
		RootConversationID        string                `json:"root_conversation_id,omitzero"`
		CompletionEventID         string                `json:"completion_event_id,omitzero"`
		CurrentTurnStoppedEventID string                `json:"current_turn_stopped_event_id,omitzero"`
		LastTurnStoppedEventID    string                `json:"last_turn_stopped_event_id,omitzero"`
		NextTurnStoppedEventID    string                `json:"next_turn_stopped_event_id,omitzero"`
		TurnClock                 int64                 `json:"turn_clock"`
		TurnOpen                  bool                  `json:"turn_open"`
		Outcome                   string                `json:"outcome,omitzero"`
		ErrorCode                 string                `json:"error_code,omitzero"`
		Stage                     op.Stage              `json:"stage"`
		Phase                     string                `json:"phase,omitzero"`
		ActiveMessageID           string                `json:"active_message_id,omitzero"`
		PendingCount              int                   `json:"pending_count"`
		PendingToolCount          int                   `json:"pending_tool_count"`
		RecordedMessageIDs        []string              `json:"recorded_message_ids"`
		Config                    *managedSettings      `json:"config,omitzero"`
		ContextWindow             *managedContextWindow `json:"context_window,omitzero"`
	}{
		managedHead:               managedHead(state.HistoryHead),
		Now:                       time.Now().UTC(),
		ConversationID:            state.ConversationID,
		Title:                     state.Title,
		SessionType:               state.SessionType,
		ParentConversationID:      state.ParentConversationID,
		RootConversationID:        state.RootConversationID,
		CompletionEventID:         completionEventID,
		CurrentTurnStoppedEventID: state.TurnEvents.Current,
		LastTurnStoppedEventID:    state.TurnEvents.Last,
		NextTurnStoppedEventID:    state.TurnEvents.Next,
		TurnClock:                 state.TurnClock,
		TurnOpen:                  state.TurnOpen,
		Outcome:                   outcome,
		ErrorCode:                 errorCode,
		Stage:                     state.Stage,
		Phase:                     state.Phase,
		ActiveMessageID:           turnview.CustomerMessageID(state.ActiveMessageID),
		PendingCount:              len(state.Pending),
		PendingToolCount:          len(state.Tools),
		RecordedMessageIDs:        recorded,
		Config:                    managedSettingsView(state.Settings),
		ContextWindow:             managedContextWindowView(state.LatestUsage, fallbackWindow),
	})
}

func managedTurnResult(state op.Observation) (string, string) {
	if state.TurnOpen {
		return "", ""
	}
	// Admission can fail before a turn has an outcome. Never relay arbitrary
	// diagnostics or the customer-facing failure notice to the execution.
	if state.Outcome == 0 && (state.ErrorCode == "initialization_failed" || state.ErrorCode == "operation_failed") {
		return "", state.ErrorCode
	}
	outcome := managedOutcomeName(state.Outcome)
	if outcome != "" && state.ErrorCode == turnview.ErrorCode(state.Outcome) {
		return outcome, state.ErrorCode
	}
	return outcome, ""
}

func managedSettingsView(cfg op.ObservedSettings) *managedSettings {
	if cfg.ProviderID.IsZero() && cfg.Protocol == "" {
		return nil
	}
	return &managedSettings{
		ProviderID:         cfg.ProviderID.String(),
		Protocol:           string(cfg.Protocol),
		Model:              cfg.Model,
		ReasoningEffort:    string(cfg.ReasoningEffort),
		ServiceTier:        string(cfg.ServiceTier),
		ThinkingBudget:     cfg.ThinkingBudgetTokens,
		ACPConfigOverrides: cfg.ACPConfigOverrides,
	}
}

func managedContextWindowView(usage *op.ObservedUsage, fallbackWindow *int64) *managedContextWindow {
	window := resolveContextWindowTokens(usage, fallbackWindow)
	used := resolveUsedTokens(usage)
	if window == nil && used == nil {
		return nil
	}
	cw := &managedContextWindow{ContextWindowTokens: window, UsedTokens: used}
	if window != nil && used != nil {
		remaining := max(int64(0), *window-*used)
		pct := int(min(int64(100), max(int64(0), remaining*100 / *window)))
		cw.RemainingTokens = new(remaining)
		cw.RemainingPercent = new(pct)
	}
	return cw
}

func resolveContextWindowTokens(usage *op.ObservedUsage, fallback *int64) *int64 {
	if usage != nil && usage.ContextWindowTokens != nil && *usage.ContextWindowTokens > 0 {
		return new(*usage.ContextWindowTokens)
	}
	if fallback != nil && *fallback > 0 {
		return new(*fallback)
	}
	return nil
}

func resolveUsedTokens(usage *op.ObservedUsage) *int64 {
	if usage == nil {
		return nil
	}
	if usage.TotalTokens != nil && *usage.TotalTokens >= 0 {
		return new(*usage.TotalTokens)
	}
	if usage.InputTokens == nil || *usage.InputTokens < 0 {
		return nil
	}
	total := *usage.InputTokens
	if usage.OutputTokens != nil && *usage.OutputTokens > 0 {
		total += *usage.OutputTokens
	}
	return new(total)
}

func managedConfigJSON(state op.Observation) ([]byte, error) {
	cfg := state.Settings
	if !cfg.Protocol.Valid() || !cfg.ServiceTier.ValidFor(cfg.Protocol) || cfg.ReasoningEffort != "" && !cfg.ReasoningEffort.IsValid() {
		return nil, managedAskDenied()
	}
	return json.Marshal(struct {
		managedHead
		TurnClock       int64  `json:"turn_clock"`
		ProviderID      string `json:"provider_id"`
		Protocol        string `json:"protocol"`
		Model           string `json:"model,omitzero"`
		ModelConfigured bool   `json:"model_configured"`
		ReasoningEffort string `json:"reasoning_effort,omitzero"`
		ServiceTier     string `json:"service_tier,omitzero"`
		ThinkingBudget  int    `json:"thinking_budget_tokens,omitzero"`
	}{
		managedHead(state.HistoryHead), state.TurnClock, cfg.ProviderID.String(), string(cfg.Protocol),
		cfg.Model, cfg.Model != "", string(cfg.ReasoningEffort), string(cfg.ServiceTier), cfg.ThinkingBudgetTokens,
	})
}

func managedRecordView(record *op.ObservedRecord) managedRecord {
	item := managedRecord{
		Pos:          (*managedPosition)(&record.Pos),
		CommitType:   record.CommitType,
		CreatedAt:    record.CreatedAt.UTC(),
		ResumeReason: string(record.ResumeReason),
	}
	if record.Message != nil {
		applyItemContent(&item, record.Message.Content)
	}
	if record.Settings != nil {
		item.Settings = managedSettingsView(*record.Settings)
	}
	if record.Usage != nil {
		item.Usage = managedUsageView(record.Usage)
	}
	if len(record.Tools) != 0 {
		item.Tools = make([]managedTool, len(record.Tools))
		for i, tool := range record.Tools {
			item.Tools[i] = managedTool{InstanceID: tool.InstanceID, Name: tool.Name, IsError: tool.IsError}
		}
	}
	return item
}

func applyItemContent(item *managedRecord, content op.ItemContent) {
	switch c := content.(type) {
	case op.UserMessage:
		item.Role = "user"
		item.MessageID = turnview.CustomerMessageID(c.MessageID)
		item.Text = c.Text
	case op.AnsweredAsk:
		applyAnsweredAsk(item, c)
	case op.ExternalEvent:
		item.Event = &managedEvent{Kind: "im_event", Source: c.Source, EventID: c.EventID, Message: truncateUTF8(c.Text)}
	case op.Commentary:
		item.Role = "assistant"
		item.Text = string(c)
	case op.FinalText:
		item.Role = "assistant"
		item.Text = string(c)
	case op.Progress:
		item.Role = "progress"
		item.Text = string(c)
	case op.ReasoningText:
		item.Reasoning = string(c)
	case op.FailureNotice:
		item.Role = "notice"
		item.Text = string(c)
	case op.Outcome:
		item.Outcome = managedOutcomeName(c)
	case op.SubagentEvent:
		item.Event = managedSubagentEventView(c)
	}
}

func applyAnsweredAsk(item *managedRecord, c op.AnsweredAsk) {
	item.Role = "user"
	item.MessageID = turnview.CustomerMessageID(c.MessageID)
	item.AskID = strconv.FormatInt(c.AskID, 10)
	item.AskForm = &c.Form
	item.AskResponse = &c.Response
}

func managedSubagentEventView(ev op.SubagentEvent) *managedEvent {
	var kind string
	switch ev.Kind {
	case op.SubagentEventCreated:
		kind = "subagent_created"
	case op.SubagentEventCompleted:
		kind = "subagent_completed"
	case op.SubagentEventFailed:
		kind = "subagent_failed"
	case op.SubagentEventAsk:
		kind = "subagent_ask"
	default:
		return nil
	}
	out := &managedEvent{
		Kind:                kind,
		SubagentID:          ev.SubagentID,
		ChildConversationID: ev.ChildConversationID,
		ChildName:           truncateUTF8(ev.ChildName),
		Role:                truncateUTF8(ev.Role),
		Summary:             truncateUTF8(ev.Summary),
	}
	if ev.AskID > 0 {
		out.AskID = strconv.FormatInt(ev.AskID, 10)
	}
	return out
}

func managedUsageView(u *op.ObservedUsage) *managedUsageRecord {
	return &managedUsageRecord{
		ProviderID:          u.ProviderID.String(),
		Protocol:            string(u.Protocol),
		Model:               u.Model,
		InputTokens:         u.InputTokens,
		OutputTokens:        u.OutputTokens,
		CachedTokens:        u.CachedTokens,
		CacheCreationTokens: u.CacheCreationTokens,
		ReasoningTokens:     u.ReasoningTokens,
		TotalTokens:         u.TotalTokens,
		ContextWindowTokens: u.ContextWindowTokens,
		DurationMS:          u.DurationMS,
		TTFTMS:              u.TTFTMS,
		Retries:             u.Retries,
	}
}

func managedOutcomeName(outcome op.Outcome) string {
	switch outcome {
	case op.OutcomeSuccess:
		return "success"
	case op.OutcomeFailed:
		return "failed"
	case op.OutcomeCancelled:
		return "cancelled"
	case op.OutcomeInterrupted:
		return "interrupted"
	case op.OutcomeMaxTokens:
		return "max_tokens"
	case op.OutcomeContentFilter:
		return "content_filter"
	case op.OutcomeIncomplete:
		return "incomplete"
	case op.OutcomeDeadlineExceeded:
		return "deadline_exceeded"
	case op.OutcomeUpstreamFailed:
		return "upstream_failed"
	case op.OutcomeRequestLimit:
		return "request_limit"
	case op.OutcomeToolLimit:
		return "tool_limit"
	default:
		return ""
	}
}

func managedCommitRecord(record domain.CommitRecord) *managedRecord {
	obs := observeRecord(record)
	if obs == nil {
		return nil
	}
	item := managedRecordView(obs)
	enrichManagedRecord(&item, record)
	return &item
}

func enrichManagedRecord(item *managedRecord, record domain.CommitRecord) {
	switch p := record.Payload.(type) {
	case domain.ReasoningPayload:
		item.Reasoning = p.VisibleText
	case domain.CompletedToolPayload:
		item.Tools = nil
		item.Tool = &managedTool{
			InstanceID: p.Call.InstanceID,
			Name:       p.Call.Name,
			Result:     truncateUTF8(managedToolResultText(p.Result)),
			IsError:    p.Result.IsError,
			Settlement: string(p.SettlementKind),
		}
		if !domain.ToolKind(p.Call.Name).HistoryOnlyArguments() {
			item.Tool.Arguments = truncateUTF8(string(p.Call.Arguments))
		}
	case domain.PendingToolsSnapshotPayload:
		enrichPendingTools(item, p.Calls)
	case domain.SchedulePayload:
		item.Event = &managedEvent{Kind: "schedule", ScheduleID: p.ScheduleID, Message: truncateUTF8(p.Message)}
	case domain.SubagentCompletedPayload, domain.SubagentAskPayload:
		enrichSubagentRecord(item, p)
	case domain.TurnAbortedPayload:
		item.Event = &managedEvent{Kind: "turn_aborted", Reason: string(p.AbortReason), Message: truncateUTF8(p.Message)}
	case domain.CompactionRejectedPayload:
		item.Event = &managedEvent{Kind: "compaction_rejected", Reason: p.Reason}
	case domain.ExecutionUpdatedPayload:
		item.Event = &managedEvent{Kind: "execution_updated", EventID: p.ExecutionID, Status: p.Status, ExitCode: p.ExitCode, Message: truncateUTF8(p.Output)}
	case domain.DynamicEventObservedPayload:
		item.Event = &managedEvent{Kind: "dynamic_event_observed", EventID: p.EventID, Payload: boundedJSON(p.Payload, managedMaxFieldBytes)}
	case domain.AwaitTimedOutPayload:
		item.Event = &managedEvent{Kind: "await_timed_out", EventID: p.CallID, EventIDs: p.EventIDs, Message: truncateUTF8(p.Message)}
	case domain.CompactionSummaryPayload:
		item.Text = p.Summary
	case domain.CompactionHandoffPayload:
		item.Text = p.Summary
	}
}

func enrichSubagentRecord(item *managedRecord, payload domain.CommitPayload) {
	switch p := payload.(type) {
	case domain.SubagentCompletedPayload:
		enrichSubagentCompleted(item, p)
	case domain.SubagentAskPayload:
		enrichSubagentAsk(item, p)
	}
}

func enrichSubagentCompleted(item *managedRecord, p domain.SubagentCompletedPayload) {
	if item.Event == nil {
		kind := "subagent_completed"
		if p.Outcome == domain.CompletionOutcomeFailure {
			kind = "subagent_failed"
		}
		item.Event = &managedEvent{
			Kind:                kind,
			SubagentID:          p.SubagentID.String(),
			ChildConversationID: p.ChildConversationID,
			ChildName:           truncateUTF8(p.ChildName),
			Summary:             truncateUTF8(p.Summary),
		}
	}
	item.Event.Outcome = string(p.Outcome)
	item.Event.CompletionEventID = p.CompletionEventID
}

func enrichSubagentAsk(item *managedRecord, p domain.SubagentAskPayload) {
	if item.Event == nil {
		item.Event = &managedEvent{
			Kind:                "subagent_ask",
			SubagentID:          p.SubagentID.String(),
			ChildConversationID: p.ChildConversationID,
			ChildName:           truncateUTF8(p.ChildName),
		}
		if p.AskID > 0 {
			item.Event.AskID = strconv.FormatInt(p.AskID, 10)
		}
	}
	if p.ExpectedEpoch >= 0 {
		item.Event.ExpectedRevertClock = new(p.ExpectedEpoch)
	}
}

func enrichPendingTools(item *managedRecord, calls []domain.PendingToolCall) {
	if len(calls) == 0 {
		return
	}
	item.Tools = make([]managedTool, len(calls))
	for i, call := range calls {
		tool := managedTool{InstanceID: call.InstanceID, Name: call.Name}
		if !domain.ToolKind(call.Name).HistoryOnlyArguments() {
			tool.Arguments = truncateUTF8(string(call.Arguments))
		}
		item.Tools[i] = tool
	}
}

func managedToolResultText(res domain.ToolResult) string {
	if len(res.Output) != 0 {
		return string(res.Output)
	}
	var b strings.Builder
	for _, part := range res.Parts {
		if part.Type == domain.MessagePartTypeText {
			b.WriteString(part.Text)
		}
	}
	return b.String()
}

func truncateUTF8(s string) string {
	if len(s) <= managedMaxFieldBytes {
		return s
	}
	const suffix = "...[truncated]"
	limit := max(0, managedMaxFieldBytes-len(suffix))
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + suffix
}

func boundedJSON(raw jsontext.Value, maxBytes int) jsontext.Value {
	if len(raw) == 0 || len(raw) > maxBytes {
		return nil
	}
	return raw
}

func (o *observer) managedRange(ctx context.Context, view managedAskView, req op.ManagedRequest) ([]byte, error) {
	if err := validateManagedPartBounds(req); err != nil {
		return nil, err
	}
	q := op.HistoryRange{RevertClock: &view.session.RevertClock, UpTo: req.To, CommitTypes: make([]op.HistoryKind, len(req.Types))}
	q.ConversationID = view.conversation.String()
	if req.From != nil {
		if *req.From < 1 {
			return nil, turncontrol.Invalid("from", apperr.ViolationMinValue, "expected a positive commit index")
		}
		q.After = *req.From - 1
	}
	for i, kind := range req.Types {
		q.CommitTypes[i] = op.HistoryKind(kind)
	}
	id := view.session.ID
	if req.Path == managedUsage {
		head, usage, err := o.usage(ctx, id, q)
		if err != nil {
			return nil, err
		}
		return managedUsageJSON(head, usage)
	}
	if req.Count {
		head, count, err := o.count(ctx, id, q)
		if err != nil {
			return nil, err
		}
		return json.Marshal(struct {
			managedHead
			Count int64 `json:"count"`
		}{managedHead(head), count})
	}
	bounds := managedHistoryBounds{
		From:     q.After + 1,
		FromPart: cloneInt32Ptr(req.FromPart),
		To:       cloneInt64Ptr(req.To),
		ToPart:   cloneInt32Ptr(req.ToPart),
	}
	return o.managedHistory(ctx, id, q, bounds, req.Last > 0, max(req.First, req.Last))
}

func validateManagedPartBounds(req op.ManagedRequest) error {
	if req.FromPart == nil && req.ToPart == nil {
		return nil
	}
	if req.Path != managedRead || req.Count {
		return turncontrol.Invalid("from_part", apperr.ViolationNotAllowed, "part bounds are only supported on history reads")
	}
	if req.RevertClock == nil {
		return turncontrol.Invalid("revert_clock", apperr.ViolationRequired, "part bounds require revert_clock")
	}
	if err := checkPartAnchor("from_part", req.From, req.FromPart); err != nil {
		return err
	}
	if err := checkPartAnchor("to_part", req.To, req.ToPart); err != nil {
		return err
	}
	if sameCommitBoundsUnordered(req) {
		return turncontrol.Invalid("to_part", apperr.ViolationOutOfRange, "from_part must not exceed to_part within the same commit")
	}
	return nil
}

func checkPartAnchor(field string, commit *int64, part *int32) error {
	if part != nil && (commit == nil || *part < 0) {
		return turncontrol.Invalid(field, apperr.ViolationInvalidFormat, field+" requires its commit bound and must be non-negative")
	}
	return nil
}

func sameCommitBoundsUnordered(req op.ManagedRequest) bool {
	return req.From != nil && req.To != nil && *req.From == *req.To &&
		req.FromPart != nil && req.ToPart != nil && *req.FromPart > *req.ToPart
}

func (o *observer) managedHistory(ctx context.Context, id public.SessionID, q op.HistoryRange, bounds managedHistoryBounds, fromEnd bool, pageSize int32) ([]byte, error) {
	size, err := pagination.ValidatePageSize(pageSize, pagination.DefaultPageSize, pagination.MaxPageSize)
	if err != nil {
		return nil, err
	}
	var (
		head  op.HistoryHead
		items []managedRecord
		next  *op.HistoryRange
	)
	err = o.readRange(ctx, id, q, func(ctx context.Context, r db.Reader, session domain.Session, span store.CommitRange) error {
		records, more, readErr := o.svc.store.ListCommitPage(ctx, r, store.ListCommitsRangeParams{
			TenantID: o.tenant, SessionID: session.ID, Range: span, GroupLimit: size, FromEnd: fromEnd,
		})
		if readErr != nil {
			return readErr
		}
		head = historyHead(session)
		bounds.From = span.AfterCommitIndex + 1
		bounds.To = cloneInt64Ptr(span.UpToCommitIndex)
		if more != nil {
			next = &op.HistoryRange{
				ConversationID: q.ConversationID, RevertClock: &session.RevertClock,
				After: more.AfterCommitIndex, UpTo: more.UpToCommitIndex,
			}
		}
		items = make([]managedRecord, 0, len(records))
		for _, record := range records {
			if item := managedCommitRecord(record); item != nil {
				item.previewBody(q.ConversationID, head.RevertClock)
				items = append(items, *item)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return managedHistoryPageJSON(head, items, bounds, next, fromEnd, managedMaxReplyBytes)
}

func managedHistoryJSON(page op.HistoryPage) ([]byte, error) {
	items := make([]managedRecord, len(page.Items))
	for i := range page.Items {
		items[i] = managedRecordView(&page.Items[i])
		items[i].previewBody("", page.RevertClock)
	}
	return managedHistoryRecordsJSON(page.HistoryHead, items, page.Next, false)
}

func managedHistoryRecordsJSON(head op.HistoryHead, items []managedRecord, pageNext *op.HistoryRange, fromEnd bool) ([]byte, error) {
	bounds := managedHistoryBounds{From: 1}
	if len(items) > 0 && items[0].Pos != nil {
		bounds.From = items[0].Pos.CommitIndex
	}
	if pageNext != nil && pageNext.UpTo != nil {
		bounds.To = cloneInt64Ptr(pageNext.UpTo)
	} else if head.HeadCommitIndex > 0 {
		bounds.To = new(head.HeadCommitIndex)
	}
	return managedHistoryPageJSON(head, items, bounds, pageNext, fromEnd, managedMaxReplyBytes)
}

func managedUsageJSON(head op.HistoryHead, usage op.ConversationUsage) ([]byte, error) {
	return json.Marshal(struct {
		managedHead
		RequestCount        int64 `json:"request_count"`
		InputTokens         int64 `json:"input_tokens"`
		OutputTokens        int64 `json:"output_tokens"`
		CachedTokens        int64 `json:"cached_tokens"`
		CacheCreationTokens int64 `json:"cache_creation_tokens"`
		ReasoningTokens     int64 `json:"reasoning_tokens"`
		TotalTokens         int64 `json:"total_tokens"`
	}{
		managedHead(head), usage.RequestCount, usage.InputTokens, usage.OutputTokens, usage.CachedTokens,
		usage.CacheCreationTokens, usage.ReasoningTokens, usage.TotalTokens,
	})
}

func (o *observer) managedIndexPage(ctx context.Context, view managedAskView, req op.ManagedRequest) ([]byte, error) {
	var before *public.CommitPos
	if req.Before != "" {
		c, p, ok := strings.Cut(req.Before, ":")
		commit, cErr := strconv.ParseInt(c, 10, 64)
		part, pErr := strconv.ParseInt(p, 10, 32)
		if !ok || cErr != nil || pErr != nil || commit <= 0 || part < 0 || req.RevertClock == nil {
			return nil, turncontrol.Invalid("before", apperr.ViolationInvalidFormat, "expected a position and revision")
		}
		before = &public.CommitPos{CommitIndex: commit, PartIndex: int32(part)}
	}
	page, err := o.index(ctx, view.session.ID, &view.session.RevertClock, before, req.Limit)
	if err != nil {
		return nil, err
	}
	items := make([]managedRecord, len(page.Items))
	for i, item := range page.Items {
		if item.Anchor != nil {
			items[i] = managedRecordView(item.Anchor)
			items[i].previewBody("", page.RevertClock)
		} else if span := item.Work; span != nil {
			items[i].Work = &managedWork{
				(*managedPosition)(span.First), (*managedPosition)(span.Last), span.WorkCount, span.ProgressCount,
			}
		}
	}
	return json.Marshal(struct {
		managedHead
		Items            []managedRecord  `json:"items"`
		OpenPendingCount int64            `json:"open_pending_count"`
		NextBefore       *managedPosition `json:"next_before,omitzero"`
	}{managedHead(page.HistoryHead), items, page.OpenPendingCount, (*managedPosition)(page.NextBefore)})
}

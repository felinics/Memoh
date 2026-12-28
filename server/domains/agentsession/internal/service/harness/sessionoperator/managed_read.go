package sessionoperator

import (
	"context"
	"encoding/json/v2"
	"strconv"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	managedList      = "session list"
	managedConfigGet = "agent config get"
	managedIndex     = "agent index"
	managedUsage     = "agent usage"
)

// Only these projections cross the shared terminal boundary. Never serialize
// an observation, a message, a provider configuration or a raw history record.
type managedHead struct {
	RevertClock     int64 `json:"revert_clock"`
	HeadCommitIndex int64 `json:"head_commit_index"`
}

type managedPosition struct {
	CommitIndex int64 `json:"commit_index"`
	PartIndex   int32 `json:"part_index"`
}

type managedRecord struct {
	Pos        *managedPosition `json:"pos,omitzero"`
	CommitType op.HistoryKind   `json:"commit_type,omitzero"`
	MessageID  string           `json:"message_id,omitzero"`
	AskID      string           `json:"ask_id,omitzero"`
	Work       *managedWork     `json:"work,omitzero"`
}

type managedWork struct {
	First         *managedPosition `json:"first"`
	Last          *managedPosition `json:"last"`
	WorkCount     int64            `json:"work_count"`
	ProgressCount int64            `json:"progress_count"`
}

func (o *observer) managedRead(ctx context.Context, view managedAskView, req op.ManagedRequest) ([]byte, error) {
	switch req.Path {
	case managedList:
		return o.managedDirectory(ctx, req)
	case "agent status", managedConfigGet:
		return o.managedStatus(ctx, view, req)
	case managedIndex:
		return o.managedIndexPage(ctx, view, req)
	case "agent read", managedUsage:
		return o.managedRange(ctx, view, req)
	default:
		return nil, managedAskDenied()
	}
}

func (o *observer) managedDirectory(ctx context.Context, req op.ManagedRequest) ([]byte, error) {
	page, err := o.listConversations(ctx, req.Limit, req.PageToken, false)
	if err != nil {
		return nil, err
	}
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

func (o *observer) managedStatus(ctx context.Context, view managedAskView, req op.ManagedRequest) ([]byte, error) {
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
	return managedStatusJSON(page.State, page.RecordedMessageIDs)
}

func managedStatusJSON(state op.Observation, recorded []string) ([]byte, error) {
	return json.Marshal(struct {
		managedHead
		TurnClock          int64    `json:"turn_clock"`
		TurnOpen           bool     `json:"turn_open"`
		Stage              op.Stage `json:"stage"`
		Phase              string   `json:"phase,omitzero"`
		ActiveMessageID    string   `json:"active_message_id,omitzero"`
		PendingCount       int      `json:"pending_count"`
		PendingToolCount   int      `json:"pending_tool_count"`
		RecordedMessageIDs []string `json:"recorded_message_ids"`
	}{
		managedHead: managedHead(state.HistoryHead), TurnClock: state.TurnClock, TurnOpen: state.TurnOpen,
		Stage: state.Stage, Phase: state.Phase, ActiveMessageID: turnview.CustomerMessageID(state.ActiveMessageID),
		PendingCount: len(state.Pending), PendingToolCount: len(state.Tools), RecordedMessageIDs: recorded,
	})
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
		ModelConfigured bool   `json:"model_configured"`
		ReasoningEffort string `json:"reasoning_effort,omitzero"`
		ServiceTier     string `json:"service_tier,omitzero"`
		ThinkingBudget  int    `json:"thinking_budget_tokens,omitzero"`
	}{
		managedHead(state.HistoryHead), state.TurnClock, cfg.ProviderID.String(), string(cfg.Protocol),
		cfg.Model != "", string(cfg.ReasoningEffort), string(cfg.ServiceTier), cfg.ThinkingBudgetTokens,
	})
}

func managedRecordView(record *op.ObservedRecord) managedRecord {
	item := managedRecord{Pos: (*managedPosition)(&record.Pos), CommitType: record.CommitType}
	if record.Message != nil {
		switch content := record.Message.Content.(type) {
		case op.UserMessage:
			item.MessageID = turnview.CustomerMessageID(content.MessageID)
		case op.AnsweredAsk:
			item.MessageID = turnview.CustomerMessageID(content.MessageID)
			item.AskID = strconv.FormatInt(content.AskID, 10)
		}
	}
	return item
}

func (o *observer) managedRange(ctx context.Context, view managedAskView, req op.ManagedRequest) ([]byte, error) {
	q := op.HistoryRange{RevertClock: &view.session.RevertClock, UpTo: req.To, CommitTypes: make([]op.HistoryKind, len(req.Types))}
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
	page, err := o.history(ctx, id, q, req.Last > 0, max(req.First, req.Last))
	if err != nil {
		return nil, err
	}
	return managedHistoryJSON(page)
}

func managedHistoryJSON(page op.HistoryPage) ([]byte, error) {
	items := make([]managedRecord, len(page.Items))
	for i := range page.Items {
		items[i] = managedRecordView(&page.Items[i])
	}
	type nextRange struct {
		From int64  `json:"from"`
		To   *int64 `json:"to"`
	}
	var next *nextRange
	if page.Next != nil {
		next = &nextRange{page.Next.After + 1, page.Next.UpTo}
	}
	return json.Marshal(struct {
		managedHead
		Items []managedRecord `json:"items"`
		Next  *nextRange      `json:"next,omitzero"`
	}{managedHead(page.HistoryHead), items, next})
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

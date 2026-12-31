package agent

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"uuid"

	agentsessionv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const (
	maxFileInputBytes    = 256 << 10
	flagAgent            = "agent"
	cmdConfig            = "config"
	flagMessage          = "message"
	flagFile             = "file"
	flagModel            = "model"
	flagResume           = "resume"
	flagRevertClock      = "revert-clock"
	flagConfigID         = "command-id"
	flagCompactID        = "compact-command"
	flagRevertID         = "revert-command"
	flagMessageID        = "message-id"
	flagExpectedTurnClk  = "expected-turn-clock"
	fieldConversationID  = "conversation_id"
	fieldStatus          = "status"
	descConversationUUID = "Conversation UUID"
	descRevertClock      = "Expected revert clock"
	descMessageID        = "Idempotent message UUID"
	descTurnClock        = "Expected turn clock (auto-fetched when omitted)"
	descResume           = "Continue inference afterwards (true|false), or omit to keep the current execution intent"
)

// NewCommand builds the Kodex-aligned agent command group.
func NewCommand(rt *runtime.Runtime) *clikit.Command {
	cmd := &clikit.Command{
		Name:  flagAgent,
		Short: "Inspect and control agent conversations",
	}
	cmd.Add(
		listCommand(rt),
		spawnCommand(rt),
		statusCommand(rt),
		readCommand(rt),
		indexCommand(rt),
		usageCommand(rt),
		NewSQLCommand(rt),
		configCommand(rt),
		renameCommand(rt),
		textControlCommand(rt, "submit", "Submit a message to an existing conversation", "Message text", func(text string, req *agentsessionv1.SubmitControlRequest) {
			req.Action = &agentsessionv1.SubmitControlRequest_Input{Input: &agentsessionv1.ChatInput{Text: text}}
		}),
		textControlCommand(rt, "commit", "Record a progress note on a conversation", "Progress note text", func(text string, req *agentsessionv1.SubmitControlRequest) {
			req.Action = &agentsessionv1.SubmitControlRequest_Progress{Progress: &agentsessionv1.ChatProgress{Text: text}}
		}),
		resumeCommand(rt),
		stopCommand(rt),
		throwCommand(rt),
		compactCommand(rt),
		revertCommand(rt),
		forkCommand(rt),
	)
	return cmd
}

func listCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "list",
		Short: "List conversations or direct child subagents",
		Flags: []clikit.FlagSpec{
			{Name: "parent", Type: clikit.FlagString, Description: "Parent conversation UUID (lists direct child subagents when set)"},
			{Name: "include-archived", Type: clikit.FlagBool, Description: "Include archived conversations"},
			{Name: "page-size", Type: clikit.FlagInt32, Description: "Maximum items per page"},
			{Name: "page-token", Type: clikit.FlagString, Description: "Opaque pagination token"},
		},
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			req := &agentsessionv1.ListConversationsRequest{
				PageSize:        inv.Int32("page-size"),
				PageToken:       inv.String("page-token"),
				IncludeArchived: inv.Bool("include-archived"),
			}
			if parent := strings.TrimSpace(inv.String("parent")); parent != "" {
				req.ParentConversationId = &parent
			}
			res, err := agentsessionv1connect.NewAgentObservationServiceClient(rpc.Conn()).ListConversations(ctx, req)
			if err != nil {
				return err
			}
			rows := make([][]string, 0, len(res.GetItems()))
			for _, item := range res.GetItems() {
				status := "idle"
				if item.GetTurnOpen() {
					status = "running"
				} else if item.GetWaiting() {
					status = "waiting"
				}
				rows = append(rows, []string{
					item.GetConversationId(),
					item.GetSessionType(),
					item.GetTitle(),
					status,
					strconv.FormatInt(int64(item.GetChildCount()), 10),
				})
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: clikit.Table{
					Columns: []string{"CONVERSATION_ID", "TYPE", "TITLE", "STATUS", "CHILDREN"},
					Rows:    rows,
				},
			})
		},
	}
}

func spawnCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "spawn",
		Short: "Spawn a direct child subagent under a parent conversation",
		Flags: []clikit.FlagSpec{
			{Name: "parent", Short: "p", Type: clikit.FlagString, Required: true, Description: "Parent conversation UUID"},
			{Name: "name", Type: clikit.FlagString, Required: true, Description: "Subagent display name"},
			{Name: "role", Type: clikit.FlagString, Description: "Optional subagent role label"},
			{Name: flagMessage, Short: "m", Type: clikit.FlagString, Description: "Delegated task prompt"},
			{Name: flagFile, Type: clikit.FlagString, Description: "Read delegated task prompt from file"},
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Description: "Optional caller-assigned child conversation UUID"},
			{Name: flagMessageID, Type: clikit.FlagString, Description: descMessageID},
			{Name: "provider", Type: clikit.FlagString, Description: "Override LLM or ACP provider ID"},
			{Name: "acp-client", Type: clikit.FlagString, Description: "Override with an ACP client provider ID (llmp_...)"},
			{Name: flagModel, Type: clikit.FlagString, Description: "Override model ID"},
			{Name: "acp-config", Type: clikit.FlagStringList, Description: "ACP config option override as KEY=VALUE (repeatable)"},
			{Name: "reasoning-effort", Type: clikit.FlagString, Description: "Override reasoning effort"},
			{Name: "service-tier", Type: clikit.FlagString, Description: "Override service tier"},
			{Name: "workspace", Type: clikit.FlagString, Description: "Override workspace ID"},
			{Name: "workdir", Type: clikit.FlagString, Description: "Override working directory"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return runSpawnSubagent(ctx, rt, inv)
		},
	}
}

func runSpawnSubagent(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation) error {
	text, err := readMessageInput(inv)
	if err != nil {
		return err
	}
	rpc, err := rt.RPC(ctx, inv, true)
	if err != nil {
		return err
	}
	req, err := buildSpawnSubagentRequest(inv, text)
	if err != nil {
		return err
	}
	res, err := agentsessionv1connect.NewAgentChatServiceClient(rpc.Conn()).SpawnSubagent(ctx, req)
	if err != nil {
		return fmt.Errorf("spawn subagent (message_id=%s): %w", req.GetMessageId(), err)
	}
	return inv.Print(clikit.Result{
		Data: res,
		View: clikit.Fields{
			{Key: fieldConversationID, Value: res.GetConversationId()},
			{Key: "session_id", Value: res.GetSessionId()},
			{Key: "parent_conversation_id", Value: res.GetParentConversationId()},
			{Key: "root_conversation_id", Value: res.GetRootConversationId()},
			{Key: "message_id", Value: res.GetMessageId()},
			{Key: "completion_event_id", Value: res.GetCompletionEventId()},
		},
	})
}

func buildSpawnSubagentRequest(inv *clikit.Invocation, text string) (*agentsessionv1.SpawnSubagentRequest, error) {
	providerID, err := resolveProviderOrACPClient(inv)
	if err != nil {
		return nil, err
	}
	overrides, err := parseACPConfigOverridesFlag(inv.Strings("acp-config"))
	if err != nil {
		return nil, err
	}
	messageID := strings.TrimSpace(inv.String(flagMessageID))
	if messageID == "" {
		messageID = uuid.NewV7().String()
	}
	req := &agentsessionv1.SpawnSubagentRequest{
		ParentConversationId: strings.TrimSpace(inv.String("parent")),
		ConversationId:       strings.TrimSpace(inv.String(flagAgent)),
		MessageId:            messageID,
		Name:                 strings.TrimSpace(inv.String("name")),
		Role:                 strings.TrimSpace(inv.String("role")),
		Text:                 text,
		RequireAcp:           strings.TrimSpace(inv.String("acp-client")) != "",
	}
	if providerID != "" {
		req.ProviderId = &providerID
	}
	if len(overrides) > 0 {
		req.AcpConfigOverrides = overrides
	}
	if v := strings.TrimSpace(inv.String(flagModel)); v != "" {
		req.Model = &v
	}
	if inv.FlagSet("reasoning-effort") {
		v := strings.TrimSpace(inv.String("reasoning-effort"))
		req.ReasoningEffort = &v
	}
	if inv.FlagSet("service-tier") {
		v := strings.TrimSpace(inv.String("service-tier"))
		req.ServiceTier = &v
	}
	if v := strings.TrimSpace(inv.String("workspace")); v != "" {
		req.WorkspaceId = &v
	}
	if v := strings.TrimSpace(inv.String("workdir")); v != "" {
		req.WorkingDirectory = &v
	}
	return req, nil
}

func throwCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "throw",
		Short: "Fail an active turn explicitly with a failure reason",
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Required: true, Description: descConversationUUID},
			{Name: flagMessage, Short: "m", Type: clikit.FlagString, Description: "Failure reason text"},
			{Name: flagFile, Type: clikit.FlagString, Description: "Read failure reason text from file"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			reason, err := readMessageInput(inv)
			if err != nil {
				return err
			}
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			convID := inv.String(flagAgent)
			stRes, err := agentsessionv1connect.NewAgentObservationServiceClient(rpc.Conn()).GetConversationState(ctx, &agentsessionv1.GetConversationStateRequest{
				ConversationId: convID,
			})
			if err != nil {
				return err
			}
			st := stRes.GetState()
			req := &agentsessionv1.StopTurnRequest{
				ConversationId: convID,
				FailureMessage: &reason,
			}
			if st.GetActiveMessageId() != "" {
				req.MessageId = st.GetActiveMessageId()
			} else {
				req.TargetTurn = &agentsessionv1.SessionTurnTarget{
					RevertClock: st.GetRevertClock(),
					TurnClock:   st.GetTurnClock(),
				}
			}
			if err = rt.VerifyRevision(ctx, inv); err != nil {
				return err
			}
			res, err := agentsessionv1connect.NewAgentChatServiceClient(rpc.Conn()).StopTurn(ctx, req)
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: clikit.Fields{
					{Key: fieldConversationID, Value: convID},
					{Key: fieldStatus, Value: "failure_requested"},
					{Key: "failure_message", Value: reason},
				},
			})
		},
	}
}

func statusCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "status",
		Short: "Show conversation state, turn clock, and settings",
		Flags: []clikit.FlagSpec{
			{Name: flagCompactID, Type: clikit.FlagString, Description: "Look up a compaction command UUID"},
			{Name: flagRevertID, Type: clikit.FlagString, Description: "Look up a rewind command UUID"},
			{Name: flagRevertClock, Type: clikit.FlagInt64, Description: "Original command revision"},
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Required: true, Description: descConversationUUID},
		},
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			if inv.FlagSet(flagCompactID) || inv.FlagSet(flagRevertID) || inv.FlagSet(flagRevertClock) {
				return lookupControl(ctx, rt, inv)
			}
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			res, err := agentsessionv1connect.NewAgentObservationServiceClient(rpc.Conn()).GetConversationState(ctx, &agentsessionv1.GetConversationStateRequest{
				ConversationId: conversationID(inv),
			})
			if err != nil {
				return err
			}
			st := res.GetState()
			fields := clikit.Fields{
				{Key: fieldConversationID, Value: conversationID(inv)},
				{Key: "session_type", Value: st.GetSessionType()},
				{Key: "parent_conversation_id", Value: st.GetParentConversationId()},
				{Key: "root_conversation_id", Value: st.GetRootConversationId()},
				{Key: "title", Value: st.GetTitle()},
				{Key: "turn_clock", Value: strconv.FormatInt(st.GetTurnClock(), 10)},
				{Key: "revert_clock", Value: strconv.FormatInt(st.GetRevertClock(), 10)},
				{Key: "head_commit_index", Value: strconv.FormatInt(st.GetHeadCommitIndex(), 10)},
				{Key: "turn_open", Value: strconv.FormatBool(st.GetTurnOpen())},
				{Key: "current_turn_stopped_event_id", Value: st.GetCurrentTurnStoppedEventId()},
				{Key: "last_turn_stopped_event_id", Value: st.GetLastTurnStoppedEventId()},
				{Key: "next_turn_stopped_event_id", Value: st.GetNextTurnStoppedEventId()},
				{Key: "completion_event_id", Value: st.GetCompletionEventId()},
				{Key: "outcome", Value: st.GetOutcome().String()},
			}
			// Only session status takes an argument. Agent status keeps its released fields.
			if len(inv.Args) > 0 {
				fields = append(fields,
					clikit.Field{Key: "stage", Value: st.GetStage()},
					clikit.Field{Key: "phase", Value: st.GetPhase()},
				)
			}
			return inv.Print(clikit.Result{Data: res, View: fields})
		},
	}
}

func readCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "read",
		Short: "Read or count conversation history records",
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Required: true, Description: descConversationUUID},
			{Name: flagRevertClock, Type: clikit.FlagInt64, Description: descRevertClock},
			{Name: "from", Type: clikit.FlagInt64, Description: "Inclusive lower commit index"},
			{Name: "to", Type: clikit.FlagInt64, Description: "Inclusive upper commit index"},
			{Name: "types", Type: clikit.FlagStringList, Description: "Filter by persisted commit types"},
			{Name: "first", Type: clikit.FlagInt32, Description: "Read first N matching commit groups"},
			{Name: "last", Type: clikit.FlagInt32, Description: "Read last N matching commit groups"},
			{Name: flagBody, ValueName: "COMMIT|NEXT_BODY", Description: "Read visible text in one commit or continue with next_body"},
			{Name: "count", Type: clikit.FlagBool, Description: "Return only the matching record count"},
		},
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return runRead(ctx, rt, inv)
		},
	}
}

func runRead(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation) error {
	if inv.FlagSet(flagBody) {
		return runBody(ctx, rt, inv)
	}
	if inv.FlagSet("first") && inv.FlagSet("last") {
		return clikit.Usagef("pass either --first or --last, not both")
	}
	rpc, err := rt.RPC(ctx, inv, true)
	if err != nil {
		return err
	}
	rng := buildConversationRange(inv)
	client := agentsessionv1connect.NewAgentObservationServiceClient(rpc.Conn())
	if inv.Bool("count") {
		res, countErr := client.CountConversationHistory(ctx, &agentsessionv1.CountConversationHistoryRequest{Range: rng})
		if countErr != nil {
			return countErr
		}
		return inv.Print(clikit.Result{
			Data: res,
			View: clikit.Fields{
				{Key: "count", Value: strconv.FormatInt(res.GetCount(), 10)},
				{Key: "head_commit_index", Value: strconv.FormatInt(res.GetHeadCommitIndex(), 10)},
				{Key: "revert_clock", Value: strconv.FormatInt(res.GetRevertClock(), 10)},
			},
		})
	}
	req := &agentsessionv1.GetConversationHistoryRequest{Range: rng}
	if inv.FlagSet("first") {
		req.PageSize = inv.Int32("first")
	}
	if inv.FlagSet("last") {
		req.PageSize = inv.Int32("last")
		req.FromEnd = true
	}
	res, histErr := client.GetConversationHistory(ctx, req)
	if histErr != nil {
		return histErr
	}
	return inv.Print(clikit.Result{Data: res})
}

func buildConversationRange(inv *clikit.Invocation) *agentsessionv1.ConversationRange {
	rng := &agentsessionv1.ConversationRange{
		ConversationId: conversationID(inv),
		CommitTypes:    inv.Strings("types"),
	}
	if inv.FlagSet(flagRevertClock) {
		v := inv.Int64(flagRevertClock)
		rng.ExpectedRevertClock = &v
	}
	if inv.FlagSet("from") && inv.Int64("from") > 0 {
		rng.AfterCommitIndex = inv.Int64("from") - 1
	}
	if inv.FlagSet("to") {
		v := inv.Int64("to")
		rng.UpToCommitIndex = &v
	}
	return rng
}

func indexCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "index",
		Short: "Read conversation anchor index",
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Required: true, Description: descConversationUUID},
			{Name: flagRevertClock, Type: clikit.FlagInt64, Description: descRevertClock},
			{Name: "limit", Type: clikit.FlagInt32, Description: "Maximum number of anchors"},
		},
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			req := &agentsessionv1.GetConversationIndexRequest{
				ConversationId: inv.String(flagAgent),
				PageSize:       inv.Int32("limit"),
			}
			if inv.FlagSet(flagRevertClock) {
				v := inv.Int64(flagRevertClock)
				req.ExpectedRevertClock = &v
			}
			res, err := agentsessionv1connect.NewAgentObservationServiceClient(rpc.Conn()).GetConversationIndex(ctx, req)
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{Data: res})
		},
	}
}

func usageCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "usage",
		Short: "Show aggregated token usage for a conversation",
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Required: true, Description: descConversationUUID},
			{Name: flagRevertClock, Type: clikit.FlagInt64, Description: descRevertClock},
			{Name: "from", Type: clikit.FlagInt64, Description: "Inclusive lower commit index"},
			{Name: "to", Type: clikit.FlagInt64, Description: "Inclusive upper commit index"},
		},
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			req := &agentsessionv1.GetConversationUsageRequest{
				ConversationId: conversationID(inv),
			}
			if inv.FlagSet(flagRevertClock) {
				v := inv.Int64(flagRevertClock)
				req.ExpectedRevertClock = &v
			}
			if inv.FlagSet("from") && inv.Int64("from") > 0 {
				req.AfterCommitIndex = inv.Int64("from") - 1
			}
			if inv.FlagSet("to") {
				v := inv.Int64("to")
				req.UpToCommitIndex = &v
			}
			res, err := agentsessionv1connect.NewAgentObservationServiceClient(rpc.Conn()).GetConversationUsage(ctx, req)
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: clikit.Fields{
					{Key: "request_count", Value: strconv.FormatInt(res.GetRequestCount(), 10)},
					{Key: "input_tokens", Value: strconv.FormatInt(res.GetInputTokens(), 10)},
					{Key: "output_tokens", Value: strconv.FormatInt(res.GetOutputTokens(), 10)},
					{Key: "cached_tokens", Value: strconv.FormatInt(res.GetCachedTokens(), 10)},
					{Key: "reasoning_tokens", Value: strconv.FormatInt(res.GetReasoningTokens(), 10)},
					{Key: "total_tokens", Value: strconv.FormatInt(res.GetTotalTokens(), 10)},
				},
			})
		},
	}
}

func configCommand(rt *runtime.Runtime) *clikit.Command {
	cmd := &clikit.Command{
		Name:  cmdConfig,
		Short: "Inspect or update conversation model configuration",
	}
	cmd.Add(configGetCommand(rt), configSetCommand(rt))
	return cmd
}

func configGetCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "get",
		Short: "Show current conversation model settings",
		Flags: []clikit.FlagSpec{
			{Name: flagConfigID, Type: clikit.FlagString, Description: "Look up a configuration command UUID"},
			{Name: flagRevertClock, Type: clikit.FlagInt64, Description: "Original command revision"},
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Required: true, Description: descConversationUUID},
		},
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			if inv.FlagSet(flagConfigID) || inv.FlagSet(flagRevertClock) {
				return lookupControl(ctx, rt, inv)
			}
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			res, err := agentsessionv1connect.NewAgentObservationServiceClient(rpc.Conn()).GetConversationState(ctx, &agentsessionv1.GetConversationStateRequest{
				ConversationId: conversationID(inv),
			})
			if err != nil {
				return err
			}
			cfg := res.GetState().GetSettings()
			fields := clikit.Fields{
				{Key: "provider_id", Value: cfg.GetProviderId()},
				{Key: "protocol", Value: cfg.GetProtocol()},
				{Key: "model", Value: cfg.GetModel()},
				{Key: "reasoning_effort", Value: cfg.GetReasoningEffort()},
				{Key: "service_tier", Value: cfg.GetServiceTier()},
				{Key: "workspace_id", Value: cfg.GetWorkspaceId()},
				{Key: "working_directory", Value: cfg.GetWorkingDirectory()},
			}
			if overrides := cfg.GetAcpConfigOverrides(); len(overrides) > 0 {
				pairs := make([]string, 0, len(overrides))
				for _, k := range slices.Sorted(maps.Keys(overrides)) {
					pairs = append(pairs, k+"="+overrides[k])
				}
				fields = append(fields, clikit.Field{Key: "acp_config", Value: strings.Join(pairs, ", ")})
			}
			return inv.Print(clikit.Result{
				Data: cfg,
				View: fields,
			})
		},
	}
}

func configSetCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "set",
		Short: "Update conversation model settings",
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Required: true, Description: descConversationUUID},
			{Name: flagMessageID, Type: clikit.FlagString, Description: descMessageID},
			{Name: flagExpectedTurnClk, Type: clikit.FlagInt64, Description: descTurnClock},
			{Name: flagResume, Type: clikit.FlagExplicitBool, Description: descResume},
			{Name: "provider", Type: clikit.FlagString, Description: "LLM provider ID (llmp_...)"},
			{Name: "acp-client", Type: clikit.FlagString, Description: "ACP client provider ID (llmp_...)"},
			{Name: "model", Type: clikit.FlagString, Description: "Model identifier"},
			{Name: "acp-config", Type: clikit.FlagStringList, Description: "ACP config option override as KEY=VALUE (repeatable)"},
			{Name: "replace-acp-config", Type: clikit.FlagBool, Description: "Replace existing ACP config overrides instead of merging"},
			{Name: "reasoning-effort", Type: clikit.FlagString, Description: "Reasoning effort level"},
			{Name: "thinking-budget-tokens", Type: clikit.FlagInt32, Description: "Thinking budget tokens"},
			{Name: "service-tier", Type: clikit.FlagString, Description: "Service tier"},
			{Name: "workspace", Type: clikit.FlagString, Description: "Bind conversation to a workspace ID (wks_...)"},
			{Name: "workdir", Type: clikit.FlagString, Description: "Working directory inside the bound workspace"},
			{Name: "clear-workspace", Type: clikit.FlagBool, Description: "Unbind the conversation's workspace"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			cfg, err := buildChatConfig(inv)
			if err != nil {
				return err
			}
			return submitControl(ctx, rt, inv, func(req *agentsessionv1.SubmitControlRequest) {
				req.Action = &agentsessionv1.SubmitControlRequest_Config{Config: cfg}
			})
		},
	}
}

func buildChatConfig(inv *clikit.Invocation) (*agentsessionv1.ChatConfig, error) {
	providerID, err := resolveProviderOrACPClient(inv)
	if err != nil {
		return nil, err
	}
	overrides, err := parseACPConfigOverridesFlag(inv.Strings("acp-config"))
	if err != nil {
		return nil, err
	}
	cfg := &agentsessionv1.ChatConfig{
		ProviderId:                providerID,
		Model:                     strings.TrimSpace(inv.String("model")),
		Resume:                    explicitResume(inv),
		ClearWorkspace:            inv.Bool("clear-workspace"),
		ReplaceAcpConfigOverrides: inv.Bool("replace-acp-config"),
		AcpConfigOverrides:        overrides,
	}
	applyOptionalChatConfigFlags(inv, cfg)
	return cfg, nil
}

// Leave the choice unset when the flag is omitted. Only the worker sees the
// state in which the command runs.
func explicitResume(inv *clikit.Invocation) *bool {
	if !inv.FlagSet(flagResume) {
		return nil
	}
	return new(inv.Bool(flagResume))
}

func resolveProviderOrACPClient(inv *clikit.Invocation) (string, error) {
	providerID := strings.TrimSpace(inv.String("provider"))
	acpClientID := strings.TrimSpace(inv.String("acp-client"))
	if providerID != "" && acpClientID != "" {
		return "", clikit.Usagef("--provider and --acp-client cannot be combined")
	}
	if acpClientID != "" {
		return acpClientID, nil
	}
	return providerID, nil
}

func parseACPConfigOverridesFlag(rawOverrides []string) (map[string]string, error) {
	if len(rawOverrides) == 0 {
		return map[string]string{}, nil
	}
	parsed := make(map[string]string, len(rawOverrides))
	for _, entry := range rawOverrides {
		k, v, ok := strings.Cut(entry, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, clikit.Usagef("invalid --acp-config %q: expected KEY=VALUE", entry)
		}
		parsed[k] = strings.TrimSpace(v)
	}
	return parsed, nil
}

func applyOptionalChatConfigFlags(inv *clikit.Invocation, cfg *agentsessionv1.ChatConfig) {
	if inv.FlagSet("reasoning-effort") {
		v := inv.String("reasoning-effort")
		cfg.ReasoningEffort = &v
	}
	if inv.FlagSet("thinking-budget-tokens") {
		v := inv.Int32("thinking-budget-tokens")
		cfg.ThinkingBudgetTokens = &v
	}
	if inv.FlagSet("service-tier") {
		v := inv.String("service-tier")
		cfg.ServiceTier = &v
	}
	if inv.FlagSet("workspace") {
		v := strings.TrimSpace(inv.String("workspace"))
		cfg.WorkspaceId = &v
	}
	if inv.FlagSet("workdir") {
		v := inv.String("workdir")
		cfg.WorkingDirectory = &v
	}
}

func renameCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "rename",
		Short: "Rename a conversation",
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Required: true, Description: descConversationUUID},
			{Name: "name", Type: clikit.FlagString, Required: true, Description: "New conversation title"},
		},
		Annotations: clikit.Annotations{Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			res, err := agentsessionv1connect.NewAgentChatServiceClient(rpc.Conn()).RenameConversation(ctx, &agentsessionv1.RenameConversationRequest{
				ConversationId: inv.String(flagAgent),
				Title:          inv.String("name"),
			})
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: clikit.Fields{
					{Key: fieldConversationID, Value: inv.String(flagAgent)},
					{Key: "title", Value: inv.String("name")},
				},
			})
		},
	}
}

func revertCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "revert",
		Short: "Rewind an idle conversation to a commit index",
		Flags: []clikit.FlagSpec{
			{Name: flagMessageID, Type: clikit.FlagString, Description: descMessageID},
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Required: true, Description: descConversationUUID},
			{Name: "until-exclusive", Type: clikit.FlagInt64, Required: true, Description: "Keep commits strictly before this index (1-based, >= 2)"},
			{Name: "expected-revert-clock", Type: clikit.FlagInt64, Description: "Expected revert clock (auto-fetched when omitted)"},
			{Name: flagResume, Type: clikit.FlagExplicitBool, Required: true, Description: "Resume inference after reverting (true|false)"},
		},
		Annotations: clikit.Annotations{Destructive: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			untilExcl := inv.Int64("until-exclusive")
			if untilExcl < 2 {
				return clikit.Usagef("--until-exclusive must be >= 2 to preserve initialization")
			}
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			convID := inv.String(flagAgent)
			revertClock := inv.Int64("expected-revert-clock")
			if !inv.FlagSet("expected-revert-clock") {
				stRes, stErr := agentsessionv1connect.NewAgentObservationServiceClient(rpc.Conn()).GetConversationState(ctx, &agentsessionv1.GetConversationStateRequest{
					ConversationId: convID,
				})
				if stErr != nil {
					return stErr
				}
				revertClock = stRes.GetState().GetRevertClock()
			}
			if err = rt.VerifyRevision(ctx, inv); err != nil {
				return err
			}
			id := inv.String(flagMessageID)
			if id == "" {
				id = uuid.NewV7().String()
			}
			res, err := agentsessionv1connect.NewAgentChatServiceClient(rpc.Conn()).RevertConversation(ctx, &agentsessionv1.RevertConversationRequest{
				CommandId:           id,
				ConversationId:      convID,
				ExpectedRevertClock: revertClock,
				TargetCommitIndex:   untilExcl - 1,
				Resume:              inv.Bool(flagResume),
			})
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{Data: res, View: receiptFields(res.GetReceipt())})
		},
	}
}

func forkCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "fork",
		Short: "Fork an idle conversation into a new independent conversation",
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Required: true, Description: "Source conversation UUID"},
			{Name: "target", Type: clikit.FlagString, Description: "Target conversation UUID (auto-generated UUIDv7 when omitted)"},
			{Name: "expected-revert-clock", Type: clikit.FlagInt64, Description: "Expected revert clock (auto-fetched when omitted)"},
			{Name: "commit-index", Type: clikit.FlagInt64, Description: "Optional inclusive commit index to fork through"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			convID := inv.String(flagAgent)
			targetID := strings.TrimSpace(inv.String("target"))
			if targetID == "" {
				targetID = uuid.NewV7().String()
			}
			revertClock := inv.Int64("expected-revert-clock")
			if !inv.FlagSet("expected-revert-clock") {
				stRes, stErr := agentsessionv1connect.NewAgentObservationServiceClient(rpc.Conn()).GetConversationState(ctx, &agentsessionv1.GetConversationStateRequest{
					ConversationId: convID,
				})
				if stErr != nil {
					return stErr
				}
				revertClock = stRes.GetState().GetRevertClock()
			}
			req := &agentsessionv1.ForkConversationRequest{
				ConversationId:       convID,
				TargetConversationId: targetID,
				ExpectedRevertClock:  revertClock,
			}
			if inv.FlagSet("commit-index") {
				v := inv.Int64("commit-index")
				req.TargetCommitIndex = &v
			}
			if err = rt.VerifyRevision(ctx, inv); err != nil {
				return err
			}
			res, err := agentsessionv1connect.NewAgentChatServiceClient(rpc.Conn()).ForkConversation(ctx, req)
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: clikit.Fields{
					{Key: fieldConversationID, Value: res.GetConversationId()},
				},
			})
		},
	}
}

func textControlCommand(rt *runtime.Runtime, name, short, msgDesc string, setAction func(string, *agentsessionv1.SubmitControlRequest)) *clikit.Command {
	return &clikit.Command{
		Name:  name,
		Short: short,
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Required: true, Description: descConversationUUID},
			{Name: flagMessageID, Type: clikit.FlagString, Description: descMessageID},
			{Name: flagExpectedTurnClk, Type: clikit.FlagInt64, Description: descTurnClock},
			{Name: flagMessage, Type: clikit.FlagString, Description: msgDesc},
			{Name: flagFile, Type: clikit.FlagString, Description: "Read text from a local file"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			text, err := readMessageInput(inv)
			if err != nil {
				return err
			}
			return submitControl(ctx, rt, inv, func(req *agentsessionv1.SubmitControlRequest) {
				setAction(text, req)
			})
		},
	}
}

func resumeCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  flagResume,
		Short: "Resume a paused conversation",
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Required: true, Description: descConversationUUID},
			{Name: flagMessageID, Type: clikit.FlagString, Description: descMessageID},
			{Name: flagExpectedTurnClk, Type: clikit.FlagInt64, Description: descTurnClock},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return submitControl(ctx, rt, inv, func(req *agentsessionv1.SubmitControlRequest) {
				req.Action = &agentsessionv1.SubmitControlRequest_Resume{Resume: &agentsessionv1.ChatResume{}}
			})
		},
	}
}

func stopCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "stop",
		Short: "Stop an active turn in a conversation",
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Required: true, Description: descConversationUUID},
			{Name: flagMessageID, Type: clikit.FlagString, Description: "Active message UUID to stop"},
			{Name: "failure-message", Type: clikit.FlagString, Description: "Optional explicit failure notice"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			req := &agentsessionv1.StopTurnRequest{
				ConversationId: inv.String(flagAgent),
				MessageId:      strings.TrimSpace(inv.String(flagMessageID)),
			}
			if inv.FlagSet("failure-message") {
				v := inv.String("failure-message")
				req.FailureMessage = &v
			}
			return stopTurn(ctx, rt, inv, req)
		},
	}
}

// stopTurn sends req once. Without a message ID it targets the turn observed
// now, so a turn that starts later is never stopped.
func stopTurn(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation, req *agentsessionv1.StopTurnRequest) error {
	rpc, err := rt.RPC(ctx, inv, true)
	if err != nil {
		return err
	}
	if req.GetMessageId() == "" {
		stRes, stErr := agentsessionv1connect.NewAgentObservationServiceClient(rpc.Conn()).GetConversationState(ctx, &agentsessionv1.GetConversationStateRequest{
			ConversationId: req.GetConversationId(),
		})
		if stErr != nil {
			return stErr
		}
		st := stRes.GetState()
		if st.GetActiveMessageId() != "" {
			req.MessageId = st.GetActiveMessageId()
		} else {
			req.TargetTurn = &agentsessionv1.SessionTurnTarget{
				RevertClock: st.GetRevertClock(),
				TurnClock:   st.GetTurnClock(),
			}
		}
	}
	if err = rt.VerifyRevision(ctx, inv); err != nil {
		return err
	}
	res, err := agentsessionv1connect.NewAgentChatServiceClient(rpc.Conn()).StopTurn(ctx, req)
	if err != nil {
		return err
	}
	return inv.Print(clikit.Result{
		Data: res,
		View: clikit.Message("Stop requested for conversation " + req.GetConversationId()),
	})
}

func compactCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "compact",
		Short: "Compact conversation history",
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Required: true, Description: descConversationUUID},
			{Name: flagMessageID, Type: clikit.FlagString, Description: descMessageID},
			{Name: flagExpectedTurnClk, Type: clikit.FlagInt64, Description: descTurnClock},
			{Name: flagResume, Type: clikit.FlagExplicitBool, Description: descResume},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return submitControl(ctx, rt, inv, func(req *agentsessionv1.SubmitControlRequest) {
				req.Action = &agentsessionv1.SubmitControlRequest_Compact{Compact: &agentsessionv1.ChatCompact{Resume: explicitResume(inv)}}
			})
		},
	}
}

func submitControl(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation, setAction func(*agentsessionv1.SubmitControlRequest)) error {
	rpc, err := rt.RPC(ctx, inv, true)
	if err != nil {
		return err
	}
	convID := conversationID(inv)
	msgID := strings.TrimSpace(inv.String(flagMessageID))
	if msgID == "" {
		msgID = uuid.NewV7().String()
	}
	var clock int64
	if inv.FlagSet(flagExpectedTurnClk) {
		clock = inv.Int64(flagExpectedTurnClk)
	} else {
		stRes, stErr := agentsessionv1connect.NewAgentObservationServiceClient(rpc.Conn()).GetConversationState(ctx, &agentsessionv1.GetConversationStateRequest{
			ConversationId: convID,
		})
		if stErr != nil {
			return stErr
		}
		clock = stRes.GetState().GetTurnClock()
	}
	if err = rt.VerifyRevision(ctx, inv); err != nil {
		return err
	}
	req := &agentsessionv1.SubmitControlRequest{
		ConversationId:    convID,
		MessageId:         msgID,
		ExpectedTurnClock: clock,
	}
	setAction(req)
	res, err := agentsessionv1connect.NewAgentChatServiceClient(rpc.Conn()).SubmitControl(ctx, req)
	if err != nil {
		return err
	}
	if res.GetReceipt() != nil {
		return inv.Print(clikit.Result{Data: res, View: receiptFields(res.GetReceipt())})
	}
	return inv.Print(clikit.Result{
		Data: res,
		View: clikit.Fields{
			{Key: fieldConversationID, Value: res.GetConversationId()},
			{Key: "message_id", Value: res.GetMessageId()},
		},
	})
}

func lookupControl(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation) error {
	req := &agentsessionv1.GetConversationStateRequest{ConversationId: conversationID(inv)}
	for flag, kind := range map[string]string{flagConfigID: cmdConfig, flagCompactID: "compact", flagRevertID: "revert"} {
		if !inv.FlagSet(flag) {
			continue
		}
		id, err := uuid.Parse(inv.String(flag))
		if err != nil || id == uuid.Nil() || req.GetCommandId() != "" {
			return clikit.Usagef("select one command UUID")
		}
		req.CommandId, req.CommandKind = id.String(), kind
	}
	if req.GetCommandId() == "" || inv.Int64(flagRevertClock) < 0 {
		return clikit.Usagef("expected a command UUID and nonnegative revision")
	}
	if inv.FlagSet(flagRevertClock) {
		req.CommandRevertClock = new(inv.Int64(flagRevertClock))
	}
	rpc, err := rt.RPC(ctx, inv, true)
	if err != nil {
		return err
	}
	res, err := agentsessionv1connect.NewAgentObservationServiceClient(rpc.Conn()).GetConversationState(ctx, req)
	if err != nil {
		return err
	}
	receipt := res.GetReceipt()
	if !matchesControlReceipt(req, receipt) {
		receipt = &agentsessionv1.ControlReceipt{CommandId: req.GetCommandId(), Kind: req.GetCommandKind(), RevertClock: req.CommandRevertClock, Status: "unknown"}
	}
	return inv.Print(clikit.Result{Data: receipt, View: receiptFields(receipt)})
}

func matchesControlReceipt(req *agentsessionv1.GetConversationStateRequest, receipt *agentsessionv1.ControlReceipt) bool {
	return receipt != nil && receipt.GetCommandId() == req.GetCommandId() && receipt.GetKind() == req.GetCommandKind() &&
		(req.CommandRevertClock == nil || receipt.RevertClock != nil && receipt.GetRevertClock() == req.GetCommandRevertClock())
}

func receiptFields(r *agentsessionv1.ControlReceipt) clikit.Fields {
	fields := clikit.Fields{{Key: "command_id", Value: r.GetCommandId()}, {Key: fieldStatus, Value: r.GetStatus()}}
	add := func(key, value string) {
		if value != "" {
			fields = append(fields, clikit.Field{Key: key, Value: value})
		}
	}
	if r == nil {
		return fields
	}
	if r.RevertClock != nil {
		add("revert_clock", strconv.FormatInt(r.GetRevertClock(), 10))
	}
	if r.CommitIndex != nil {
		add("commit_index", strconv.FormatInt(r.GetCommitIndex(), 10))
	}
	if r.ResultingRevertClock != nil {
		add("resulting_revert_clock", strconv.FormatInt(r.GetResultingRevertClock(), 10))
	}
	add("provider_id", r.GetProviderId())
	add("model", r.GetModel())
	add("rejection_code", r.GetRejectionCode())
	add("resume_command_id", r.GetResumeCommandId())
	add("resume_status", r.GetResumeStatus())
	add("resume_error_code", r.GetResumeErrorCode())
	return fields
}

func readMessageInput(inv *clikit.Invocation) (string, error) {
	hasMsg := inv.FlagSet(flagMessage)
	hasFile := inv.FlagSet(flagFile)
	if hasMsg == hasFile {
		return "", clikit.Usagef("pass exactly one of --message or --file")
	}
	if hasMsg {
		v := inv.String(flagMessage)
		if strings.TrimSpace(v) == "" {
			return "", clikit.Usagef("--message must not be empty")
		}
		return v, nil
	}
	data, err := os.ReadFile(inv.String(flagFile))
	if err != nil {
		return "", clikit.Usagef("read --file: %v", err)
	}
	if len(data) == 0 || len(data) > maxFileInputBytes || strings.TrimSpace(string(data)) == "" {
		return "", clikit.Usagef("--file is empty or exceeds maximum length")
	}
	return string(data), nil
}

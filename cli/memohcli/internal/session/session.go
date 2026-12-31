package session

import (
	"context"
	"os"
	"slices"
	"strings"
	"uuid"

	"connectrpc.com/connect/v2"

	agentsessionv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	llmrequestsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1/llmrequestsv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/agent"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

const (
	maxFileInputBytes = 256 << 10
	commandNew        = "new"
	flagACPClient     = "acp-client"
	flagAgent         = "agent"
	flagMessageID     = "message-id"
	flagParent        = "parent"
	descConversation  = "Conversation UUID"
	fieldConversation = "conversation_id"
)

// NewCommand builds the Kodex-aligned session command group.
func NewCommand(rt *runtime.Runtime) *clikit.Command {
	observeClient := func(ctx context.Context, inv *clikit.Invocation) (agentsessionv1connect.AgentObservationServiceClient, error) {
		rpc, err := rt.RPC(ctx, inv, true)
		if err != nil {
			return nil, err
		}
		return agentsessionv1connect.NewAgentObservationServiceClient(rpc.Conn()), nil
	}

	cmd := &clikit.Command{
		Name:  "session",
		Short: "Manage and query agent sessions",
	}
	cmd.Add(
		clikit.Unary("list", "List your conversations in the active team", observeClient, agentsessionv1connect.AgentObservationServiceClient.ListConversations,
			clikit.Annotate(clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true}),
			clikit.ExtraFlagSpecs(clikit.FlagSpec{Name: flagParent, Type: clikit.FlagString, ValueName: "UUID", Description: "List direct children of this conversation (short for --parent-conversation-id)"}),
			clikit.Prepare(applyParent),
		),
		agent.NewSQLCommand(rt),
		spawnCommand(rt),
		newCommand(rt),
		agent.SessionDelegateCommand(rt),
		agent.SessionSendCommand(rt),
		agent.SessionResumeCommand(rt),
		agent.SessionCompactCommand(rt),
		agent.SessionStopCommand(rt),
		renameCommand(rt),
		archiveCommand(rt, "archive", "Archive a conversation", true),
		archiveCommand(rt, "unarchive", "Restore an archived conversation", false),
		deleteCommand(rt),
	)
	return cmd.Add(agent.SessionReadCommands(rt)...)
}

func applyParent(_ context.Context, inv *clikit.Invocation, req *agentsessionv1.ListConversationsRequest) error {
	if !inv.FlagSet(flagParent) {
		return nil
	}
	if req.ParentConversationId != nil {
		return clikit.Usagef("--parent cannot be combined with --parent-conversation-id or a parent in --data")
	}
	parent := inv.String(flagParent)
	if err := agent.ValidateConversationID(parent); err != nil {
		return err
	}
	req.ParentConversationId = &parent
	return nil
}

func resolveSessionTarget(inv *clikit.Invocation) (string, error) {
	hasArg := len(inv.Args) > 0
	hasFlag := inv.FlagSet(flagAgent)
	if hasArg && hasFlag {
		return "", clikit.Usagef("pass either a positional conversation UUID or --%s, not both", flagAgent)
	}
	if !hasArg && !hasFlag {
		return "", clikit.Usagef("a conversation UUID is required (pass <uuid> or --%s UUID)", flagAgent)
	}
	raw := strings.TrimSpace(inv.String(flagAgent))
	if hasArg {
		raw = inv.Args[0]
	}
	if err := agent.ValidateConversationID(raw); err != nil {
		return "", err
	}
	return raw, nil
}

func renameCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "rename",
		Short: "Rename a conversation",
		Args:  []clikit.ArgSpec{{Name: "uuid", Description: descConversation}},
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Description: descConversation},
			{Name: "name", Type: clikit.FlagString, Required: true, Description: "New conversation title"},
		},
		Annotations: clikit.Annotations{Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			convID, err := resolveSessionTarget(inv)
			if err != nil {
				return err
			}
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			res, err := agentsessionv1connect.NewAgentChatServiceClient(rpc.Conn()).RenameConversation(ctx, &agentsessionv1.RenameConversationRequest{
				ConversationId: convID,
				Title:          inv.String("name"),
			})
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: clikit.Fields{
					{Key: fieldConversation, Value: convID},
					{Key: "title", Value: inv.String("name")},
				},
			})
		},
	}
}

func archiveCommand(rt *runtime.Runtime, name, short string, archived bool) *clikit.Command {
	return &clikit.Command{
		Name:  name,
		Short: short,
		Args:  []clikit.ArgSpec{{Name: "uuid", Description: descConversation}},
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Description: descConversation},
		},
		Annotations: clikit.Annotations{Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			convID, err := resolveSessionTarget(inv)
			if err != nil {
				return err
			}
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			res, err := agentsessionv1connect.NewAgentChatServiceClient(rpc.Conn()).SetConversationArchived(ctx, &agentsessionv1.SetConversationArchivedRequest{
				ConversationId: convID,
				Archived:       archived,
			})
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: clikit.Fields{
					{Key: fieldConversation, Value: convID},
					{Key: "archived", Value: map[bool]string{true: "true", false: "false"}[archived]},
				},
			})
		},
	}
}

func deleteCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "delete",
		Short: "Delete a conversation permanently",
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Required: true, Description: descConversation},
		},
		Annotations: clikit.Annotations{Destructive: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			res, err := agentsessionv1connect.NewAgentChatServiceClient(rpc.Conn()).DeleteConversation(ctx, &agentsessionv1.DeleteConversationRequest{
				ConversationId: inv.String(flagAgent),
			})
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: clikit.Message("Deleted conversation " + inv.String(flagAgent)),
			})
		},
	}
}

func spawnCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "spawn",
		Short: "Start a new conversation session",
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Description: "Conversation UUID (auto-generated UUIDv7 when omitted)"},
			{Name: flagMessageID, Type: clikit.FlagString, Description: "Idempotent message UUID (auto-generated UUIDv7 when omitted)"},
			{Name: "provider", Type: clikit.FlagString, Description: "LLM provider ID (llmp_...)"},
			{Name: flagACPClient, Type: clikit.FlagString, Description: "ACP client provider ID (llmp_...)"},
			{Name: "model", Type: clikit.FlagString, Description: "Model identifier"},
			{Name: "acp-config", Type: clikit.FlagStringList, Description: "ACP config option override as KEY=VALUE (repeatable)"},
			{Name: "reasoning-effort", Type: clikit.FlagString, Description: "Reasoning effort level"},
			{Name: "service-tier", Type: clikit.FlagString, Description: "Provider service tier"},
			{Name: "workspace", Type: clikit.FlagString, Description: "Workspace ID (wks_...) to bind"},
			{Name: "workdir", Type: clikit.FlagString, Description: "Initial working directory inside the bound workspace"},
			{Name: "message", Type: clikit.FlagString, Description: "Opening message text"},
			{Name: "file", Type: clikit.FlagString, Description: "Read opening message text from a local file"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return runSpawn(ctx, rt, inv)
		},
	}
}

// newCommand derives the conversation from the opening message alone.
func newCommand(rt *runtime.Runtime) *clikit.Command {
	cmd := spawnCommand(rt)
	cmd.Name = commandNew
	cmd.Short = "Start a new independent conversation"
	cmd.Flags = slices.DeleteFunc(cmd.Flags, func(f clikit.FlagSpec) bool { return f.Name == flagAgent })
	for i := range cmd.Flags {
		switch cmd.Flags[i].Name {
		case flagMessageID:
			cmd.Flags[i].Description = "Opening message UUID. Reuse it with the same input to retry, or omit for a fresh UUIDv7"
		case flagACPClient:
			cmd.Flags[i].Description = "Require an ACP provider (llmp_...), including on retries"
		}
	}
	return cmd
}

func writeUUID(inv *clikit.Invocation, flag string) (string, error) {
	if !inv.FlagSet(flag) {
		return uuid.NewV7().String(), nil
	}
	id, err := uuid.Parse(strings.TrimSpace(inv.String(flag)))
	if err != nil || id == uuid.Nil() {
		return "", clikit.Usagef("--%s requires a nonzero UUID", flag)
	}
	return id.String(), nil
}

// Include only validated identities from the submitted request. A lost reply
// cannot tell the caller whether another submission would duplicate the work.
func writeReceiptError(err error, ids string) error {
	switch code := clikit.ExitCode(err); code {
	case clikit.ExitUnavailable, clikit.ExitTempFail, clikit.ExitFailure:
		return &clikit.ExitError{Code: code, Err: err, Hint: "Check the outcome before retrying (" + ids + ")."}
	default:
		return err
	}
}

func openingIDs(inv *clikit.Invocation) (string, string, error) {
	if inv.Command.Name == commandNew {
		msgID, err := writeUUID(inv, flagMessageID)
		if err != nil {
			return "", "", err
		}
		return op.OpeningConversationID(msgID).String(), msgID, nil
	}
	convID := strings.TrimSpace(inv.String(flagAgent))
	if convID == "" {
		convID = uuid.NewV7().String()
	}
	msgID := strings.TrimSpace(inv.String(flagMessageID))
	if msgID == "" {
		msgID = uuid.NewV7().String()
	}
	return convID, msgID, nil
}

func runSpawn(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation) error {
	text, err := readMessageInput(inv, true)
	if err != nil {
		return err
	}
	convID, msgID, err := openingIDs(inv)
	if err != nil {
		return err
	}
	rpc, err := rt.RPC(ctx, inv, true)
	if err != nil {
		return err
	}
	input, err := buildSpawnInput(inv, text)
	if err != nil {
		return err
	}
	if err = verifyACPProvider(ctx, rpc.Conn(), input); err != nil {
		return err
	}
	if err = rt.VerifyRevision(ctx, inv); err != nil {
		return err
	}
	res, err := agentsessionv1connect.NewAgentChatServiceClient(rpc.Conn()).SubmitControl(ctx, &agentsessionv1.SubmitControlRequest{
		ConversationId:    convID,
		MessageId:         msgID,
		ExpectedTurnClock: 0,
		Action:            &agentsessionv1.SubmitControlRequest_Input{Input: input},
	})
	if inv.Command.Name == "spawn" {
		if err != nil {
			return err
		}
		// Keep the two-field receipt used by existing scripts.
		res.SessionId = ""
	} else {
		if err == nil && (res.GetConversationId() != convID || res.GetMessageId() != msgID) {
			err = connect.NewError(connect.CodeDataLoss, "session creation outcome unknown because the receipt IDs do not match the request")
		}
		if err != nil {
			return writeReceiptError(err, "conversation_id="+convID+", message_id="+msgID)
		}
	}
	fields := clikit.Fields{
		{Key: fieldConversation, Value: res.GetConversationId()},
		{Key: "message_id", Value: res.GetMessageId()},
	}
	if res.GetSessionId() != "" {
		fields = append(fields, clikit.Field{Key: "session_id", Value: res.GetSessionId()})
	}
	return inv.Print(clikit.Result{Data: res, View: fields})
}

// Confirm the provider's immutable ACP protocol before submitting so servers
// without RequireAcp enforcement never admit a non-ACP opening.
func verifyACPProvider(ctx context.Context, conn *connect.Client, input *agentsessionv1.ChatInput) error {
	if !input.GetRequireAcp() {
		return nil
	}
	providerID := input.GetProviderId()
	res, err := llmrequestsv1connect.NewLlmProviderServiceClient(conn).GetProvider(ctx, &llmrequestsv1.GetProviderRequest{
		ProviderId: providerID,
	})
	if err != nil {
		return err
	}
	provider := res.GetProvider()
	if provider == nil || provider.GetId() != providerID {
		return connect.NewError(connect.CodeDataLoss, "provider lookup response did not match the requested provider")
	}
	if provider.GetAcp() == nil {
		return connect.NewError(connect.CodeInvalidArgument, "specified provider is not an ACP client")
	}
	return nil
}

func buildSpawnInput(inv *clikit.Invocation, text string) (*agentsessionv1.ChatInput, error) {
	providerID := strings.TrimSpace(inv.String("provider"))
	acpClientID := strings.TrimSpace(inv.String(flagACPClient))
	requireACP := inv.Command.Name == commandNew && inv.FlagSet(flagACPClient)
	if requireACP && acpClientID == "" {
		return nil, clikit.Usagef("--acp-client requires a provider ID")
	}
	if providerID != "" && acpClientID != "" {
		return nil, clikit.Usagef("--provider and --acp-client cannot be combined")
	}
	if acpClientID != "" {
		providerID = acpClientID
	}
	if providerID == "" {
		return nil, clikit.Usagef("either --provider or --acp-client is required")
	}
	overrides, err := parseSpawnACPOverrides(inv.Strings("acp-config"))
	if err != nil {
		return nil, err
	}
	input := &agentsessionv1.ChatInput{
		Text:               text,
		ProviderId:         providerID,
		RequireAcp:         requireACP,
		Model:              strings.TrimSpace(inv.String("model")),
		AcpConfigOverrides: overrides,
	}
	if inv.FlagSet("reasoning-effort") {
		v := inv.String("reasoning-effort")
		input.ReasoningEffort = &v
	}
	if inv.FlagSet("service-tier") {
		v := inv.String("service-tier")
		input.ServiceTier = &v
	}
	if inv.FlagSet("workspace") {
		v := strings.TrimSpace(inv.String("workspace"))
		input.WorkspaceId = &v
	}
	if inv.FlagSet("workdir") {
		v := inv.String("workdir")
		input.WorkingDirectory = &v
	}
	return input, nil
}

func parseSpawnACPOverrides(rawOverrides []string) (map[string]string, error) {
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

func readMessageInput(inv *clikit.Invocation, required bool) (string, error) {
	hasMsg := inv.FlagSet("message")
	hasFile := inv.FlagSet("file")
	if hasMsg && hasFile {
		return "", clikit.Usagef("pass either --message or --file, not both")
	}
	if !hasMsg && !hasFile {
		if required {
			return "", clikit.Usagef("either --message or --file is required")
		}
		return "", nil
	}
	if hasMsg {
		v := inv.String("message")
		if strings.TrimSpace(v) == "" {
			return "", clikit.Usagef("--message must not be empty")
		}
		return v, nil
	}
	data, err := os.ReadFile(inv.String("file"))
	if err != nil {
		return "", clikit.Usagef("read --file: %v", err)
	}
	if len(data) == 0 || len(data) > maxFileInputBytes || strings.TrimSpace(string(data)) == "" {
		return "", clikit.Usagef("--file is empty or exceeds maximum length")
	}
	return string(data), nil
}

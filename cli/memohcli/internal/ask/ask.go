package ask

import (
	"context"
	"encoding/json/v2"
	"os"
	"strconv"
	"strings"
	"uuid"

	agentsessionv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const (
	maxFileInputBytes = 256 << 10
	flagAgent         = "agent"
	flagSession       = "session"
	descConversation  = "Conversation UUID"
)

// NewCommand builds the Kodex-aligned ask command group.
func NewCommand(rt *runtime.Runtime) *clikit.Command {
	cmd := &clikit.Command{
		Name:  "ask",
		Short: "Inspect and answer pending user questions on a conversation",
	}
	cmd.Add(
		listCommand(rt),
		answerCommand(rt),
	)
	return cmd
}

func listCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "list",
		Short: "List pending questions for a conversation",
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Description: descConversation},
			{Name: flagSession, Short: "s", Type: clikit.FlagString, Description: "Alias for --agent: " + descConversation},
		},
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			convID, err := resolveConversationFlag(inv)
			if err != nil {
				return err
			}
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			res, err := agentsessionv1connect.NewAgentChatServiceClient(rpc.Conn()).GetConversation(ctx, &agentsessionv1.GetConversationRequest{
				ConversationId: convID,
			})
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{Data: res.GetPendingAsks()})
		},
	}
}

func answerCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "answer",
		Short: "Submit answers to a pending ask form",
		Args:  []clikit.ArgSpec{{Name: "ask-id", Required: true, Description: "Numeric ask ID or <conversation-uuid>:<ask-id>"}},
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Description: descConversation},
			{Name: flagSession, Short: "s", Type: clikit.FlagString, Description: "Alias for --agent: " + descConversation},
			{Name: "message-id", Type: clikit.FlagString, Description: "Idempotent message UUID"},
			{Name: "expected-turn-clock", Type: clikit.FlagInt64, Description: "Expected turn clock (auto-fetched when omitted)"},
			{Name: "expected-revert-clock", Type: clikit.FlagInt64, Description: "Expected revert clock (auto-fetched when omitted)"},
			{Name: "answers", Type: clikit.FlagString, Description: "JSON map of question ID to {answers, user_note, skipped}"},
			{Name: "file", Type: clikit.FlagString, Description: "Read JSON answers from a local file"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return runAnswer(ctx, rt, inv)
		},
	}
}

func runAnswer(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation) error {
	convID, askID, err := resolveAskAnswerTarget(inv)
	if err != nil {
		return err
	}
	answers, err := parseAnswersInput(inv)
	if err != nil {
		return err
	}
	rpc, err := rt.RPC(ctx, inv, true)
	if err != nil {
		return err
	}
	msgID := strings.TrimSpace(inv.String("message-id"))
	if msgID == "" {
		msgID = uuid.NewV7().String()
	}
	turnClock, revertClock, err := resolveClocks(ctx, agentsessionv1connect.NewAgentObservationServiceClient(rpc.Conn()), inv, convID)
	if err != nil {
		return err
	}
	if err = rt.VerifyRevision(ctx, inv); err != nil {
		return err
	}
	res, err := agentsessionv1connect.NewAgentChatServiceClient(rpc.Conn()).SubmitControl(ctx, &agentsessionv1.SubmitControlRequest{
		ConversationId:    convID,
		MessageId:         msgID,
		ExpectedTurnClock: turnClock,
		Action: &agentsessionv1.SubmitControlRequest_SubmitAskResponse{
			SubmitAskResponse: &agentsessionv1.SubmitAskResponse{
				AskId:               askID,
				ExpectedRevertClock: &revertClock,
				Answers:             answers,
			},
		},
	})
	if err != nil {
		return err
	}
	return inv.Print(clikit.Result{
		Data: res,
		View: clikit.Fields{
			{Key: "conversation_id", Value: res.GetConversationId()},
			{Key: "message_id", Value: res.GetMessageId()},
		},
	})
}

func resolveConversationFlag(inv *clikit.Invocation) (string, error) {
	hasAgent := inv.FlagSet(flagAgent)
	hasSession := inv.FlagSet(flagSession)
	if hasAgent && hasSession {
		return "", clikit.Usagef("pass either --%s or --%s, not both", flagAgent, flagSession)
	}
	if !hasAgent && !hasSession {
		return "", clikit.Usagef("either --%s or --%s is required", flagAgent, flagSession)
	}
	raw := strings.TrimSpace(inv.String(flagAgent))
	if hasSession {
		raw = strings.TrimSpace(inv.String(flagSession))
	}
	if raw == "" {
		return "", clikit.Usagef("conversation UUID must not be empty")
	}
	return raw, nil
}

func resolveAskAnswerTarget(inv *clikit.Invocation) (string, int64, error) {
	hasAgent := inv.FlagSet(flagAgent)
	hasSession := inv.FlagSet(flagSession)
	if hasAgent && hasSession {
		return "", 0, clikit.Usagef("pass either --%s or --%s, not both", flagAgent, flagSession)
	}
	hasFlag := hasAgent || hasSession
	raw := strings.TrimSpace(inv.Args[0])
	if left, right, composite := strings.Cut(raw, ":"); composite {
		if hasFlag {
			return "", 0, clikit.Usagef("pass conversation UUID either in <uuid>:<ask-id> or via --%s/--%s, not both", flagAgent, flagSession)
		}
		if strings.Contains(right, ":") {
			return "", 0, clikit.Usagef("invalid composite ask target %q: expected <uuid>:<ask-id>", raw)
		}
		id, err := uuid.Parse(left)
		if err != nil || id == uuid.Nil() {
			return "", 0, clikit.Usagef("expected a nonzero conversation UUID in %q", raw)
		}
		askID, err := parsePositiveAskID(right)
		if err != nil {
			return "", 0, err
		}
		return left, askID, nil
	}
	askID, err := parsePositiveAskID(raw)
	if err != nil {
		return "", 0, err
	}
	convID, err := resolveConversationFlag(inv)
	if err != nil {
		return "", 0, err
	}
	return convID, askID, nil
}

func parsePositiveAskID(raw string) (int64, error) {
	askID, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || askID <= 0 || strconv.FormatInt(askID, 10) != raw {
		return 0, clikit.Usagef("ask-id must be a positive integer")
	}
	return askID, nil
}

func parseAnswersInput(inv *clikit.Invocation) (map[string]*agentsessionv1.QuestionAnswer, error) {
	raw, err := readAnswersInput(inv)
	if err != nil {
		return nil, err
	}
	var parsed map[string]struct {
		Answers  []string `json:"answers"`
		UserNote *string  `json:"user_note"`
		Skipped  bool     `json:"skipped"`
	}
	if unmarshalErr := json.Unmarshal(raw, &parsed, json.RejectUnknownMembers(true)); unmarshalErr != nil || len(parsed) == 0 {
		return nil, clikit.Usagef("invalid answers JSON payload")
	}
	answers := make(map[string]*agentsessionv1.QuestionAnswer, len(parsed))
	for k, v := range parsed {
		answers[k] = &agentsessionv1.QuestionAnswer{
			Answers:  v.Answers,
			UserNote: v.UserNote,
			Skipped:  v.Skipped,
		}
	}
	return answers, nil
}

func resolveClocks(ctx context.Context, obs agentsessionv1connect.AgentObservationServiceClient, inv *clikit.Invocation, convID string) (int64, int64, error) {
	turnClock := inv.Int64("expected-turn-clock")
	revertClock := inv.Int64("expected-revert-clock")
	if inv.FlagSet("expected-turn-clock") && inv.FlagSet("expected-revert-clock") {
		return turnClock, revertClock, nil
	}
	stRes, err := obs.GetConversationState(ctx, &agentsessionv1.GetConversationStateRequest{
		ConversationId: convID,
	})
	if err != nil {
		return 0, 0, err
	}
	if !inv.FlagSet("expected-turn-clock") {
		turnClock = stRes.GetState().GetTurnClock()
	}
	if !inv.FlagSet("expected-revert-clock") {
		revertClock = stRes.GetState().GetRevertClock()
	}
	return turnClock, revertClock, nil
}

func readAnswersInput(inv *clikit.Invocation) ([]byte, error) {
	hasAnswers := inv.FlagSet("answers")
	hasFile := inv.FlagSet("file")
	if hasAnswers == hasFile {
		return nil, clikit.Usagef("pass either --answers or --file")
	}
	if hasAnswers {
		v := strings.TrimSpace(inv.String("answers"))
		if v == "" {
			return nil, clikit.Usagef("--answers must not be empty")
		}
		return []byte(v), nil
	}
	data, err := os.ReadFile(inv.String("file"))
	if err != nil {
		return nil, clikit.Usagef("read --file: %v", err)
	}
	if len(data) == 0 || len(data) > maxFileInputBytes {
		return nil, clikit.Usagef("--file is empty or exceeds maximum length")
	}
	return data, nil
}

package schedule

import (
	"context"
	"os"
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
	flagRequestID     = "request-id"
	descConversation  = "Conversation UUID"
)

// NewCommand builds the Kodex-aligned schedule command group.
func NewCommand(rt *runtime.Runtime) *clikit.Command {
	client := func(ctx context.Context, inv *clikit.Invocation) (agentsessionv1connect.AgentScheduleServiceClient, error) {
		rpc, err := rt.RPC(ctx, inv, true)
		if err != nil {
			return nil, err
		}
		return agentsessionv1connect.NewAgentScheduleServiceClient(rpc.Conn()), nil
	}

	cmd := &clikit.Command{
		Name:  "schedule",
		Short: "Create, list, update, and delete conversation schedules",
	}
	cmd.Add(
		clikit.Unary("list", "List active schedules", client, agentsessionv1connect.AgentScheduleServiceClient.ListSchedules,
			clikit.Annotate(clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true}),
		),
		createCommand(rt),
		updateCommand(rt),
		deleteCommand(rt),
	)
	return cmd
}

func createCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "create",
		Short: "Create a scheduled prompt for a conversation",
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Description: descConversation},
			{Name: flagSession, Short: "s", Type: clikit.FlagString, Description: "Alias for --agent: " + descConversation},
			{Name: flagRequestID, Type: clikit.FlagString, Description: "Idempotent request UUID (auto-generated when omitted)"},
			{Name: "description", Type: clikit.FlagString, Required: true, Description: "Human-readable schedule description"},
			{Name: "message", Type: clikit.FlagString, Description: "Message text delivered when triggered"},
			{Name: "file", Type: clikit.FlagString, Description: "Read message text from a local file"},
			{Name: "delay-seconds", Type: clikit.FlagInt64, Description: "Trigger once after N seconds"},
			{Name: "at", Type: clikit.FlagString, Description: "Trigger once at RFC3339 timestamp"},
			{Name: "cron", Type: clikit.FlagString, Description: "Recurring 5-field UTC cron expression or CRON_TZ=<zone> followed by 5 fields"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			text, err := readMessageInput(inv, true)
			if err != nil {
				return err
			}
			trigger, err := parseTrigger(inv, true)
			if err != nil {
				return err
			}
			return changeSchedule(ctx, rt, inv, func(req *agentsessionv1.ChangeScheduleRequest) {
				req.Action = &agentsessionv1.ChangeScheduleRequest_Create{
					Create: &agentsessionv1.ScheduleCreate{
						Description: inv.String("description"),
						Message:     text,
						Trigger:     trigger,
					},
				}
			})
		},
	}
}

func updateCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "update",
		Short: "Update an existing schedule",
		Args:  []clikit.ArgSpec{{Name: "schedule-id", Required: true, Description: "Schedule UUID"}},
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Description: descConversation},
			{Name: flagSession, Short: "s", Type: clikit.FlagString, Description: "Alias for --agent: " + descConversation},
			{Name: flagRequestID, Type: clikit.FlagString, Description: "Idempotent request UUID"},
			{Name: "description", Type: clikit.FlagString, Description: "Updated description"},
			{Name: "message", Type: clikit.FlagString, Description: "Updated message text"},
			{Name: "file", Type: clikit.FlagString, Description: "Read updated message text from a local file"},
			{Name: "enabled", Type: clikit.FlagExplicitBool, Description: "Enable or pause the schedule (true|false)"},
			{Name: "delay-seconds", Type: clikit.FlagInt64, Description: "Trigger once after N seconds"},
			{Name: "at", Type: clikit.FlagString, Description: "Trigger once at RFC3339 timestamp"},
			{Name: "cron", Type: clikit.FlagString, Description: "Recurring 5-field UTC cron expression or CRON_TZ=<zone> followed by 5 fields"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			text, err := readMessageInput(inv, false)
			if err != nil {
				return err
			}
			trigger, err := parseTrigger(inv, false)
			if err != nil {
				return err
			}
			upd := &agentsessionv1.ScheduleUpdate{
				ScheduleId: inv.Args[0],
			}
			if trigger.GetRule() != nil {
				upd.Trigger = trigger
			}
			if inv.FlagSet("description") {
				v := inv.String("description")
				upd.Description = &v
			}
			if text != "" {
				upd.Message = &text
			}
			if inv.FlagSet("enabled") {
				v := inv.Bool("enabled")
				upd.Enabled = &v
			}
			return changeSchedule(ctx, rt, inv, func(req *agentsessionv1.ChangeScheduleRequest) {
				req.Action = &agentsessionv1.ChangeScheduleRequest_Update{Update: upd}
			})
		},
	}
}

func deleteCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "delete",
		Short: "Delete an existing schedule",
		Args:  []clikit.ArgSpec{{Name: "schedule-id", Required: true, Description: "Schedule UUID"}},
		Flags: []clikit.FlagSpec{
			{Name: flagAgent, Short: "a", Type: clikit.FlagString, Description: descConversation},
			{Name: flagSession, Short: "s", Type: clikit.FlagString, Description: "Alias for --agent: " + descConversation},
			{Name: flagRequestID, Type: clikit.FlagString, Description: "Idempotent request UUID"},
		},
		Annotations: clikit.Annotations{Destructive: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return changeSchedule(ctx, rt, inv, func(req *agentsessionv1.ChangeScheduleRequest) {
				req.Action = &agentsessionv1.ChangeScheduleRequest_DeleteScheduleId{DeleteScheduleId: inv.Args[0]}
			})
		},
	}
}

func changeSchedule(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation, setAction func(*agentsessionv1.ChangeScheduleRequest)) error {
	convID, err := resolveConversationFlag(inv)
	if err != nil {
		return err
	}
	rpc, err := rt.RPC(ctx, inv, true)
	if err != nil {
		return err
	}
	reqID := strings.TrimSpace(inv.String(flagRequestID))
	if reqID == "" {
		reqID = uuid.NewV7().String()
	}
	req := &agentsessionv1.ChangeScheduleRequest{
		RequestId:      reqID,
		ConversationId: convID,
	}
	setAction(req)
	res, err := agentsessionv1connect.NewAgentScheduleServiceClient(rpc.Conn()).ChangeSchedule(ctx, req)
	if err != nil {
		return err
	}
	return inv.Print(clikit.Result{Data: res})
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

func normalizeCronExpr(raw string) (string, error) {
	fields := strings.Fields(raw)
	if len(fields) == 5 && !strings.Contains(fields[0], "=") {
		return "CRON_TZ=UTC " + strings.Join(fields, " "), nil
	}
	if len(fields) == 6 && strings.HasPrefix(fields[0], "CRON_TZ=") && fields[0] != "CRON_TZ=" {
		return strings.Join(fields, " "), nil
	}
	return "", clikit.Usagef("invalid --cron expression: expected 5-field UTC cron or CRON_TZ=<zone> followed by 5 fields")
}

func parseTrigger(inv *clikit.Invocation, required bool) (*agentsessionv1.ScheduleTrigger, error) {
	count := 0
	if inv.FlagSet("delay-seconds") {
		count++
	}
	if inv.FlagSet("at") {
		count++
	}
	if inv.FlagSet("cron") {
		count++
	}
	if count > 1 {
		return nil, clikit.Usagef("pass at most one of --delay-seconds, --at, or --cron")
	}
	if count == 0 {
		if required {
			return nil, clikit.Usagef("one of --delay-seconds, --at, or --cron is required")
		}
		return &agentsessionv1.ScheduleTrigger{}, nil
	}
	switch {
	case inv.FlagSet("delay-seconds"):
		return &agentsessionv1.ScheduleTrigger{Rule: &agentsessionv1.ScheduleTrigger_DelaySeconds{DelaySeconds: inv.Int64("delay-seconds")}}, nil
	case inv.FlagSet("at"):
		return &agentsessionv1.ScheduleTrigger{Rule: &agentsessionv1.ScheduleTrigger_At{At: inv.String("at")}}, nil
	default:
		cronExpr, err := normalizeCronExpr(inv.String("cron"))
		if err != nil {
			return nil, err
		}
		return &agentsessionv1.ScheduleTrigger{Rule: &agentsessionv1.ScheduleTrigger_Cron{Cron: cronExpr}}, nil
	}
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

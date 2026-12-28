package toolcli

import (
	"context"
	"encoding/json/v2"
	"strconv"
	"uuid"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

const (
	// AskHint describes how to ask the user through the managed CLI in this session.
	AskHint = "Use `memoh ask create` to ask the user in this session (see `memoh ask --help` or `memoh tool help ask` for the JSON form). `get` and `list` show status only; answers arrive as user input, so do not poll."

	askCreate = "create"
	askGet    = "get"
	askUsage  = "Usage: memoh ask create --message-id <UUID> --json <AskForm>\n" +
		"       memoh ask get <id>\n" +
		"       memoh ask list [--after <id>]\n"
	askHelp = askUsage +
		`Example AskForm: {"questions":[{"id":"q1","question":"Continue?"}]}` + "\n" +
		"Use a fresh UUID for each new request. Reuse the original UUID and form to reconcile an uncertain outcome.\n" +
		"Create confirms the form was saved, not that the user answered. Get and list show status only.\n"
)

// AskFunc executes one request in the session bound to this invocation.
type AskFunc func(context.Context, op.ManagedAskRequest) (op.ManagedAskResult, error)

type askItem struct {
	AskID  string `json:"ask_id"`
	Status string `json:"status"`
}

func runAsk(ctx context.Context, args []string, invoke AskFunc) Result {
	req, ok := parseAsk(args)
	if !ok {
		return UsageError()
	}
	result, err := invoke(ctx, req)
	if ctx.Err() != nil || err != nil {
		return commandFailure(ctx, err, unconfirmedAsk(req.Action))
	}
	data, ok := askOutput(req, result)
	if !ok {
		return unconfirmedAsk(req.Action)
	}
	return Result{Stdout: append(data, '\n')}
}

func parseAsk(args []string) (op.ManagedAskRequest, bool) {
	var req op.ManagedAskRequest
	if len(args) == 0 {
		return req, false
	}
	req.Action = args[0]
	switch {
	case req.Action == askCreate && len(args) == 5:
		return parseCreate(args[1:])
	case req.Action == askGet && len(args) == 2:
		req.AskID = positiveID(args[1])
		return req, req.AskID != 0
	case req.Action == list && len(args) == 1:
		return req, true
	case req.Action == list && len(args) == 3 && args[1] == "--after":
		req.After = positiveID(args[2])
		return req, req.After != 0 || args[2] == "0"
	default:
		return req, false
	}
}

func parseCreate(flags []string) (op.ManagedAskRequest, bool) {
	req := op.ManagedAskRequest{Action: askCreate}
	var raw string
	switch {
	case flags[0] == "--message-id" && flags[2] == flagJSON:
		req.MessageID, raw = flags[1], flags[3]
	case flags[2] == "--message-id" && flags[0] == flagJSON:
		req.MessageID, raw = flags[3], flags[1]
	default:
		return req, false
	}
	id, err := uuid.Parse(req.MessageID)
	if err != nil || id == uuid.Nil() || id.String() != req.MessageID {
		return req, false
	}
	err = json.Unmarshal([]byte(raw), &req.Form, json.RejectUnknownMembers(true))
	return req, err == nil && len(req.Form.Questions) > 0
}

func positiveID(raw string) int64 {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != raw {
		return 0
	}
	return id
}

// Project only validated receipt fields. In particular, never serialize a
// domain response or treat an arbitrary status string as safe terminal text.
func askOutput(req op.ManagedAskRequest, result op.ManagedAskResult) ([]byte, bool) {
	if result.RevertClock < 0 || len(result.Items) > 32 {
		return nil, false
	}
	items := make([]askItem, 0, len(result.Items))
	last := req.After
	for _, item := range result.Items {
		if item.AskID <= last || item.Status != "pending" && item.Status != "answered" {
			return nil, false
		}
		last = item.AskID
		items = append(items, askItem{AskID: strconv.FormatInt(last, 10), Status: item.Status})
	}
	if req.Action != list {
		if len(items) != 1 || result.NextAfter != 0 || req.Action == askGet && last != req.AskID {
			return nil, false
		}
		b, err := json.Marshal(struct {
			askItem
			RevertClock int64 `json:"revert_clock"`
		}{items[0], result.RevertClock})
		return b, err == nil
	}
	return askPage(result, items, last)
}

func askPage(result op.ManagedAskResult, items []askItem, last int64) ([]byte, bool) {
	var next string
	if result.NextAfter != 0 {
		if len(items) == 0 || result.NextAfter != last {
			return nil, false
		}
		next = strconv.FormatInt(last, 10)
	}
	b, err := json.Marshal(struct {
		Items       []askItem `json:"items"`
		RevertClock int64     `json:"revert_clock"`
		NextAfter   string    `json:"next_after,omitempty"`
	}{items, result.RevertClock, next})
	return b, err == nil
}

func unconfirmedAsk(action string) Result {
	if action == askCreate {
		return Result{Stderr: []byte(toolipc.AskOutcomeUnknown), ExitCode: exitUnavailable}
	}
	return Unavailable()
}

package toolcli

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

const (
	// AskHint describes how to ask the user through the managed CLI in this session.
	AskHint = "Use `memoh ask create` to ask the user in this session (pass `--wait` or run `memoh ask wait <id>` to block until answered, or pass the returned `resolved_event_id` to `await_event`; see `memoh ask --help` or `memoh tool help ask` for `--json` / `--file` AskForm details)."

	askCreate = "create"
	askWait   = "wait"
	askGet    = "get"
	flagFile  = "--file"
	flagWait  = "--wait"
	flagMsgID = "--message-id"
	askUsage  = "Usage: memoh ask create [--message-id <UUID>] (--json <AskForm> | --file <PATH>) [--wait]\n" +
		"       memoh ask wait <id>\n" +
		"       memoh ask get <id>\n" +
		"       memoh ask list [--after <id>]\n"
	askHelp = askUsage +
		"AskForm fields: {\"questions\":[{\"id\":\"q1\",\"header\":\"Topic\",\"question\":\"Continue?\"," +
		"\"options\":[{\"label\":\"Yes\",\"description\":\"Proceed\"}],\"isMultiSelect\":false,\"isSecret\":false}]}\n" +
		"Snake-case aliases `is_multi_select` and `is_secret` are also accepted.\n" +
		`Example AskForm: {"questions":[{"id":"q1","question":"Continue?"}]}` + "\n" +
		"Omit --message-id to auto-generate a UUIDv7, or reuse the original UUID and form to reconcile an uncertain outcome.\n" +
		"Pass --wait on create, run `memoh ask wait <id>`, or pass the returned `resolved_event_id` to `await_event` to wait until the user answers. Secret answers are redacted.\n"
)

// AskFunc executes one request in the session bound to this invocation.
type AskFunc func(context.Context, op.ManagedAskRequest) (op.ManagedAskResult, error)

type askItem struct {
	AskID           string          `json:"ask_id"`
	Status          string          `json:"status"`
	ResolvedEventID string          `json:"resolved_event_id,omitzero"`
	Form            *op.AskForm     `json:"form,omitzero"`
	Response        *op.AskResponse `json:"response,omitzero"`
	CreatedAt       time.Time       `json:"created_at,omitzero"`
	AnsweredAt      time.Time       `json:"answered_at,omitzero"`
}

type askCreateFlags struct {
	messageID string
	rawJSON   string
	hasJSON   bool
	hasFile   bool
	wait      bool
}

type cliAskForm struct {
	Questions []cliAskQuestion `json:"questions"`
}

type cliAskQuestion struct {
	ID              string         `json:"id"`
	Header          string         `json:"header,omitzero"`
	Question        string         `json:"question"`
	Options         []op.AskOption `json:"options,omitzero"`
	IsMultiSelect   *bool          `json:"isMultiSelect,omitzero"`
	IsMultiSelectSN *bool          `json:"is_multi_select,omitzero"`
	IsSecret        *bool          `json:"isSecret,omitzero"`
	IsSecretSN      *bool          `json:"is_secret,omitzero"`
}

// IsAskWait reports whether args invoke a blocking ask wait operation.
func IsAskWait(args []string) bool {
	if len(args) < 2 || args[0] != ask {
		return false
	}
	if args[1] == askWait {
		return len(args) == 3 && positiveID(args[2]) != 0
	}
	if args[1] != askCreate {
		return false
	}
	parsed, ok := parseCreateFlags(args[2:])
	return ok && parsed.wait
}

func runAsk(ctx context.Context, args []string, stdin []byte, invoke AskFunc) Result {
	req, code := parseAsk(args, stdin)
	if code != 0 {
		return askParseError(code)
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

func askParseError(code int) Result {
	if code == exitData {
		return unexpectedInput()
	}
	return UsageError()
}

func parseAsk(args []string, stdin []byte) (op.ManagedAskRequest, int) {
	var req op.ManagedAskRequest
	if len(args) == 0 {
		return req, exitUsage
	}
	req.Action = args[0]
	if req.Action != askCreate && len(stdin) != 0 {
		return req, exitData
	}
	switch req.Action {
	case askCreate:
		return parseCreate(args[1:], stdin)
	case askGet, askWait:
		return parseAskByID(req.Action, args[1:])
	case list:
		return parseAskList(args[1:])
	default:
		return req, exitUsage
	}
}

func parseAskByID(action string, args []string) (op.ManagedAskRequest, int) {
	if len(args) != 1 {
		return op.ManagedAskRequest{}, exitUsage
	}
	id := positiveID(args[0])
	if id == 0 {
		return op.ManagedAskRequest{}, exitUsage
	}
	return op.ManagedAskRequest{Action: action, AskID: id}, 0
}

func parseAskList(args []string) (op.ManagedAskRequest, int) {
	if len(args) == 0 {
		return op.ManagedAskRequest{Action: list}, 0
	}
	if len(args) != 2 || args[0] != "--after" {
		return op.ManagedAskRequest{}, exitUsage
	}
	after := positiveID(args[1])
	if after == 0 && args[1] != "0" {
		return op.ManagedAskRequest{}, exitUsage
	}
	return op.ManagedAskRequest{Action: list, After: after}, 0
}

func parseCreate(flags []string, stdin []byte) (op.ManagedAskRequest, int) {
	parsed, ok := parseCreateFlags(flags)
	if !ok {
		return op.ManagedAskRequest{}, exitUsage
	}
	if !parsed.hasFile && len(stdin) != 0 {
		return op.ManagedAskRequest{}, exitData
	}
	raw := []byte(parsed.rawJSON)
	if parsed.hasFile {
		if !validFilePayload(stdin) {
			return op.ManagedAskRequest{}, exitData
		}
		raw = stdin
	}
	req := op.ManagedAskRequest{Action: askCreate, MessageID: parsed.messageID, Wait: parsed.wait}
	if req.MessageID == "" {
		req.MessageID = uuid.NewV7().String()
	} else if id, err := uuid.Parse(req.MessageID); err != nil || id == uuid.Nil() || id.String() != req.MessageID {
		return op.ManagedAskRequest{}, exitUsage
	}
	form, ok := decodeAskForm(raw)
	if !ok {
		return op.ManagedAskRequest{}, exitUsage
	}
	req.Form = form
	return req, 0
}

func decodeAskForm(raw []byte) (op.AskForm, bool) {
	var parsed cliAskForm
	if err := json.Unmarshal(raw, &parsed, json.RejectUnknownMembers(true)); err != nil || len(parsed.Questions) == 0 {
		return op.AskForm{}, false
	}
	out := op.AskForm{Questions: make([]op.AskQuestion, len(parsed.Questions))}
	for i, q := range parsed.Questions {
		if q.IsMultiSelect != nil && q.IsMultiSelectSN != nil || q.IsSecret != nil && q.IsSecretSN != nil {
			return op.AskForm{}, false
		}
		out.Questions[i] = op.AskQuestion{
			ID:            q.ID,
			Header:        q.Header,
			Question:      q.Question,
			Options:       q.Options,
			IsMultiSelect: boolVal(q.IsMultiSelect, q.IsMultiSelectSN),
			IsSecret:      boolVal(q.IsSecret, q.IsSecretSN),
		}
	}
	return out, true
}

func boolVal(primary, alias *bool) bool {
	if primary != nil {
		return *primary
	}
	if alias != nil {
		return *alias
	}
	return false
}

func parseCreateFlags(flags []string) (askCreateFlags, bool) {
	var parsed askCreateFlags
	var hasMsgID bool
	for i := 0; i < len(flags); i++ {
		next, ok := applyCreateFlag(flags, i, &parsed, &hasMsgID)
		if !ok {
			return askCreateFlags{}, false
		}
		i = next
	}
	return parsed, parsed.hasJSON != parsed.hasFile
}

func applyCreateFlag(flags []string, index int, parsed *askCreateFlags, hasMsgID *bool) (int, bool) {
	name, value, hasEq := strings.Cut(flags[index], "=")
	if name == flagWait {
		if hasEq || parsed.wait {
			return index, false
		}
		parsed.wait = true
		return index, true
	}
	v, next, ok := flagValue(flags, index, value, hasEq)
	if !ok || strings.TrimSpace(v) == "" {
		return index, false
	}
	switch name {
	case flagMsgID:
		if *hasMsgID || v == "" {
			return index, false
		}
		parsed.messageID, *hasMsgID = v, true
	case flagJSON:
		if parsed.hasJSON {
			return index, false
		}
		parsed.rawJSON, parsed.hasJSON = v, true
	case flagFile:
		if parsed.hasFile {
			return index, false
		}
		parsed.hasFile = true
	default:
		return index, false
	}
	return next, true
}

func flagValue(args []string, index int, inline string, hasEq bool) (string, int, bool) {
	if hasEq {
		return inline, index, true
	}
	if index+1 >= len(args) {
		return "", index, false
	}
	return args[index+1], index + 1, true
}

func validFilePayload(data []byte) bool {
	return len(data) > 0 && len(data) <= toolipc.MaxStream &&
		utf8.Valid(data) && !bytes.ContainsRune(data, 0) &&
		strings.TrimSpace(string(data)) != ""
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
		items = append(items, askItem{
			AskID:           strconv.FormatInt(last, 10),
			Status:          item.Status,
			ResolvedEventID: item.ResolvedEventID,
			Form:            item.Form,
			Response:        item.Response,
			CreatedAt:       item.CreatedAt,
			AnsweredAt:      item.AnsweredAt,
		})
	}
	if req.Action != list {
		return askSingleOutput(req, result, items, last)
	}
	return askPage(result, items, last)
}

func askSingleOutput(req op.ManagedAskRequest, result op.ManagedAskResult, items []askItem, last int64) ([]byte, bool) {
	if len(items) != 1 || result.NextAfter != 0 {
		return nil, false
	}
	if (req.Action == askGet || req.Action == askWait) && last != req.AskID {
		return nil, false
	}
	if (req.Action == askWait || req.Action == askCreate && req.Wait) && items[0].Status != "answered" {
		return nil, false
	}
	b, err := json.Marshal(struct {
		askItem
		RevertClock int64 `json:"revert_clock"`
	}{items[0], result.RevertClock})
	return b, err == nil && len(b) < toolipc.MaxStream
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
	return b, err == nil && len(b) < toolipc.MaxStream
}

func unconfirmedAsk(action string) Result {
	if action == askCreate {
		return Result{Stderr: []byte(toolipc.AskOutcomeUnknown), ExitCode: exitUnavailable}
	}
	return Unavailable()
}

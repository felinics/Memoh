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
	// AskHint describes how to ask the user through the managed CLI in a root session.
	AskHint = "Use `memoh ask create` to ask the user in this session (pass `--wait` or run `memoh ask wait <id>` to block until answered, or pass the returned `resolved_event_id` to `await_event`; see `memoh ask --help` or `memoh tool help ask` for `--json` / `--file` AskForm details)."

	askHintRootNoDynamic     = "Use `memoh ask create` to ask the user in this session (pass `--wait` or run `memoh ask wait <id>` to block until answered; see `memoh ask --help` or `memoh tool help ask` for `--json` / `--file` AskForm details)."
	askHintSubagentDynamic   = "Use `memoh ask create` to ask your direct parent agent (pass `--wait` or run `memoh ask wait <id>` to block until answered, or pass the returned `resolved_event_id` to `await_event`; see `memoh ask --help` or `memoh tool help ask` for `--json` / `--file` AskForm details)."
	askHintSubagentNoDynamic = "Use `memoh ask create` to ask your direct parent agent (pass `--wait` or run `memoh ask wait <id>` to block until answered; see `memoh ask --help` or `memoh tool help ask` for `--json` / `--file` AskForm details)."

	askCreate = "create"
	askWait   = "wait"
	askGet    = "get"
	askAnswer = "answer"
	flagFile  = "--file"
	flagWait  = "--wait"
	flagMsgID = "--message-id"
	flagAgent = "--agent"
	flagRev   = "--expected-revert-clock"
	askUsage  = "Usage: memoh ask create [--message-id <UUID>] (--json <AskForm> | --file <PATH>) [--wait]\n" +
		"       memoh ask wait <id>\n" +
		"       memoh ask get (<id> | <child>:<id>)\n" +
		"       memoh ask list [--agent <child>] [--after <id>]\n" +
		"       memoh ask answer <child>:<id> [--message-id <UUID>] (--json <AskResponse> | --file <PATH>) [--expected-revert-clock <N>]\n"
	askHelp = askUsage +
		"AskForm fields: {\"questions\":[{\"id\":\"q1\",\"header\":\"Topic\",\"question\":\"Continue?\"," +
		"\"options\":[{\"label\":\"Yes\",\"description\":\"Proceed\"}],\"isMultiSelect\":false,\"isSecret\":false}]}\n" +
		"Snake-case aliases `is_multi_select` and `is_secret` are also accepted.\n" +
		`Example AskForm: {"questions":[{"id":"q1","question":"Continue?"}]}` + "\n" +
		`Example AskResponse: {"answers":{"q1":{"answers":["Yes"],"user_note":"Proceed"}}}` + "\n" +
		"Omit --message-id to auto-generate a UUIDv7, or reuse the original UUID and payload to reconcile an uncertain outcome.\n" +
		"ask answer returns an admission receipt (`status: \"admitted\"`) once queued, not proof that the child has committed it; run `memoh ask get <child>:<id>` to confirm `answered` status.\n" +
		"Pass --wait on create, run `memoh ask wait <id>`, or pass the returned `resolved_event_id` to `await_event` to wait until the user answers. Secret answers are redacted.\n"
)

// AskFunc executes one request in the session bound to this invocation.
type AskFunc func(context.Context, op.ManagedAskRequest) (op.ManagedAskResult, error)

type askItem struct {
	AskID           string          `json:"ask_id"`
	ConversationID  string          `json:"conversation_id,omitzero"`
	SessionID       string          `json:"session_id,omitzero"`
	ChildName       string          `json:"child_name,omitzero"`
	RevertClock     *int64          `json:"revert_clock,omitzero"`
	Status          string          `json:"status"`
	ResolvedEventID string          `json:"resolved_event_id,omitzero"`
	Form            *op.AskForm     `json:"form,omitzero"`
	Response        *op.AskResponse `json:"response,omitzero"`
	CreatedAt       time.Time       `json:"created_at,omitzero"`
	AnsweredAt      time.Time       `json:"answered_at,omitzero"`
}

type askAnswerFlags struct {
	rawJSON     string
	hasJSON     bool
	hasFile     bool
	messageID   string
	hasMsgID    bool
	revertClock *int64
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

// AskHintForSession returns session-aware guidance for `memoh ask create`, scoping subagent
// questions to the direct parent and omitting dynamic-event guidance when unavailable.
func AskHintForSession(isSubagent, dynamicEvents bool) string {
	switch {
	case isSubagent && dynamicEvents:
		return askHintSubagentDynamic
	case isSubagent:
		return askHintSubagentNoDynamic
	case dynamicEvents:
		return AskHint
	default:
		return askHintRootNoDynamic
	}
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
	if req.Action != askCreate && req.Action != askAnswer && len(stdin) != 0 {
		return req, exitData
	}
	switch req.Action {
	case askCreate:
		return parseCreate(args[1:], stdin)
	case askAnswer:
		return parseAskAnswer(args[1:], stdin)
	case askGet:
		return parseAskGet(args[1:])
	case askWait:
		return parseAskByID(req.Action, args[1:])
	case list:
		return parseAskList(args[1:])
	default:
		return req, exitUsage
	}
}

func parseAskGet(args []string) (op.ManagedAskRequest, int) {
	if len(args) != 1 {
		return op.ManagedAskRequest{}, exitUsage
	}
	if target, id, ok := parseChildAskRef(args[0]); ok {
		return op.ManagedAskRequest{Action: askGet, Target: target, AskID: id}, 0
	}
	return parseAskByID(askGet, args)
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
	req := op.ManagedAskRequest{Action: list}
	var hasAfter, hasAgent bool
	for i := 0; i < len(args); i++ {
		name, value, hasEq := strings.Cut(args[i], "=")
		v, next, ok := flagValue(args, i, value, hasEq)
		if !ok || strings.TrimSpace(v) == "" {
			return op.ManagedAskRequest{}, exitUsage
		}
		switch name {
		case "--after":
			if hasAfter {
				return op.ManagedAskRequest{}, exitUsage
			}
			after := positiveID(v)
			if after == 0 && v != "0" {
				return op.ManagedAskRequest{}, exitUsage
			}
			req.After, hasAfter = after, true
		case flagAgent, "-a":
			if hasAgent || !validChildTarget(v) {
				return op.ManagedAskRequest{}, exitUsage
			}
			req.Target, hasAgent = v, true
		default:
			return op.ManagedAskRequest{}, exitUsage
		}
		i = next
	}
	return req, 0
}

func parseChildAskRef(raw string) (string, int64, bool) {
	target, rawID, ok := strings.Cut(raw, ":")
	if !ok || !validChildTarget(target) {
		return "", 0, false
	}
	id := positiveID(rawID)
	if id == 0 {
		return "", 0, false
	}
	return target, id, true
}

func validChildTarget(raw string) bool {
	if id, err := uuid.Parse(raw); err == nil && id != uuid.Nil() && id.String() == raw {
		return true
	}
	return strings.HasPrefix(raw, "asess_") && len(raw) > len("asess_") && len(raw) <= 64
}

func parseAskAnswerFlags(flags []string) (askAnswerFlags, bool) {
	var parsed askAnswerFlags
	for i := 0; i < len(flags); i++ {
		name, value, hasEq := strings.Cut(flags[i], "=")
		v, next, flagOK := flagValue(flags, i, value, hasEq)
		if !flagOK || strings.TrimSpace(v) == "" || !applyAskAnswerFlag(name, v, &parsed) {
			return askAnswerFlags{}, false
		}
		i = next
	}
	return parsed, parsed.hasJSON != parsed.hasFile
}

func applyAskAnswerFlag(name, v string, parsed *askAnswerFlags) bool {
	switch name {
	case flagJSON:
		if parsed.hasJSON {
			return false
		}
		parsed.rawJSON, parsed.hasJSON = v, true
	case flagFile:
		if parsed.hasFile {
			return false
		}
		parsed.hasFile = true
	case flagMsgID:
		if parsed.hasMsgID {
			return false
		}
		parsed.messageID, parsed.hasMsgID = v, true
	case flagRev:
		if parsed.revertClock != nil {
			return false
		}
		rev, err := strconv.ParseInt(v, 10, 64)
		if err != nil || rev < 0 || strconv.FormatInt(rev, 10) != v {
			return false
		}
		parsed.revertClock = &rev
	default:
		return false
	}
	return true
}

func parseAskAnswer(args []string, stdin []byte) (op.ManagedAskRequest, int) {
	if len(args) < 2 {
		return op.ManagedAskRequest{}, exitUsage
	}
	target, askID, ok := parseChildAskRef(args[0])
	if !ok {
		return op.ManagedAskRequest{}, exitUsage
	}
	parsed, ok := parseAskAnswerFlags(args[1:])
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
	messageID := parsed.messageID
	if messageID == "" {
		messageID = uuid.NewV7().String()
	} else if id, err := uuid.Parse(messageID); err != nil || id == uuid.Nil() || id.String() != messageID {
		return op.ManagedAskRequest{}, exitUsage
	}
	resp, ok := decodeAskResponse(raw)
	if !ok {
		return op.ManagedAskRequest{}, exitUsage
	}
	return op.ManagedAskRequest{
		Action:              askAnswer,
		Target:              target,
		AskID:               askID,
		MessageID:           messageID,
		ExpectedRevertClock: parsed.revertClock,
		Response:            &resp,
	}, 0
}

func decodeAskResponse(raw []byte) (op.AskResponse, bool) {
	type rawAnswer struct {
		Answers   []string `json:"answers,omitzero"`
		UserNote  *string  `json:"user_note,omitzero"`
		UserNoteC *string  `json:"userNote,omitzero"`
		Skipped   bool     `json:"skipped,omitzero"`
	}
	convert := func(m map[string]rawAnswer) (op.AskResponse, bool) {
		if len(m) == 0 {
			return op.AskResponse{}, false
		}
		out := op.AskResponse{Answers: make(map[string]op.QuestionAnswer, len(m))}
		for k, v := range m {
			if strings.TrimSpace(k) == "" || (v.UserNote != nil && v.UserNoteC != nil) {
				return op.AskResponse{}, false
			}
			note := v.UserNote
			if note == nil {
				note = v.UserNoteC
			}
			out.Answers[k] = op.QuestionAnswer{
				Answers:  v.Answers,
				UserNote: note,
				Skipped:  v.Skipped,
			}
		}
		return out, true
	}
	var envelope struct {
		Answers map[string]rawAnswer `json:"answers"`
	}
	if err := json.Unmarshal(raw, &envelope, json.RejectUnknownMembers(true)); err == nil && len(envelope.Answers) > 0 {
		return convert(envelope.Answers)
	}
	var direct map[string]rawAnswer
	if err := json.Unmarshal(raw, &direct, json.RejectUnknownMembers(true)); err == nil && len(direct) > 0 {
		return convert(direct)
	}
	return op.AskResponse{}, false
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
	if req.Action == askAnswer {
		return askAnswerOutput(req, result)
	}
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
			ConversationID:  item.ConversationID,
			SessionID:       item.SessionID,
			ChildName:       item.ChildName,
			RevertClock:     item.RevertClock,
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

func askAnswerOutput(req op.ManagedAskRequest, result op.ManagedAskResult) ([]byte, bool) {
	adm := result.Admission
	if adm == nil || adm.ConversationID == "" || adm.AskID != req.AskID || adm.RevertClock < 0 || len(result.Items) != 0 {
		return nil, false
	}
	b, err := json.Marshal(struct {
		Status          string `json:"status"`
		ConversationID  string `json:"conversation_id"`
		AskID           string `json:"ask_id"`
		MessageID       string `json:"message_id,omitzero"`
		ResolvedEventID string `json:"resolved_event_id,omitzero"`
		RevertClock     int64  `json:"revert_clock"`
	}{
		Status:          "admitted",
		ConversationID:  adm.ConversationID,
		AskID:           strconv.FormatInt(adm.AskID, 10),
		MessageID:       adm.MessageID,
		ResolvedEventID: adm.ResolvedEventID,
		RevertClock:     adm.RevertClock,
	})
	return b, err == nil && len(b) < toolipc.MaxStream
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
	var childAsks []askItem
	for _, ca := range result.ChildAsks {
		childAsks = append(childAsks, askItem{
			AskID:           strconv.FormatInt(ca.AskID, 10),
			ConversationID:  ca.ConversationID,
			SessionID:       ca.SessionID,
			ChildName:       ca.ChildName,
			RevertClock:     ca.RevertClock,
			Status:          ca.Status,
			ResolvedEventID: ca.ResolvedEventID,
			Form:            ca.Form,
			Response:        ca.Response,
			CreatedAt:       ca.CreatedAt,
			AnsweredAt:      ca.AnsweredAt,
		})
	}
	b, err := json.Marshal(struct {
		Items       []askItem `json:"items"`
		ChildAsks   []askItem `json:"child_asks,omitzero"`
		RevertClock int64     `json:"revert_clock"`
		NextAfter   string    `json:"next_after,omitempty"`
	}{items, childAsks, result.RevertClock, next})
	return b, err == nil && len(b) < toolipc.MaxStream
}

func unconfirmedAsk(action string) Result {
	if action == askCreate || action == askAnswer {
		return Result{Stderr: []byte(toolipc.AskOutcomeUnknown), ExitCode: exitUnavailable}
	}
	return Unavailable()
}

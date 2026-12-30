package domain

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

// MaxToolTitleRunes caps single-line public tool titles, matching workspace display names.
const MaxToolTitleRunes = 120

var defaultNamedToolTitles = map[string]string{
	string(PendingCallKindStartExecution): "Run a script",
	"spawn_terminal":                      "Run a command",
	string(PendingCallKindReadOutput):     "Read script output",
	string(PendingCallKindWriteStdin):     "Send terminal input",
	string(PendingCallKindStopExecution):  "Stop script",
	string(PendingCallKindApplyPatch):     "Apply patch",
	"workspace_connect":                   "Connect workspace",
}

// WriteStdinArgs carries the target execution ID, verbatim UTF-8 input and an optional end of file.
type WriteStdinArgs struct {
	ExecutionID string `json:"execution_id"`
	Data        string `json:"data"`
	CloseStdin  bool   `json:"close_stdin"`
	Name        string `json:"name"`
}

// SpawnScriptMeta carries the public label and background notification policy of a spawn_script call.
type SpawnScriptMeta struct {
	Name         string
	NotifyOnExit bool
}

// IsValidToolTitle reports whether raw is nonblank, valid UTF-8, single-line text without control characters.
func IsValidToolTitle(raw string) bool {
	if !utf8.ValidString(raw) || strings.TrimSpace(raw) == "" {
		return false
	}
	return strings.IndexFunc(raw, func(r rune) bool {
		return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
	}) < 0
}

// ValidateToolTitle validates a public single-line tool title without hiding control characters behind trimming.
func ValidateToolTitle(raw string) (string, error) {
	if !IsValidToolTitle(raw) || utf8.RuneCountInString(raw) > MaxToolTitleRunes {
		return "", errors.New("tool title must be nonblank single-line UTF-8 text")
	}
	return strings.TrimSpace(raw), nil
}

// ToolTitleFromArguments extracts the sanitized public single-line title for a tool invocation,
// falling back to a deterministic human-readable label for legacy or malformed records.
// It never inspects private payload fields such as script, patch, env, or stdin data.
func ToolTitleFromArguments(name string, raw jsontext.Value) string {
	var fields struct {
		Name    *string `json:"name"`
		Message *string `json:"message"`
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &fields)
	}
	if name == string(PendingCallKindAwaitEvent) {
		if title, ok := sanitizedTitlePtr(fields.Message); ok {
			return title
		}
		if HasExecutionIDArg(raw) {
			return "Wait for script"
		}
		return "Wait for events"
	}
	fallback, known := defaultNamedToolTitles[name]
	if !known {
		return name
	}
	if title, ok := sanitizedTitlePtr(fields.Name); ok {
		return title
	}
	return fallback
}

// PublicTrimToolTitle extracts the validated public single-line title from a public tool's
// arguments for trim compaction history, returning empty when absent or invalid.
// It never inspects private payload fields such as script, patch, env, or stdin data.
func PublicTrimToolTitle(name string, raw jsontext.Value) string {
	if !IsPublicTrimTool(name) || len(raw) == 0 {
		return ""
	}
	var fields struct {
		Name    *string `json:"name"`
		Message *string `json:"message"`
	}
	if json.Unmarshal(raw, &fields) != nil {
		return ""
	}
	var candidate *string
	if name == string(PendingCallKindAwaitEvent) {
		candidate = fields.Message
	} else if _, known := defaultNamedToolTitles[name]; known {
		candidate = fields.Name
	}
	if candidate == nil {
		return ""
	}
	title, err := ValidateToolTitle(*candidate)
	if err != nil {
		return ""
	}
	return title
}

func sanitizedTitlePtr(raw *string) (string, bool) {
	if raw == nil || !IsValidToolTitle(*raw) {
		return "", false
	}
	return strings.TrimSpace(*raw), true
}

// ParseSpawnScriptMeta extracts the public name and notify_on_exit policy (default true) from spawn_script arguments.
func ParseSpawnScriptMeta(raw jsontext.Value) (SpawnScriptMeta, bool) {
	args := struct {
		Name         *string `json:"name"`
		NotifyOnExit *bool   `json:"notify_on_exit"`
	}{NotifyOnExit: new(true)}
	if len(raw) == 0 || json.Unmarshal(raw, &args) != nil || args.NotifyOnExit == nil {
		return SpawnScriptMeta{}, false
	}
	var title string
	if args.Name != nil && IsValidToolTitle(*args.Name) {
		title = strings.TrimSpace(*args.Name)
	}
	return SpawnScriptMeta{Name: title, NotifyOnExit: *args.NotifyOnExit}, true
}

// ToolKind classifies a model tool by its exact name, never by its arguments.
// Internal wait states cannot be requested as tools.
func ToolKind(name string) PendingCallKind {
	switch kind := PendingCallKind(name); kind {
	case PendingCallKindStartExecution, PendingCallKindAwaitEvent, PendingCallKindReadOutput, PendingCallKindWriteStdin, PendingCallKindStopExecution, PendingCallKindApplyPatch:
		return kind
	default:
		return PendingCallKindTool
	}
}

// HistoryOnlyArguments reports whether a tool's arguments should be withheld
// from stream events, managed reads, and portable handoff text.
// Workspace file edits (apply_patch) belong to the session owner and remain
// visible in live streams, managed reads, and cross-model handoffs; only
// dedicated secret channels (isSecret ask answers, provider credentials) are redacted.
func (k PendingCallKind) HistoryOnlyArguments() bool {
	return false
}

// ValidateStoredArguments runs before JSONB sanitization can replace a NUL
// in text that will later be applied to files or sent to a terminal. It does not authorize dispatch.
func (k PendingCallKind) ValidateStoredArguments(raw jsontext.Value) error {
	switch k {
	case PendingCallKindApplyPatch:
		_, err := ParsePatchArguments(raw)
		return err
	case PendingCallKindWriteStdin:
		_, err := ParseWriteStdinArguments(raw)
		return err
	default:
		return nil
	}
}

// ParsePatchArguments bounds the decoded UTF-8 bytes without changing the text.
func ParsePatchArguments(raw jsontext.Value) (string, error) {
	var args struct {
		Patch string  `json:"patch"`
		Name  *string `json:"name"`
	}
	if json.Unmarshal(raw, &args, json.RejectUnknownMembers(true)) != nil ||
		len(args.Patch) > patch.MaxInputBytes || strings.TrimSpace(args.Patch) == "" || strings.ContainsRune(args.Patch, 0) {
		return "", errors.New("invalid apply_patch arguments")
	}
	if args.Name == nil {
		return "", errors.New("invalid apply_patch arguments")
	}
	if _, err := ValidateToolTitle(*args.Name); err != nil {
		return "", errors.New("invalid apply_patch arguments")
	}
	return args.Patch, nil
}

// ParseWriteStdinArguments validates the execution TypeID and preserves UTF-8
// input verbatim without appending a newline. Input may be empty only to close stdin.
func ParseWriteStdinArguments(raw jsontext.Value) (WriteStdinArgs, error) {
	var args struct {
		ExecutionID string  `json:"execution_id"`
		Data        *string `json:"data"`
		CloseStdin  *bool   `json:"close_stdin"`
		Name        *string `json:"name"`
	}
	args.Data, args.CloseStdin = new(string), new(bool)
	if json.Unmarshal(raw, &args, json.RejectUnknownMembers(true)) != nil || args.Data == nil || args.CloseStdin == nil {
		return WriteStdinArgs{}, errors.New("invalid write_stdin arguments")
	}
	if _, err := workspace.ParseExecutionID(args.ExecutionID); err != nil {
		return WriteStdinArgs{}, errors.New("invalid write_stdin arguments")
	}
	if (*args.Data == "" && !*args.CloseStdin) || !utf8.ValidString(*args.Data) || strings.ContainsRune(*args.Data, 0) {
		return WriteStdinArgs{}, errors.New("invalid write_stdin arguments")
	}
	if args.Name == nil {
		return WriteStdinArgs{}, errors.New("invalid write_stdin arguments")
	}
	title, err := ValidateToolTitle(*args.Name)
	if err != nil {
		return WriteStdinArgs{}, errors.New("invalid write_stdin arguments")
	}
	return WriteStdinArgs{ExecutionID: args.ExecutionID, Data: *args.Data, CloseStdin: *args.CloseStdin, Name: title}, nil
}

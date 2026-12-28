package domain

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
	"unicode/utf8"

	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

// WriteStdinArgs carries the target execution ID and verbatim UTF-8 input.
type WriteStdinArgs struct {
	ExecutionID string `json:"execution_id"`
	Data        string `json:"data"`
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

// HistoryOnlyArguments keeps the original arguments in authorized history and
// native replay, but out of events, summaries and portable handoff text.
func (k PendingCallKind) HistoryOnlyArguments() bool {
	return k == PendingCallKindApplyPatch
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
		Patch string `json:"patch"`
	}
	if json.Unmarshal(raw, &args, json.RejectUnknownMembers(true)) != nil ||
		len(args.Patch) > patch.MaxInputBytes || strings.TrimSpace(args.Patch) == "" || strings.ContainsRune(args.Patch, 0) {
		return "", errors.New("invalid apply_patch arguments")
	}
	return args.Patch, nil
}

// ParseWriteStdinArguments validates the execution TypeID and preserves non-empty
// UTF-8 input verbatim without appending a newline.
func ParseWriteStdinArguments(raw jsontext.Value) (WriteStdinArgs, error) {
	var args WriteStdinArgs
	if json.Unmarshal(raw, &args, json.RejectUnknownMembers(true)) != nil {
		return WriteStdinArgs{}, errors.New("invalid write_stdin arguments")
	}
	if _, err := workspace.ParseExecutionID(args.ExecutionID); err != nil {
		return WriteStdinArgs{}, errors.New("invalid write_stdin arguments")
	}
	if args.Data == "" || !utf8.ValidString(args.Data) || strings.ContainsRune(args.Data, 0) {
		return WriteStdinArgs{}, errors.New("invalid write_stdin arguments")
	}
	return args, nil
}

// Package toolcli implements commands whose results can be shared with all
// viewers of a managed execution.
package toolcli

import (
	"context"
	"slices"
	"strings"
	"uuid"
)

const (
	exitUsage       = 64
	exitData        = 65
	exitUnavailable = 69
	exitNoPerm      = 77
)

const (
	list  = "list"
	help  = "help"
	usage = "Usage: memoh tool list [--json]\n" +
		"       memoh tool help [list|help]\n" +
		"       memoh tool help --stdin\n" +
		"       memoh tool --help\n"
	listHelp = "Usage: memoh tool list [--json]\nList available commands, one per line or as a JSON array.\n"
	helpHelp = "Usage: memoh tool help [list|help]\n       memoh tool help --stdin\nRead one command name from stdin with --stdin.\n"
)

// Caller identifies the original operator and execution verified by the server
// for this call. Only agent starts carry an agent session ID.
type Caller struct {
	TenantID, WorkspaceID, ExecutionID uuid.UUID
	PrincipalID, MemberID              uuid.UUID
	Origin, AgentSessionID             string
}

// Result keeps command output separate from diagnostics.
type Result struct {
	Stdout, Stderr []byte
	ExitCode       int
}

func (c Caller) complete() bool {
	if c.TenantID == uuid.Nil() || c.WorkspaceID == uuid.Nil() || c.ExecutionID == uuid.Nil() ||
		c.PrincipalID == uuid.Nil() || c.MemberID == uuid.Nil() {
		return false
	}
	switch c.Origin {
	case "agent":
		return strings.TrimSpace(c.AgentSessionID) != ""
	case "session", "pat", "tenant_api_key":
		return c.AgentSessionID == ""
	default:
		return false
	}
}

// UsageError returns a short hint for a request rejected before dispatch.
func UsageError() Result {
	return Result{Stderr: []byte("Usage: memoh tool --help\n"), ExitCode: exitUsage}
}

// InputTooLarge reports that stdin exceeded the request limit.
func InputTooLarge() Result {
	return Result{Stderr: []byte("Input too large.\n"), ExitCode: exitData}
}

// Unavailable reports a failed call without implying access was revoked.
func Unavailable() Result {
	return Result{Stderr: []byte("Tool unavailable.\n"), ExitCode: exitUnavailable}
}

// Denied reports an access refusal without exposing the reason.
func Denied() Result {
	return Result{Stderr: []byte("Tool access denied.\n"), ExitCode: exitNoPerm}
}

// Run accepts the arguments after tool and a separately authorized caller.
func Run(ctx context.Context, caller Caller, args []string, stdin []byte) Result {
	if ctx.Err() != nil {
		return Unavailable()
	}
	if !caller.complete() {
		return Denied()
	}
	return runShared(args, stdin)
}

// Only exact command forms may select fixed responses. Never echo input or
// pass the caller's identity into shared output.
func runShared(args []string, stdin []byte) Result {
	var output string
	switch {
	case slices.Equal(args, []string{list}):
		output = "help\nlist\n"
	case slices.Equal(args, []string{list, "--json"}):
		output = "[\"help\",\"list\"]\n"
	case slices.Equal(args, []string{"--help"}), slices.Equal(args, []string{help}):
		output = usage
	case slices.Equal(args, []string{help, list}):
		output = listHelp
	case slices.Equal(args, []string{help, help}):
		output = helpHelp
	case slices.Equal(args, []string{help, "--stdin"}):
		switch string(stdin) {
		case list, list + "\n", list + "\r\n":
			return Result{Stdout: []byte(listHelp)}
		case help, help + "\n", help + "\r\n":
			return Result{Stdout: []byte(helpHelp)}
		default:
			return Result{Stderr: []byte("Expected one command name on stdin.\n"), ExitCode: exitData}
		}
	default:
		return Result{Stderr: []byte(usage), ExitCode: exitUsage}
	}
	if len(stdin) != 0 {
		return Result{Stderr: []byte("Unexpected input.\n"), ExitCode: exitData}
	}
	return Result{Stdout: []byte(output)}
}

package agentcli

import (
	"regexp"
	"strings"
)

const helpCommand = "help"

var validDynamicMCPServerRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

var reservedDynamicMCPNames = map[string]bool{
	"acp":       true,
	"agent":     true,
	"ask":       true,
	"auth":      true,
	"call":      true,
	"config":    true,
	"daemon":    true,
	"event":     true,
	helpCommand: true,
	"inspect":   true,
	"launcher":  true,
	"list":      true,
	"mcp":       true,
	"provider":  true,
	"schedule":  true,
	"script":    true,
	"session":   true,
	"tool":      true,
}

// IsMountableMCPServerName reports whether name is a valid dynamic MCP server command token
// that does not collide with built-in top-level or `memoh tool` subcommands.
func IsMountableMCPServerName(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || !validDynamicMCPServerRE.MatchString(trimmed) {
		return false
	}
	return !reservedDynamicMCPNames[strings.ToLower(trimmed)]
}

// TranslateDynamicToolArgs translates `memoh tool <server> ...` arguments (without the leading
// "tool" token) into canonical managed MCP tool help or call command arguments.
//
// Supported forms:
//   - <server> (--help | -h | help) [--scope user|tenant]
//   - <server> <tool> (--help | -h | help) [--scope user|tenant]
//   - <server> <tool> [--json JSON | --file PATH] [--scope user|tenant]
func TranslateDynamicToolArgs(args []string) ([]string, bool) {
	if len(args) < 2 || !IsMountableMCPServerName(args[0]) {
		return nil, false
	}
	server, tool := args[0], args[1]
	if isToolHelp(tool) {
		out := append(strings.Fields(MCPToolHelp), "--"+serverFlag, server)
		return append(out, args[2:]...), true
	}
	if strings.HasPrefix(tool, "-") || strings.TrimSpace(tool) == "" {
		return nil, false
	}
	path, flags := MCPToolCall, args[2:]
	if len(flags) > 0 && isToolHelp(flags[0]) {
		path, flags = MCPToolHelp, flags[1:]
	}
	out := append(strings.Fields(path), "--"+serverFlag, server, "--"+toolFlag, tool)
	return append(out, flags...), true
}

func isToolHelp(arg string) bool {
	return arg == "--help" || arg == "-h" || arg == helpCommand
}

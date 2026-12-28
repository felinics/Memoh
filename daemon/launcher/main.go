// Command memoh-client selects a verified client core from its own installation.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/felinics/memoh/v2/daemon/internal/release"
)

const (
	usage      = "Usage: memoh-client version | update | daemon run|connect|register|unregister|status"
	toolUsage  = "Usage: memoh tool|ask|agent|session|provider|schedule <command>"
	toolName   = "memoh" + suffix
	clientName = "memoh-client" + suffix
	serviceRun = "__service-run"
)

type invocation struct {
	args      []string
	minimum   uint64
	localOnly bool
}

func main() {
	os.Exit(run())
}

func run() int {
	exe, err := release.Executable()
	if err != nil || len(os.Args) == 0 {
		return failure("cannot locate the launcher")
	}
	root, launcher, ok := installation(exe, os.Args[0])
	if !ok {
		return failure("use the launcher in the private installation's bin directory")
	}
	_, toolShell := os.LookupEnv("MEMOHD_TOOL_SOCKET")
	toolOnly := toolShell || filepath.Base(launcher) == toolName
	if !toolOnly && len(os.Args) == 2 && (os.Args[1] == "--help" || os.Args[1] == "-h") {
		_, _ = fmt.Fprintln(os.Stdout, usage)
		return 0
	}
	cmd, ok := parse(os.Args[1:], toolOnly)
	if !ok {
		message := usage
		if toolOnly {
			message = toolUsage
		}
		_, _ = fmt.Fprintln(os.Stderr, message)
		return 2
	}
	return cmd.launch(context.Background(), root, launcher)
}

func (cmd invocation) launch(ctx context.Context, root, launcher string) int {
	if cmd.args[0] == "update" {
		installed, err := release.Update(ctx, root)
		if err != nil {
			return failure("update failed; check for a newer signed release or reinstall from a trusted bundle in a new private directory")
		}
		_, _ = fmt.Fprintln(os.Stdout, "memoh-client-core", installed.Number)
		return 0
	}
	core, err := cmd.openCore(ctx, root)
	if err != nil {
		return failure("no verified client meets the requirement; run memoh-client update manually or reinstall from a trusted bundle")
	}
	defer func() { _ = core.Close() }()
	// Leave stdin untouched. Only the selected core may consume a daemon pipe.
	return start(core, append([]string{launcher}, cmd.args...))
}

func (cmd invocation) openCore(ctx context.Context, root string) (*os.File, error) {
	if !cmd.localOnly {
		core, _, err := release.Open(ctx, root, cmd.minimum)
		return core, err
	}
	core, number, err := release.OpenLocal(ctx, root)
	if err == nil && number < cmd.minimum {
		_ = core.Close()
		return nil, os.ErrNotExist
	}
	return core, err
}

func failure(message string) int {
	_, _ = fmt.Fprintln(os.Stderr, "memoh-client:", message)
	return 1
}

func parse(args []string, toolOnly bool) (invocation, bool) {
	if len(args) == 0 {
		return invocation{}, false
	}
	cmd := invocation{args: args, localOnly: toolOnly}
	if toolOnly {
		return cmd, managedCommand(args)
	}
	switch args[0] {
	case "tool", "ask":
		cmd.localOnly = true
		return cmd, true
	case "--version":
		return invocation{args: []string{"version"}}, len(args) == 1
	case "version", "update":
		return cmd, len(args) == 1
	case "daemon":
		if len(args) < 2 {
			return invocation{}, false
		}
		switch args[1] {
		case "run", "connect", "register", "unregister", "status", serviceRun:
			cmd.localOnly = args[1] == serviceRun
			return cmd, true
		}
		return invocation{}, false
	case "--minimum-release":
		return restart(args)
	}
	return invocation{}, false
}

func managedCommand(args []string) bool {
	switch args[0] {
	case "tool", "ask", "agent", "session", "provider", "schedule":
		return true
	case "--help", "-h":
		return len(args) == 1
	}
	return false
}

func restart(args []string) (invocation, bool) {
	if len(args) < 4 || args[2] != "daemon" || args[3] != "run" {
		return invocation{}, false
	}
	n, err := strconv.ParseUint(args[1], 10, 64)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != args[1] {
		return invocation{}, false
	}
	return invocation{args: args[2:], minimum: n}, true
}

// argv[0] can restrict a launch but must never select a directory or binary.
func installation(exe, argv0 string) (string, string, bool) {
	name := filepath.Base(exe)
	bin := filepath.Dir(exe)
	if !filepath.IsAbs(exe) || filepath.Base(bin) != "bin" || (name != clientName && name != toolName) {
		return "", "", false
	}
	if argv0 != name && argv0+suffix != name {
		invoked, err := filepath.Abs(argv0)
		if err != nil || invoked != exe {
			return "", "", false
		}
	}
	if !release.TrustedLauncher(exe) {
		return "", "", false
	}
	return filepath.Dir(bin), exe, true
}

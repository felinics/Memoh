// Command memoh-client selects a verified client core from its own installation.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/release"
)

const (
	usage       = "Usage: memoh-client version | update | launcher status|update|clean | daemon run|connect|enroll|register|unregister|status"
	toolUsage   = "Usage: memoh tool|ask|agent|session|provider|schedule <command>"
	toolName    = "memoh" + suffix
	clientName  = "memoh-client" + suffix
	serviceRun  = "__service-run"
	launcherCmd = "launcher"
	daemonCmd   = "daemon"
	updateCmd   = "update"
	statusCmd   = "status"
	versionCmd  = "version"
	runCmd      = "run"
	helpFlag    = "--help"
)

type invocation struct {
	args      []string
	minimum   uint64
	localOnly bool
	refresh   bool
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
	managed := toolShell || os.Getenv("MEMOH_NO_PROFILE") == "1"
	if filepath.Base(launcher) == toolName && !managed {
		return runCLI(context.Background(), root, launcher, os.Args[1:])
	}
	toolOnly := toolShell || filepath.Base(launcher) == toolName
	return runClient(root, launcher, toolOnly, managed)
}

func runClient(root, launcher string, toolOnly, managed bool) int {
	if !toolOnly && len(os.Args) == 2 && (os.Args[1] == helpFlag || os.Args[1] == "-h") {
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
	if managed && (cmd.args[0] == launcherCmd || cmd.args[0] == updateCmd || cmd.args[0] == daemonCmd) {
		return failure("daemon and update commands are unavailable in a managed session")
	}
	cmd.localOnly = cmd.localOnly || managed
	return cmd.launch(context.Background(), root, launcher)
}

func (cmd invocation) launch(ctx context.Context, root, launcher string) int {
	if cmd.args[0] == updateCmd || cmd.args[0] == launcherCmd {
		return manage(ctx, root, cmd.args)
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
	ctx, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()
	if cmd.refresh && !cmd.localOnly && cmd.minimum == 0 && os.Getenv("MEMOH_NO_AUTO_UPDATE") != "1" {
		return release.Refresh(ctx, root)
	}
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
	name := clientName
	if len(os.Args) != 0 && filepath.Base(os.Args[0]) == toolName {
		name = toolName
	}
	_, _ = fmt.Fprintln(os.Stderr, name+":", message)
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
	case launcherCmd:
		return cmd, validAction(args)
	case "tool", "ask":
		cmd.localOnly = true
		return cmd, true
	case "--version":
		return invocation{args: []string{versionCmd}}, len(args) == 1
	case versionCmd, updateCmd:
		return cmd, len(args) == 1
	case daemonCmd:
		if len(args) < 2 {
			return invocation{}, false
		}
		switch args[1] {
		case runCmd, "connect", "enroll", "register", "unregister", statusCmd, serviceRun:
			cmd.localOnly = args[1] == serviceRun
			cmd.refresh = args[1] == runCmd || args[1] == "connect" || args[1] == "enroll"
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
	case helpFlag, "-h":
		return len(args) == 1
	}
	return false
}

func restart(args []string) (invocation, bool) {
	if len(args) < 4 || args[2] != daemonCmd || args[3] != runCmd {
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

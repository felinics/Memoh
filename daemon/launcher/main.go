// Command memoh is the unified launcher that verifies and launches memoh-core.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/daemon/internal/clientcmd"
	"github.com/felinics/memoh/v2/daemon/internal/release"
)

const (
	launcherUsage = "Usage: memoh launcher status | update [--backend-url <url>] | clean"
	launcherName  = "memoh" + suffix
	launchGate    = "__launch"
	launcherCmd   = "launcher"
	daemonCmd     = "daemon"
	setupCmd      = "setup"
	unpairCmd     = "unpair"
	updateCmd     = "update"
	statusCmd     = "status"
	cleanCmd      = "clean"
	runCmd        = "run"
	helpFlag      = "--help"
)

type invocation struct {
	args      []string
	minimum   uint64
	localOnly bool
	refresh   bool
	manage    bool
	backend   string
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
	return runArgs(context.Background(), root, launcher, os.Args[1:], os.LookupEnv)
}

func runArgs(ctx context.Context, root, launcher string, args []string, lookupEnv func(string) (string, bool)) int {
	toolShell := clientcmd.InTerminal(lookupEnv)
	noProfile, _ := lookupEnv("MEMOH_NO_PROFILE")
	managed := toolShell || noProfile == "1"
	if !managed && len(args) == 2 && args[0] == launcherCmd && (args[1] == helpFlag || args[1] == "-h") {
		_, _ = fmt.Fprintln(os.Stdout, launcherUsage)
		return 0
	}
	cmd, ok := parse(args, toolShell)
	if !ok {
		message := launcherUsage
		if toolShell {
			message = "Usage: memoh " + strings.Join(toolipc.ManagedRoots(), "|") + " <command>"
		}
		_, _ = fmt.Fprintln(os.Stderr, message)
		return 2
	}
	if managed && cmd.managesMachine() {
		return failure("daemon and update commands are unavailable in a managed session")
	}
	if cmd.pairing() && !clientcmd.CleanEnvironment() {
		return failure("unset credential variables before setup")
	}
	cmd.localOnly = cmd.localOnly || managed
	return cmd.launch(ctx, root, launcher)
}

func (cmd invocation) pairing() bool {
	return len(cmd.args) > 0 && (cmd.args[0] == setupCmd || cmd.args[0] == unpairCmd)
}

func (cmd invocation) managesMachine() bool {
	return cmd.manage || cmd.minimum != 0 || cmd.pairing() || len(cmd.args) > 0 && cmd.args[0] == daemonCmd
}

func (cmd invocation) launch(ctx context.Context, root, launcher string) int {
	if cmd.manage {
		return manage(ctx, root, cmd.args, cmd.backend)
	}
	core, err := cmd.openCore(ctx, root)
	if err != nil {
		return failure("no verified client meets the requirement; run memoh launcher update manually or reinstall from a trusted bundle")
	}
	defer func() { _ = core.Close() }()
	// Leave stdin untouched. Only the selected core may consume a daemon pipe.
	return start(ctx, core, append([]string{launcher}, cmd.args...))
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
	_, _ = fmt.Fprintln(os.Stderr, "memoh:", message)
	return 1
}

func parse(args []string, toolOnly bool) (invocation, bool) {
	if toolOnly {
		if len(args) == 0 || !managedCommand(args) {
			return invocation{}, false
		}
		return invocation{args: args, localOnly: true}, true
	}
	if len(args) == 0 {
		return invocation{args: args}, true
	}
	switch args[0] {
	case setupCmd, unpairCmd:
		return parsePairing(args)
	case launchGate:
		return invocation{}, false
	case launcherCmd:
		return parseLauncherAction(args)
	case updateCmd:
		if len(args) != 1 {
			return invocation{}, false
		}
		return invocation{args: []string{launcherCmd, updateCmd}, manage: true}, true
	case daemonCmd:
		return parseDaemonAction(args)
	case "--minimum-release":
		return restart(args)
	default:
		return invocation{args: args}, true
	}
}

// Only the core reads the one-time code from stdin. Never pass a misplaced
// credential to another process or include it in a diagnostic.
func parsePairing(args []string) (invocation, bool) {
	for _, arg := range args[1:] {
		if strings.Contains(arg, "mc_enr_") || strings.Contains(arg, "mc_wk_") {
			return invocation{}, false
		}
	}
	return invocation{args: args, refresh: args[0] == setupCmd}, true
}

func parseDaemonAction(args []string) (invocation, bool) {
	cmd := invocation{args: args}
	if len(args) < 2 {
		return cmd, true
	}
	switch args[1] {
	case runCmd:
		cmd.refresh = true
		return cmd, true
	case helpFlag, "-h":
		return cmd, true
	default:
		return cmd, clientcmd.ServiceAction(args[1])
	}
}

func managedCommand(args []string) bool {
	if args[0] == helpFlag || args[0] == "-h" {
		return len(args) == 1
	}
	return slices.Contains(toolipc.ManagedRoots(), args[0])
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
	if !filepath.IsAbs(exe) || filepath.Base(bin) != "bin" || name != launcherName {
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

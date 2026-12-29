package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/release"
)

func validAction(args []string) bool {
	return len(args) == 2 && args[0] == launcherCmd && slices.Contains([]string{statusCmd, updateCmd, "clean"}, args[1])
}

func manage(ctx context.Context, root string, args []string) int {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()
	const name = "memoh-client-core"
	switch args[len(args)-1] {
	case statusCmd:
		st, err := release.Status(ctx, root)
		if err != nil {
			return failure("cannot verify installation")
		}
		_, _ = fmt.Fprintf(os.Stdout, "launcher: %d\nsource: %s\nkey configured: %t\nfloor: %d\ncached: %v\n%s: %d\n",
			st.LauncherBuild, st.ManifestURL, st.KeyConfigured, st.Floor, st.CachedReleases, name, st.Active.Number)
	case "clean":
		res, err := release.Clean(ctx, root)
		if err != nil {
			return failure("cannot clean installation")
		}
		_, _ = fmt.Fprintf(os.Stdout, "active: %d\nremoved: %v\nin use: %v\n", res.KeptRelease, res.RemovedReleases, res.SkippedInUse)
	case updateCmd:
		installed, err := release.Update(ctx, root)
		if err != nil {
			return failure("update failed: " + err.Error())
		}
		_, _ = fmt.Fprintln(os.Stdout, name, installed.Number)
	default:
		return 2
	}
	return 0
}

// Both installed names select the same release. PTY aliases bypass this
// entry and never see launcher operations or perform network refreshes.
func runCLI(ctx context.Context, root, launcher string, args []string) int {
	if validAction(args) || len(args) == 1 && args[0] == updateCmd {
		return manage(ctx, root, args)
	}
	if len(args) == 1 {
		switch args[0] {
		case helpFlag, "-h":
			_, _ = fmt.Fprintln(os.Stdout, toolUsage+"\n       memoh version | update | launcher status|update|clean")
			return 0
		case versionCmd, "--version":
			core, number, err := release.Open(ctx, root, 0)
			if err != nil {
				return failure("cannot verify installation; run memoh update")
			}
			_ = core.Close()
			_, _ = fmt.Fprintln(os.Stdout, "memoh", number)
			return 0
		}
	}
	if len(args) == 0 || !managedCommand(args) {
		_, _ = fmt.Fprintln(os.Stderr, toolUsage)
		return 2
	}
	return (invocation{args: args, refresh: true}).launch(ctx, root, launcher)
}

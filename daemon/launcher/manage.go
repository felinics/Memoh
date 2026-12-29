package main

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/cli/releasesource"
	"github.com/felinics/memoh/v2/daemon/internal/release"
)

func parseLauncherAction(args []string) (invocation, bool) {
	if len(args) < 2 || args[0] != launcherCmd {
		return invocation{}, false
	}
	action := args[1]
	if action == statusCmd || action == cleanCmd {
		return invocation{args: args, manage: true}, len(args) == 2
	}
	if action != updateCmd {
		return invocation{}, false
	}
	backend, ok := parseUpdateBackendFlag(args[2:])
	if !ok {
		return invocation{}, false
	}
	return invocation{args: []string{launcherCmd, updateCmd}, manage: true, backend: backend}, true
}

func parseUpdateBackendFlag(args []string) (string, bool) {
	var backend string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--backend-url":
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") || backend != "" {
				return "", false
			}
			backend = strings.TrimSpace(args[i+1])
			i++
		case strings.HasPrefix(arg, "--backend-url="):
			if backend != "" {
				return "", false
			}
			backend = strings.TrimSpace(strings.TrimPrefix(arg, "--backend-url="))
		default:
			return "", false
		}
		if backend == "" {
			return "", false
		}
	}
	return backend, true
}

func manage(ctx context.Context, root string, args []string, backendURL string) int {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()
	const name = "memoh-core"
	action := args[len(args)-1]
	if !slices.Contains([]string{statusCmd, updateCmd, cleanCmd}, action) {
		return 2
	}
	switch action {
	case statusCmd:
		st, err := release.Status(ctx, root)
		if err != nil {
			return failure("cannot verify installation")
		}
		_, _ = fmt.Fprintf(os.Stdout, "launcher: %d\nsource: %s\nkey configured: %t\nfloor: %d\ncached: %v\n%s: %d\n",
			st.LauncherBuild, st.ManifestURL, st.KeyConfigured, st.Floor, st.CachedReleases, name, st.Active.Number)
	case cleanCmd:
		res, err := release.Clean(ctx, root)
		if err != nil {
			return failure("cannot clean installation")
		}
		_, _ = fmt.Fprintf(os.Stdout, "active: %d\nremoved: %v\nin use: %v\n", res.KeptRelease, res.RemovedReleases, res.SkippedInUse)
	case updateCmd:
		var (
			installed release.Installed
			err       error
		)
		if backendURL != "" {
			manifestURL := strings.TrimRight(backendURL, "/") + "/client-releases/" + runtime.GOOS + "-" + runtime.GOARCH + "/manifest.json"
			if _, ok := releasesource.Parse(manifestURL); !ok {
				return failure("invalid --backend-url; expected an HTTPS or loopback HTTP origin")
			}
			installed, err = release.UpdateFrom(ctx, root, manifestURL)
		} else {
			installed, err = release.Update(ctx, root)
		}
		if err != nil {
			return failure("update failed: " + err.Error())
		}
		_, _ = fmt.Fprintln(os.Stdout, name, installed.Number)
	}
	return 0
}

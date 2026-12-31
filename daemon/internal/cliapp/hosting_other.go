//go:build !linux

package cliapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
)

func supportsForegroundSetup() bool {
	return false
}

func platformDefaultHostingMode() string {
	switch runtime.GOOS {
	case darwinOS:
		return "launchd"
	case windowsOS:
		return "task_scheduler"
	default:
		return "service"
	}
}

func defaultHostingOps() hostingOps {
	return hostingOps{nonSystemd: false}
}

func runDetachedChild(_ []string, stderr io.Writer) int {
	_, _ = fmt.Fprintln(stderr, "memoh: detached daemon runner is only supported on Linux")
	return clikit.ExitUsage
}

func resolveRunPolicy(_ context.Context, native string, args []string, fromPipe bool) runPolicy {
	if fromPipe || native == "" || len(args) == 0 {
		return runPolicy{mode: hostingModeForeground, update: updatePolicyManual}
	}
	return runPolicy{mode: hostingModeSystemd, update: updatePolicyAuto}
}

func resolveUpdateGate(_ string) func(context.Context, selfupdate.Transaction) error {
	return nil
}

func runPlatformUpdater(ctx context.Context, serviceDir, txID string) error {
	driver := service.UpdateDriver("")
	if driver == nil {
		return errors.New("user service updater is unavailable on this platform")
	}
	return selfupdate.RunUpdaterTransactionWithGate(ctx, serviceDir, txID, driver, selfupdate.DefaultVerifier, resolveUpdateGate(serviceDir))
}

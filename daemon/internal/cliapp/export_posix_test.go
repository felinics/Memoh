//go:build linux || darwin

package cliapp

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	ExternalHelperEnv           = "MEMOH_SETUP_GUIDANCE_TEST_HELPER"
	ExternalHelperServeCmd      = "__test-serve-registered"
	ExternalHelperDaemonPIDFile = "test-daemon.pid"
	ExternalHelperDaemonLogFile = "test-daemon.log"
	ExternalExitInterrupted     = exitCodeInterrupted
)

type ExternalSyntheticStack struct {
	inner *syntheticNativeStack
}

func NewExternalSyntheticStack(t *testing.T) *ExternalSyntheticStack {
	t.Helper()
	s := newSyntheticNativeStack(t)
	s.enforceCAS = true
	s.autoApproveFor = uuid.UUID{}
	return &ExternalSyntheticStack{inner: s}
}

func (s *ExternalSyntheticStack) URL() string       { return s.inner.url }
func (s *ExternalSyntheticStack) TeamA() uuid.UUID  { return s.inner.teamA }
func (s *ExternalSyntheticStack) UserID() uuid.UUID { return s.inner.userID }

func (s *ExternalSyntheticStack) SampleConvID() uuid.UUID { return s.inner.sampleConvID }

func (s *ExternalSyntheticStack) IssueEnrollCode(team uuid.UUID) string {
	return s.inner.issueEnrollCode(team)
}

func (s *ExternalSyntheticStack) IssueBrowserToken(uid uuid.UUID) string {
	return s.inner.issueBrowserToken(uid)
}

func (s *ExternalSyntheticStack) RedeemCalls() int32 { return s.inner.redeemCalls.Load() }

func (s *ExternalSyntheticStack) GetCredCalls() int32 { return s.inner.getCredCalls.Load() }

func (s *ExternalSyntheticStack) BindCalls() int32 { return s.inner.bindCalls.Load() }

func (s *ExternalSyntheticStack) NativeLinkConnects() int32 { return s.inner.nativeLinkConnects.Load() }

func (s *ExternalSyntheticStack) ActiveLinkStreams() int32 { return s.inner.activeLinkStreams.Load() }

func (s *ExternalSyntheticStack) ListConvCalls() int32 { return s.inner.listConvCalls.Load() }

func (s *ExternalSyntheticStack) GetConvCalls() int32 { return s.inner.getConvCalls.Load() }

func (s *ExternalSyntheticStack) LinkIdentifyCalls() int32 { return s.inner.linkIdentifyCalls.Load() }

func (s *ExternalSyntheticStack) LinkConnectCalls() int32 { return s.inner.linkConnectCalls.Load() }

func (s *ExternalSyntheticStack) IsStaticRevoked(ws wspub.WorkspaceID) bool {
	return s.inner.isStaticRevoked(ws)
}

func (s *ExternalSyntheticStack) NewBrowserClient(token string) (iamv1connect.NativeSessionServiceClient, func(context.Context) context.Context) {
	return s.inner.newBrowserClient(token)
}

func ExternalDefaultServiceDir() (string, error) {
	return defaultServiceDir()
}

func ExternalReadSavedRegistration(serviceDir string) (string, string, bool, error) {
	r, found, readErr := readSavedRegistration(serviceDir)
	if readErr != nil || !found {
		return "", "", found, readErr
	}
	return r.Workspace, r.Connector, true, nil
}

func ConfigureExternalSetupGuidanceHelper() {
	checkMachineHome = func() error { return nil }
	configureExternalHelperLinuxHosting()
	defaultServiceInspect = func(context.Context, string) (service.Snapshot, error) {
		return service.Snapshot{State: service.SnapshotAbsent}, nil
	}
	defaultServiceManage = func(cmd service.Command, _ context.Context, launcher string, _ io.Writer) error {
		return handleExternalHelperService(cmd, launcher)
	}
}

func RunExternalHelperDaemon() int {
	native := installedExecutable()
	if native == "" {
		return clikit.ExitConfig
	}
	ctx, stop := daemonContext()
	defer stop()
	r, err := loadVerifiedSavedRegistration(native)
	if err != nil {
		return daemonFailure(os.Stderr, err)
	}
	cfg, err := buildRegisteredConfig(ctx, native, r)
	if err != nil {
		return daemonFailure(os.Stderr, err)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err = serveWithHooks(ctx, native, cfg, logger, nil, os.LookupEnv, serveHooks{}); err != nil {
		return daemonFailure(os.Stderr, err)
	}
	return clikit.ExitOK
}

func ReadExternalHelperDaemonPID(serviceDir string) (int, bool) {
	raw, err := os.ReadFile(filepath.Join(serviceDir, ExternalHelperDaemonPIDFile))
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

func handleExternalHelperService(cmd service.Command, launcher string) error {
	if server, id, _ := cmd.Pairing(); server != "" && id != "" {
		return spawnExternalHelperDaemon(launcher)
	}
	serviceDir, err := defaultServiceDir()
	if err != nil {
		return err
	}
	if pid, ok := ReadExternalHelperDaemonPID(serviceDir); ok {
		if killErr := syscall.Kill(pid, 0); killErr != nil {
			return errors.New("test helper daemon is not running")
		}
	}
	return nil
}

func spawnExternalHelperDaemon(launcher string) error {
	serviceDir, err := defaultServiceDir()
	if err != nil {
		return err
	}
	logPath := filepath.Join(serviceDir, ExternalHelperDaemonLogFile)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = logFile.Close() }()

	//nolint:noctx // Detached verified test-helper daemon outlives setup and is terminated explicitly by test cleanup.
	cmd := exec.Command(launcher, ExternalHelperServeCmd)
	cmd.Env = os.Environ()
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err = cmd.Start(); err != nil {
		return err
	}
	pidPath := filepath.Join(serviceDir, ExternalHelperDaemonPIDFile)
	if writeErr := os.WriteFile(pidPath, []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0o600); writeErr != nil {
		_ = cmd.Process.Kill()
		return writeErr
	}
	_ = cmd.Process.Release()
	return nil
}

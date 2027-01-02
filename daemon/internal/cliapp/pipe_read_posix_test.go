//go:build unix

package cliapp

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/creack/pty"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/service"
)

const (
	replacePipePTYEnv  = "MEMOH_TEST_REPLACE_PIPE_PTY"
	replacePipeHoldEnv = "MEMOH_TEST_REPLACE_PIPE_HOLD"
)

type ptyReplaceHelperConfig struct {
	TimeoutMS  int    `json:"timeout_ms"`
	ServerURL  string `json:"server_url"`
	ServiceDir string `json:"service_dir"`
	Launcher   string `json:"launcher"`
	Workdir    string `json:"workdir"`
}

type portalNoopPairingServer struct {
	workspacev1connect.UnimplementedWorkspacePairingServiceHandler
	redeems  atomic.Int32
	mu       sync.Mutex
	gotToken string
}

type ptyReplacePipeOutcome struct {
	exitCode     int
	stdoutOut    string
	ptyOut       string
	stderrOut    string
	gotToken     string
	redeemCalls  int32
	stagedExists bool
	regUnchanged bool
}

func (s *portalNoopPairingServer) RedeemPortalEnrollment(
	_ context.Context,
	req *workspacev1.RedeemPortalEnrollmentRequest,
) (*workspacev1.RedeemPortalEnrollmentResponse, error) {
	s.redeems.Add(1)
	s.mu.Lock()
	s.gotToken = req.GetToken()
	s.mu.Unlock()
	return &workspacev1.RedeemPortalEnrollmentResponse{}, nil
}

func TestReplacePipePTYHelperProcess(t *testing.T) {
	if os.Getenv(replacePipeHoldEnv) == "1" {
		// Hold inherited pipe write FD open until killed by the parent test.
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	if os.Getenv(replacePipePTYEnv) != "1" {
		return
	}
	cfgFile := os.NewFile(4, "pty-helper-cfg")
	var cfg ptyReplaceHelperConfig
	if decErr := json.UnmarshalRead(cfgFile, &cfg); decErr != nil {
		_ = cfgFile.Close()
		_, _ = fmt.Fprintf(os.Stderr, "decode helper cfg: %v\n", decErr)
		os.Exit(91)
	}
	_ = cfgFile.Close()
	if cfg.TimeoutMS > 0 {
		tokenPipeReadTimeout = time.Duration(cfg.TimeoutMS) * time.Millisecond
	}
	local, err := openInstallation(cfg.Launcher, cfg.ServiceDir)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "openInstallation: %v\n", err)
		os.Exit(90)
	}
	local.inspectService = func(context.Context, string) (service.Snapshot, error) {
		return service.Snapshot{State: service.SnapshotAbsent}, nil
	}
	local.manage = func(service.Command, context.Context, string, io.Writer) error { return nil }
	local.hosting = hostingOps{}

	p := pairing{
		scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
		server:    cfg.ServerURL,
		connector: cfg.ServerURL,
		name:      "pty-replace-box",
		workdir:   cfg.Workdir,
	}
	var out, diag bytes.Buffer
	reopened, _, runErr := local.setupFlow(t.Context(), p, os.Stdin, &out, &diag)
	if reopened != nil && reopened != local {
		reopened.close()
	}
	local.close()
	if out.Len() > 0 {
		_, _ = os.Stdout.Write(out.Bytes())
	}
	if diag.Len() > 0 {
		_, _ = os.Stderr.Write(diag.Bytes())
	}
	if runErr != nil {
		_, _ = fmt.Fprintf(os.Stderr, "SETUP_ERR=%v|HINT=%s\n", runErr, hintOf(runErr))
		os.Exit(clikit.ExitCode(runErr))
	}
	os.Exit(0)
}

// TestRealPTYReplacementWithLongLivedPipeWriterHolder reproduces the real Mac
// replacement hang in an isolated directory + synthetic existing registration +
// local stub + real controlling PTY + a long-lived child process holding the
// stdin pipe write FD open, and proves the fix never blocks silently.
func TestRealPTYReplacementWithLongLivedPipeWriterHolder(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	token := portalEnrollmentToken(t)

	runScenario := func(t *testing.T, writePayload string, reply1 []byte, timeoutMS int) ptyReplacePipeOutcome {
		t.Helper()
		svc := &portalNoopPairingServer{}
		mux := http.NewServeMux()
		rpc := connect.NewServer()
		workspacev1connect.RegisterWorkspacePairingServiceHandler(rpc, svc)
		connecthttp.Mount(mux, rpc)
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		f := newReplaceFixture(t)
		serviceDir := f.serviceDir
		launcher := f.launcher
		projA := f.project
		projB := f.otherProj
		oldReg := registration{
			Server:     srv.URL,
			Connector:  srv.URL,
			Workspace:  replaceOldWS,
			TenantID:   testTeamID,
			OwnerScope: scopeUserValue,
			Workdir:    projA,
		}
		f.seedBoundRegistration(oldReg, false)
		// Release lock G in the parent process before launching the real-PTY child helper.
		f.local.close()

		// Create a real pipe and spawn a long-lived helper process that holds
		// the pipe write FD open (exactly reproducing a third-party write-end holder).
		pipeR, pipeW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pipeR.Close() }()
		if writePayload != "" {
			if _, wErr := pipeW.WriteString(writePayload); wErr != nil {
				_ = pipeW.Close()
				t.Fatal(wErr)
			}
		}
		holderCmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestReplacePipePTYHelperProcess$")
		holderCmd.Env = append(os.Environ(), replacePipeHoldEnv+"=1")
		holderCmd.ExtraFiles = []*os.File{pipeW}
		if hErr := holderCmd.Start(); hErr != nil {
			_ = pipeW.Close()
			t.Fatalf("start pipe holder: %v", hErr)
		}
		defer func() {
			_ = holderCmd.Process.Kill()
			_ = holderCmd.Wait()
		}()
		// Parent closes its copy of pipeW; ONLY holderCmd keeps the write end open!
		_ = pipeW.Close()

		master, slave, err := pty.Open()
		if err != nil {
			t.Fatalf("pty.Open: %v", err)
		}
		defer func() { _ = master.Close(); _ = slave.Close() }()

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cfgR, cfgW, cfgErr := os.Pipe()
		if cfgErr != nil {
			t.Fatalf("os.Pipe cfg: %v", cfgErr)
		}
		defer func() { _ = cfgR.Close(); _ = cfgW.Close() }()
		if encErr := json.MarshalWrite(cfgW, ptyReplaceHelperConfig{
			TimeoutMS:  timeoutMS,
			ServerURL:  srv.URL,
			ServiceDir: serviceDir,
			Launcher:   launcher,
			Workdir:    projB,
		}); encErr != nil {
			t.Fatalf("encode helper cfg: %v", encErr)
		}
		_ = cfgW.Close()
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestReplacePipePTYHelperProcess$")
		cmd.Stdin = pipeR
		var stdoutBuf, stderrBuf bytes.Buffer
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf
		cmd.ExtraFiles = []*os.File{slave, cfgR}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 3}
		env := make([]string, 0, len(os.Environ())+2)
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "CI=") || strings.HasPrefix(kv, "MEMOH_") || strings.HasPrefix(kv, "MEMOHD_") {
				continue
			}
			env = append(env, kv)
		}
		env = append(env, replacePipePTYEnv+"=1")
		cmd.Env = env
		if startErr := cmd.Start(); startErr != nil {
			t.Fatalf("start PTY helper: %v", startErr)
		}
		_ = slave.Close()
		_ = cfgR.Close()

		var ptyBuf bytes.Buffer
		var ptyMu sync.Mutex
		ptyDone := make(chan struct{})
		var waitOnce sync.Once
		var waitErr error
		reap := func(kill bool) {
			waitOnce.Do(func() {
				if kill && cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				waitErr = cmd.Wait()
				_ = master.Close()
				<-ptyDone
			})
		}
		promptCh := make(chan string, 16)
		go func() {
			defer close(ptyDone)
			tmp := make([]byte, 1024)
			for {
				n, rErr := master.Read(tmp)
				if n > 0 {
					ptyMu.Lock()
					ptyBuf.Write(tmp[:n])
					snap := ptyBuf.String()
					ptyMu.Unlock()
					select {
					case promptCh <- snap:
					default:
					}
				}
				if rErr != nil {
					return
				}
			}
		}()
		defer reap(true)

		waitPrompt := func(substr string) {
			deadline := time.After(5 * time.Second)
			for {
				ptyMu.Lock()
				cur := ptyBuf.String()
				ptyMu.Unlock()
				if strings.Contains(cur, substr) {
					return
				}
				select {
				case s := <-promptCh:
					if strings.Contains(s, substr) {
						return
					}
				case <-deadline:
					ptyMu.Lock()
					finalPTY := ptyBuf.String()
					ptyMu.Unlock()
					t.Fatalf("timed out waiting for PTY prompt %q; got=%q", substr, finalPTY)
				}
			}
		}

		// Prompt 1: Replace the local registration? [Y/n]:
		waitPrompt("Replace the local registration?")
		time.Sleep(30 * time.Millisecond)
		if _, wErr := master.Write(reply1); wErr != nil {
			t.Fatalf("write prompt 1: %v", wErr)
		}

		reap(false)
		exitCode := 0
		if waitErr != nil {
			if ee, ok := errors.AsType[*exec.ExitError](waitErr); ok {
				exitCode = ee.ExitCode()
			} else {
				exitCode = -1
			}
		}
		checkInst, err := openInstallation(launcher, serviceDir)
		if err != nil {
			t.Fatalf("reopen serviceDir: %v", err)
		}
		defer checkInst.close()
		_, stagedExists, stagedErr := checkInst.readReplacement()
		if stagedErr != nil {
			t.Fatalf("readReplacement: %v", stagedErr)
		}
		gotReg, ok, _ := checkInst.read()
		svc.mu.Lock()
		gotToken := svc.gotToken
		svc.mu.Unlock()
		return ptyReplacePipeOutcome{
			exitCode:     exitCode,
			stdoutOut:    stdoutBuf.String(),
			ptyOut:       ptyBuf.String(),
			stderrOut:    stderrBuf.String(),
			gotToken:     gotToken,
			redeemCalls:  svc.redeems.Load(),
			stagedExists: stagedExists,
			regUnchanged: ok && gotReg == oldReg,
		}
	}

	t.Run("held_writer_with_token_and_LF_immediately_reads_and_reaches_server", func(t *testing.T) {
		for name, reply1 := range map[string][]byte{
			"explicit_y":  []byte("y\r"),
			"default_yes": []byte("\r"),
		} {
			t.Run(name, func(t *testing.T) {
				res := runScenario(t, token+"\n", reply1, 2000)
				if res.exitCode != clikit.ExitConfig || !strings.Contains(res.stderrOut, "portal verification fingerprint or target mismatch") {
					t.Fatalf("expected deterministic mismatch exit after server redeem: exit=%d stderr=%q", res.exitCode, res.stderrOut)
				}
				if res.redeemCalls != 1 || res.gotToken != token {
					t.Fatalf("held-writer pipe read did not reach server with exact token: redeems=%d tokenMatch=%t exit=%d pty=%q stderr=%q",
						res.redeemCalls, res.gotToken == token, res.exitCode, res.ptyOut, res.stderrOut)
				}
				if res.stagedExists || !res.regUnchanged {
					t.Fatalf("unexpected post-rejection state: staged=%t regUnchanged=%t", res.stagedExists, res.regUnchanged)
				}
				if strings.Contains(res.stdoutOut+res.ptyOut+res.stderrOut, token) {
					t.Fatal("leaked enrollment token into stdout, PTY, or stderr")
				}
			})
		}
	})

	t.Run("held_writer_without_newline_exits_boundedly_with_diagnostic_and_zero_side_effects", func(t *testing.T) {
		res := runScenario(t, "", []byte("y\r"), 250)
		if res.exitCode != clikit.ExitConfig || !strings.Contains(res.stderrOut, "timed out") || !strings.Contains(res.stderrOut, "not used") || !strings.Contains(res.stderrOut, setupHint) {
			t.Fatalf("unexpected timeout outcome: exit=%d stderr=%q pty=%q", res.exitCode, res.stderrOut, res.ptyOut)
		}
		if res.redeemCalls != 0 || res.gotToken != "" || res.stagedExists || !res.regUnchanged {
			t.Fatalf("side effects on pipe timeout: redeems=%d staged=%t regUnchanged=%t", res.redeemCalls, res.stagedExists, res.regUnchanged)
		}
		if strings.Contains(res.stdoutOut+res.ptyOut+res.stderrOut, token) {
			t.Fatal("leaked enrollment token into stdout, PTY, or stderr")
		}
	})
}

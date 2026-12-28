//go:build linux || darwin

package execution

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

type clockChild struct {
	Process
	done     chan struct{}
	released bool
}

func (p *clockChild) Release() error {
	p.released = true
	return nil
}

func (p *clockChild) Kill() error {
	select {
	case <-p.done:
	default:
		close(p.done)
	}
	return nil
}

func (p *clockChild) Wait() error {
	<-p.done
	return nil
}

func (p *clockChild) Done() <-chan struct{} { return p.done }
func (*clockChild) PTY() *proc.PTY          { return nil }

func toolReq(id string) Request {
	return Request{
		ExecutionID:    id,
		StartSeq:       1,
		Script:         "exit 0",
		ToolCredential: bytes.Repeat([]byte{0x2a}, upstream.ToolCredentialSize),
		ServerURL:      "https://api.memoh.example",
		Identity:       upstream.Identity{InstallationID: "inst_1", TenantID: "tnt_1", WorkspaceID: "wrk_1"},
	}
}

func TestWorkspaceToolInstallFailureRunsOnlyOriginalCommand(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "memoh"), 0o700); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	spec := proctest.Shell(`test -z "${MEMOHD_TOOL_SOCKET+x}" && test -z "${MEMOHD_EXECUTION_ID+x}" && test "$PATH" = "$1"`, bin)
	spec.Overrides = []string{"PATH=" + bin}
	req := toolReq("exec_install")
	for _, mode := range []string{"connected", "disconnected during cleanup"} {
		t.Run(mode, func(t *testing.T) {
			ctx, disconnect := context.WithCancel(t.Context())
			defer disconnect()
			var stopped, started bool
			m := NewManager(func(ctx context.Context, spec proc.Spec) (Process, error) {
				if !stopped || started || ctx.Err() != nil {
					t.Fatal("command must start once, after cleanup, on the live link")
				}
				started = true
				return StartProcess(ctx, spec)
			})
			p, err := m.startWithTool(ctx, req, spec, func(grant context.Context, _ toolipc.Handler) (string, func(), error) {
				return filepath.Join(dir, "cli"), func() {
					stopped = grant.Err() != nil
					if mode != "connected" {
						disconnect()
					}
				}, nil
			})
			if mode != "connected" {
				if !stopped || started || p != nil || !errors.Is(err, errToolUnavailable) {
					t.Fatal("disconnect must prevent fallback after closing the tool socket")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Release(); err != nil {
				t.Fatal(err)
			}
			if err := p.Wait(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWorkspaceToolInjectsOnlySocketAndExecutionIDAndZerosOnRevoke(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, disconnect := context.WithCancel(t.Context())
		defer disconnect()
		dir := t.TempDir()
		socket := filepath.Join(dir, "cli")
		child := &clockChild{done: make(chan struct{})}
		req := toolReq("exec_env")
		credStr, _ := toolipc.EncodeCredential(req.ToolCredential)
		m := NewManager(func(_ context.Context, spec proc.Spec) (Process, error) {
			if !slices.Contains(spec.Overrides, "PATH=/bin:"+dir) ||
				!slices.Contains(spec.Overrides, toolipc.SocketEnv+"="+socket) ||
				!slices.Contains(spec.Overrides, toolipc.ExecutionIDEnv+"="+req.ExecutionID) {
				t.Fatalf("unexpected tool overrides: %v", spec.Overrides)
			}
			for _, entry := range spec.Overrides {
				if strings.Contains(entry, credStr) {
					t.Fatalf("tool credential leaked into env: %s", entry)
				}
			}
			return child, nil
		})
		var socketErr func() error
		p, err := m.startWithTool(ctx, req, proc.Spec{Env: []string{"PATH=/bin"}}, func(link context.Context, _ toolipc.Handler) (string, func(), error) {
			socketErr = link.Err
			return socket, func() {}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Release(); err != nil {
			t.Fatal(err)
		}
		// Link disconnect must not revoke the live terminal's IPC socket.
		disconnect()
		synctest.Wait()
		if socketErr() != nil {
			t.Fatal("disconnect tore down the tool socket")
		}
		if err := p.Kill(); err != nil {
			t.Fatal(err)
		}
		tp, ok := p.(*toolProcess)
		if !ok {
			t.Fatalf("expected *toolProcess, got %T", p)
		}
		for _, b := range tp.cred {
			if b != 0 {
				t.Fatal("credential was not zeroed on revoke")
			}
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) || !errors.Is(socketErr(), context.Canceled) {
			t.Fatal("tool survived process kill")
		}
	})
}

func TestWorkspaceToolTimeoutStartsAtRelease(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		req := toolReq("exec_clock")
		req.Timeout = time.Second
		child := &clockChild{done: make(chan struct{})}
		m := NewManager(func(context.Context, proc.Spec) (Process, error) {
			synctest.Sleep(2 * req.Timeout)
			return child, nil
		})
		defer m.Close(ctx)

		served := make(chan context.Context, 1)
		var closed atomic.Bool
		dir := t.TempDir()
		serve := func(link context.Context, _ toolipc.Handler) (string, func(), error) {
			served <- link
			return filepath.Join(dir, "cli"), func() { closed.Store(true) }, nil
		}
		p, err := m.startWithTool(ctx, req, proc.Spec{}, serve)
		if err != nil {
			t.Fatal(err)
		}
		running := m.track(ctx, req, p, newOutputRing())
		if res, err := m.release(ctx, running); err != nil || res.Status != SpawnStarted || !child.released {
			t.Fatalf("slow preparation prevented release: %+v, %v", res, err)
		}
		delegation := <-served
		synctest.Sleep(req.Timeout - time.Nanosecond)
		if delegation.Err() != nil || closed.Load() {
			t.Fatal("preparation consumed the execution timeout")
		}
		synctest.Sleep(time.Nanosecond)
		if !errors.Is(delegation.Err(), context.Canceled) || !closed.Load() {
			t.Fatalf("deadline: err=%v closed=%t", delegation.Err(), closed.Load())
		}
		select {
		case <-running.ended:
			if running.cause != upstream.ResultTimeout {
				t.Fatalf("cause=%s, want timeout", running.cause)
			}
		default:
			t.Fatal("command outlived its deadline")
		}
	})
}

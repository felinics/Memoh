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
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/daemon/internal/proc"
	"github.com/felinics/memoh/v2/daemon/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
)

type clockChild struct {
	Process
	done     chan struct{}
	released bool
}

type stoppingGroup struct {
	*clockChild
	stop func() error
}

func (p *stoppingGroup) KillGroup() error { return p.stop() }

func (*stoppingGroup) ExitStatus() proc.ExitStatus { return proc.ExitStatus{} }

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
		TTY:            true,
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
	spec := proctest.Shell(`
		test -z "${MEMOHD_TOOL_SOCKET+x}" && test -z "${MEMOHD_EXECUTION_ID+x}" &&
		test "${PATH#*:}" = "$1" && test "$(command -v memoh)" = "${PATH%%:*}/memoh"`, bin)
	spec.Overrides = []string{"PATH=" + bin}
	req := toolReq("exec_install")
	for _, mode := range []string{"connected", "disconnected during cleanup"} {
		t.Run(mode, func(t *testing.T) {
			ctx, disconnect := context.WithCancel(t.Context())
			defer disconnect()
			var stopped, started bool
			var entry string
			m := NewManager(func(ctx context.Context, spec proc.Spec) (Process, error) {
				if !stopped || started || ctx.Err() != nil {
					t.Fatal("command must start once, after cleanup, on the live link")
				}
				started = true
				entry = managedEntryDir(t, spec)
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
			// The original script has exited, but Wait cannot rule out descendants.
			requireManagedEntry(t, entry)
			if err := stopWriters(p); err != nil {
				t.Fatal(err)
			}
			if _, statErr := os.Stat(entry); entry == "" || !errors.Is(statErr, os.ErrNotExist) {
				t.Fatal("the temporary managed entry was not removed")
			}
		})
	}
}

func managedEntryDir(t *testing.T, spec proc.Spec) string {
	t.Helper()
	for _, item := range spec.Overrides {
		if path, ok := strings.CutPrefix(item, "PATH="); ok {
			dir, _, _ := strings.Cut(path, ":")
			return dir
		}
	}
	t.Fatal("missing managed PATH")
	return ""
}

func requireManagedEntry(t *testing.T, dir string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.Stat(self)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.Stat(filepath.Join(dir, "memoh"))
	if err != nil || !os.SameFile(got, want) {
		t.Fatalf("managed entry lost before group termination: %v", err)
	}
}

func TestToolRevocationPrecedesGroupStopButEntryRemovalFollowsIt(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"leader exited", "stop requested"} {
		t.Run(reason, func(t *testing.T) {
			stopping, resume := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(resume) })
			child := &stoppingGroup{
				clockChild: &clockChild{done: make(chan struct{})},
				stop: func() error {
					close(stopping)
					<-resume
					return nil
				},
			}
			var socket string
			m := NewManager(func(_ context.Context, spec proc.Spec) (Process, error) {
				for _, entry := range spec.Overrides {
					if value, ok := strings.CutPrefix(entry, toolipc.SocketEnv+"="); ok {
						socket = value
					}
				}
				return child, nil
			})
			ctx := t.Context()
			var stop sync.WaitGroup
			defer stop.Wait()
			defer m.Close(ctx)
			defer unblock()
			defer func() { _ = child.Kill() }()
			req := toolReq("exec_stop")
			if res, err := m.Spawn(ctx, req); err != nil || res.Status != SpawnStarted || socket == "" {
				t.Fatalf("spawn: %+v, %v", res, err)
			}
			m.mu.Lock()
			running := m.running[req.ExecutionID]
			m.mu.Unlock()
			p, ok := running.p.(*toolProcess)
			if !ok {
				t.Fatalf("expected a granted terminal, got %T", running.p)
			}
			if _, err := os.Lstat(socket); err != nil {
				t.Fatal(err)
			}
			if reason == "leader exited" {
				close(child.done)
			} else {
				stop.Go(func() {
					if err := m.Kill(ctx, req.ExecutionID, true); err != nil {
						t.Errorf("stop: %v", err)
					}
				})
			}
			select {
			case <-stopping:
			case <-time.After(5 * time.Second):
				t.Fatal("group stop was not attempted")
			}
			if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) || p.ctx.Err() == nil {
				t.Fatal("IPC remained active during group stop")
			}
			p.mu.Lock()
			revoked := p.revoked && p.cred == [upstream.ToolCredentialSize]byte{}
			p.mu.Unlock()
			if !revoked {
				t.Fatal("credential remained live during group stop")
			}
			var wg sync.WaitGroup
			for range 4 {
				wg.Go(running.revokeTool)
			}
			wg.Wait()
			dir := filepath.Dir(socket)
			requireManagedEntry(t, dir)
			_ = child.Kill()
			unblock()
			<-running.ended
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("managed entry survived confirmed group termination")
			}
		})
	}
}

func TestManagedEntryCleanupOnStartAndStopFailure(t *testing.T) {
	t.Parallel()
	for _, grant := range []bool{true, false} {
		req := toolReq("exec_failure")
		if !grant {
			req.ToolCredential = nil
		}
		var dir string
		startErr := errors.New("start refused")
		stopErr := errors.New("group still running")
		child := &stoppingGroup{clockChild: &clockChild{done: make(chan struct{})}}
		child.stop = func() error { return stopErr }
		m := NewManager(func(_ context.Context, spec proc.Spec) (Process, error) {
			dir = managedEntryDir(t, spec)
			requireManagedEntry(t, dir)
			if startErr != nil {
				return nil, startErr
			}
			return child, nil
		})
		if _, err := m.startHeld(t.Context(), req, proc.Spec{}); !errors.Is(err, startErr) {
			t.Fatalf("unexpected start error: %v", err)
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("failed start leaked the managed entry")
		}
		startErr = nil
		p, err := m.startHeld(t.Context(), req, proc.Spec{})
		if err != nil {
			t.Fatal(err)
		}
		if err = p.Release(); err != nil {
			t.Fatal(err)
		}
		close(child.done)
		if err = stopWriters(p); !errors.Is(err, stopErr) {
			t.Fatalf("unexpected group stop error: %v", err)
		}
		if err = p.Wait(); err != nil {
			t.Fatal(err)
		}
		requireManagedEntry(t, dir)
		stopErr = nil
		if err = stopWriters(p); err != nil {
			t.Fatal(err)
		}
		if _, err = os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("confirmed termination leaked the managed entry")
		}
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
			if !slices.Contains(spec.Overrides, "PATH="+dir+":/bin") ||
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
		ring := newOutputRing()
		ring.startDrain(outputFeeds(p, outputPipes{}))
		running := m.track(ctx, req, p, ring)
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

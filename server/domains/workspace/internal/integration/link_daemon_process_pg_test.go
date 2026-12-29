//go:build linux || darwin

package integration_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

// ConfigureDaemon points a child daemon at this holder with the fixture's machine identity.
func (s *linkServer) ConfigureDaemon(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	transport, ok := s.client.Transport.(linkBearerTransport)
	if !ok {
		t.Fatal("missing machine credential transport")
	}
	cmd.Stdin = strings.NewReader(transport.token)
	cmd.Env = append(cmd.Env, "MEMOHD_SERVER="+s.edge.URL(), "MEMOHD_WORKSPACE="+s.WorkspaceID.String())
}

// Count actual program starts independently of the scripted peer's dispatch counter.
func TestMemohdSpawnAcrossProcesses(t *testing.T) {
	dbtest.RequirePostgres(t)
	redistest.RequireRedis(t)
	bin := filepath.Join(t.TempDir(), "memoh")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "./cli/memoh") //nolint:gosec // G204: build the unified memoh core in a test-owned directory.
	build.Dir = filepath.Join("..", "..", "..", "..", "..")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build daemon: %v: %s", err, output)
	}
	runDaemon := func(t *testing.T, srv *linkServer, project string, run func()) {
		t.Helper()
		daemon := exec.CommandContext(t.Context(), bin, "daemon", "run", "--workdir", project, "--file-root", project) //nolint:gosec // G204: run only the binary built by this test.
		daemon.Env = []string{"HOME=" + t.TempDir(), "PATH=/usr/bin:/bin", "MEMOHD_STATE_DIR=" + t.TempDir()}
		srv.ConfigureDaemon(t, daemon)
		if err := daemon.Start(); err != nil {
			t.Fatal(err)
		}
		var waitErr error
		done := make(chan struct{})
		go func() {
			waitErr = daemon.Wait()
			close(done)
		}()
		t.Cleanup(func() {
			_ = daemon.Process.Kill()
			<-done
		})
		waitForConnectionRoute(t, srv, srv.WorkspaceID)
		run()
		if err := daemon.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
			if waitErr != nil {
				t.Fatal(waitErr)
			}
		case <-time.After(linkWaitTimeout):
			t.Fatal("daemon shutdown timed out")
		}
	}
	for mode, want := range map[string]string{"delivered": "x", "lost reply": "x", "expired": ""} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			cfg, srv, routes := startSpawnHolder(t, mode)
			cfg.Project = t.TempDir()
			runDaemon(t, srv, cfg.Project, func() {
				waitForSharedRoute(t, routes, srv, shared.Route{Holder: cfg.Holder, Credential: srv.CredentialID, Start: 1, Epoch: 1})
				cfg.runChild(t)
			})
			data, err := os.ReadFile(filepath.Join(cfg.Project, "starts"))
			if want == "" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected marker after expiration: %v", err)
				}
			} else if err != nil || string(data) != want {
				t.Fatalf("expected one marker, got %d bytes: %v", len(data), err)
			}
		})
	}
	t.Run("committed kill without forward", func(t *testing.T) {
		t.Parallel()
		srv := newLinkServer(t)
		previous := connectLinkDaemon(t, srv, srv.linkWorkspace)
		barrier := linkLaunchExecution(t, srv, srv.WorkspaceID).ID
		if err := previous.stream.Close(); err != nil {
			t.Fatal(err)
		}
		waitForNoConnectionRoute(t, srv)
		routes := srv.redisRoutes(redistest.Connect(t).NewClient(t), 50*time.Millisecond)
		srv.StartRoutedHolder(t, routes)
		project := t.TempDir()
		runDaemon(t, srv, project, func() {
			linkRequireEventually(t, "initial route ready", func() bool {
				_, found, err := routes.Lookup(t.Context(), srv.TenantID, srv.WorkspaceID)
				return err == nil && found
			})
			_ = barrier
			route, found, err := routes.Lookup(t.Context(), srv.TenantID, srv.WorkspaceID)
			if err != nil || !found || route.Holder != srv.Receiver.Holder || route.Credential != srv.CredentialID {
				t.Fatalf("missing original daemon route: %v", err)
			}
			target, err := srv.API.Launch(srv.Member(t.Context()), process.LaunchInput{
				TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, ExecutionID: domain.NewExecutionID(),
				Script: "printf x >> starts; exec sleep 60", Timeout: 2 * linkWaitTimeout,
			})
			if err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(project, "starts")
			linkRequireEventually(t, "running child", func() bool { data, _ := os.ReadFile(marker); return string(data) == "x" })
			if _, err = srv.API.RequestKill(srv.Member(t.Context()), spi.ProcessKey{WorkspaceID: target.WorkspaceID, ExecutionID: target.ID}); err != nil {
				t.Fatal(err)
			}
			linkRequireEventually(t, "daemon kill result", func() bool { return linkResultOf(t, srv, srv.WorkspaceID, target.ID) == domain.ResultKill })
			got := linkGetExecutionRecord(t, srv, srv.WorkspaceID, target.ID)
			if got.FinalEventID == "" || !got.SameAttempt(target) || got.BootSequence != route.Start || srv.SpawnCount(target.ID) != 1 {
				t.Fatal("expected the original daemon's final event for one launch")
			}
			waitForSharedRoute(t, routes, srv, route)
			if data, err := os.ReadFile(marker); err != nil || string(data) != "x" {
				t.Fatalf("expected one program start, got %d bytes: %v", len(data), err)
			}
		})
	})
}

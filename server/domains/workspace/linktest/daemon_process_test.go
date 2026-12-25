//go:build linux || darwin

package linktest_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/link"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

// Count actual program starts independently of the scripted peer's dispatch counter.
func TestMemohdSpawnAcrossProcesses(t *testing.T) {
	dbtest.RequirePostgres(t)
	redistest.RequireRedis(t)
	bin := filepath.Join(t.TempDir(), "memohd")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "./cli/memohd") //nolint:gosec // G204: build the local daemon in a test-owned directory.
	build.Dir = filepath.Join("..", "..", "..", "..")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build daemon: %v: %s", err, output)
	}
	for mode, want := range map[string]string{"delivered": "x", "lost reply": "x", "expired": ""} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			cfg, srv, routes := startSpawnHolder(t, mode)
			cfg.Project = t.TempDir()
			daemon := exec.CommandContext(t.Context(), bin, "--workdir", cfg.Project) //nolint:gosec // G204: run only the binary built by this test.
			daemon.Env = []string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH"), "MEMOHD_STATE_DIR=" + t.TempDir()}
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
			waitForRoute(t, srv, cfg.Workspace)
			waitForSharedRoute(t, routes, srv, link.Route{Holder: cfg.Holder, Credential: srv.CredentialID, Start: 1, Epoch: 1})
			cfg.runChild(t)
			if err := daemon.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
				if waitErr != nil {
					t.Fatal(waitErr)
				}
			case <-time.After(waitTimeout):
				t.Fatal("daemon shutdown timed out")
			}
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
}

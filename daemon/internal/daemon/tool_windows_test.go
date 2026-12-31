package daemon_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
	"github.com/felinics/memoh/v2/daemon/internal/upstream/upstreamtest"
)

func TestWindowsRejectsWorkspaceToolBeforeStart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, err := store.Open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := upstreamtest.NewServer(1)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- daemon.New(daemon.Config{
			FileRoot:    t.TempDir(),
			StateDir:    dir,
			Store:       st,
			Dialer:      srv,
			WorkspaceID: upstreamtest.DefaultIdentity.WorkspaceID,
			RedialDelay: 20 * time.Millisecond,
		}).Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		if runErr := <-done; !errors.Is(runErr, context.Canceled) {
			t.Errorf("unexpected daemon shutdown: %v", runErr)
		}
	})

	conn := srv.WaitConn(t, 0, 10*time.Second)
	cmd := upstream.Command{Kind: upstream.CommandSpawn, ExecutionID: "exec_tool", StartSeq: conn.StartSeq()}
	cmd.Spawn.Script = "echo ok"
	cmd.Spawn.ToolCredential = bytes.Repeat([]byte{1}, upstream.ToolCredentialSize)
	if reply := conn.Call(t, cmd, 10*time.Second); reply.Status != upstream.ReplyError {
		t.Fatalf("unsupported delegation was not rejected: %+v", reply)
	}
}

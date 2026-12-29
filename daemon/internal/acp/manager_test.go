//go:build linux || darwin

package acp_test

import (
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/acp"
)

func TestManagerSpawnsAndBridgesStdioSubprocess(t *testing.T) {
	t.Parallel()
	mgr := acp.NewManager(t.TempDir())
	defer mgr.CloseAll()

	lines := make(chan string, 4)
	exited := make(chan *int32, 1)

	err := mgr.Open(t.Context(), "bridge_1", acp.OpenSpec{
		Command: "/bin/sh",
		Args:    []string{"-c", `while IFS= read -r line; do printf '{"echo":%s}\n' "$line"; done`},
	}, acp.Observer{
		OnLine: func(_, line string) { lines <- line },
		OnExit: func(_ string, code *int32, _ string) { exited <- code },
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if err := mgr.Send("bridge_1", `{"id":1}`); err != nil {
		t.Fatalf("Send: %v", err)
	}
	select {
	case got := <-lines:
		if got != `{"echo":{"id":1}}` {
			t.Fatalf("got line %q, want echo JSON", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ACP stdout line")
	}

	if err := mgr.Close("bridge_1"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case code := <-exited:
		if code == nil || *code != 0 {
			t.Fatalf("unexpected exit code: %v", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ACP exit")
	}
}

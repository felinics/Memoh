//go:build linux || darwin

package acp_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/daemon/internal/acp"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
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

func TestManagerInjectsManagedToolEnvAndCleansUpOnClose(t *testing.T) {
	t.Parallel()
	mgr := acp.NewManager(t.TempDir())
	defer mgr.CloseAll()

	cred := bytes.Repeat([]byte{0x5a}, upstream.ToolCredentialSize)
	lines := make(chan string, 4)
	exited := make(chan *int32, 1)

	err := mgr.Open(t.Context(), "bridge_tool", acp.OpenSpec{
		Command: "/bin/sh",
		Args: []string{"-c", `
printf '%s|%s|%s|%s\n' "$MEMOHD_TOOL_SOCKET" "$MEMOHD_EXECUTION_ID" "$MEMOH_NO_PROFILE" "$(command -v memoh)"
while IFS= read -r _; do :; done
`},
		ToolCredential: cred,
		ExecutionID:    "exec_01h455vb4pex5vsknk084sn02s",
		ServerURL:      "http://127.0.0.1:8080",
		Identity: upstream.Identity{
			TenantID:    "tnt_01h455vb4pex5vsknk084sn02s",
			WorkspaceID: "wks_01h455vb4pex5vsknk084sn02s",
		},
	}, acp.Observer{
		OnLine: func(_, line string) { lines <- line },
		OnExit: func(_ string, code *int32, _ string) { exited <- code },
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	var envLine string
	select {
	case envLine = <-lines:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ACP child environment line")
	}
	fields := strings.Split(envLine, "|")
	if len(fields) != 4 {
		t.Fatalf("unexpected env report %q", envLine)
	}
	socketPath, execID, noProfile, memohPath := fields[0], fields[1], fields[2], fields[3]
	if !toolipc.ValidSocketPath(socketPath) || execID != "exec_01h455vb4pex5vsknk084sn02s" || noProfile != "1" {
		t.Fatalf("unexpected tool env: socket=%q execID=%q noProfile=%q", socketPath, execID, noProfile)
	}
	if wantMemoh := filepath.Join(filepath.Dir(socketPath), "memoh"); memohPath != wantMemoh {
		t.Fatalf("command -v memoh = %q, want %q", memohPath, wantMemoh)
	}
	if live := mgr.LiveExecutionIDs(); len(live) != 1 || live[0] != execID {
		t.Fatalf("LiveExecutionIDs = %v, want [%s]", live, execID)
	}
	// External process outside the ACP child's OS session must be denied by toolipc peer check.
	if _, fetchErr := toolipc.Fetch(t.Context(), socketPath); !errors.Is(fetchErr, toolipc.ErrDenied) {
		t.Fatalf("foreign peer Fetch err = %v, want ErrDenied", fetchErr)
	}

	if err := mgr.Close("bridge_tool"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ACP exit")
	}
	if _, statErr := os.Stat(filepath.Dir(socketPath)); !os.IsNotExist(statErr) {
		t.Fatalf("expected tool socket directory %q to be removed on close, stat err = %v", filepath.Dir(socketPath), statErr)
	}
}

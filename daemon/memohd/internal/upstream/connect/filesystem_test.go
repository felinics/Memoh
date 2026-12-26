//go:build linux || darwin

package connect_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

type fileWire struct {
	upstream.Dialer
	srv       *testLinkServer
	interrupt atomic.Bool
	received  atomic.Int32
}

type fileConn struct {
	upstream.Conn
	wire *fileWire
}

func (w *fileWire) Dial(ctx context.Context, id string) (upstream.Conn, error) {
	c, err := w.Dialer.Dial(ctx, id)
	if err != nil {
		return nil, err
	}
	return fileConn{Conn: c, wire: w}, nil
}

func (c fileConn) Reply(ctx context.Context, r upstream.Reply) error {
	if r.File != nil {
		c.wire.received.Add(1)
		if c.wire.interrupt.CompareAndSwap(true, false) {
			c.wire.srv.SetOffline(true)
			return upstream.ErrClosed
		}
	}
	return c.Conn.Reply(ctx, r)
}

func serveProject(t *testing.T, srv *testLinkServer, dir string) *fileWire {
	t.Helper()
	state := t.TempDir()
	st, err := store.Open(t.Context(), filepath.Join(state, daemon.StateFile))
	if err != nil {
		t.Fatal(err)
	}
	d := srv.NewDialer()
	d.SupportsFiles = true
	w := &fileWire{Dialer: d, srv: srv}
	run := daemon.New(daemon.Config{
		WorkspaceID: srv.WorkspaceID, Store: st, FileRoot: dir,
		OutputDir: filepath.Join(state, daemon.OutputDir), Dialer: w, RedialDelay: 20 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case e := <-done:
			if !errors.Is(e, context.Canceled) && !errors.Is(e, upstream.ErrSuperseded) && !errors.Is(e, upstream.ErrRevoked) {
				t.Errorf("daemon exit: %v", e)
			}
		case <-time.After(10 * time.Second):
			t.Error("daemon stuck")
		}
		_ = st.Close()
	})
	srv.AwaitRoute(t, srv.WorkspaceID)
	return w
}

func mustFileCall(t *testing.T, srv *testLinkServer, req *linkv1.FileSystemRequest, want linkv1.FileStatus) *linkv1.FileSystemReply {
	t.Helper()
	reply, err := srv.CallFile(t.Context(), srv.WorkspaceID, req)
	if err != nil {
		t.Fatalf("CallFile %s: %v", req.GetAction(), err)
	}
	if reply.GetStatus() != want {
		t.Fatalf("CallFile %s (%q) status = %s, want %s", req.GetAction(), req.GetPath(), reply.GetStatus(), want)
	}
	return reply
}

func TestProjectFilesShareCommandDirectoryAndRejectStaleChanges(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	dir := t.TempDir()
	serveProject(t, srv, dir)

	dirs := []string{"one"}
	data := []byte{0, 1, 2, 255}
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_WRITE, Directories: dirs, Path: "src/data", Data: data, Mode: 0o600,
	}, linkv1.FileStatus_FILE_STATUS_OK)

	id := srv.Spawn(t, &linkv1.Command{
		Directories: dirs,
		Argv:        []string{"sh", "-c", "cat src/data > result; pwd"},
	})
	ev := srv.WaitResult(t, id)
	if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_EXIT || ev.GetExitCode() != 0 {
		t.Fatalf("command failed: %+v", ev)
	}
	outReply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, &linkv1.Command{
		Kind: linkv1.CommandKind_COMMAND_KIND_READ_OUTPUT, TerminalId: id, Channel: linkv1.Channel_CHANNEL_STDOUT, Limit: 1024,
	})
	if err != nil || !bytes.Contains(outReply.GetOutput(), []byte("/one")) {
		t.Fatalf("cwd %q %v", outReply.GetOutput(), err)
	}

	readResult := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_READ, Directories: dirs, Path: "result",
	}, linkv1.FileStatus_FILE_STATUS_OK)
	if !bytes.Equal(readResult.GetData(), data) {
		t.Fatalf("bytes = %x, want %x", readResult.GetData(), data)
	}

	ver := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_READ, Directories: dirs, Path: "src/data",
	}, linkv1.FileStatus_FILE_STATUS_OK)
	if ver.GetRevision() == "" {
		t.Fatalf("missing revision: %+v", ver)
	}

	part := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_READ, Directories: dirs, Path: "src/data", Offset: 1, Limit: 2,
	}, linkv1.FileStatus_FILE_STATUS_OK)
	if !bytes.Equal(part.GetData(), data[1:3]) || part.GetRevision() != ver.GetRevision() {
		t.Fatalf("range %+v", part)
	}

	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_CHMOD, Directories: dirs, Path: "src/data", Mode: 0o755,
	}, linkv1.FileStatus_FILE_STATUS_OK)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_WRITE, Directories: dirs, Path: "src/data", Data: []byte("edited"), Mode: 0o600,
	}, linkv1.FileStatus_FILE_STATUS_OK)

	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_WRITE, Directories: dirs, Path: "src/data", Data: data, Mode: 0o644, ExpectedRevision: ver.GetRevision(),
	}, linkv1.FileStatus_FILE_STATUS_CONFLICT)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_REMOVE, Directories: dirs, Path: "src/data", ExpectedRevision: ver.GetRevision(),
	}, linkv1.FileStatus_FILE_STATUS_CONFLICT)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_CREATE, Directories: dirs, Path: "src/data", Data: data, Mode: 0o600,
	}, linkv1.FileStatus_FILE_STATUS_EXISTS)

	current := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_READ, Directories: dirs, Path: "src/data",
	}, linkv1.FileStatus_FILE_STATUS_OK)
	if fs.FileMode(current.GetInfo().GetMode()).Perm() != 0o755 || string(current.GetData()) != "edited" {
		t.Fatalf("current = %+v", current)
	}

	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_COPY, Directories: dirs, Path: "src/data", Destination: "copy",
	}, linkv1.FileStatus_FILE_STATUS_OK)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_MOVE, Directories: dirs, Path: "src/data", Destination: "copy", ExpectedRevision: current.GetRevision(),
	}, linkv1.FileStatus_FILE_STATUS_EXISTS)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_MOVE, Directories: dirs, Path: "src/data", Destination: "moved", ExpectedRevision: current.GetRevision(),
	}, linkv1.FileStatus_FILE_STATUS_OK)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_RENAME, Directories: dirs, Path: "moved", Destination: "copy",
	}, linkv1.FileStatus_FILE_STATUS_OK)

	page := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_LIST, Directories: dirs, Path: ".", Limit: 1,
	}, linkv1.FileStatus_FILE_STATUS_OK)
	if len(page.GetEntries()) != 1 || page.GetNextCursor() == "" {
		t.Fatalf("page = %+v", page)
	}
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_MKDIR, Directories: dirs, Path: "nested/child", Mode: 0o755,
	}, linkv1.FileStatus_FILE_STATUS_OK)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_LIST, Directories: dirs, Path: ".", Cursor: page.GetNextCursor(), Limit: 1,
	}, linkv1.FileStatus_FILE_STATUS_CONFLICT)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_REMOVE, Directories: dirs, Path: "nested",
	}, linkv1.FileStatus_FILE_STATUS_EXISTS)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_REMOVE_ALL, Directories: dirs, Path: "nested",
	}, linkv1.FileStatus_FILE_STATUS_OK)

	// Root directory does not see files written under the "one" binding.
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_READ, Path: "result",
	}, linkv1.FileStatus_FILE_STATUS_NOT_FOUND)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_WRITE, Directories: dirs, Path: "huge", Data: make([]byte, 1<<20+1), Mode: 0o600,
	}, linkv1.FileStatus_FILE_STATUS_LIMIT)
}

func TestProjectFileLinksAndSpecialFiles(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	dir, other := t.TempDir(), t.TempDir()
	serveProject(t, srv, dir)

	for name, want := range map[string]string{"AGENTS.md": "local", ".agents/skills/build/SKILL.md": "build", "project.toml": "mode = 'test'"} {
		mustFileCall(t, srv, &linkv1.FileSystemRequest{
			Action: linkv1.FileAction_FILE_ACTION_WRITE, Path: name, Data: []byte(want), Mode: 0o600,
		}, linkv1.FileStatus_FILE_STATUS_OK)
		got := mustFileCall(t, srv, &linkv1.FileSystemRequest{
			Action: linkv1.FileAction_FILE_ACTION_READ, Path: name,
		}, linkv1.FileStatus_FILE_STATUS_OK)
		if string(got.GetData()) != want {
			t.Fatalf("read %s = %q, want %q", name, got.GetData(), want)
		}
	}

	if err := os.Symlink("AGENTS.md", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if reply := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_READLINK, Path: "link",
	}, linkv1.FileStatus_FILE_STATUS_OK); reply.GetPath() != "AGENTS.md" {
		t.Fatalf("readlink = %q", reply.GetPath())
	}
	if reply := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_STAT, Path: "link",
	}, linkv1.FileStatus_FILE_STATUS_OK); fs.FileMode(reply.GetInfo().GetMode())&fs.ModeSymlink == 0 {
		t.Fatalf("stat link = %+v", reply)
	}
	if reply := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_STAT_TARGET, Path: "link",
	}, linkv1.FileStatus_FILE_STATUS_OK); !fs.FileMode(reply.GetInfo().GetMode()).IsRegular() {
		t.Fatalf("stat target = %+v", reply)
	}
	expected, err := filepath.EvalSymlinks(filepath.Join(dir, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if reply := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_CANONICALIZE, Path: "link",
	}, linkv1.FileStatus_FILE_STATUS_OK); reply.GetPath() != expected {
		t.Fatalf("canonicalize = %q, want %q", reply.GetPath(), expected)
	}

	if err := os.Symlink(other, filepath.Join(dir, "external")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(other, "written"), "../written", "external/written", "link"} {
		reply, callErr := srv.CallFile(t.Context(), srv.WorkspaceID, &linkv1.FileSystemRequest{
			Action: linkv1.FileAction_FILE_ACTION_WRITE, Path: path, Data: []byte("x"), Mode: 0o600,
		})
		if callErr != nil || reply.GetStatus() == linkv1.FileStatus_FILE_STATUS_OK {
			t.Fatalf("unsafe write to %q succeeded: %+v %v", path, reply, callErr)
		}
	}
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_REMOVE_ALL, Path: "external",
	}, linkv1.FileStatus_FILE_STATUS_OK)
	if entries, err := os.ReadDir(other); err != nil || len(entries) != 0 {
		t.Fatalf("external tree changed: %v %v", entries, err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_READ, Path: "pipe",
	}, linkv1.FileStatus_FILE_STATUS_UNSUPPORTED)
}

func TestFileMutationWithLostReplyIsNeverRepeated(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	dir := t.TempDir()
	wire := serveProject(t, srv, dir)

	wire.interrupt.Store(true)
	if _, err := srv.CallFile(t.Context(), srv.WorkspaceID, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_WRITE, Path: "once", Data: []byte("first"), Mode: 0o600,
	}); err == nil {
		t.Fatal("expected error on dropped reply")
	}
	if data, err := os.ReadFile(filepath.Join(dir, "once")); err != nil || string(data) != "first" {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "once"), []byte("editor"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv.SetOffline(false)
	srv.AwaitRoute(t, srv.WorkspaceID)
	read := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_READ, Path: "once",
	}, linkv1.FileStatus_FILE_STATUS_OK)
	if string(read.GetData()) != "editor" || wire.received.Load() != 2 {
		t.Fatalf("after reconnect: %q %d attempts", read.GetData(), wire.received.Load())
	}
	id := srv.Spawn(t, &linkv1.Command{Argv: []string{"cat", "once"}})
	srv.WaitResult(t, id)
	outReply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, &linkv1.Command{
		Kind: linkv1.CommandKind_COMMAND_KIND_READ_OUTPUT, TerminalId: id, Channel: linkv1.Channel_CHANNEL_STDOUT, Limit: 64,
	})
	if err != nil || string(outReply.GetOutput()) != "editor" {
		t.Fatalf("same instance reconnect: %q %v", outReply.GetOutput(), err)
	}
}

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
	st, err := store.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	d := srv.NewDialer()
	d.SupportsFiles = true
	w := &fileWire{Dialer: d, srv: srv}
	run := daemon.New(daemon.Config{
		WorkspaceID: srv.WorkspaceID, Store: st, FileRoot: dir,
		StateDir: state, Dialer: w, RedialDelay: 20 * time.Millisecond,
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
		t.Fatalf("CallFile %T: %v", req.GetOperation(), err)
	}
	if reply.GetStatus() != want {
		t.Fatalf("CallFile %T status = %s, want %s", req.GetOperation(), reply.GetStatus(), want)
	}
	wantRevision := want == linkv1.FileStatus_FILE_STATUS_OK && req.GetRead().GetLimit() > 0
	if (reply.GetRevision() != "") != wantRevision {
		t.Fatalf("CallFile %T revision = %q, want present: %t", req.GetOperation(), reply.GetRevision(), wantRevision)
	}
	return reply
}

func TestProjectFilesShareCommandDirectoryAndDetectRangeChanges(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	dir := t.TempDir()
	serveProject(t, srv, dir)

	dirs := []string{"one"}
	data := []byte{0, 1, 2, 255}
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Write{Write: &linkv1.FileWrite{Path: "src/data", Data: data, Mode: 0o600}},
	}, linkv1.FileStatus_FILE_STATUS_OK)

	id := srv.Spawn(t, spawnCommand("", "cat src/data > result; pwd", &linkv1.SpawnSpec{
		Directories: dirs,
	}))
	ev := srv.WaitResult(t, id)
	if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_EXIT || ev.GetExitCode() != 0 {
		t.Fatalf("command failed: %+v", ev)
	}
	outReply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, readOutputCommand(id, 1024))
	if err != nil || !hasRange(outReply) || !bytes.Contains(outReply.GetRange().GetData(), []byte("/one")) {
		t.Fatalf("cwd %q %v", outReply.GetRange().GetData(), err)
	}

	readResult := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: "result"}},
	}, linkv1.FileStatus_FILE_STATUS_OK)
	if !bytes.Equal(readResult.GetData(), data) {
		t.Fatalf("bytes = %x, want %x", readResult.GetData(), data)
	}

	readRange := func(offset int64) *linkv1.FileSystemReply {
		t.Helper()
		return mustFileCall(t, srv, &linkv1.FileSystemRequest{
			Directories: dirs,
			Operation:   &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: "src/data", Offset: offset, Limit: 2}},
		}, linkv1.FileStatus_FILE_STATUS_OK)
	}
	first, part := readRange(0), readRange(1)
	if !bytes.Equal(first.GetData(), data[:2]) || !bytes.Equal(part.GetData(), data[1:3]) || part.GetRevision() != first.GetRevision() {
		t.Fatalf("ranges %+v %+v", first, part)
	}

	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Chmod{Chmod: &linkv1.FileChmod{Path: "src/data", Mode: 0o755}},
	}, linkv1.FileStatus_FILE_STATUS_OK)
	changed := readRange(0)
	if !bytes.Equal(changed.GetData(), first.GetData()) || changed.GetRevision() == first.GetRevision() {
		t.Fatalf("permission change not reflected in range: %+v", changed)
	}
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Write{Write: &linkv1.FileWrite{Path: "src/data", Data: []byte("edited"), Mode: 0o600}},
	}, linkv1.FileStatus_FILE_STATUS_OK)
	if edited := readRange(0); string(edited.GetData()) != "ed" || edited.GetRevision() == changed.GetRevision() {
		t.Fatalf("replacement not reflected in range: %+v", edited)
	}
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Create{Create: &linkv1.FileCreate{Path: "src/data", Data: data, Mode: 0o600}},
	}, linkv1.FileStatus_FILE_STATUS_EXISTS)

	current := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: "src/data"}},
	}, linkv1.FileStatus_FILE_STATUS_OK)
	if fs.FileMode(current.GetInfo().GetMode()).Perm() != 0o755 || string(current.GetData()) != "edited" {
		t.Fatalf("current = %+v", current)
	}

	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Copy{Copy: &linkv1.FileCopy{Path: "src/data", Destination: "copy"}},
	}, linkv1.FileStatus_FILE_STATUS_OK)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Move{Move: &linkv1.FileMove{Path: "src/data", Destination: "copy"}},
	}, linkv1.FileStatus_FILE_STATUS_EXISTS)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Move{Move: &linkv1.FileMove{Path: "src/data", Destination: "moved"}},
	}, linkv1.FileStatus_FILE_STATUS_OK)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Rename{Rename: &linkv1.FileRename{Path: "moved", Destination: "copy"}},
	}, linkv1.FileStatus_FILE_STATUS_OK)

	page := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_List{List: &linkv1.FileList{Path: ".", Limit: 1}},
	}, linkv1.FileStatus_FILE_STATUS_OK)
	if len(page.GetEntries()) != 1 || page.GetNextCursor() == "" {
		t.Fatalf("page = %+v", page)
	}
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Mkdir{Mkdir: &linkv1.FileMkdir{Path: "nested/child", Mode: 0o755}},
	}, linkv1.FileStatus_FILE_STATUS_OK)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_List{List: &linkv1.FileList{Path: ".", Cursor: page.GetNextCursor(), Limit: 1}},
	}, linkv1.FileStatus_FILE_STATUS_CONFLICT)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Remove{Remove: &linkv1.FileRemove{Path: "nested"}},
	}, linkv1.FileStatus_FILE_STATUS_EXISTS)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_RemoveAll{RemoveAll: &linkv1.FileRemoveAll{Path: "nested"}},
	}, linkv1.FileStatus_FILE_STATUS_OK)

	// Root directory does not see files written under the "one" binding.
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Operation: &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: "result"}},
	}, linkv1.FileStatus_FILE_STATUS_NOT_FOUND)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Write{Write: &linkv1.FileWrite{Path: "huge", Data: make([]byte, 1<<20+1), Mode: 0o600}},
	}, linkv1.FileStatus_FILE_STATUS_LIMIT)
}

func TestProjectFilesExclusiveCreateAndRename(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	dir := t.TempDir()
	wire := serveProject(t, srv, dir)
	create := func(name, data string, want linkv1.FileStatus) {
		t.Helper()
		mustFileCall(t, srv, &linkv1.FileSystemRequest{
			Operation: &linkv1.FileSystemRequest_Create{Create: &linkv1.FileCreate{Path: name, Data: []byte(data), Mode: 0o700}},
		}, want)
	}
	const src, taken, dst = "nested/source", "taken", "moved"
	create(src, "source", linkv1.FileStatus_FILE_STATUS_OK)
	move := func(to string, want linkv1.FileStatus) {
		t.Helper()
		mustFileCall(t, srv, &linkv1.FileSystemRequest{
			Operation: &linkv1.FileSystemRequest_Move{Move: &linkv1.FileMove{Path: src, Destination: to}},
		}, want)
	}
	original, err := os.Lstat(filepath.Join(dir, src))
	if err != nil || !original.Mode().IsRegular() || original.Mode().Perm() != 0o700 {
		t.Fatalf("created file: %v, %v", original, err)
	}
	if err = os.WriteFile(filepath.Join(dir, taken), []byte("editor"), 0o600); err != nil {
		t.Fatal(err)
	}
	create(taken, "new", linkv1.FileStatus_FILE_STATUS_EXISTS)
	if err = os.Symlink("nested", filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	rejected := []struct {
		path string
		want linkv1.FileStatus
	}{
		{taken, linkv1.FileStatus_FILE_STATUS_EXISTS},
		{"missing/file", linkv1.FileStatus_FILE_STATUS_NOT_FOUND},
		{"alias/file", linkv1.FileStatus_FILE_STATUS_CONFLICT},
		{"taken/file", linkv1.FileStatus_FILE_STATUS_CONFLICT},
		{filepath.Join(t.TempDir(), "outside"), linkv1.FileStatus_FILE_STATUS_DENIED},
	}
	for _, tc := range rejected {
		move(tc.path, tc.want)
	}
	if _, err = os.Lstat(filepath.Join(dir, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unexpected destination directory: %v", err)
	}
	for name, want := range map[string]string{src: "source", taken: "editor"} {
		if data, readErr := os.ReadFile(filepath.Join(dir, name)); readErr != nil || string(data) != want {
			t.Fatalf("%s after rejected changes: %q, %v", name, data, readErr)
		}
	}
	move(dst, linkv1.FileStatus_FILE_STATUS_OK)
	moved, err := os.Lstat(filepath.Join(dir, dst))
	if err != nil || !os.SameFile(original, moved) || moved.Mode() != original.Mode() {
		t.Fatalf("moved file: %v, %v", moved, err)
	}
	if _, err = os.Lstat(filepath.Join(dir, src)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("old name after move: %v", err)
	}
	if got, want := int(wire.received.Load()), 2+len(rejected)+1; got != want {
		t.Fatalf("got %d file replies for %d operations", got, want)
	}
}

func TestProjectFileLinksAndSpecialFiles(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	dir, other := t.TempDir(), t.TempDir()
	serveProject(t, srv, dir)

	for name, want := range map[string]string{"AGENTS.md": "local", ".agents/skills/build/SKILL.md": "build", "project.toml": "mode = 'test'"} {
		mustFileCall(t, srv, &linkv1.FileSystemRequest{
			Operation: &linkv1.FileSystemRequest_Write{Write: &linkv1.FileWrite{Path: name, Data: []byte(want), Mode: 0o600}},
		}, linkv1.FileStatus_FILE_STATUS_OK)
		got := mustFileCall(t, srv, &linkv1.FileSystemRequest{
			Operation: &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: name}},
		}, linkv1.FileStatus_FILE_STATUS_OK)
		if string(got.GetData()) != want {
			t.Fatalf("read %s = %q, want %q", name, got.GetData(), want)
		}
	}

	if err := os.Symlink("AGENTS.md", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if reply := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Operation: &linkv1.FileSystemRequest_Readlink{Readlink: &linkv1.FileReadlink{Path: "link"}},
	}, linkv1.FileStatus_FILE_STATUS_OK); reply.GetPath() != "AGENTS.md" {
		t.Fatalf("readlink = %q", reply.GetPath())
	}
	if reply := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Operation: &linkv1.FileSystemRequest_Stat{Stat: &linkv1.FileStat{Path: "link"}},
	}, linkv1.FileStatus_FILE_STATUS_OK); fs.FileMode(reply.GetInfo().GetMode())&fs.ModeSymlink == 0 {
		t.Fatalf("stat link = %+v", reply)
	}
	if reply := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Operation: &linkv1.FileSystemRequest_StatTarget{StatTarget: &linkv1.FileStatTarget{Path: "link"}},
	}, linkv1.FileStatus_FILE_STATUS_OK); !fs.FileMode(reply.GetInfo().GetMode()).IsRegular() {
		t.Fatalf("stat target = %+v", reply)
	}
	expected, err := filepath.EvalSymlinks(filepath.Join(dir, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if reply := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Operation: &linkv1.FileSystemRequest_Canonicalize{Canonicalize: &linkv1.FileCanonicalize{Path: "link"}},
	}, linkv1.FileStatus_FILE_STATUS_OK); reply.GetPath() != expected {
		t.Fatalf("canonicalize = %q, want %q", reply.GetPath(), expected)
	}

	if err := os.Symlink(other, filepath.Join(dir, "external")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(other, "written"), "../written", "external/written", "link"} {
		reply, callErr := srv.CallFile(t.Context(), srv.WorkspaceID, &linkv1.FileSystemRequest{
			Operation: &linkv1.FileSystemRequest_Write{Write: &linkv1.FileWrite{Path: path, Data: []byte("x"), Mode: 0o600}},
		})
		if callErr != nil || reply.GetStatus() == linkv1.FileStatus_FILE_STATUS_OK {
			t.Fatalf("unsafe write to %q succeeded: %+v %v", path, reply, callErr)
		}
	}
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Operation: &linkv1.FileSystemRequest_RemoveAll{RemoveAll: &linkv1.FileRemoveAll{Path: "external"}},
	}, linkv1.FileStatus_FILE_STATUS_OK)
	if entries, err := os.ReadDir(other); err != nil || len(entries) != 0 {
		t.Fatalf("external tree changed: %v %v", entries, err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Operation: &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: "pipe"}},
	}, linkv1.FileStatus_FILE_STATUS_UNSUPPORTED)
}

func TestFileMutationWithLostReplyIsNeverRepeated(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	dir := t.TempDir()
	wire := serveProject(t, srv, dir)

	wire.interrupt.Store(true)
	if _, err := srv.CallFile(t.Context(), srv.WorkspaceID, &linkv1.FileSystemRequest{
		Operation: &linkv1.FileSystemRequest_Write{Write: &linkv1.FileWrite{Path: "once", Data: []byte("first"), Mode: 0o600}},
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
		Operation: &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: "once"}},
	}, linkv1.FileStatus_FILE_STATUS_OK)
	if string(read.GetData()) != "editor" || wire.received.Load() != 2 {
		t.Fatalf("after reconnect: %q %d attempts", read.GetData(), wire.received.Load())
	}
	id := srv.Spawn(t, spawnCommand("", "cat once", nil))
	srv.WaitResult(t, id)
	outReply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, readOutputCommand(id, 64))
	if err != nil || !hasRange(outReply) || string(outReply.GetRange().GetData()) != "editor" {
		t.Fatalf("same instance reconnect: %q %v", outReply.GetRange().GetData(), err)
	}
}

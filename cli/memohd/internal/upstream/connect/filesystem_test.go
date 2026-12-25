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
	"uuid"

	"github.com/felinics/memoh/v2/cli/memohd/internal/daemon"
	"github.com/felinics/memoh/v2/cli/memohd/internal/store"
	"github.com/felinics/memoh/v2/cli/memohd/internal/upstream"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

type projectFiles interface {
	public.VersionedFiles
	public.FileOperations
}

type fileWire struct {
	upstream.Dialer
	srv       *linktest.Server
	interrupt atomic.Bool
	received  atomic.Int32
}
type fileConn struct {
	upstream.Conn
	wire *fileWire
}

func (w *fileWire) Dial(ctx context.Context, id string) (upstream.Conn, error) {
	c, e := w.Dialer.Dial(ctx, id)
	if e != nil {
		return nil, e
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

func serveProject(t *testing.T, srv *linktest.Server, dir string) *fileWire {
	t.Helper()
	state := t.TempDir()
	st, err := store.Open(t.Context(), filepath.Join(state, daemon.StateFile))
	if err != nil {
		t.Fatal(err)
	}
	d := newDialer(srv, srv.Workspace)
	d.SupportsFiles = true
	w := &fileWire{Dialer: d, srv: srv}
	run := daemon.New(daemon.Config{WorkspaceID: srv.WorkspaceID.String(), Store: st, FileRoot: dir, OutputDir: filepath.Join(state, daemon.OutputDir), Dialer: w, RedialDelay: 20 * time.Millisecond})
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
	awaitRoute(t, srv)
	return w
}

func openProject(t *testing.T, srv *linktest.Server) (public.Workspace, context.Context, uuid.UUID) {
	t.Helper()
	actor := uuid.NewV7()
	ctx := authctx.WithContext(t.Context(), authctxtest.Customer(actor, srv.TenantID, public.DefaultOwnerPermissions()...))
	ws, err := srv.API.Open(ctx, srv.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	return ws, ctx, actor
}

func requireProjectFiles(t *testing.T, ws public.Workspace) projectFiles {
	t.Helper()
	files, ok := ws.Files().(projectFiles)
	if !ok {
		t.Fatal("expected versioned files and file operations on this machine")
	}
	return files
}

func TestProjectFilesShareCommandDirectoryAndRejectStaleChanges(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	dir := t.TempDir()
	serveProject(t, srv, dir)
	ws, ctx, _ := openProject(t, srv)
	project, err := ws.WithDir(ctx, "one")
	if err != nil {
		t.Fatal(err)
	}
	files := requireProjectFiles(t, project)
	data := []byte{0, 1, 2, 255}
	if err = files.WriteFile(ctx, "src/data", data, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := project.Command("sh", "-c", "cat src/data > result; pwd").Output(ctx)
	if err != nil || !bytes.Contains(out, []byte("/one")) {
		t.Fatalf("cwd %q %v", out, err)
	}
	b, err := files.ReadFile(ctx, "result")
	if err != nil || !bytes.Equal(b, data) {
		t.Fatalf("bytes %q %v", b, err)
	}
	v, err := files.ReadVersion(ctx, "src/data")
	if err != nil || v.Revision == "" {
		t.Fatal(v, err)
	}
	part, err := files.ReadRange(ctx, "src/data", 1, 2)
	if err != nil || !bytes.Equal(part.Data, data[1:3]) || part.Revision != v.Revision {
		t.Fatalf("range %+v %v", part, err)
	}
	if err = files.Chmod(ctx, "src/data", 0o755); err != nil {
		t.Fatal(err)
	}
	if err = files.WriteFile(ctx, "src/data", []byte("edited"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = files.WriteIf(ctx, "src/data", data, 0o644, v.Revision); !errors.Is(err, public.ErrRevisionConflict) {
		t.Fatalf("stale edit %v", err)
	}
	if err = files.RemoveIf(ctx, "src/data", v.Revision); !errors.Is(err, public.ErrRevisionConflict) {
		t.Fatalf("stale delete %v", err)
	}
	if _, err = files.CreateFile(ctx, "src/data", data, 0o600); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("unsafe create: %v", err)
	}
	current, err := files.ReadVersion(ctx, "src/data")
	if err != nil || current.Info.Mode.Perm() != 0o755 || string(current.Data) != "edited" {
		t.Fatal(current, err)
	}
	if err = files.Copy(ctx, "src/data", "copy"); err != nil {
		t.Fatal(err)
	}
	if err = files.MoveFile(ctx, "src/data", "copy", current.Revision); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("move replaced destination: %v", err)
	}
	if err = files.MoveFile(ctx, "src/data", "moved", current.Revision); err != nil {
		t.Fatal(err)
	}
	if err = files.Rename(ctx, "moved", "copy"); err != nil {
		t.Fatal(err)
	}
	page, err := files.ReadDirPage(ctx, ".", "", 1)
	if err != nil || len(page.Entries) != 1 || page.NextCursor == "" {
		t.Fatal(page, err)
	}
	if err = files.MkdirAll(ctx, "nested/child", 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err = files.ReadDirPage(ctx, ".", page.NextCursor, 1); !errors.Is(err, public.ErrRevisionConflict) {
		t.Fatalf("stale directory page %v", err)
	}
	if err = files.Remove(ctx, "nested"); err == nil {
		t.Fatal("removed nonempty directory")
	}
	if err = files.RemoveAll(ctx, "nested"); err != nil {
		t.Fatal(err)
	}
	if _, err = ws.Files().ReadFile(ctx, "result"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("binding leaked: %v", err)
	}
	if err = files.WriteFile(ctx, "huge", make([]byte, 1<<20+1), 0o600); !errors.Is(err, public.ErrFileLimit) {
		t.Fatalf("oversize write %v", err)
	}
}

func TestProjectFilePermissionsAndLinks(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	dir, other := t.TempDir(), t.TempDir()
	wire := serveProject(t, srv, dir)
	ws, ctx, actor := openProject(t, srv)
	files := requireProjectFiles(t, ws)
	reader := authctx.WithContext(ctx, authctxtest.Customer(actor, srv.TenantID, public.PermRead, public.PermTeam))
	var source public.FileReader = files
	contextFiles := map[string]string{"AGENTS.md": "local", ".agents/skills/build/SKILL.md": "build", "project.toml": "mode = 'test'"}
	for name, want := range contextFiles {
		if err := files.WriteFile(ctx, name, []byte(want), 0o600); err != nil {
			t.Fatal(err)
		}
		if data, err := source.ReadFile(reader, name); err != nil || string(data) != want {
			t.Fatalf("read %s: %q, %v", name, data, err)
		}
	}
	before := wire.received.Load()
	if err := files.Remove(reader, "AGENTS.md"); err == nil {
		t.Fatal("read-only principal mutated a file")
	}
	for _, ac := range []authctx.AuthContext{authctxtest.Customer(actor, srv.TenantID), authctxtest.Customer(actor, srv.TenantID, public.PermManage), authctxtest.Customer(uuid.NewV7(), srv.TenantID, public.DefaultOwnerPermissions()...), authctxtest.Customer(actor, uuid.NewV7(), public.DefaultOwnerPermissions()...)} {
		for name := range contextFiles {
			if data, err := source.ReadFile(authctx.WithContext(ctx, ac), name); err == nil || len(data) != 0 {
				t.Fatalf("read of %s crossed principal, permission or tenant", name)
			}
		}
	}
	if wire.received.Load() != before {
		t.Fatal("denied operation reached machine")
	}
	if err := os.Symlink("AGENTS.md", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if target, err := files.Readlink(ctx, "link"); err != nil || target != "AGENTS.md" {
		t.Fatal(target, err)
	}
	if entry, err := files.Stat(ctx, "link"); err != nil || entry.Mode&fs.ModeSymlink == 0 {
		t.Fatal(entry, err)
	}
	if entry, err := files.StatTarget(ctx, "link"); err != nil || !entry.Mode.IsRegular() {
		t.Fatal(entry, err)
	}
	expected, err := filepath.EvalSymlinks(filepath.Join(dir, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if resolved, err := files.Canonicalize(ctx, "link"); err != nil || resolved != expected {
		t.Fatal(resolved, err)
	}
	if err := os.Symlink(other, filepath.Join(dir, "external")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(other, "written"), "../written", "external/written", "link"} {
		if err := files.WriteFile(ctx, path, []byte("x"), 0o600); err == nil {
			t.Fatalf("unsafe write to %q", path)
		}
	}
	if err := files.RemoveAll(ctx, "external"); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(other); err != nil || len(entries) != 0 {
		t.Fatalf("external tree changed: %v %v", entries, err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := files.ReadFile(ctx, "pipe"); !errors.Is(err, public.ErrUnsupported) {
		t.Fatalf("special file: %v", err)
	}
	srv.RevokeElsewhere(t)
	if _, err := files.ReadFile(ctx, "AGENTS.md"); err == nil {
		t.Fatal("stale credential allowed file read")
	}
}

func TestFileMutationWithLostReplyIsNeverRepeated(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	dir := t.TempDir()
	wire := serveProject(t, srv, dir)
	ws, ctx, _ := openProject(t, srv)
	f := ws.Files()
	wire.interrupt.Store(true)
	if err := f.WriteFile(ctx, "once", []byte("first"), 0o600); !errors.Is(err, public.ErrOutcomeUnknown) {
		t.Fatalf("lost reply: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "once")); err != nil || string(data) != "first" {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "once"), []byte("editor"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv.SetOffline(false)
	awaitRoute(t, srv)
	if b, err := f.ReadFile(ctx, "once"); err != nil || string(b) != "editor" || wire.received.Load() != 2 {
		t.Fatalf("after reconnect: %q %v %d attempts", b, err, wire.received.Load())
	}
	if out, runErr := ws.Command("cat", "once").Output(ctx); runErr != nil || string(out) != "editor" {
		t.Fatalf("same instance reconnect: %q %v", out, runErr)
	}
}

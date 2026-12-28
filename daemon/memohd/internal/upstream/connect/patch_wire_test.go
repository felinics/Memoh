package connect

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	files "github.com/felinics/memoh/v2/daemon/memohd/internal/filesystem"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/fileops"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

func TestFileWireRequiresCurrentFileCapability(t *testing.T) {
	t.Parallel()
	d := &Dialer{SupportsFiles: true, workspaceID: "workspace"}
	id := &linkv1.Identity{InstallationId: "installation", TenantId: "tenant", WorkspaceId: d.workspaceID}
	if _, err := d.checkSelection(protocolVersion, []string{"files_v3"}, id); err != nil {
		t.Fatal(err)
	}
	for _, old := range []string{"files", "files_v2"} {
		if _, err := d.checkSelection(protocolVersion, []string{"pty", old}, id); !errors.Is(err, upstream.ErrIncompatible) {
			t.Fatalf("accepted %s: %v", old, err)
		}
	}
	d.SupportsFiles = false
	if _, err := d.checkSelection(protocolVersion, []string{"files_v3"}, id); !errors.Is(err, upstream.ErrIncompatible) {
		t.Fatal("accepted unconfigured files")
	}
}

func patchRequest(input string, dirs ...string) *linkv1.FileSystemRequest {
	return &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_ApplyPatch{ApplyPatch: &linkv1.FileApplyPatch{Patch: input}},
	}
}

func TestFileWireAppliesWholePatchInBoundProject(t *testing.T) {
	t.Parallel()
	for _, mode := range []fs.FileMode{0o600, 0o700} {
		t.Run(mode.String(), func(t *testing.T) {
			checkWholePatchInBoundProject(t, mode)
		})
	}
}

func checkWholePatchInBoundProject(t *testing.T, mode fs.FileMode) {
	t.Helper()
	base := t.TempDir()
	cwd := filepath.Join(base, "work")
	project := filepath.Join(cwd, "team", "project")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{base, cwd, project} {
		if err := os.WriteFile(filepath.Join(dir, "src"), []byte("before\r\n"), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(project, "old"), []byte("gone\nlast"), 0o600); err != nil {
		t.Fatal(err)
	}
	original, err := os.Stat(filepath.Join(project, "src"))
	if err != nil {
		t.Fatal(err)
	}
	root, err := files.Open(base, "", cwd, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	const input = "*** Begin Patch\n*** Add File: nested/file\n+hello\n*** Update File: src\n*** Move to: dst\n@@\n-before\n+after\n*** Delete File: old\n*** End Patch"
	got := runFileWire(t, root, patchRequest(input, "team", "project"), linkv1.FileStatus_FILE_STATUS_OK)
	want := &linkv1.FileSystemReply{Id: "request", Status: linkv1.FileStatus_FILE_STATUS_OK, Patch: &linkv1.FilePatchResult{Changes: []*linkv1.FilePatchChange{
		{Operation: "add", Status: "applied", Added: 1},
		{Operation: "move", Status: "applied", Moved: true, Added: 1, Removed: 1},
		{Operation: "delete", Status: "applied", Removed: 2},
	}}}
	if !proto.Equal(got, want) {
		t.Fatalf("unexpected patch evidence: %v", got)
	}
	moved, err := os.Stat(filepath.Join(project, "dst"))
	if err != nil {
		t.Fatal(err)
	}
	if moved.Mode() != original.Mode() {
		t.Fatalf("mode after move and edit: %v, want %v", moved.Mode(), original.Mode())
	}
	for name, text := range map[string]string{
		filepath.Join(project, "nested", "file"): "hello\n", filepath.Join(project, "dst"): "after\r\n",
		filepath.Join(base, "src"): "before\r\n", filepath.Join(cwd, "src"): "before\r\n",
	} {
		if data, readErr := os.ReadFile(name); readErr != nil || string(data) != text {
			t.Fatalf("wrong contents at %s: %v", name, readErr)
		}
	}
	for _, name := range []string{"src", "old"} {
		if _, err = os.Lstat(filepath.Join(project, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("unexpected %s: %v", name, err)
		}
	}
}

func TestFileWirePatchPreflightPreservesFailureClass(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root, err := files.Open(dir, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	for name, text := range map[string]string{"src": "before\n", "bin": "\x00", "large": strings.Repeat("x", files.MaxBytes+1)} {
		if err = os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		edit, op, status string
		failure          linkv1.FileStatus
	}{
		{"*** Update File: src\n@@\n-wrong\n+after", "update", "conflict", linkv1.FileStatus_FILE_STATUS_UNSPECIFIED},
		{"*** Add File: src\n+new", "add", "conflict", linkv1.FileStatus_FILE_STATUS_EXISTS},
		{"*** Delete File: missing", "delete", "conflict", linkv1.FileStatus_FILE_STATUS_NOT_FOUND},
		{"*** Delete File: bin", "delete", "rejected", linkv1.FileStatus_FILE_STATUS_INVALID},
		{"*** Delete File: large", "delete", "rejected", linkv1.FileStatus_FILE_STATUS_LIMIT},
	} {
		input := "*** Begin Patch\n*** Add File: new/first\n+one\n" + tc.edit + "\n*** End Patch"
		got := runFileWire(t, root, patchRequest(input), linkv1.FileStatus_FILE_STATUS_OK)
		want := &linkv1.FilePatchResult{Failure: tc.failure, Changes: []*linkv1.FilePatchChange{
			{Operation: "add", Status: "unattempted"}, {Operation: tc.op, Status: tc.status},
		}}
		if !proto.Equal(got.GetPatch(), want) {
			t.Fatalf("unexpected preflight evidence: %v, want %v", got, want)
		}
	}
	if _, err = os.Lstat(filepath.Join(dir, "new")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("preflight changed the project: %v", err)
	}
}

func TestFileWireRejectsMalformedPatchWithoutEvidence(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root, err := files.Open(dir, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	const input = "*** Begin Patch\n*** Add File: first\n+one\n*** End Patch"
	outer, inner := patchRequest(input), patchRequest(input)
	outer.ProtoReflect().SetUnknown([]byte{0x10, 0x01})
	inner.GetApplyPatch().ProtoReflect().SetUnknown([]byte{0x10, 0x01})
	for _, req := range []*linkv1.FileSystemRequest{
		outer, inner, patchRequest(""), patchRequest(input, ""), patchRequest(input + "\x00"),
		patchRequest(strings.Replace(input, "first", "../first", 1)),
		patchRequest(input, strings.Fields(strings.Repeat(". ", 33))...),
	} {
		got := runFileWire(t, root, req, linkv1.FileStatus_FILE_STATUS_INVALID)
		if !proto.Equal(got, &linkv1.FileSystemReply{Id: "request", Status: linkv1.FileStatus_FILE_STATUS_INVALID}) {
			t.Fatalf("unexpected data on invalid patch: %v", got)
		}
	}
	runFileWire(t, root, patchRequest(strings.Repeat("x", files.MaxBytes+1)), linkv1.FileStatus_FILE_STATUS_LIMIT)
	if _, err = os.Lstat(filepath.Join(dir, "first")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("malformed request wrote file: %v", err)
	}
}

func TestFileWirePatchKeepsPartialEvidenceOnly(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status  patch.Status
		err     error
		failure linkv1.FileStatus
	}{
		{patch.Unknown, fileops.ErrOutcomeUnknown, linkv1.FileStatus_FILE_STATUS_UNKNOWN_OUTCOME},
		{patch.Conflict, errors.Join(patch.ErrConflict, fileops.ErrRevisionConflict), linkv1.FileStatus_FILE_STATUS_CONFLICT},
		{patch.Rejected, &fs.PathError{Op: "write", Path: "private", Err: fs.ErrPermission}, linkv1.FileStatus_FILE_STATUS_DENIED},
	} {
		v := &files.Result{Patch: &patch.Result{Changes: []patch.Change{
			{Operation: "add", Status: patch.Applied, Added: 1},
			{Operation: "move", Status: tc.status, Moved: true},
			{Operation: "delete", Status: patch.Unattempted},
		}}}
		reply := upstream.Reply{CommandID: "request", File: v, FileError: tc.err}
		want := &linkv1.FileSystemReply{Id: "request", Status: linkv1.FileStatus_FILE_STATUS_OK, Patch: &linkv1.FilePatchResult{
			Failure: tc.failure, Changes: []*linkv1.FilePatchChange{
				{Operation: "add", Status: "applied", Added: 1},
				{Operation: "move", Status: string(tc.status), Moved: true},
				{Operation: "delete", Status: "unattempted"},
			},
		}}
		if got := fileReply(reply).GetFileReply(); !proto.Equal(got, want) {
			t.Fatalf("partial result: %v, want %v", got, want)
		}
		v.Data = []byte("unrelated")
		want = &linkv1.FileSystemReply{Id: "request", Status: linkv1.FileStatus_FILE_STATUS_UNKNOWN_OUTCOME}
		if got := fileReply(reply).GetFileReply(); !proto.Equal(got, want) {
			t.Fatalf("accepted mixed reply: %v", got)
		}
	}
}

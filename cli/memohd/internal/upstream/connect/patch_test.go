//go:build linux || darwin

package connect_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

// Interleave an external edit or connection loss after all preflight reads.
type beforeWrite struct {
	public.VersionedFiles
	before func()
}

func (f beforeWrite) WriteIf(ctx context.Context, path string, data []byte, mode fs.FileMode, revision string) (string, error) {
	f.before()
	return f.VersionedFiles.WriteIf(ctx, path, data, mode, revision)
}

func TestPatchPreflightLeavesProjectUntouched(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	root := t.TempDir()
	serveProject(t, srv, root)
	ws, ctx, _ := openProject(t, srv)
	f := ws.Files()
	for name, data := range map[string]string{"source": strings.Repeat("repeated\n", 2), "target": "editor\n", "bin": "\x00"} {
		if err := f.WriteFile(ctx, name, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const first = "*** Begin Patch\n*** Add File: new/first\n+text\n"
	for _, tc := range []struct {
		body string
		want error
	}{
		{"*** Update File: source\n@@\n-repeated\n+one", patch.ErrConflict},
		{"*** Update File: source\n@@\n-absent\n+one", patch.ErrConflict},
		{"*** Update File: source\n*** Move to: target", patch.ErrConflict},
		{"*** Add File: target\n+x", patch.ErrConflict},
		{"*** Add File: new/first/sub\n+x", patch.ErrConflict},
		{"*** Add File: caf\u00e9\n+one\n*** Add File: cafe\u0301\n+two", patch.ErrConflict},
		{"*** Add File: Caf\u00e9\n+one\n*** Add File: cafe\u0301/sub\n+two", patch.ErrConflict},
		{"*** Delete File: missing", patch.ErrConflict},
		{"*** Delete File: bin", patch.ErrInvalid},
		{"*** Delete File: ../outside", patch.ErrInvalid},
		{"*** Add File: /absolute\n+foo", patch.ErrInvalid},
		{"*** Add File: C:\\test\n+foo", patch.ErrInvalid},
		{"*** Update File: source\n@@\n repeated", patch.ErrInvalid},
		{"*** Update File: source\n@@\n+\x00", patch.ErrInvalid},
		{"*** Add File: large\n+" + strings.Repeat("x", 1<<20), public.ErrFileLimit},
	} {
		res, err := patch.Apply(ctx, f, first+tc.body+"\n*** End Patch\n")
		if !errors.Is(err, tc.want) || res != nil && res.Changes[0].Status != patch.Unattempted {
			t.Fatalf("%.48s: %+v %v", tc.body, res, err)
		}
		if _, err = os.Stat(filepath.Join(root, "new")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal("preflight created a directory")
		}
	}
	if data, err := f.ReadFile(ctx, "target"); err != nil || string(data) != "editor\n" {
		t.Fatal(string(data), err)
	}
	if _, err := patch.Apply(ctx, f, "*** Begin Patch\n*** Update File: source\n@@\n-repeated\n+last\n*** End of File\n*** End Patch"); err != nil {
		t.Fatal(err)
	}
	if data, err := f.ReadFile(ctx, "source"); err != nil || string(data) != "repeated\nlast\n" {
		t.Fatal(string(data), err)
	}
}

func TestPatchChecksTheOriginalMachineAtWriteTime(t *testing.T) {
	for _, name := range []string{"replacement", "revocation"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := linktest.New(t)
			original, other := t.TempDir(), t.TempDir()
			for _, dir := range []string{original, other} {
				if err := os.WriteFile(filepath.Join(dir, "source"), []byte("same\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			wire := serveProject(t, srv, original)
			ws, ctx, _ := openProject(t, srv)
			first, err := srv.Daemon.CurrentBoot(ctx, srv.TenantID, srv.WorkspaceID)
			if err != nil {
				t.Fatal(err)
			}
			var afterReads int32
			var replacement *fileWire
			files := beforeWrite{requireProjectFiles(t, ws), func() {
				afterReads = wire.received.Load()
				if name == "revocation" {
					srv.RevokeElsewhere(t)
					return
				}
				replacement = serveProject(t, srv, other)
				eventually(t, "the replacement project to take over", func() bool {
					boot, bootErr := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID)
					return bootErr == nil && boot.Sequence > first.Sequence
				})
			}}
			res, err := patch.Apply(ctx, files, "*** Begin Patch\n*** Update File: source\n@@\n-same\n+changed\n*** Add File: next\n+new\n*** End Patch")
			if name == "revocation" {
				_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
			} else if !errors.Is(err, public.ErrWorkspaceRestarted) {
				t.Fatalf("write after replacement: %v", err)
			}
			if res == nil || len(res.Changes) != 2 || res.Changes[0].Status != patch.Rejected || res.Changes[1].Status != patch.Unattempted {
				t.Fatalf("patch result: %+v", res)
			}
			if afterReads == 0 || wire.received.Load() != afterReads || replacement != nil && replacement.received.Load() != 0 {
				t.Fatal("expected preflight reads only")
			}
			for _, dir := range []string{original, other} {
				if data, readErr := os.ReadFile(filepath.Join(dir, "source")); readErr != nil || string(data) != "same\n" {
					t.Fatalf("source changed: %q, %v", data, readErr)
				}
				if _, statErr := os.Stat(filepath.Join(dir, "next")); !errors.Is(statErr, fs.ErrNotExist) {
					t.Fatalf("unexpected second edit: %v", statErr)
				}
			}
		})
	}
}

func TestPatchRejectsIdenticalFileFromAnotherDirectory(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	root := t.TempDir()
	serveProject(t, srv, root)
	ws, ctx, _ := openProject(t, srv)
	f := requireProjectFiles(t, ws)
	for _, name := range []string{"alpha/file", "beta/file"} {
		if err := f.WriteFile(ctx, name, []byte("same\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	v, err := f.ReadVersion(ctx, "alpha/file")
	if err != nil {
		t.Fatal(err)
	}
	wrapped := beforeWrite{f, func() {
		if renameErr := f.Rename(ctx, "alpha", "original"); renameErr != nil {
			t.Fatal(renameErr)
		}
		if renameErr := f.Rename(ctx, "beta", "alpha"); renameErr != nil {
			t.Fatal(renameErr)
		}
	}}
	res, err := patch.Apply(ctx, wrapped, "*** Begin Patch\n*** Update File: alpha/file\n@@\n-same\n+wrong\n*** End Patch")
	if !errors.Is(err, patch.ErrConflict) || res.Changes[0].Status != patch.Conflict {
		t.Fatal(res, err)
	}
	if err = f.RemoveIf(ctx, "alpha/file", v.Revision); !errors.Is(err, public.ErrRevisionConflict) {
		t.Fatal(err)
	}
	if err = f.MoveFile(ctx, "alpha/file", "moved", v.Revision); !errors.Is(err, public.ErrRevisionConflict) {
		t.Fatal(err)
	}
	for _, name := range []string{"original/file", "alpha/file"} {
		if data, readErr := f.ReadFile(ctx, name); readErr != nil || string(data) != "same\n" {
			t.Fatal(name, string(data), readErr)
		}
	}
}

func TestPatchStopsAfterConflictingOrUnconfirmedStep(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"conflict", "moved", "disconnect"} {
		t.Run(scenario, func(t *testing.T) {
			srv := linktest.New(t)
			root := t.TempDir()
			wire := serveProject(t, srv, root)
			ws, ctx, _ := openProject(t, srv)
			f := requireProjectFiles(t, ws)
			if err := f.WriteFile(ctx, "source", []byte("initial\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			path, move := "source", ""
			if scenario == "moved" {
				path, move = "destination", "*** Move to: destination\n"
			}
			current := filepath.Join(root, path)
			wrapped := beforeWrite{f, func() {
				if scenario == "disconnect" {
					wire.interrupt.Store(true)
					return
				}
				if err := os.WriteFile(current, []byte("editor\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}}
			res, err := patch.Apply(ctx, wrapped, "*** Begin Patch\n*** Add File: first\n+done\n*** Update File: source\n"+move+"@@\n-initial\n+updated\n*** Add File: last\n+never\n*** End Patch")
			want, reason := patch.Conflict, patch.ErrConflict
			if scenario == "disconnect" {
				want, reason = patch.Unknown, public.ErrOutcomeUnknown
			}
			if !errors.Is(err, reason) || res == nil || len(res.Changes) != 3 || res.Changes[0].Status != patch.Applied || res.Changes[1].Status != want || res.Changes[1].Moved != (scenario == "moved") || res.Changes[2].Status != patch.Unattempted {
				t.Fatal(res, err)
			}
			if data, readErr := os.ReadFile(filepath.Join(root, "first")); readErr != nil || string(data) != "done\n" {
				t.Fatal(string(data), readErr)
			}
			if scenario == "disconnect" {
				if data, readErr := os.ReadFile(current); readErr != nil || string(data) != "updated\n" {
					t.Fatal(string(data), readErr)
				}
				if err = os.WriteFile(current, []byte("editor\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				srv.SetOffline(false)
				awaitRoute(t, srv)
			}
			if data, readErr := f.ReadFile(ctx, path); readErr != nil || string(data) != "editor\n" {
				t.Fatal(string(data), readErr)
			}
			if _, statErr := f.Stat(ctx, "last"); !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatal(statErr)
			}
		})
	}
}

func TestPatchRejectsSubstitutedProjectDirectory(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	root := t.TempDir()
	serveProject(t, srv, root)
	ws, ctx, _ := openProject(t, srv)
	for _, name := range []string{"alpha/src/file", "beta/file"} {
		if err := ws.Files().WriteFile(ctx, name, []byte("same\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	project, err := ws.WithDir(ctx, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	f := requireProjectFiles(t, project)
	v, err := f.ReadVersion(ctx, "src/file")
	if err != nil {
		t.Fatal(err)
	}
	wrapped := beforeWrite{f, func() {
		src := filepath.Join(root, "alpha", "src")
		if renameErr := os.Rename(src, src+".old"); renameErr != nil {
			t.Fatal(renameErr)
		}
		if linkErr := os.Symlink("../beta", src); linkErr != nil {
			t.Fatal(linkErr)
		}
	}}
	res, err := patch.Apply(ctx, wrapped, "*** Begin Patch\n*** Update File: src/file\n@@\n-same\n+wrong\n*** End Patch")
	if !errors.Is(err, patch.ErrConflict) || res.Changes[0].Status != patch.Conflict {
		t.Fatal(res, err)
	}
	if _, err = f.CreateFile(ctx, "src/new/file", nil, 0o600); !errors.Is(err, public.ErrRevisionConflict) {
		t.Fatal(err)
	}
	if err = f.MoveFile(ctx, "src.old/file", "src/new", v.Revision); !errors.Is(err, public.ErrRevisionConflict) {
		t.Fatal(err)
	}
	if err = f.RemoveIf(ctx, "src/file", v.Revision); !errors.Is(err, public.ErrRevisionConflict) {
		t.Fatal(err)
	}
	for _, name := range []string{"alpha/src.old/file", "beta/file"} {
		if data, readErr := ws.Files().ReadFile(ctx, name); readErr != nil || string(data) != "same\n" {
			t.Fatalf("%s changed: %q %v", name, data, readErr)
		}
	}
	if _, err = ws.Files().Stat(ctx, "beta/new"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
}

//go:build linux || darwin

package filesystem_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	files "github.com/felinics/memoh/v2/daemon/internal/filesystem"
)

func TestProjectBindsPhysicalDirectory(t *testing.T) {
	t.Parallel()
	project, other, state := t.TempDir(), t.TempDir(), t.TempDir()
	child := filepath.Join(project, "child")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(other, "link")
	if err := os.Symlink(child, link); err != nil {
		t.Fatal(err)
	}
	base := link + "/.."
	for _, pair := range [][2]string{{base, child}, {child, base}, {link, child}} {
		if f, err := files.Open(pair[0], pair[1], "", ""); !errors.Is(err, fs.ErrPermission) {
			if f != nil {
				_ = f.Close()
			}
			t.Fatalf("state overlap %q: %v", pair, err)
		}
	}
	f, err := files.Open(base, state, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err = f.Do(t.Context(), files.Request{Action: files.Write, Path: "target", Mode: 0o600}); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(project, "target")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".", "child/..", "child/.", "../target"} {
		if _, err = f.Do(t.Context(), files.Request{Action: files.RemoveAll, Path: name}); err == nil {
			t.Fatalf("removed %s", name)
		}
	}
	if err = os.Rename(project, project+"-old"); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Base(); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("new command directory: %v", err)
	}
	if _, err = f.Do(t.Context(), files.Request{Action: files.Write, Path: "target", Mode: 0o600}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("replacement: %v", err)
	}
}

func TestProjectMutationsRejectLinkedParents(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	f, err := files.Open(project, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	for _, name := range []string{"beta/sub/file", "source"} {
		if _, err := f.Do(t.Context(), files.Request{Action: files.Write, Path: name, Data: []byte("original"), Mode: 0o600}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("beta", filepath.Join(project, "alpha")); err != nil {
		t.Fatal(err)
	}
	for _, r := range []files.Request{
		{Action: files.Write, Path: "alpha/sub/file", Mode: 0o600},
		{Action: files.Mkdir, Path: "alpha/new", Mode: 0o700},
		{Action: files.Chmod, Path: "alpha/sub/file", Mode: 0o700},
		{Action: files.Copy, Path: "alpha/sub/file", Destination: "copy"},
		{Action: files.Rename, Path: "source", Destination: "alpha/target"},
		{Action: files.Rename, Path: "alpha/sub/file", Destination: "moved"},
		{Action: files.Remove, Path: "alpha/sub/file"},
		{Action: files.RemoveAll, Path: "alpha/sub"},
	} {
		if _, err := f.Do(t.Context(), r); !errors.Is(err, files.ErrConflict) {
			t.Errorf("%s %s -> %s: %v", r.Action, r.Path, r.Destination, err)
		}
	}
	if _, err := f.Do(t.Context(), files.Request{Action: files.RemoveAll, Path: "alpha"}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(project, "beta", "sub", "file")); err != nil || string(b) != "original" {
		t.Fatal(string(b), err)
	}
}

func TestHomeRejectsPrivateLinksHardlinksAndReplacedParents(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))

	state := filepath.Join(home, "state")
	sshDir := filepath.Join(home, ".ssh")
	sshSub := filepath.Join(sshDir, "sub")
	cfgDir := filepath.Join(home, "cfg")
	plainDir := filepath.Join(home, "plain")
	subDir := filepath.Join(home, "sub")
	for _, dir := range []string{state, sshSub, cfgDir, plainDir, subDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	secret := filepath.Join(sshDir, "id_rsa")
	if err := os.WriteFile(secret, []byte("private-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	realProfile := filepath.Join(plainDir, "real-config.json")
	if err := os.WriteFile(realProfile, []byte("profile-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	profileLink := filepath.Join(cfgDir, "config.json")
	if err := os.Symlink(realProfile, profileLink); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plainDir, "notes.txt"), []byte("visible"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Relative, absolute, nested, and parent-traversing symlinks targeting private paths.
	if err := os.Symlink(".ssh", filepath.Join(home, "rel-ssh")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sshDir, filepath.Join(home, "abs-ssh")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".ssh/sub", filepath.Join(home, "rel-ssh-sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../.ssh/id_rsa", filepath.Join(subDir, "nested-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../plain/notes.txt", filepath.Join(subDir, "safe-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(secret, filepath.Join(home, "hard-secret")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(realProfile, filepath.Join(home, "hard-profile")); err != nil {
		t.Fatal(err)
	}

	f, err := files.Open(home, state, home, profileLink)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	// Bidirectional profile protection: both link and plain target are denied, sibling note stays accessible.
	for _, path := range []string{"cfg/config.json", "plain/real-config.json", "hard-profile"} {
		for _, req := range []files.Request{
			{Action: files.Stat, Path: path},
			{Action: files.Read, Path: path},
			{Action: files.Write, Path: path, Data: []byte("x"), Mode: 0o600},
			{Action: files.Remove, Path: path},
			{Action: files.Copy, Path: path, Destination: "out"},
			{Action: files.Rename, Path: path, Destination: "out"},
			{Action: files.Move, Path: path, Destination: "out"},
		} {
			if _, opErr := f.Do(t.Context(), req); !errors.Is(opErr, fs.ErrPermission) {
				t.Errorf("%s %s = %v, want fs.ErrPermission", req.Action, path, opErr)
			}
		}
	}
	if res, readErr := f.Do(t.Context(), files.Request{Action: files.Read, Path: "plain/notes.txt"}); readErr != nil || string(res.Data) != "visible" {
		t.Fatalf("plain/notes.txt = (%q, %v)", res.Data, readErr)
	}
	plainList, err := f.Do(t.Context(), files.Request{Action: files.List, Path: "plain"})
	if err != nil || len(plainList.Entries) != 1 || plainList.Entries[0].Name != "notes.txt" {
		t.Fatalf("plain listing should hide symlinked profile target: (%+v, %v)", plainList.Entries, err)
	}

	// Symlink and link/.. bypasses must all be denied.
	for _, req := range []files.Request{
		{Action: files.StatTarget, Path: "rel-ssh"},
		{Action: files.Read, Path: "rel-ssh/id_rsa"},
		{Action: files.List, Path: "rel-ssh"},
		{Action: files.Readlink, Path: "rel-ssh"},
		{Action: files.Canonicalize, Path: "rel-ssh"},
		{Action: files.Remove, Path: "rel-ssh"},
		{Action: files.Read, Path: "abs-ssh/id_rsa"},
		{Action: files.StatTarget, Path: "abs-ssh"},
		{Action: files.Read, Path: "rel-ssh/../.ssh/id_rsa"},
		{Action: files.Read, Path: "rel-ssh/../plain/notes.txt"},
		{Action: files.Read, Path: "rel-ssh-sub/../id_rsa"},
		{Action: files.Read, Path: "sub/nested-link"},
		{Action: files.Remove, Path: "sub/nested-link"},
		{Action: files.Read, Path: "hard-secret"},
		{Action: files.Chmod, Path: "hard-secret", Mode: 0o644},
		{Action: files.Copy, Path: "hard-secret", Destination: "copied"},
	} {
		if _, opErr := f.Do(t.Context(), req); !errors.Is(opErr, fs.ErrPermission) {
			t.Errorf("%s %s = %v, want fs.ErrPermission", req.Action, req.Path, opErr)
		}
	}
	// Root and nested listings must hide symlinks targeting private paths.
	homeList, err := f.Do(t.Context(), files.Request{Action: files.List, Path: "."})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range homeList.Entries {
		if e.Name == "rel-ssh" || e.Name == "abs-ssh" || e.Name == "rel-ssh-sub" || e.Name == "hard-profile" {
			t.Fatalf("home listing leaked protected alias %q", e.Name)
		}
	}
	subList, err := f.Do(t.Context(), files.Request{Action: files.List, Path: "sub"})
	if err != nil || len(subList.Entries) != 1 || subList.Entries[0].Name != "safe-link" {
		t.Fatalf("sub listing should hide nested-link and show safe-link: (%+v, %v)", subList.Entries, err)
	}
	// Removing a symlink to an ordinary file outside sub remains allowed.
	if _, err = f.Do(t.Context(), files.Request{Action: files.Remove, Path: "sub/safe-link"}); err != nil {
		t.Fatalf("removing safe-link failed: %v", err)
	}

	// Replacing a parent directory with a symlink to a private directory must fail.
	swapDir := filepath.Join(home, "swap")
	if err = os.Mkdir(swapDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(swapDir); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(".ssh", swapDir); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Do(t.Context(), files.Request{Action: files.Write, Path: "swap/new", Data: []byte("bad"), Mode: 0o600}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("write through replaced parent link = %v, want fs.ErrPermission", err)
	}
}

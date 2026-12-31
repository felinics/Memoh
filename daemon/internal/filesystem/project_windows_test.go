package filesystem_test

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	files "github.com/felinics/memoh/v2/daemon/internal/filesystem"
)

func TestWindowsProjectRejectsAmbiguousNames(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	f, err := files.Open(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err = f.Do(t.Context(), files.Request{Action: files.Create, Path: "keep", Data: []byte("original"), Mode: 0o600}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{`C:keep`, `\keep`, `/keep`, `..\keep`, `keep:stream`, `NUL.txt`, `keep.`, `keep `, `sub.\keep`, `sub /keep`} {
		for _, req := range []files.Request{
			{Action: files.Write, Path: path, Mode: 0o600},
			{Action: files.Move, Path: "keep", Destination: path},
		} {
			if _, err = f.Do(t.Context(), req); !errors.Is(err, fs.ErrInvalid) && !errors.Is(err, fs.ErrPermission) {
				t.Errorf("%s with %q: %v", req.Action, path, err)
			}
		}
	}
	if data, err := os.ReadFile(filepath.Join(root, "keep")); err != nil || string(data) != "original" {
		t.Fatalf("original changed: %q, %v", data, err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected files: %v, %v", entries, err)
	}
}

func TestWindowsProjectRejectsJunctionToPrivateDirectory(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	project, state := filepath.Join(base, "project"), filepath.Join(base, "state")
	private := filepath.Join(state, "data")
	for _, dir := range []string{project, private} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	sentinel := filepath.Join(private, "file")
	if err := os.WriteFile(sentinel, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := files.Open(project, state, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err = f.Do(t.Context(), files.Request{Action: files.Create, Path: "source", Mode: 0o600}); err != nil {
		t.Fatal(err)
	}
	// A real directory junction does not require symbolic link privileges.
	cmd := exec.CommandContext(t.Context(), "cmd.exe", "/d", "/c", "mklink", "/J", `project\alias`, `state\data`)
	cmd.Dir = base
	if out, cmdErr := cmd.CombinedOutput(); cmdErr != nil {
		t.Fatalf("create NTFS junction: %v: %s", cmdErr, out)
	}
	alias := filepath.Join(project, "alias")
	if data, readErr := os.ReadFile(filepath.Join(alias, "file")); readErr != nil || string(data) != "original" {
		t.Fatalf("junction fixture: %q, %v", data, readErr)
	}
	if exposed, openErr := files.Open(alias, state, "", ""); openErr == nil {
		_ = exposed.Close()
		t.Fatal("accepted a project inside private state through a junction")
	}
	for _, req := range []files.Request{
		{Action: files.Read, Path: `alias\file`},
		{Action: files.Write, Path: "alias/file", Mode: 0o600},
		{Action: files.Create, Path: "alias/new", Mode: 0o600},
		{Action: files.Mkdir, Path: "alias/sub", Mode: 0o700},
		{Action: files.Remove, Path: "alias/file"},
		{Action: files.RemoveAll, Path: "alias/file"},
		{Action: files.Rename, Path: "source", Destination: "alias/file"},
		{Action: files.Move, Path: "alias/file", Destination: "target"},
		{Action: files.Move, Path: "alias", Destination: "moved"},
	} {
		if _, err = f.Do(t.Context(), req); err == nil {
			t.Errorf("accepted %s %s -> %s", req.Action, req.Path, req.Destination)
		}
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "original" {
		t.Fatalf("private file changed: %q, %v", data, err)
	}
	if entries, err := os.ReadDir(private); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected private files: %v, %v", entries, err)
	}
}

func TestWindowsHomeRejectsJunctionAliasesADSAndTrailingDots(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))

	state := filepath.Join(home, "state")
	sshDir := filepath.Join(home, ".ssh")
	credDir := filepath.Join(home, "AppData", "Roaming", "Microsoft", "Credentials")
	for _, dir := range []string{state, sshDir, credDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	sentinel := filepath.Join(state, "secret")
	if err := os.WriteFile(sentinel, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_rsa"), []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(credDir, "item"), []byte("cred"), 0o600); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(home, ".config", "memohd", "config.json")
	if err := os.MkdirAll(filepath.Dir(profile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profile, []byte("cfg"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "cmd.exe", "/d", "/c", "mklink", "/J", "state-alias", "state")
	cmd.Dir = home
	if out, cmdErr := cmd.CombinedOutput(); cmdErr != nil {
		t.Fatalf("create NTFS junction: %v: %s", cmdErr, out)
	}

	f, err := files.Open(home, state, home, profile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	for _, req := range []files.Request{
		{Action: files.Read, Path: `state-alias\secret`},
		{Action: files.Write, Path: "state-alias/secret", Data: []byte("bad"), Mode: 0o600},
		{Action: files.Create, Path: "state-alias/new", Data: []byte("bad"), Mode: 0o600},
		{Action: files.Mkdir, Path: "state-alias/sub", Mode: 0o700},
		{Action: files.List, Path: "state-alias"},
		{Action: files.StatTarget, Path: "state-alias"},
		{Action: files.Canonicalize, Path: "state-alias"},
		{Action: files.Remove, Path: "state-alias/secret"},
		{Action: files.RemoveAll, Path: "state-alias"},
		{Action: files.Read, Path: `.SSH\id_rsa`},
		{Action: files.Read, Path: `STATE\secret`},
		{Action: files.Read, Path: `APPDATA\ROAMING\MICROSOFT\CREDENTIALS\item`},
		{Action: files.Create, Path: `.CONFIG\GH\hosts.yml`, Data: []byte("bad"), Mode: 0o600},
		{Action: files.Read, Path: ".ssh:stream"},
		{Action: files.Write, Path: "state:stream", Mode: 0o600},
		{Action: files.Read, Path: ".netrc:$DATA"},
		{Action: files.Read, Path: `.ssh.\id_rsa`},
		{Action: files.Read, Path: `.ssh \id_rsa`},
		{Action: files.Read, Path: `state.\secret`},
		{Action: files.Read, Path: `state \secret`},
		{Action: files.Write, Path: ".netrc.", Mode: 0o600},
	} {
		if _, opErr := f.Do(t.Context(), req); !errors.Is(opErr, fs.ErrPermission) && !errors.Is(opErr, fs.ErrInvalid) {
			t.Errorf("%s %q = %v, want permission or invalid error", req.Action, req.Path, opErr)
		}
	}
	listRes, err := f.Do(t.Context(), files.Request{Action: files.List, Path: "."})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range listRes.Entries {
		if e.Name == "state" || e.Name == "state-alias" || e.Name == ".ssh" {
			t.Fatalf("home listing leaked %q", e.Name)
		}
	}
	if data, readErr := os.ReadFile(sentinel); readErr != nil || string(data) != "original" {
		t.Fatalf("private file changed: %q, %v", data, readErr)
	}
}

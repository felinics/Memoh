package filesystem

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestCredentialDirectoryCannotBeShared(t *testing.T) {
	home := t.TempDir()
	private := filepath.Join(home, ".agents")
	if err := os.Mkdir(private, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", private)
	state := t.TempDir()
	reject := func(root string) {
		t.Helper()
		if err := CheckCredentialBoundary(root); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("preflight accepted %s: %v", root, err)
		}
		f, err := Open(root, state, "", "")
		if f != nil {
			_ = f.Close()
		}
		if !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("shared %s: %v", root, err)
		}
	}
	reject(home) // No pairing yet.
	dir := filepath.Join(private, "memoh", "credentials")
	child := filepath.Join(dir, "child")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(home, "alias")
	if err := os.Symlink(private, alias); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{home, dir, child, alias} {
		reject(root)
	}
	project := t.TempDir()
	files, err := Open(project, state, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = files.Close() }()
	files.homeDir = func() (string, error) { return home, nil }
	if _, err = files.Do(t.Context(), Request{Action: Stat, Path: "~/.agents"}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("credential directory reachable via user context: %v", err)
	}
}

func TestHomeCredentialBoundaryCases(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", "")

	// Default XDG_STATE_HOME: credential directory is strictly under HOME and protected before creation.
	if err := CheckCredentialBoundary(home); err != nil {
		t.Fatalf("CheckCredentialBoundary(home) = %v, want nil", err)
	}
	externalState := t.TempDir()
	f, err := Open(home, externalState, home, "")
	if err != nil {
		t.Fatalf("Open(home, externalState) = %v", err)
	}
	credRel := ".local/state/memoh/credentials"
	for _, req := range []Request{
		{Action: Read, Path: credRel + "/secret"},
		{Action: Create, Path: credRel + "/secret", Data: []byte("bad"), Mode: 0o600},
		{Action: Mkdir, Path: credRel, Mode: 0o700},
		{Action: Mkdir, Path: ".local/state/memoh", Mode: 0o700},
		{Action: Write, Path: ".local/state/memoh/decoy", Data: []byte("bad"), Mode: 0o600},
	} {
		if _, opErr := f.Do(t.Context(), req); !errors.Is(opErr, fs.ErrPermission) {
			t.Fatalf("request %+v = %v, want fs.ErrPermission", req, opErr)
		}
	}
	if _, statErr := os.Lstat(filepath.Join(home, ".local")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("future credential parent was preemptively created: %v", statErr)
	}
	_ = f.Close()

	// Created default credential directory remains inaccessible and hidden from listings.
	credDir := filepath.Join(home, filepath.FromSlash(credRel))
	if err = os.MkdirAll(credDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(credDir, "pair.dat"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err = Open(home, externalState, home, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Do(t.Context(), Request{Action: Read, Path: credRel + "/pair.dat"}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("read credential file = %v, want fs.ErrPermission", err)
	}
	if _, err = f.Do(t.Context(), Request{Action: RemoveAll, Path: ".local/state/memoh"}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("remove credential ancestor = %v, want fs.ErrPermission", err)
	}
	listRes, err := f.Do(t.Context(), Request{Action: List, Path: ".local/state/memoh"})
	if err != nil || len(listRes.Entries) != 0 {
		t.Fatalf("credentials visible in listing: (%+v, %v)", listRes.Entries, err)
	}
	_ = f.Close()
	if err = CheckCredentialBoundary(credDir); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("CheckCredentialBoundary(credDir) = %v, want fs.ErrPermission", err)
	}

	// Custom XDG_STATE_HOME overlapping ~/.agents: HOME protects the subdir, while ~/.agents root and user context are refused.
	agents := filepath.Join(home, ".agents")
	if err = os.MkdirAll(agents, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", agents)
	if err = CheckCredentialBoundary(home); err != nil {
		t.Fatalf("CheckCredentialBoundary(home) with custom XDG_STATE_HOME = %v, want nil", err)
	}
	if err = CheckCredentialBoundary(agents); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("CheckCredentialBoundary(agents) = %v, want fs.ErrPermission", err)
	}
	f, err = Open(home, externalState, home, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err = f.Do(t.Context(), Request{Action: Stat, Path: "~/.agents"}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("user context overlapping credentials = %v, want fs.ErrPermission", err)
	}
	if _, err = f.Do(t.Context(), Request{Action: Create, Path: ".agents/memoh/credentials/x", Data: []byte("bad"), Mode: 0o600}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("custom credential dir writable = %v, want fs.ErrPermission", err)
	}

	// Invalid XDG_STATE_HOME fails closed.
	t.Setenv("XDG_STATE_HOME", "relative/state")
	if err = CheckCredentialBoundary(home); err == nil {
		t.Fatal("expected relative XDG_STATE_HOME to fail closed")
	}
	if bad, openErr := Open(home, externalState, home, ""); openErr == nil {
		_ = bad.Close()
		t.Fatal("expected Open(home) with relative XDG_STATE_HOME to fail closed")
	}

	// Credential symlink resolving to HOME or an ancestor of HOME is rejected.
	custom := t.TempDir()
	t.Setenv("XDG_STATE_HOME", custom)
	linkParent := filepath.Join(custom, "memoh")
	if err = os.MkdirAll(linkParent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(home, filepath.Join(linkParent, "credentials")); err != nil {
		t.Fatal(err)
	}
	if err = CheckCredentialBoundary(home); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("CheckCredentialBoundary(home) with symlink to home = %v, want fs.ErrPermission", err)
	}
	if bad, openErr := Open(home, externalState, home, ""); !errors.Is(openErr, fs.ErrPermission) {
		if bad != nil {
			_ = bad.Close()
		}
		t.Fatalf("Open(home) with credential symlink to home = %v, want fs.ErrPermission", openErr)
	}
}

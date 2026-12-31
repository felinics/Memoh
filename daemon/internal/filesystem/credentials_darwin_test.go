//go:build darwin

package filesystem

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/daemon/internal/vault"
)

func checkDarwinCredentialDenials(t *testing.T, phase string, f *Files, home, credRel, credFileRel, credTarget, secret string) {
	t.Helper()
	credAbs := filepath.Join(home, filepath.FromSlash(credFileRel))
	caseAlias := "library/application support/memoh/CREDENTIALS/" + credTarget
	parentBoundDir := []string{"Library/Application Support/memoh"}
	base := [...]Request{
		{Action: Stat, Path: credRel},
		{Action: StatTarget, Path: credRel},
		{Action: List, Path: credRel},
		{Action: Readlink, Path: credRel},
		{Action: Canonicalize, Path: credRel},
		{Action: Read, Path: credFileRel},
		{Action: Stat, Path: credFileRel},
		{Action: Write, Path: credFileRel, Data: []byte("overwrite"), Mode: 0o600},
		{Action: Create, Path: credRel + "/injected", Data: []byte("bad"), Mode: 0o600},
		{Action: Mkdir, Path: credRel + "/sub", Mode: 0o700},
		{Action: Chmod, Path: credFileRel, Mode: 0o644},
		{Action: Remove, Path: credFileRel},
		{Action: RemoveAll, Path: credRel},
		{Action: Read, Path: "./" + credFileRel},
		{Action: Read, Path: "notes/../" + credFileRel},
		{Action: Read, Path: credAbs},
		{Action: Read, Path: caseAlias},
		{Action: Read, Directories: parentBoundDir, Path: "credentials/" + credTarget},
		{Action: Write, Directories: parentBoundDir, Path: "credentials/" + credTarget, Data: []byte("bad"), Mode: 0o600},
		{Action: Read, Path: "cred-link/" + credTarget},
		{Action: Stat, Path: "cred-link"},
		{Action: Read, Path: "cred-file-link"},
		{Action: Readlink, Path: "cred-file-link"},
		{Action: Copy, Path: credFileRel, Destination: "stolen.txt"},
		{Action: Copy, Path: "plain.txt", Destination: credFileRel},
		{Action: Rename, Path: credFileRel, Destination: "moved-out.txt"},
		{Action: Rename, Path: "plain.txt", Destination: credFileRel},
		{Action: Move, Path: credFileRel, Destination: "moved-out.txt"},
		{Action: Move, Path: "plain.txt", Destination: credFileRel},
		{Action: Copy, Path: credRel, Destination: "stolen-dir"},
		{Action: Rename, Path: credRel, Destination: "moved-dir"},
		{Action: Move, Path: credRel, Destination: "moved-dir"},
	}
	ancestors := [...]string{"Library", "Library/Application Support", "Library/Application Support/memoh"}
	requests := make([]Request, 0, len(base)+len(ancestors)*5)
	requests = append(requests, base[:]...)
	for _, anc := range ancestors {
		requests = append(requests,
			Request{Action: Remove, Path: anc},
			Request{Action: RemoveAll, Path: anc},
			Request{Action: Rename, Path: anc, Destination: "renamed-anc"},
			Request{Action: Move, Path: anc, Destination: "moved-anc"},
			Request{Action: Copy, Path: "plain.txt", Destination: anc},
		)
	}
	for idx, req := range requests {
		_, opErr := f.Do(t.Context(), req)
		if !errors.Is(opErr, fs.ErrPermission) {
			t.Fatalf("phase=%s request[%d] action=%v got error=%s, want fs.ErrPermission", phase, idx, req.Action, fixedErrorKind(opErr))
		}
		assertNoLeakPermissionError(t, opErr, credRel, secret)
	}
	listMemoh, err := f.Do(t.Context(), Request{Action: List, Path: "Library/Application Support/memoh"})
	if err != nil || len(listMemoh.Entries) != 0 {
		t.Fatalf("Library/Application Support/memoh listing exposed credentials: (%+v, %v)", listMemoh.Entries, err)
	}
	listRoot, err := f.Do(t.Context(), Request{Action: List, Path: "."})
	if err != nil {
		t.Fatalf("root listing failed: %v", err)
	}
	for _, item := range listRoot.Entries {
		if item.Name == "cred-link" || item.Name == "cred-file-link" {
			t.Fatalf("root listing exposed symlink alias %q", item.Name)
		}
	}
}

func TestDarwinHomeCredentialBoundaryLifecycle(t *testing.T) {
	const (
		credTarget = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		secret     = "sentinel-darwin-credential-never-leak"
		regText    = "{\"workspace_id\":\"wks_01j9bjq7rkf0tbgt3a5c7w2ncd\"}\n"
		credRel    = "Library/Application Support/memoh/credentials"
	)
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	externalState, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)

	wantCredDir := filepath.Join(home, filepath.FromSlash(credRel))
	gotCredDir, err := vault.FileDirectory()
	if err != nil || gotCredDir != wantCredDir {
		t.Fatalf("vault.FileDirectory() = (%q, %v), want %q", gotCredDir, err, wantCredDir)
	}

	// Phase 1: before credential directory exists, HOME is allowed and preemption fails.
	if err = CheckCredentialBoundary(home); err != nil {
		t.Fatalf("CheckCredentialBoundary(home) = %v, want nil", err)
	}
	serviceDir := filepath.Join(home, "Library", "Application Support", "memohd", "service")
	f, err := Open(home, externalState, home, "")
	if err != nil {
		t.Fatalf("Open(home, externalState, home) = %v", err)
	}
	for _, rel := range []string{
		"Library/Application Support/memoh",
		credRel,
		credRel + "/secret",
		"Library/Application Support/memoh/decoy",
	} {
		for _, req := range []Request{
			{Action: Create, Path: rel, Data: []byte("preempt"), Mode: 0o600},
			{Action: Write, Path: rel, Data: []byte("preempt"), Mode: 0o600},
			{Action: Mkdir, Path: rel, Mode: 0o700},
		} {
			_, opErr := f.Do(t.Context(), req)
			assertNoLeakPermissionError(t, opErr, rel, "preempt")
		}
	}
	if _, statErr := os.Lstat(filepath.Join(home, "Library")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("future credential parent was preemptively created: %v", statErr)
	}
	if _, err = f.Do(t.Context(), Request{Action: Create, Path: "notes/readme.txt", Data: []byte("ok"), Mode: 0o600}); err != nil {
		t.Fatalf("ordinary sibling directory rejected: %v", err)
	}
	if _, err = f.Do(t.Context(), Request{Action: Create, Path: "plain.txt", Data: []byte("plain"), Mode: 0o600}); err != nil {
		t.Fatalf("ordinary file rejected: %v", err)
	}

	// Phase 2: create credential directory and aliases while the original handle stays open.
	credFileRel := credRel + "/" + credTarget
	credFile := filepath.Join(home, filepath.FromSlash(credFileRel))
	regFile := filepath.Join(serviceDir, "registration.json")
	writeFixtureFile(t, credFile, secret)
	writeFixtureFile(t, regFile, regText)
	if _, err = f.Do(t.Context(), Request{Action: Create, Path: "Library/Application Support/memoh-notes/keep.txt", Data: []byte("keep"), Mode: 0o600}); err != nil {
		t.Fatalf("ordinary sibling under Application Support rejected: %v", err)
	}
	if err = os.Symlink(wantCredDir, filepath.Join(home, "cred-link")); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(credFile, filepath.Join(home, "cred-file-link")); err != nil {
		t.Fatal(err)
	}

	checkDarwinCredentialDenials(t, "phase2-open-handle", f, home, credRel, credFileRel, credTarget, secret)
	_ = f.Close()

	// Phase 3: reopen Files and verify the same protection holds across restarts.
	reopened, err := Open(home, externalState, home, "", serviceDir)
	if err != nil {
		t.Fatalf("reopen home failed: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	checkDarwinCredentialDenials(t, "phase3-reopened", reopened, home, credRel, credFileRel, credTarget, secret)

	credSub := filepath.Join(wantCredDir, "nested")
	if err = os.MkdirAll(credSub, 0o700); err != nil {
		t.Fatal(err)
	}
	nonHomeRoots := []string{
		filepath.Join(home, "Library"),
		filepath.Join(home, "Library", "Application Support"),
		filepath.Join(home, "Library", "Application Support", "memoh"),
		wantCredDir,
		credSub,
	}
	for _, badRoot := range nonHomeRoots {
		if cbErr := CheckCredentialBoundary(badRoot); !errors.Is(cbErr, fs.ErrPermission) {
			t.Fatalf("CheckCredentialBoundary(%q) = %v, want fs.ErrPermission", badRoot, cbErr)
		}
		bad, openErr := Open(badRoot, externalState, "", "")
		if bad != nil {
			_ = bad.Close()
		}
		if !errors.Is(openErr, fs.ErrPermission) {
			t.Fatalf("Open(%q) = %v, want fs.ErrPermission", badRoot, openErr)
		}
	}

	for _, check := range []struct {
		path string
		want string
	}{
		{path: credFile, want: secret},
		{path: regFile, want: regText},
		{path: filepath.Join(home, "plain.txt"), want: "plain"},
	} {
		data, readErr := os.ReadFile(check.path)
		if readErr != nil || string(data) != check.want {
			t.Fatalf("file %q mutated: (%q, %v)", check.path, data, readErr)
		}
	}
	for _, absent := range []string{"stolen.txt", "moved-out.txt", "stolen-dir", "moved-dir", "renamed-anc"} {
		if _, statErr := os.Lstat(filepath.Join(home, absent)); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("unexpected side effect at %q: %v", absent, statErr)
		}
	}
}

func TestDarwinCredentialSymlinkToHomeRejected(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	externalState, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	linkParent := filepath.Join(home, "Library", "Application Support", "memoh")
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
		t.Fatalf("Open(home) with symlink to home = %v, want fs.ErrPermission", openErr)
	}
	if strings.Contains(openErrorText(err), home) {
		t.Fatal("permission error leaked home path")
	}
}

func fixedErrorKind(err error) string {
	switch {
	case err == nil:
		return "nil"
	case errors.Is(err, fs.ErrPermission):
		return "fs.ErrPermission"
	case errors.Is(err, fs.ErrNotExist):
		return "fs.ErrNotExist"
	case errors.Is(err, fs.ErrExist):
		return "fs.ErrExist"
	case errors.Is(err, fs.ErrInvalid):
		return "fs.ErrInvalid"
	default:
		return "other_error"
	}
}

func openErrorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

//go:build darwin || linux

package filesystem

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/public/fileops"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

type genericDiskFS struct {
	root string
}

func (g genericDiskFS) FileCapabilities() fileops.FileCapabilities {
	return fileops.FileCapabilities{
		CreateExclusive:       true,
		ReplacePreservingMode: true,
		RenameExclusive:       true,
		RemoveNonRecursive:    true,
	}
}

func (g genericDiskFS) Stat(_ context.Context, name string) (fileops.FileInfo, error) {
	info, err := os.Lstat(g.full(name))
	if err != nil {
		return fileops.FileInfo{}, err
	}
	return fileops.FileInfo{Name: info.Name(), Mode: info.Mode(), Size: info.Size(), ModTime: info.ModTime()}, nil
}

func (g genericDiskFS) ReadFile(_ context.Context, name string) ([]byte, error) {
	return os.ReadFile(g.full(name))
}

func (g genericDiskFS) ReadDir(_ context.Context, _ string) ([]fileops.FileInfo, error) {
	return nil, fileops.ErrUnsupported
}

func (g genericDiskFS) WriteFile(_ context.Context, name string, data []byte, mode fs.FileMode) error {
	full := g.full(name)
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		return err
	}
	return os.WriteFile(full, data, mode)
}

func (g genericDiskFS) CreateExclusive(_ context.Context, name string, data []byte, mode fs.FileMode) error {
	full := g.full(name)
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		return err
	}
	file, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func (g genericDiskFS) MkdirAll(_ context.Context, name string, mode fs.FileMode) error {
	return os.MkdirAll(g.full(name), mode)
}

func (g genericDiskFS) Rename(_ context.Context, _, _ string) error {
	return fileops.ErrUnsupported
}

func (g genericDiskFS) RenameExclusive(_ context.Context, src, dst string) error {
	if _, err := os.Lstat(g.full(dst)); err == nil {
		return fs.ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Rename(g.full(src), g.full(dst))
}

func (g genericDiskFS) Remove(_ context.Context, name string) error {
	return os.Remove(g.full(name))
}

func (g genericDiskFS) RemoveAll(_ context.Context, _ string) error {
	return fileops.ErrUnsupported
}

func (g genericDiskFS) full(name string) string {
	return filepath.Join(g.root, filepath.FromSlash(name))
}

func seedTree(t *testing.T, dir string, files map[string]struct {
	body string
	mode fs.FileMode
},
) {
	t.Helper()
	for name, f := range files {
		full := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(f.body), f.mode); err != nil {
			t.Fatal(err)
		}
	}
}

func snapshotTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	got := make(map[string]string)
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(dir, path)
		if relErr != nil {
			return relErr
		}
		info, statErr := root.Lstat(rel)
		if statErr != nil {
			return statErr
		}
		data, readErr := root.ReadFile(rel)
		if readErr != nil {
			return readErr
		}
		got[filepath.ToSlash(rel)] = info.Mode().Perm().String() + ":" + string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestPatchMatchesGenericAndNativeExecution(t *testing.T) {
	t.Parallel()
	seed := map[string]struct {
		body string
		mode fs.FileMode
	}{
		"implicit.txt": {body: "line 1\nline 2\n", mode: 0o600},
		"dup.txt":      {body: "section\nvalue = 1\nend\nsection\nvalue = 2\nend\n", mode: 0o640},
		"fuzzy.txt":    {body: "note \u2013 keep\u00a0dashes   \nold\n", mode: 0o644},
		"old.sh":       {body: "#!/bin/sh\r\nprintf old\r\n", mode: 0o700},
		"blank.txt":    {body: "before\n\nafter\n", mode: 0o644},
		"delete.txt":   {body: "gone\n", mode: 0o644},
		"nonl.txt":     {body: "alpha\nbeta", mode: 0o644},
	}
	const input = "*** Begin Patch\n" +
		"*** Add File: created/note.txt\n" +
		"+hello\n" +
		"+world\n" +
		"*** Update File: implicit.txt\n" +
		" line 1\n" +
		"-line 2\n" +
		"+line two\n" +
		"*** Update File: dup.txt\n" +
		"@@ section\n" +
		"-value = 1\n" +
		"+value = 10\n" +
		"@@ section\n" +
		"-value = 2\n" +
		"+value = 20\n" +
		"*** Update File: fuzzy.txt\n" +
		"@@\n" +
		" note - keep dashes\n" +
		"-old\n" +
		"+new\n" +
		"*** Update File: old.sh\n" +
		"*** Move to: run.sh\n" +
		"@@\n" +
		"-printf old\n" +
		"+printf new\n" +
		"*** Update File: blank.txt\n" +
		"@@\n" +
		" before\n" +
		"\n" +
		"-after\n" +
		"+AFTER\n" +
		"*** Update File: nonl.txt\n" +
		"@@\n" +
		" beta\n" +
		"+gamma\n" +
		"*** End of File\n" +
		"*** Delete File: delete.txt\n" +
		"*** End Patch"

	nativeDir := t.TempDir()
	genericDir := t.TempDir()
	seedTree(t, nativeDir, seed)
	seedTree(t, genericDir, seed)

	f, err := Open(nativeDir, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })

	nativeRes, nativeErr := f.Do(t.Context(), Request{Action: ApplyPatch, Data: []byte(input)})
	if nativeErr != nil || nativeRes.Patch == nil || !nativeRes.Patch.Matches(input) {
		t.Fatalf("native apply failed: res=%+v err=%v", nativeRes.Patch, nativeErr)
	}
	genericRes, genericErr := patch.Apply(t.Context(), genericDiskFS{root: genericDir}, input)
	if genericErr != nil || genericRes == nil || !genericRes.Matches(input) {
		t.Fatalf("generic apply failed: res=%+v err=%v", genericRes, genericErr)
	}
	if !slices.Equal(nativeRes.Patch.Changes, genericRes.Changes) {
		t.Fatalf("changes differ: native=%+v generic=%+v", nativeRes.Patch.Changes, genericRes.Changes)
	}
	nativeSnap := snapshotTree(t, nativeDir)
	genericSnap := snapshotTree(t, genericDir)
	if len(nativeSnap) != len(genericSnap) {
		t.Fatalf("file counts differ: native=%v generic=%v", nativeSnap, genericSnap)
	}
	for k, want := range genericSnap {
		if got := nativeSnap[k]; got != want {
			t.Errorf("file %s differs: native=%q generic=%q", k, got, want)
		}
	}
	if got := nativeSnap["fuzzy.txt"]; !strings.Contains(got, "note \u2013 keep\u00a0dashes   \nnew\n") {
		t.Fatalf("fuzzy context line was rewritten: %q", got)
	}
	if got := nativeSnap["run.sh"]; !strings.HasSuffix(got, "#!/bin/sh\r\nprintf new\r\n") || !strings.HasPrefix(got, "-rwx------:") {
		t.Fatalf("moved script lost CRLF or mode: %q", got)
	}
	if got := nativeSnap["nonl.txt"]; !strings.HasSuffix(got, "alpha\nbeta\ngamma") {
		t.Fatalf("EOF append added unexpected newline: %q", got)
	}
}

func TestPatchNativeRejectsShellWrapperAndConflictsWithoutWriting(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedTree(t, dir, map[string]struct {
		body string
		mode fs.FileMode
	}{
		"doc.txt": {body: "first\nsecond\n", mode: 0o600},
	})
	f, err := Open(dir, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })

	const wrapped = "<<'EOF'\n*** Begin Patch\n*** Add File: created.txt\n+hi\n*** End Patch\nEOF\n"
	if res, applyErr := f.Do(t.Context(), Request{Action: ApplyPatch, Data: []byte(wrapped)}); !errors.Is(applyErr, patch.ErrInvalid) || res.Patch != nil {
		t.Fatalf("accepted heredoc wrapper: %+v %v", res.Patch, applyErr)
	}
	const reversed = "*** Begin Patch\n*** Add File: first.txt\n+one\n*** Update File: doc.txt\n@@\n-second\n+SECOND\n@@\n-first\n+FIRST\n*** End Patch"
	res, applyErr := f.Do(t.Context(), Request{Action: ApplyPatch, Data: []byte(reversed)})
	if !errors.Is(applyErr, patch.ErrConflict) || !res.Patch.Matches(reversed) ||
		!slices.Equal(res.Patch.Changes, []patch.Change{
			{Operation: "add", Status: patch.Unattempted},
			{Operation: "update", Status: patch.Conflict},
		}) {
		t.Fatalf("unexpected conflict result: %+v %v", res.Patch, applyErr)
	}
	snap := snapshotTree(t, dir)
	if len(snap) != 1 || !strings.HasSuffix(snap["doc.txt"], "first\nsecond\n") {
		t.Fatalf("preflight conflict mutated tree: %v", snap)
	}
}

func TestPatchHomeBoundaryAndMixedRejection(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))

	state := filepath.Join(home, "state")
	profile := filepath.Join(home, ".config", "memohd", "config.json")
	seedTree(t, home, map[string]struct {
		body string
		mode fs.FileMode
	}{
		"notes.txt":                  {body: "old\n", mode: 0o600},
		".config/app/cfg.txt":        {body: "v1\n", mode: 0o600},
		".ssh/id_rsa":                {body: "ssh-key\n", mode: 0o600},
		".netrc":                     {body: "netrc\n", mode: 0o600},
		".config/gh/hosts.yml":       {body: "gh\n", mode: 0o600},
		".config/memohd/config.json": {body: "cfg\n", mode: 0o600},
		"state/secret.txt":           {body: "state-secret\n", mode: 0o600},
	})
	f, err := Open(home, state, home, profile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })

	// Ordinary patch targeting HOME (including non-private subtree under .config) succeeds.
	const okPatch = "*** Begin Patch\n" +
		"*** Add File: created.txt\n+hello\n" +
		"*** Update File: notes.txt\n@@\n-old\n+new\n" +
		"*** Update File: .config/app/cfg.txt\n@@\n-v1\n+v2\n" +
		"*** End Patch"
	if res, applyErr := f.Do(t.Context(), Request{Action: ApplyPatch, Data: []byte(okPatch)}); applyErr != nil || res.Patch == nil || !res.Patch.Matches(okPatch) {
		t.Fatalf("ordinary HOME patch failed: (%+v, %v)", res.Patch, applyErr)
	}

	// Single private/ancestor operations and mixed patches must be rejected before any write.
	rejected := []string{
		"*** Begin Patch\n*** Add File: .ssh/evil\n+x\n*** End Patch",
		"*** Begin Patch\n*** Update File: .netrc\n@@\n-netrc\n+evil\n*** End Patch",
		"*** Begin Patch\n*** Delete File: state/secret.txt\n*** End Patch",
		"*** Begin Patch\n*** Update File: notes.txt\n*** Move to: .config/gh/hosts.yml\n*** End Patch",
		"*** Begin Patch\n*** Update File: .config/memohd/config.json\n*** Move to: leaked.json\n*** End Patch",
		"*** Begin Patch\n*** Add File: safe.txt\n+should-not-exist\n*** Update File: .ssh/id_rsa\n@@\n-ssh-key\n+pwn\n*** End Patch",
		"*** Begin Patch\n*** Add File: safe.txt\n+should-not-exist\n*** Delete File: .config\n*** End Patch",
		"*** Begin Patch\n*** Add File: safe.txt\n+should-not-exist\n*** Update File: notes.txt\n*** Move to: .netrc\n*** End Patch",
	}
	for _, input := range rejected {
		if res, applyErr := f.Do(t.Context(), Request{Action: ApplyPatch, Data: []byte(input)}); !errors.Is(applyErr, fs.ErrPermission) || res.Patch != nil {
			t.Fatalf("patch was not rejected before write: res=%+v err=%v patch=%q", res.Patch, applyErr, input)
		}
	}
	for _, absent := range []string{"safe.txt", "leaked.json", ".ssh/evil"} {
		if _, statErr := os.Lstat(filepath.Join(home, filepath.FromSlash(absent))); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("rejected patch created %s: %v", absent, statErr)
		}
	}
	if data, readErr := os.ReadFile(filepath.Join(home, ".ssh", "id_rsa")); readErr != nil || string(data) != "ssh-key\n" {
		t.Fatalf(".ssh/id_rsa mutated: (%q, %v)", data, readErr)
	}
}

func TestPatchDarwinCredentialBoundaryAndMixedRejection(t *testing.T) {
	if runtime.GOOS != "darwin" {
		return
	}
	const (
		credRel     = "Library/Application Support/memoh/credentials"
		credFileRel = credRel + "/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	profile := filepath.Join(home, "Library", "Application Support", "memohd", "config.json")
	seedTree(t, home, map[string]struct {
		body string
		mode fs.FileMode
	}{
		"notes.txt": {body: "old\n", mode: 0o600},
		"Library/Application Support/memoh/doc.txt": {body: "doc\n", mode: 0o600},
		credFileRel: {body: "cred-secret\n", mode: 0o600},
	})
	f, err := Open(home, state, home, profile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })

	rejected := []struct {
		dirs  []string
		input string
	}{
		{input: "*** Begin Patch\n*** Add File: " + credRel + "/evil\n+x\n*** End Patch"},
		{input: "*** Begin Patch\n*** Update File: " + credFileRel + "\n@@\n-cred-secret\n+pwn\n*** End Patch"},
		{input: "*** Begin Patch\n*** Delete File: " + credFileRel + "\n*** End Patch"},
		{input: "*** Begin Patch\n*** Update File: " + credFileRel + "\n*** Move to: leaked.txt\n*** End Patch"},
		{input: "*** Begin Patch\n*** Update File: notes.txt\n*** Move to: " + credFileRel + "\n*** End Patch"},
		{input: "*** Begin Patch\n*** Add File: safe.txt\n+should-not-exist\n*** Update File: " + credFileRel + "\n@@\n-cred-secret\n+pwn\n*** End Patch"},
		{input: "*** Begin Patch\n*** Add File: safe.txt\n+should-not-exist\n*** Delete File: Library/Application Support/memoh\n*** End Patch"},
		{input: "*** Begin Patch\n*** Add File: safe.txt\n+should-not-exist\n*** Update File: notes.txt\n*** Move to: " + credRel + "/evil\n*** End Patch"},
		{
			dirs:  []string{"Library/Application Support/memoh"},
			input: "*** Begin Patch\n*** Add File: credentials/evil\n+x\n*** End Patch",
		},
		{
			dirs:  []string{"Library/Application Support/memoh"},
			input: "*** Begin Patch\n*** Update File: credentials/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n@@\n-cred-secret\n+pwn\n*** End Patch",
		},
		{
			dirs:  []string{"Library/Application Support/memoh"},
			input: "*** Begin Patch\n*** Delete File: credentials/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n*** End Patch",
		},
		{
			dirs:  []string{"Library/Application Support/memoh"},
			input: "*** Begin Patch\n*** Update File: credentials/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n*** Move to: leaked.txt\n*** End Patch",
		},
		{
			dirs:  []string{"Library/Application Support/memoh"},
			input: "*** Begin Patch\n*** Update File: doc.txt\n*** Move to: credentials/evil\n*** End Patch",
		},
	}
	for _, tc := range rejected {
		res, applyErr := f.Do(t.Context(), Request{Action: ApplyPatch, Directories: tc.dirs, Data: []byte(tc.input)})
		if !errors.Is(applyErr, fs.ErrPermission) || res.Patch != nil {
			t.Fatalf("patch was not rejected before write: dirs=%v res=%+v err=%v patch=%q", tc.dirs, res.Patch, applyErr, tc.input)
		}
	}
	for _, absent := range []string{"safe.txt", "leaked.txt", credRel + "/evil", "Library/Application Support/memoh/leaked.txt"} {
		if _, statErr := os.Lstat(filepath.Join(home, filepath.FromSlash(absent))); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("rejected patch created %s: %v", absent, statErr)
		}
	}
	if data, readErr := os.ReadFile(filepath.Join(home, filepath.FromSlash(credFileRel))); readErr != nil || string(data) != "cred-secret\n" {
		t.Fatalf("credential sentinel mutated: (%q, %v)", data, readErr)
	}
}

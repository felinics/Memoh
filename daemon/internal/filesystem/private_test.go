package filesystem

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type homeFixture struct {
	home       string
	state      string
	installDir string
	serviceDir string
	cliCfgDir  string
	profile    string
	secretText string
}

func setupHomeFixture(t *testing.T) homeFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
		t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
		t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	} else {
		t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	}
	fix := homeFixture{
		home:       home,
		state:      filepath.Join(home, "daemon-state"),
		installDir: filepath.Join(home, "opt", "memoh-bin"),
		serviceDir: filepath.Join(home, "service-root"),
		cliCfgDir:  filepath.Join(home, ".config", "memoh-cli"),
		profile:    filepath.Join(home, ".config", "memohd", "config.json"),
		secretText: "sentinel-secret-value-never-leak",
	}
	return fix
}

func writeFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertNoLeakPermissionError(t *testing.T, err error, secretPath, secretContent string) {
	t.Helper()
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("err = %v, want fs.ErrPermission", err)
	}
	msg := err.Error()
	if secretPath != "" && strings.Contains(msg, secretPath) {
		t.Fatalf("error leaked private path %q: %q", secretPath, msg)
	}
	if secretContent != "" && strings.Contains(msg, secretContent) {
		t.Fatalf("error leaked private content: %q", msg)
	}
}

func (fix homeFixture) privateDirs() []string {
	return []string{fix.installDir, fix.serviceDir, fix.cliCfgDir}
}

func TestHomeAllowsOrdinaryFilesAndProtectsPrivatePaths(t *testing.T) {
	fix := setupHomeFixture(t)
	privateRelFiles := []string{
		"daemon-state/token.dat",
		"opt/memoh-bin/memohd",
		"service-root/unit.cfg",
		".config/memoh-cli/auth.json",
		".config/memohd/config.json",
		".ssh/id_rsa",
		".gnupg/secring.gpg",
		".aws/credentials",
		".kube/config",
		".netrc",
		".git-credentials",
		".npmrc",
		".docker/config.json",
		".config/gh/hosts.yml",
		".config/gcloud/credentials.db",
		".config/git/credentials",
		".codex/auth.json",
	}
	if runtime.GOOS == "darwin" {
		privateRelFiles = append(privateRelFiles,
			"Library/Keychains/login.keychain-db",
			"Library/Application Support/memoh/credentials/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		)
	}
	if runtime.GOOS == "windows" {
		privateRelFiles = append(privateRelFiles,
			"AppData/Roaming/Microsoft/Credentials/item",
			"AppData/Local/Microsoft/Credentials/item",
			"AppData/Roaming/Microsoft/Vault/item",
			"AppData/Local/Microsoft/Vault/item",
			"AppData/Roaming/Microsoft/Protect/item",
		)
	}
	for _, rel := range privateRelFiles {
		writeFixtureFile(t, filepath.Join(fix.home, filepath.FromSlash(rel)), fix.secretText)
	}
	writeFixtureFile(t, filepath.Join(fix.home, "plain.txt"), "hello")

	if err := CheckCredentialBoundary(fix.home); err != nil {
		t.Fatalf("CheckCredentialBoundary(home) = %v, want nil", err)
	}
	f, err := Open(fix.home, fix.state, fix.home, fix.profile, fix.privateDirs()...)
	if err != nil {
		t.Fatalf("Open(home) = %v", err)
	}
	defer func() { _ = f.Close() }()

	// Ordinary CRUD works normally, including dot-prefixed siblings and non-private dotfiles.
	if _, err = f.Do(t.Context(), Request{Action: Create, Path: ".gitignore", Data: []byte("*.log\n"), Mode: 0o600}); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Do(t.Context(), Request{Action: Write, Path: "notes/readme.md", Data: []byte("ok"), Mode: 0o600}); err != nil {
		t.Fatal(err)
	}
	got, err := f.Do(t.Context(), Request{Action: Read, Path: "notes/readme.md"})
	if err != nil || string(got.Data) != "ok" {
		t.Fatalf("read ordinary file = (%q, %v)", got.Data, err)
	}
	if _, err = f.Do(t.Context(), Request{Action: Create, Path: ".ssh-notes/note.txt", Data: []byte("safe"), Mode: 0o600}); err != nil {
		t.Fatalf("same-prefix sibling .ssh-notes rejected: %v", err)
	}
	if _, err = f.Do(t.Context(), Request{Action: Create, Path: ".aws-demo/info.txt", Data: []byte("safe"), Mode: 0o600}); err != nil {
		t.Fatalf("same-prefix sibling .aws-demo rejected: %v", err)
	}
	if _, err = f.Do(t.Context(), Request{Action: Create, Path: ".config/gh-notes/info.txt", Data: []byte("safe"), Mode: 0o600}); err != nil {
		t.Fatalf("same-prefix sibling .config/gh-notes rejected: %v", err)
	}
	if _, err = f.Do(t.Context(), Request{Action: Copy, Path: "notes/readme.md", Destination: "notes/copy.md"}); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Do(t.Context(), Request{Action: Rename, Path: "notes/copy.md", Destination: "notes/renamed.md"}); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Do(t.Context(), Request{Action: Move, Path: "notes/renamed.md", Destination: "notes/moved.md"}); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if _, err = f.Do(t.Context(), Request{Action: Chmod, Path: "notes/moved.md", Mode: 0o640}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = f.Do(t.Context(), Request{Action: Remove, Path: "notes/moved.md"}); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Do(t.Context(), Request{Action: Mkdir, Path: "notes/sub", Mode: 0o700}); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Do(t.Context(), Request{Action: RemoveAll, Path: "notes/sub"}); err != nil {
		t.Fatal(err)
	}

	// Every protected path refuses all operations without leaking paths or contents.
	for _, rel := range privateRelFiles {
		parent := filepath.ToSlash(filepath.Dir(rel))
		requests := []Request{
			{Action: Stat, Path: rel},
			{Action: StatTarget, Path: rel},
			{Action: Read, Path: rel},
			{Action: List, Path: rel},
			{Action: Readlink, Path: rel},
			{Action: Canonicalize, Path: rel},
			{Action: Write, Path: rel, Data: []byte("overwrite"), Mode: 0o600},
			{Action: Create, Path: rel, Data: []byte("new"), Mode: 0o600},
			{Action: Create, Path: rel + "/child", Data: []byte("new"), Mode: 0o600},
			{Action: Mkdir, Path: rel, Mode: 0o700},
			{Action: Mkdir, Path: rel + "/sub", Mode: 0o700},
			{Action: Chmod, Path: rel, Mode: 0o644},
			{Action: Remove, Path: rel},
			{Action: RemoveAll, Path: rel},
			{Action: Copy, Path: rel, Destination: "stolen.txt"},
			{Action: Copy, Path: "plain.txt", Destination: rel},
			{Action: Rename, Path: rel, Destination: "moved-out.txt"},
			{Action: Rename, Path: "plain.txt", Destination: rel},
			{Action: Move, Path: rel, Destination: "moved-out.txt"},
			{Action: Move, Path: "plain.txt", Destination: rel},
		}
		if parent != "." && parent != ".config" && parent != ".config/git" && parent != ".config/memohd" && parent != ".docker" && parent != ".codex" && parent != "opt" && parent != "Library" && parent != "AppData" {
			requests = append(requests, Request{Action: List, Path: parent})
		}
		for _, req := range requests {
			_, opErr := f.Do(t.Context(), req)
			if !errors.Is(opErr, fs.ErrPermission) {
				t.Fatalf("rel=%q action=%v path=%q dst=%q: err = %v, want fs.ErrPermission", rel, req.Action, req.Path, req.Destination, opErr)
			}
			assertNoLeakPermissionError(t, opErr, rel, fix.secretText)
		}
		// Ensure sentinel contents remain untouched.
		data, readErr := os.ReadFile(filepath.Join(fix.home, filepath.FromSlash(rel)))
		if readErr != nil || string(data) != fix.secretText {
			t.Fatalf("private file %s mutated: (%q, %v)", rel, data, readErr)
		}
	}
	for _, leaked := range []string{"stolen.txt", "moved-out.txt"} {
		if _, statErr := os.Lstat(filepath.Join(fix.home, leaked)); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("unexpected side-effect file %s: %v", leaked, statErr)
		}
	}
	if listed, listErr := f.Do(t.Context(), Request{Action: List, Path: ".config/memohd"}); listErr != nil || len(listed.Entries) != 0 {
		t.Fatalf(".config/memohd listing exposed profile file: (%+v, %v)", listed.Entries, listErr)
	}
}

func TestHomeAncestorsAreReadOnlyAndFilteredListingsStayStable(t *testing.T) {
	fix := setupHomeFixture(t)
	if err := os.MkdirAll(fix.state, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, filepath.Join(fix.home, "a.txt"), "a")
	writeFixtureFile(t, filepath.Join(fix.home, "b.txt"), "b")
	writeFixtureFile(t, filepath.Join(fix.home, "c.txt"), "c")
	writeFixtureFile(t, filepath.Join(fix.home, ".ssh", "id_rsa"), fix.secretText)
	writeFixtureFile(t, filepath.Join(fix.home, ".config", "gh", "hosts.yml"), fix.secretText)
	writeFixtureFile(t, filepath.Join(fix.home, ".config", "git", "credentials"), fix.secretText)
	writeFixtureFile(t, filepath.Join(fix.home, ".config", "app", "settings.toml"), "theme = 'light'")
	writeFixtureFile(t, filepath.Join(fix.home, ".codex", "auth.json"), fix.secretText)
	writeFixtureFile(t, filepath.Join(fix.home, ".codex", "notes.txt"), "visible")

	f, err := Open(fix.home, fix.state, "", fix.profile, fix.privateDirs()...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	for _, ancestor := range []string{".", ".config", ".config/git", ".codex"} {
		if _, err = f.Do(t.Context(), Request{Action: Stat, Path: ancestor}); err != nil {
			t.Fatalf("Stat ancestor %s failed: %v", ancestor, err)
		}
		if _, err = f.Do(t.Context(), Request{Action: Canonicalize, Path: ancestor}); err != nil {
			t.Fatalf("Canonicalize ancestor %s failed: %v", ancestor, err)
		}
		if ancestor == "." {
			continue
		}
		mutations := []Request{
			{Action: Write, Path: ancestor, Data: []byte("x"), Mode: 0o600},
			{Action: Create, Path: ancestor, Data: []byte("x"), Mode: 0o600},
			{Action: Mkdir, Path: ancestor, Mode: 0o700},
			{Action: Chmod, Path: ancestor, Mode: 0o700},
			{Action: Remove, Path: ancestor},
			{Action: RemoveAll, Path: ancestor},
			{Action: Rename, Path: ancestor, Destination: "renamed-anc"},
			{Action: Move, Path: ancestor, Destination: "moved-anc"},
			{Action: Rename, Path: "a.txt", Destination: ancestor},
			{Action: Move, Path: "a.txt", Destination: ancestor},
			{Action: Copy, Path: "a.txt", Destination: ancestor},
		}
		for _, req := range mutations {
			_, opErr := f.Do(t.Context(), req)
			assertNoLeakPermissionError(t, opErr, ancestor, fix.secretText)
		}
	}

	// Pagination cursor must ignore private entries completely.
	page1, err := f.Do(t.Context(), Request{Action: List, Path: ".", Limit: 2})
	if err != nil || page1.NextCursor == "" {
		t.Fatalf("page1 = (%+v, %v)", page1, err)
	}
	writeFixtureFile(t, filepath.Join(fix.home, ".netrc"), "new-secret")
	writeFixtureFile(t, filepath.Join(fix.home, ".ssh", "known_hosts"), "new-host")
	page2, err := f.Do(t.Context(), Request{Action: List, Path: ".", Limit: 2, Cursor: page1.NextCursor})
	if err != nil {
		t.Fatalf("private change invalidated cursor: %v", err)
	}
	all := append(append([]Entry(nil), page1.Entries...), page2.Entries...)
	for _, e := range all {
		if e.Name == ".ssh" || e.Name == ".netrc" || e.Name == "daemon-state" {
			t.Fatalf("listing leaked protected entry %q", e.Name)
		}
	}
	cfgList, err := f.Do(t.Context(), Request{Action: List, Path: ".config"})
	if err != nil {
		t.Fatal(err)
	}
	var sawApp, sawGit bool
	for _, e := range cfgList.Entries {
		switch e.Name {
		case "gh", "gcloud", "memohd", "memoh-cli":
			t.Fatalf(".config listing leaked protected entry %q", e.Name)
		case "app":
			sawApp = true
		case "git":
			sawGit = true
		}
	}
	if !sawApp || !sawGit {
		t.Fatalf("expected app and git ancestors visible in .config, got %+v", cfgList.Entries)
	}
	gitList, err := f.Do(t.Context(), Request{Action: List, Path: ".config/git"})
	if err != nil || len(gitList.Entries) != 0 {
		t.Fatalf(".config/git should hide credentials: (%+v, %v)", gitList.Entries, err)
	}
	codexList, err := f.Do(t.Context(), Request{Action: List, Path: ".codex"})
	if err != nil || len(codexList.Entries) != 1 || codexList.Entries[0].Name != "notes.txt" {
		t.Fatalf(".codex should hide auth.json and show notes.txt: (%+v, %v)", codexList.Entries, err)
	}
}

func TestHomeProtectsFuturePathsAndRejectsPreemption(t *testing.T) {
	fix := setupHomeFixture(t)
	if err := os.MkdirAll(fix.state, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := Open(fix.home, fix.state, "", fix.profile, fix.privateDirs()...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	// None of these exist yet; neither direct creation nor missing noPreempt parent creation may succeed.
	targets := []string{
		".ssh",
		".ssh/id_ed25519",
		".netrc",
		".config/gh",
		".config/memohd",
		".config/memohd/config.json",
		"opt",
		"opt/memoh-bin",
		"opt/memoh-bin/daemon",
		"service-root",
		"service-root/data",
	}
	if runtime.GOOS == "linux" {
		targets = append(targets, ".local", ".local/state", ".local/state/memoh", ".local/state/memoh/credentials", ".local/state/memoh/decoy")
	}
	if runtime.GOOS == "darwin" {
		targets = append(targets,
			"Library/Application Support/memoh",
			"Library/Application Support/memoh/credentials",
			"Library/Application Support/memoh/credentials/decoy",
		)
	}
	for _, rel := range targets {
		for _, req := range []Request{
			{Action: Create, Path: rel, Data: []byte("preempt"), Mode: 0o600},
			{Action: Write, Path: rel, Data: []byte("preempt"), Mode: 0o600},
			{Action: Mkdir, Path: rel, Mode: 0o700},
		} {
			_, opErr := f.Do(t.Context(), req)
			assertNoLeakPermissionError(t, opErr, rel, "preempt")
		}
		if _, statErr := os.Lstat(filepath.Join(fix.home, filepath.FromSlash(rel))); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("future path %s was created: %v", rel, statErr)
		}
	}
}

func TestHomeRejectsInvalidRootsWorkdirsAndReplacement(t *testing.T) {
	fix := setupHomeFixture(t)
	if err := os.MkdirAll(fix.state, 0o700); err != nil {
		t.Fatal(err)
	}
	sysRoot := string(filepath.Separator)
	if runtime.GOOS == "windows" {
		sysRoot = filepath.VolumeName(fix.home) + string(filepath.Separator)
	}
	if _, err := WorkingDirectory(sysRoot); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("WorkingDirectory(%q) = %v, want fs.ErrPermission", sysRoot, err)
	}
	if f, err := Open(sysRoot, fix.state, "", ""); !errors.Is(err, fs.ErrPermission) {
		if f != nil {
			_ = f.Close()
		}
		t.Fatalf("Open(%q) = %v, want fs.ErrPermission", sysRoot, err)
	}
	if err := CheckCredentialBoundary(sysRoot); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("CheckCredentialBoundary(%q) = %v, want fs.ErrPermission", sysRoot, err)
	}

	parent := filepath.Dir(fix.home)
	for _, bad := range []struct {
		state   string
		profile string
		priv    []string
		workdir string
	}{
		{state: fix.home},
		{state: parent},
		{state: fix.state, profile: fix.home},
		{state: fix.state, priv: []string{fix.home}},
		{state: fix.state, priv: []string{parent}},
		{state: fix.state, workdir: fix.state},
		{state: fix.state, workdir: filepath.Join(fix.home, ".ssh")},
	} {
		if strings.HasSuffix(bad.workdir, ".ssh") {
			if err := os.MkdirAll(bad.workdir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		f, err := Open(fix.home, bad.state, bad.workdir, bad.profile, bad.priv...)
		if f != nil {
			_ = f.Close()
		}
		if !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("Open(%+v) = %v, want fs.ErrPermission", bad, err)
		}
	}

	// Root identity replacement must fail closed on platforms that permit renaming an open directory.
	if runtime.GOOS != "windows" {
		f, err := Open(fix.home, fix.state, "", fix.profile, fix.privateDirs()...)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		backup := fix.home + "-moved"
		if err = os.Rename(fix.home, backup); err != nil {
			t.Fatal(err)
		}
		if err = os.Mkdir(fix.home, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.RemoveAll(fix.home)
			_ = os.Rename(backup, fix.home)
		})
		if _, err = f.Base(); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("Base after home replacement = %v, want fs.ErrPermission", err)
		}
		if _, err = f.Do(t.Context(), Request{Action: Read, Path: "plain.txt"}); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("Do after home replacement = %v, want fs.ErrPermission", err)
		}
	}
}

func TestCheckPrivateDirBoundary(t *testing.T) {
	fix := setupHomeFixture(t)
	cfgDir := filepath.Join(fix.home, ".config")
	futureCliCfg := filepath.Join(cfgDir, "memoh")
	ordinary := filepath.Join(fix.home, "ordinary")
	existingPriv := filepath.Join(fix.home, "existing-private")
	for _, dir := range []string{cfgDir, ordinary, existingPriv} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	sysRoot := string(filepath.Separator)
	if runtime.GOOS == "windows" {
		sysRoot = filepath.VolumeName(fix.home) + string(filepath.Separator)
	}

	if err := CheckPrivateDirBoundary("", futureCliCfg); err != nil {
		t.Fatalf("CheckPrivateDirBoundary(\"\") = %v, want nil", err)
	}
	if err := CheckPrivateDirBoundary(cfgDir, futureCliCfg); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("CheckPrivateDirBoundary(.config, future memoh) = %v, want fs.ErrPermission", err)
	}
	if err := CheckPrivateDirBoundary(cfgDir, filepath.Join(cfgDir, "nested", "service")); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("CheckPrivateDirBoundary(.config, future nested service) = %v, want fs.ErrPermission", err)
	}
	if err := CheckPrivateDirBoundary(existingPriv, existingPriv); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("CheckPrivateDirBoundary(existing private dir) = %v, want fs.ErrPermission", err)
	}
	if err := CheckPrivateDirBoundary(fix.home, futureCliCfg, fix.installDir, fix.serviceDir); err != nil {
		t.Fatalf("CheckPrivateDirBoundary(home, strict subdirs) = %v, want nil", err)
	}
	if err := CheckPrivateDirBoundary(fix.home, fix.home); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("CheckPrivateDirBoundary(home, home) = %v, want fs.ErrPermission", err)
	}
	if err := CheckPrivateDirBoundary(fix.home, filepath.Dir(fix.home)); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("CheckPrivateDirBoundary(home, home parent) = %v, want fs.ErrPermission", err)
	}
	if err := CheckPrivateDirBoundary(ordinary, futureCliCfg, fix.installDir); err != nil {
		t.Fatalf("CheckPrivateDirBoundary(ordinary, disjoint private dirs) = %v, want nil", err)
	}
	if err := CheckPrivateDirBoundary(sysRoot, futureCliCfg); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("CheckPrivateDirBoundary(system root) = %v, want fs.ErrPermission", err)
	}
	if err := CheckPrivateDirBoundary(filepath.Join(fix.home, "missing-root"), futureCliCfg); err == nil {
		t.Fatal("CheckPrivateDirBoundary(missing root) = nil, want error")
	}
}

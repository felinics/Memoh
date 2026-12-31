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

func TestUserContextReadOnlyAndBoundaryEnforcement(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	home := filepath.Join(root, "home")
	state := filepath.Join(root, "state")
	profile := filepath.Join(root, "cfg", "config.json")
	for _, dir := range []string{
		project,
		state,
		filepath.Dir(profile),
		filepath.Join(home, ".agents", "skills", "deploy"),
		filepath.Join(home, ".agents", "skills", ".secret"),
		filepath.Join(home, ".memoh"),
		filepath.Join(home, ".codex", "skills", "lint"),
		filepath.Join(home, ".ssh"),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p, content string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(home, ".agents", "AGENTS.md"), "global rules")
	write(filepath.Join(home, ".agents", "secret.txt"), "top secret")
	write(filepath.Join(home, ".agents", "skills", "deploy", "SKILL.md"), "---\ndescription: deploy\n---\n")
	write(filepath.Join(home, ".agents", "skills", ".secret", "SKILL.md"), "---\ndescription: hidden\n---\n")
	write(filepath.Join(home, ".memoh", "AGENTS.override.md"), "override rules")
	write(filepath.Join(home, ".codex", "skills", "lint", "SKILL.md"), "---\ndescription: lint\n---\n")
	write(filepath.Join(home, ".ssh", "id_rsa"), "private key")

	files, err := Open(project, state, project, profile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = files.Close() }()
	files.homeDir = func() (string, error) { return home, nil }

	res, err := files.Do(t.Context(), Request{Action: Read, Directories: []string{"."}, Path: "~/.agents/AGENTS.md", Limit: 1024})
	if err != nil || string(res.Data) != "global rules" {
		t.Fatalf("read ~/.agents/AGENTS.md = (%q, %v), want global rules", string(res.Data), err)
	}
	res, err = files.Do(t.Context(), Request{Action: Read, Directories: []string{"."}, Path: "~/.memoh/AGENTS.override.md", Limit: 1024})
	if err != nil || string(res.Data) != "override rules" {
		t.Fatalf("read ~/.memoh/AGENTS.override.md = (%q, %v), want override rules", string(res.Data), err)
	}
	listRes, err := files.Do(t.Context(), Request{Action: List, Directories: []string{"."}, Path: "~/.codex/skills"})
	if err != nil || len(listRes.Entries) != 1 || listRes.Entries[0].Name != "lint" {
		t.Fatalf("list ~/.codex/skills = (%+v, %v), want [lint]", listRes.Entries, err)
	}
	skillRes, err := files.Do(t.Context(), Request{Action: Read, Directories: []string{"."}, Path: "~/.agents/skills/deploy/SKILL.md", Limit: 1024})
	if err != nil || string(skillRes.Data) == "" {
		t.Fatalf("read global skill = (%q, %v)", string(skillRes.Data), err)
	}

	denied := []Request{
		{Action: Read, Path: "~/.agents/secret.txt", Limit: 1024},
		{Action: Read, Path: "~/.ssh/id_rsa", Limit: 1024},
		{Action: Stat, Path: "~/.ssh"},
		{Action: Read, Path: "~/.agents/../.ssh/id_rsa", Limit: 1024},
		{Action: Read, Path: "~/.agents/skills/.secret/SKILL.md", Limit: 1024},
		{Action: Write, Path: "~/.agents/AGENTS.md", Data: []byte("hijack"), Mode: 0o600},
		{Action: Remove, Path: "~/.agents/AGENTS.md"},
		{Action: Read, Path: "~/.agents/AGENTS.md", Limit: maxUserInstructionRead + 1},
		{Action: Read, Path: "~/.agents/skills/deploy/SKILL.md", Limit: maxUserSkillRead + 1},
	}
	for _, req := range denied {
		if _, err := files.Do(t.Context(), req); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("request %+v err = %v, want fs.ErrPermission", req, err)
		}
	}

	// State or profile overlapping a user context root must be refused.
	files.state = filepath.Join(home, ".memoh")
	if _, err := files.Do(t.Context(), Request{Action: Stat, Path: "~/.memoh"}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("state-overlapping user root err = %v, want fs.ErrPermission", err)
	}
	files.state = state
	files.profile = filepath.Join(home, ".memoh", "config.json")
	if _, err := files.Do(t.Context(), Request{Action: Stat, Path: "~/.memoh"}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("profile-overlapping user root err = %v, want fs.ErrPermission", err)
	}
	files.profile = profile

	if runtime.GOOS != "windows" {
		escapeLink := filepath.Join(home, ".agents", "AGENTS.override.md")
		if err := os.Symlink(filepath.Join(home, ".ssh", "id_rsa"), escapeLink); err != nil {
			t.Fatal(err)
		}
		if _, err := files.Do(t.Context(), Request{Action: Read, Path: "~/.agents/AGENTS.override.md", Limit: 1024}); err == nil {
			t.Fatal("symlink escaping user context root must be refused")
		}
	}
}

func TestUserContextWhenHomeIsFileRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	} else {
		t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	}
	state := filepath.Join(home, "daemon-state")
	profile := filepath.Join(home, ".config", "memohd", "config.json")
	extraPrivate := filepath.Join(home, ".memoh", "service")
	for _, dir := range []string{
		state,
		filepath.Dir(profile),
		extraPrivate,
		filepath.Join(home, ".agents", "skills", "deploy"),
		filepath.Join(home, ".codex", "skills", "lint"),
		filepath.Join(home, ".ssh"),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p, content string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(home, ".agents", "AGENTS.md"), "global rules")
	write(filepath.Join(home, ".codex", "AGENTS.md"), "codex rules")
	write(filepath.Join(home, ".codex", "auth.json"), "codex-secret")
	write(filepath.Join(home, ".codex", "skills", "lint", "SKILL.md"), "lint skill")
	write(filepath.Join(home, ".ssh", "id_rsa"), "ssh-secret")
	write(filepath.Join(home, "README.md"), "project readme")

	files, err := Open(home, state, home, profile, extraPrivate)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = files.Close() }()

	if res, readErr := files.Do(t.Context(), Request{Action: Read, Path: "~/.agents/AGENTS.md", Limit: 1024}); readErr != nil || string(res.Data) != "global rules" {
		t.Fatalf("read ~/.agents/AGENTS.md = (%q, %v)", res.Data, readErr)
	}
	if res, readErr := files.Do(t.Context(), Request{Action: Read, Path: "~/.codex/AGENTS.md", Limit: 1024}); readErr != nil || string(res.Data) != "codex rules" {
		t.Fatalf("read ~/.codex/AGENTS.md = (%q, %v)", res.Data, readErr)
	}
	if res, listErr := files.Do(t.Context(), Request{Action: List, Path: "~/.codex/skills"}); listErr != nil || len(res.Entries) != 1 || res.Entries[0].Name != "lint" {
		t.Fatalf("list ~/.codex/skills = (%+v, %v)", res.Entries, listErr)
	}
	if res, readErr := files.Do(t.Context(), Request{Action: Read, Path: "README.md"}); readErr != nil || string(res.Data) != "project readme" {
		t.Fatalf("read README.md = (%q, %v)", res.Data, readErr)
	}

	for _, req := range []Request{
		{Action: Stat, Path: "~/.memoh"},
		{Action: Stat, Path: "~/.ssh"},
		{Action: Read, Path: "~/.ssh/id_rsa", Limit: 1024},
		{Action: Read, Path: "~/.codex/auth.json", Limit: 1024},
		{Action: Read, Path: "~/.agents/../.ssh/id_rsa", Limit: 1024},
		{Action: Read, Path: ".codex/auth.json"},
		{Action: Read, Path: ".ssh/id_rsa"},
	} {
		if _, opErr := files.Do(t.Context(), req); !errors.Is(opErr, fs.ErrPermission) {
			t.Fatalf("request %+v = %v, want fs.ErrPermission", req, opErr)
		}
	}
	if runtime.GOOS != "windows" {
		escapeLink := filepath.Join(home, ".agents", "AGENTS.override.md")
		if err = os.Symlink(filepath.Join(home, ".ssh", "id_rsa"), escapeLink); err != nil {
			t.Fatal(err)
		}
		if _, err = files.Do(t.Context(), Request{Action: Read, Path: "~/.agents/AGENTS.override.md", Limit: 1024}); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("symlink escaping ~/.agents to ~/.ssh = %v, want fs.ErrPermission", err)
		}
	}
}

func TestUserContextRejectsDarwinCredentialSymlinks(t *testing.T) {
	if runtime.GOOS != "darwin" {
		return
	}
	const secret = "darwin-cred-secret-never-leak"
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	profile := filepath.Join(home, "Library", "Application Support", "memohd", "config.json")
	credDir := filepath.Join(home, "Library", "Application Support", "memoh", "credentials")
	credFile := filepath.Join(credDir, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	writeFixtureFile(t, credFile, secret)
	for _, dir := range []string{
		filepath.Join(home, ".agents", "skills", "cred-file"),
		filepath.Dir(profile),
	} {
		if err = os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.Symlink(credDir, filepath.Join(home, ".codex")); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(credDir, filepath.Join(home, ".agents", "skills", "cred-dir")); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(credFile, filepath.Join(home, ".agents", "skills", "cred-file", "SKILL.md")); err != nil {
		t.Fatal(err)
	}

	homeFiles, err := Open(home, state, home, profile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = homeFiles.Close() }()
	reqs := []Request{
		{Action: Stat, Path: "~/.codex"},
		{Action: List, Path: "~/.codex/skills"},
		{Action: Read, Path: "~/.codex/AGENTS.md", Limit: 1024},
		{Action: List, Path: "~/.agents/skills/cred-dir"},
		{Action: Read, Path: "~/.agents/skills/cred-file/SKILL.md", Limit: 1024},
	}
	for _, req := range reqs {
		_, opErr := homeFiles.Do(t.Context(), req)
		assertNoLeakPermissionError(t, opErr, credDir, secret)
	}

	projFiles, err := Open(project, state, project, profile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = projFiles.Close() }()
	projFiles.homeDir = func() (string, error) { return home, nil }
	for _, req := range reqs[:3] {
		_, opErr := projFiles.Do(t.Context(), req)
		assertNoLeakPermissionError(t, opErr, credDir, secret)
	}
	for _, req := range reqs[3:] {
		_, opErr := projFiles.Do(t.Context(), req)
		if opErr == nil || strings.Contains(opErr.Error(), secret) {
			t.Fatalf("project user context allowed or leaked credential symlink %+v: %v", req, opErr)
		}
	}
}

package filesystem

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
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

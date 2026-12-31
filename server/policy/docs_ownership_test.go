package policy_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const (
	uiPath = "packages/ui"
	uiURL  = "https://github.com/felinics/ui.git"
)

// Require one ordinary cached entry, not an unmerged, skipped or assumed file.
var stageZero = regexp.MustCompile(`^H (100644|160000) ([0-9a-f]{40}) 0\t([^\x00]+)\x00$`)

type docsRepo struct {
	dir   string
	index string
}

type uiDocs struct {
	repo docsRepo
	pin  string
}

// Use raw Git objects, never checkout filters, replacement refs or lazy fetches.
// Only the superproject may inherit an index selected by a commit hook.
func (r docsRepo) command(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "--literal-pathspecs", "-c", "core.fsmonitor=false")
	cmd.Args = append(cmd.Args, args...)
	cmd.Dir = r.dir
	cmd.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL="}
	if r.index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+r.index)
	}
	return cmd
}

func (r docsRepo) git(t *testing.T, args ...string) string {
	t.Helper()
	out, err := r.command(t, args...).Output()
	if err != nil {
		return ""
	}
	return string(out)
}

func (r docsRepo) staged(t *testing.T, name, mode string) string {
	t.Helper()
	entry := stageZero.FindStringSubmatch(r.git(t, "ls-files", "--stage", "-v", "-z", "--", name))
	if entry == nil || entry[1] != mode || entry[3] != name {
		return ""
	}
	return entry[2]
}

func (r docsRepo) mapped(t *testing.T, name, target string) bool {
	t.Helper()
	blob := r.staged(t, name, "100644")
	info, err := os.Lstat(filepath.Join(r.dir, name))
	if err != nil || !info.Mode().IsRegular() || blob == "" || r.git(t, "hash-object", "--no-filters", "--", name) != blob+"\n" {
		return false
	}
	want := "submodule.ui.path\n" + target + "\x00submodule.ui.url\n" + uiURL + "\x00"
	mapping := r.git(t, "config", "--no-includes", "--blob="+blob, "--null", "--list")
	return mapping == want || mapping == want+"submodule.ui.branch\nmain\x00"
}

// The host may have an inline HEAD during migration, or no HEAD in a fresh
// export. Require the indexed gitlink and a separate checkout at its exact pin.
func pinnedUIDocs(t *testing.T, root *os.Root) uiDocs {
	t.Helper()
	dir, err := filepath.Abs(root.Name())
	if err != nil {
		return uiDocs{}
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return uiDocs{}
	}
	host := docsRepo{dir: dir, index: os.Getenv("GIT_INDEX_FILE")}
	prefix := ""
	if host.git(t, "rev-parse", "--show-toplevel") != dir+"\n" {
		host.dir = filepath.Dir(dir)
		prefix = "oss/"
		if _, statErr := root.Lstat(".git"); !os.IsNotExist(statErr) || filepath.Base(dir) != "oss" ||
			host.git(t, "rev-parse", "--show-toplevel") != host.dir+"\n" || !host.mapped(t, "oss/.gitmodules", uiPath) {
			return uiDocs{}
		}
	}
	pin := host.staged(t, prefix+uiPath, "160000")
	if pin == "" || !host.mapped(t, ".gitmodules", prefix+uiPath) ||
		host.git(t, "config", "--local", "--no-includes", "--null", "--get-all", "submodule.ui.url") != uiURL+"\x00" {
		return uiDocs{}
	}
	gitFile, err := root.Lstat(uiPath + "/.git")
	if err != nil || !gitFile.Mode().IsRegular() {
		return uiDocs{}
	}
	ui := docsRepo{dir: filepath.Join(dir, uiPath)}
	gitDir := strings.TrimSuffix(host.git(t, "rev-parse", "--absolute-git-dir"), "\n")
	want := ui.dir + "\n" + filepath.Join(gitDir, "modules", "ui") + "\n" + pin + "\n"
	if gitDir == "" || ui.git(t, "rev-parse", "--show-toplevel", "--absolute-git-dir", "--verify", "HEAD^{commit}") != want ||
		ui.git(t, "config", "--local", "--no-includes", "--null", "--get-all", "remote.origin.url") != uiURL+"\x00" {
		return uiDocs{}
	}
	return uiDocs{repo: ui, pin: pin}
}

// Only bytes present at this exact path in both the pin and the UI index
// belong to the dependency. Local and untracked documentation stays in scope.
func (ui uiDocs) owns(t *testing.T, rel string, data []byte) bool {
	t.Helper()
	name, ok := strings.CutPrefix(rel, uiPath+"/")
	if !ok || ui.pin == "" || len(data) == 0 {
		return false
	}
	blob := ui.repo.staged(t, name, "100644")
	return blob != "" && ui.repo.git(t, "ls-tree", "-z", ui.pin, "--", name) == "100644 blob "+blob+"\t"+name+"\x00" &&
		ui.repo.git(t, "cat-file", "blob", blob) == string(data)
}

// The fixture creates its own objects and gitlink without fetching anything.
func TestDocsUIOwnership(t *testing.T) {
	t.Setenv("GIT_INDEX_FILE", "")
	const (
		doc  = "guide [1].md"
		text = "# \u4e2d\u6587\n"
	)
	for _, scenario := range []string{
		"standalone", "nested", "no-git", "archive", "inline", "fake-gitfile", "wrong-mapping", "wrong-origin", "wrong-pin",
		"dirty-mapping", "conflict", "modified",
		"assume-unchanged", "staged-only", "ignored", "untracked", "host-doc",
	} {
		t.Run(scenario, func(t *testing.T) {
			git := func(dir string, args ...string) string {
				t.Helper()
				out, err := (docsRepo{dir: dir}).command(t, args...).CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v: %s", args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			host := t.TempDir()
			prefix := ""
			if scenario == "nested" {
				prefix = "oss/"
			}
			dir := filepath.Join(host, prefix)
			ui := filepath.Join(dir, uiPath)
			mapping := func(prefix string) string {
				return "[submodule \"ui\"]\npath = " + prefix + uiPath + "\nurl = " + uiURL + "\n"
			}
			writeFixtureFile(t, dir, ".gitmodules", mapping(""))
			writeFixtureFile(t, host, ".gitmodules", mapping(prefix))
			writeFixtureFile(t, ui, doc, text)
			if scenario == "archive" {
				assertDocsOwnership(t, dir, uiPath+"/"+doc)
				return
			}
			git(host, "init", "--template=")
			git(host, "add", ".gitmodules", prefix+".gitmodules")
			git(host, "config", "submodule.ui.url", uiURL)
			want := uiPath + "/" + doc
			if scenario == "inline" {
				git(host, "add", uiPath)
			} else {
				if err := os.MkdirAll(filepath.Join(host, ".git/modules"), 0o750); err != nil {
					t.Fatal(err)
				}
				git(ui, "init", "--template=", "--separate-git-dir="+filepath.Join(host, ".git/modules/ui"))
				git(ui, "config", "remote.origin.url", uiURL)
				git(ui, "add", doc)
				git(ui, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "docs: fixture")
				pin := git(ui, "rev-parse", "HEAD")
				if scenario == "wrong-pin" {
					pin = strings.Repeat("1", 40)
				}
				if scenario == "conflict" {
					cmd := (docsRepo{dir: host}).command(t, "update-index", "--index-info")
					cmd.Stdin = strings.NewReader("160000 " + pin + " 2\t" + uiPath + "\n")
					if err := cmd.Run(); err != nil {
						t.Fatal(err)
					}
				} else {
					git(host, "update-index", "--add", "--cacheinfo", "160000,"+pin+","+prefix+uiPath)
				}
			}
			switch scenario {
			case "standalone", "nested":
				want = ""
			case "no-git":
				t.Setenv("PATH", t.TempDir())
			case "fake-gitfile":
				writeFixtureFile(t, ui, ".git", "gitdir: ../../.git\n")
			case "wrong-mapping", "dirty-mapping":
				writeFixtureFile(t, host, ".gitmodules", mapping("other/"))
				if scenario == "wrong-mapping" {
					git(host, "add", ".gitmodules")
				}
			case "wrong-origin":
				git(ui, "config", "remote.origin.url", "https://example.invalid/ui.git")
			case "modified", "assume-unchanged":
				if scenario == "assume-unchanged" {
					git(ui, "update-index", "--assume-unchanged", doc)
				}
				writeFixtureFile(t, ui, doc, text+"local")
			case "staged-only":
				writeFixtureFile(t, ui, doc, "staged")
				git(ui, "add", doc)
				writeFixtureFile(t, ui, doc, text)
			case "ignored", "untracked":
				if scenario == "ignored" {
					writeFixtureFile(t, ui, ".gitignore", "local.md\n")
				}
				writeFixtureFile(t, ui, "local.md", text)
				want = uiPath + "/local.md"
			case "host-doc":
				writeFixtureFile(t, dir, "local.md", text)
				want = "local.md"
			}
			assertDocsOwnership(t, dir, want)
		})
	}
}

func assertDocsOwnership(t *testing.T, dir, want string) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	got := checkOSSDocsEnglishOnly(t, root)
	if want == "" && len(got) == 0 {
		return
	}
	if len(got) != 1 || got[0].file != want || got[0].line != 1 {
		t.Fatalf("expected violation for %q, got %+v", want, got)
	}
}

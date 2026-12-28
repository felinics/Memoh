//go:build linux || darwin

package service

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const fakeManager = `#!/bin/sh
set -eu
cd "$HOME"
test "$1 $2 $3" = '--user --no-pager --no-ask-password'
shift 3
printf '%s\n' "$*" >> calls
case "$1" in
  show)
    test "$3" = memoh-client.service
    if test -f swap-provider; then mv swap-provider provider; fi
    if test -e missing-state; then
      cat missing-state
    elif test -e foreign; then
      printf 'LoadState=loaded\nFragmentPath=/other/service\n'
    elif test -f systemd/user/memoh-client.service; then
      printf 'LoadState=loaded\nFragmentPath=%s/systemd/user/memoh-client.service\nNeedDaemonReload=no\n' "$HOME"
      if test -f enabled; then printf 'ActiveState=active\nUnitFileState=enabled\n'; else printf 'ActiveState=inactive\nUnitFileState=disabled\n'; fi
      if test -f wrong-pid; then printf 'MainPID=0\n'; else printf 'MainPID=%s\n' "$PPID"; fi
      if test -f override; then printf 'DropInPaths=/other/override.conf\n'; fi
    else
      printf 'LoadState=not-found\nActiveState=inactive\nMainPID=0\n'
    fi ;;
  daemon-reload) ;;
  enable) test "$*" = 'enable --now memoh-client.service'; : > enabled ;;
  disable) test "$*" = 'disable --now memoh-client.service'; test ! -e fail; rm enabled ;;
  *) exit 1 ;;
esac
`

func writeFixture(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o700); err != nil { //nolint:gosec // G306: only the fixture owner may execute the simulated programs.
		t.Fatal(err)
	}
}

func fixture(t *testing.T) (manager, []string, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root = filepath.Join(root, "install")
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	m := manager{
		home:      root,
		launcher:  filepath.Join(root, "bin/memoh-client"),
		unit:      filepath.Join(root, "systemd/user", unitName),
		systemctl: filepath.Join(root, "systemctl"),
		env:       []string{"HOME=" + root, "PATH=/usr/bin:/bin"},
	}
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	provider := filepath.Join(root, "provider")
	writeFixture(t, m.launcher, "#!/bin/sh\nexit 1\n")
	writeFixture(t, m.systemctl, fakeManager)
	writeFixture(t, provider, `#!/bin/sh
test "$#" = 0 && test -p /dev/stdout || exit 1
printf 'fixture\n'
`)
	return m, []string{providerFlag, provider, serverFlag, "https://example.invalid", workspaceFlag, "wks_demo", "--workdir", project}, root
}

func TestUserServiceLifecycle(t *testing.T) {
	m, args, root := fixture(t)
	ctx := t.Context()
	var out bytes.Buffer
	if m.run(ctx, status, nil, &out) == nil {
		t.Fatal("missing service reported as running")
	}
	for range 2 {
		if err := m.run(ctx, register, args, &out); err != nil {
			t.Fatal(err)
		}
	}
	unit, err := os.ReadFile(m.unit)
	if err != nil || !strings.Contains(string(unit), "ExecStart="+m.launcher+" daemon __service-run "+strings.Join(args, " ")) {
		t.Fatalf("unexpected unit: %s (%v)", unit, err)
	}
	if err = m.run(ctx, status, nil, &out); err != nil || !strings.Contains(out.String(), ": active (enabled)") {
		t.Fatalf("unexpected status: %s (%v)", &out, err)
	}
	changed := slices.Clone(args)
	changed[3] = "https://different.invalid"
	if m.run(ctx, register, changed, &out) == nil || m.run(ctx, serviceRun, changed, &out) == nil {
		t.Fatal("replaced an existing service's destination")
	}
	if err = os.Remove(args[1]); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = m.run(ctx, unregister, nil, &out); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = os.Lstat(m.unit); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unit was not removed")
	}
	calls, err := os.ReadFile(filepath.Join(root, "calls"))
	if err != nil || bytes.Count(calls, []byte("enable --now")) != 1 || bytes.Count(calls, []byte("disable --now")) != 1 {
		t.Fatalf("unexpected manager calls: %s (%v)", calls, err)
	}
}

func TestOnlyRegisteredMainProcessCanPassProviderPipe(t *testing.T) {
	m, args, root := fixture(t)
	ctx := t.Context()
	calls := 0
	m.replace = func(path string, input *os.File, argv, env []string) error {
		calls++
		original, err := os.Stat(m.launcher)
		if err != nil {
			t.Fatal(err)
		}
		// The pathname changes after the last validation, at the exec boundary.
		if err = os.Rename(m.launcher, m.launcher+".old"); err != nil {
			t.Fatal(err)
		}
		writeFixture(t, m.launcher, "#!/bin/sh\nexit 34\n")
		actual, err := os.Stat(path)
		if err != nil || path == m.launcher || !os.SameFile(original, actual) {
			t.Fatal("expected the launcher's open file, not its replaceable name")
		}
		if err = os.Rename(m.launcher+".old", m.launcher); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(argv, append([]string{m.launcher, "daemon", "run"}, args[2:]...)) || !slices.Equal(env, m.env) {
			t.Fatal("unexpected launcher arguments or environment")
		}
		info, err := input.Stat()
		if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
			t.Fatal("expected a pipe")
		}
		data, err := io.ReadAll(input)
		if err != nil || string(data) != "fixture\n" {
			t.Fatal("provider output not passed intact")
		}
		return nil
	}
	if m.run(ctx, serviceRun, args, io.Discard) == nil {
		t.Fatal("started without a unit")
	}
	if err := m.run(ctx, register, args, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := m.run(ctx, serviceRun, args, io.Discard); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, args[1], "#!/bin/sh\nprintf 'fixture\\n'\nexit 1\n")
	if err := m.run(ctx, serviceRun, args, io.Discard); !errors.Is(err, errProvider) {
		t.Fatal("accepted a failed credential provider")
	}
	writeFixture(t, filepath.Join(root, "wrong-pid"), "")
	if err := m.run(ctx, serviceRun, args, io.Discard); !errors.Is(err, errUnit) || calls != 1 {
		t.Fatal("accepted an unrelated caller")
	}
}

func TestUserServiceRefusesUnsafeInputBeforeWriting(t *testing.T) {
	m, args, root := fixture(t)
	ctx := t.Context()
	for _, bad := range [][]string{
		args[2:], append([]string{providerFlag, "provider"}, args[2:]...),
		append([]string{providerFlag, args[1] + " --flag"}, args[2:]...),
		append([]string{providerFlag, root + "/missing"}, args[2:]...),
		append(slices.Clone(args), "--token", "mc_wk_dummy"),
		append(slices.Clone(args), "--state-dir=/tmp/mc_wk_dummy"),
		append(slices.Clone(args), "--launcher", m.launcher),
		append(slices.Clone(args), serverFlag, "https://duplicate.invalid"),
		append(slices.Clone(args), "--file-root=/tmp/x\nExecStart=/other"),
		append(slices.Clone(args), "--file-root=/tmp/%h"),
		append(slices.Clone(args), "--file-root=/tmp/${HOME}"),
		{providerFlag, args[1], "--server=https://user@example.invalid", "--workspace=wks_one"},
		{providerFlag, args[1], "--server=https://example.invalid/?key=value", "--workspace=wks_one"},
	} {
		if err := m.run(ctx, register, bad, io.Discard); err == nil || strings.Contains(err.Error(), "mc_wk_dummy") {
			t.Fatal("accepted or disclosed an unsafe option")
		}
	}
	for _, action := range []string{status, unregister} {
		if m.run(ctx, action, args, io.Discard) == nil {
			t.Fatal("accepted extra arguments")
		}
	}
	alias := m
	alias.launcher = filepath.Join(root, "bin/memoh")
	writeFixture(t, alias.launcher, "#!/bin/sh\nexit 1\n")
	if alias.run(ctx, register, args, io.Discard) == nil {
		t.Fatal("registered the tool-only launcher")
	}
	t.Setenv("MEMOHD_TOOL_SOCKET", "")
	if m.run(ctx, register, args, io.Discard) == nil {
		t.Fatal("tool context can manage a service")
	}
	if _, err := os.Stat(filepath.Join(root, "calls")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("called the manager with rejected inputs")
	}
}

func TestRegistrationRejectsUnreadableProvider(t *testing.T) {
	cases := []string{"empty"}
	if os.Geteuid() != 0 {
		cases = append(cases, "execute only")
	}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			m, args, root := fixture(t)
			if name == "empty" {
				writeFixture(t, args[1], "")
			} else if err := os.Chmod(args[1], 0o111); err != nil { //nolint:gosec // G302: reproduce an execute-only provider inside the private fixture.
				t.Fatal(err)
			}
			if err := m.run(t.Context(), register, args, io.Discard); !errors.Is(err, errProvider) {
				t.Fatalf("expected provider rejection, got %v", err)
			}
			for _, path := range []string{m.unit, filepath.Join(root, "calls")} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected no registration side effects at %s, got %v", path, err)
				}
			}
		})
	}
}

func TestUserServicePreservesForeignAndFailedUnits(t *testing.T) {
	for _, conflict := range []string{"foreign", "override", "edited", "symlink", "fail"} {
		t.Run(conflict, func(t *testing.T) {
			m, args, root := fixture(t)
			ctx := t.Context()
			if err := m.run(ctx, register, args, io.Discard); err != nil {
				t.Fatal(err)
			}
			switch conflict {
			case "edited":
				writeFixture(t, m.unit, "[Service]\nExecStart=/other\n")
			case "symlink":
				if err := os.Rename(m.unit, m.unit+".other"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(m.unit+".other", m.unit); err != nil {
					t.Fatal(err)
				}
			default:
				writeFixture(t, filepath.Join(root, conflict), "")
			}
			if m.run(ctx, unregister, nil, io.Discard) == nil {
				t.Fatal("reported a successful removal")
			}
			for _, path := range []string{m.unit, filepath.Join(root, "enabled")} {
				if _, err := os.Lstat(path); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestUnregisterChecksMissingUnitWithManager(t *testing.T) {
	m, args, root := fixture(t)
	ctx := t.Context()
	if err := m.run(ctx, register, args, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(m.unit); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{
		"LoadState=loaded\nActiveState=active\nMainPID=123\n",
		"LoadState=not-found\nActiveState=active\nMainPID=0\n",
		"LoadState=not-found\nActiveState=inactive\nMainPID=123\n",
		"LoadState=not-found\n",
	} {
		writeFixture(t, filepath.Join(root, "missing-state"), state)
		if err := m.run(ctx, unregister, nil, io.Discard); !errors.Is(err, errUnit) {
			t.Fatal("reported an unverified service as removed")
		}
	}
	calls, err := os.ReadFile(filepath.Join(root, "calls"))
	if err != nil || bytes.Contains(calls, []byte("disable")) || bytes.Contains(calls, []byte("stop")) {
		t.Fatal("modified a service without a local unit")
	}
	writeFixture(t, m.systemctl, "#!/bin/sh\nexit 1\n")
	if err := m.run(ctx, unregister, nil, io.Discard); !errors.Is(err, errManager) {
		t.Fatal("manager failure reported as successful removal")
	}
}

func TestServiceRejectsProjectProvider(t *testing.T) {
	for _, name := range []string{"workdir", "file-root", "directory alias", "hard link", "default home"} {
		t.Run(name, func(t *testing.T) {
			m, args, root := fixture(t)
			project := args[7]
			provider := filepath.Join(project, "provider")
			writeFixture(t, provider, "#!/bin/sh\n: > \"$HOME/ran\"\nexit 1\n")
			args[1] = provider
			switch name {
			case "file-root":
				args[6] = "--file-root"
			case "directory alias":
				args[7] = filepath.Join(root, "alias")
				if err := os.Symlink(project, args[7]); err != nil {
					t.Fatal(err)
				}
			case "hard link":
				args[1] = filepath.Join(root, "alias")
				if err := os.Link(provider, args[1]); err != nil {
					t.Fatal(err)
				}
			case "default home":
				m.home, args = project, args[:6]
			}
			if err := m.run(t.Context(), register, args, io.Discard); !errors.Is(err, errProvider) {
				t.Fatal("registered a project-controlled provider")
			}
			// Simulate a unit that predates the project boundary check.
			r, ok := parse(args)
			if !ok || m.create(t.Context(), r.text(m.launcher)) != nil {
				t.Fatal("could not stage the unit")
			}
			if err := m.run(t.Context(), serviceRun, args, io.Discard); !errors.Is(err, errProvider) {
				t.Fatal("started a project-controlled provider")
			}
			if _, err := os.Stat(filepath.Join(root, "ran")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("executed the rejected provider")
			}
		})
	}
}

func TestServiceRechecksFilesAfterWaiting(t *testing.T) {
	for _, change := range []struct{ name, command string }{
		{"launcher replacement", "mv other bin/memoh-client"},
		{"launcher edit", "printf '#!/bin/sh\nexit 2\n' > bin/memoh-client"},
		{"provider replacement", "mv other provider"},
		{"project alias", "mv project saved && ln -s . project"},
		{"unit replacement", ": > systemd/user/memoh-client.service"},
		{"main process lost", ": > wrong-pid"},
		{"before provider starts", ": > ran"},
	} {
		t.Run(change.name, func(t *testing.T) {
			m, args, root := fixture(t)
			m.replace = func(string, *os.File, []string, []string) error {
				t.Fatal("passed the credential pipe after an unsafe change")
				return nil
			}
			writeFixture(t, args[1], "#!/bin/sh\nset -eu\ncd \"$HOME\"\nprintf 'fixture-only\\n'\n"+change.command+"\n: > changed\n")
			if err := m.run(t.Context(), register, args, io.Discard); err != nil {
				t.Fatal(err)
			}
			before := change.name == "before provider starts"
			if before {
				writeFixture(t, filepath.Join(root, "swap-provider"), "#!/bin/sh\n: > \"$HOME/ran\"\n")
			} else {
				// Identical launcher contents must not hide an inode change.
				writeFixture(t, filepath.Join(root, "other"), "#!/bin/sh\nexit 1\n")
			}
			err := m.run(t.Context(), serviceRun, args, io.Discard)
			if err == nil || strings.Contains(err.Error(), "fixture-only") {
				t.Fatal("expected a safe, non-disclosing refusal")
			}
			if before {
				if _, err := os.Stat(filepath.Join(root, "ran")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("ran a provider replaced while checking the unit")
				}
			} else if _, err := os.Stat(filepath.Join(root, "changed")); err != nil {
				t.Fatal("fixture did not change the installation during the wait")
			}
		})
	}
}

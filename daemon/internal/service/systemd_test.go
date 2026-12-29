//go:build linux || darwin

package service

import (
	"bytes"
	"context"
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
    test "$3" = memohd.service
    if test -e missing-state; then
      cat missing-state
    elif test -e foreign; then
      printf 'LoadState=loaded\nFragmentPath=/other/service\n'
    elif test -f systemd/user/memohd.service; then
      printf 'LoadState=loaded\nFragmentPath=%s/systemd/user/memohd.service\nNeedDaemonReload=no\n' "$HOME"
      if test -f enabled; then printf 'ActiveState=active\nUnitFileState=enabled\n'; else printf 'ActiveState=inactive\nUnitFileState=disabled\n'; fi
      printf 'MainPID=%s\n' "$PPID"
      if test -f override; then printf 'DropInPaths=/other/override.conf\n'; fi
    else
      printf 'LoadState=not-found\nActiveState=inactive\nMainPID=0\n'
    fi ;;
  stop) test "$2" = memohd.service; rm -f enabled ;;
  start|restart) test "$2" = memohd.service; : > enabled ;;
  daemon-reload) ;;
  enable) test "$*" = 'enable --now memohd.service'; : > enabled ;;
  disable) test "$*" = 'disable --now memohd.service'; test ! -e fail; rm enabled ;;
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
		launcher:  filepath.Join(root, "bin/memoh"),
		unit:      filepath.Join(root, "systemd/user", unitName),
		systemctl: filepath.Join(root, "systemctl"),
		env:       []string{"HOME=" + root, "PATH=/usr/bin:/bin"},
	}
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, m.launcher, "#!/bin/sh\nexit 1\n")
	writeFixture(t, m.systemctl, fakeManager)
	return m, []string{serverFlag, "https://example.invalid", workspaceFlag, "wks_01j9bjq7rkf0tbgt3a5c7w2ncd", "--workdir", project}, root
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
	if err != nil || !strings.Contains(string(unit), "ExecStart="+m.launcher+" daemon run "+strings.Join(args, " ")) {
		t.Fatalf("unexpected unit: %s (%v)", unit, err)
	}
	if err = m.run(ctx, status, nil, &out); err != nil || !strings.Contains(out.String(), ": active (enabled)") {
		t.Fatalf("unexpected status: %s (%v)", &out, err)
	}
	changed := slices.Clone(args)
	changed[1] = "https://different.invalid"
	if m.run(ctx, register, changed, &out) == nil {
		t.Fatal("replaced an existing service's destination")
	}
	if err = os.Remove(args[5]); err != nil {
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

func TestUserServiceRefusesUnsafeInputBeforeWriting(t *testing.T) {
	m, args, root := fixture(t)
	ctx := t.Context()
	for _, bad := range [][]string{
		args[2:], args[:4], append(slices.Clone(args), "--file-root", "relative"),
		append(slices.Clone(args), "--state-dir", root+"/state --flag"),
		append(slices.Clone(args), "--state-dir", root+"/mc_enr_dummy"),
		append(slices.Clone(args), "--token", "mc_wk_dummy"),
		append(slices.Clone(args), "--state-dir=/tmp/mc_wk_dummy"),
		append(slices.Clone(args), "--launcher", m.launcher),
		append(slices.Clone(args), serverFlag, "https://duplicate.invalid"),
		append(slices.Clone(args), "--file-root=/tmp/x\nExecStart=/other"),
		append(slices.Clone(args), "--file-root=/tmp/%h"),
		append(slices.Clone(args), "--file-root=/tmp/${HOME}"),
		{"--server=https://user@example.invalid", "--workspace=wks_one", "--workdir", args[5]},
		{"--server=https://example.invalid/?key=value", "--workspace=wks_one", "--workdir", args[5]},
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
	alias.launcher = filepath.Join(root, "bin/other-launcher")
	writeFixture(t, alias.launcher, "#!/bin/sh\nexit 1\n")
	if alias.run(ctx, register, args, io.Discard) == nil {
		t.Fatal("registered the renamed launcher")
	}
	t.Setenv("MEMOHD_TOOL_SOCKET", "")
	if m.run(ctx, register, args, io.Discard) == nil {
		t.Fatal("tool context can manage a service")
	}
	if _, err := os.Stat(filepath.Join(root, "calls")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("called the manager with rejected inputs")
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

func TestServiceRejectsProjectControlledFiles(t *testing.T) {
	for _, name := range []string{"workdir", "file-root", "directory alias", "hard link", "unit directory"} {
		t.Run(name, func(t *testing.T) {
			m, args, root := fixture(t)
			switch name {
			case "workdir":
				args[5] = root
			case "file-root":
				args = append(args, "--file-root", root)
			case "directory alias":
				args[5] = filepath.Join(root, "alias")
				if err := os.Symlink(root, args[5]); err != nil {
					t.Fatal(err)
				}
			case "hard link":
				if err := os.Link(m.launcher, filepath.Join(args[5], "alias")); err != nil {
					t.Fatal(err)
				}
			case "unit directory":
				m.unit = filepath.Join(args[5], unitName)
			}
			if err := m.run(t.Context(), register, args, io.Discard); err == nil {
				t.Fatal("registered an unsafe service")
			}
			if _, err := os.Stat(filepath.Join(root, "calls")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("unsafe service reached systemd")
			}
		})
	}
}

func TestRegistrationRechecksUnitAfterReload(t *testing.T) {
	m, args, _ := fixture(t)
	writeFixture(t, m.systemctl, strings.Replace(fakeManager, "daemon-reload) ;;", "daemon-reload) echo altered > systemd/user/memohd.service ;;", 1))
	if err := m.run(t.Context(), register, args, io.Discard); !errors.Is(err, errUnit) {
		t.Fatal("enabled a unit changed while reloading")
	}
}

func TestUserServiceRemovalPreservesConcurrentReplacement(t *testing.T) {
	m, args, _ := fixture(t)
	if err := m.run(t.Context(), register, args, io.Discard); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, m.systemctl, strings.Replace(fakeManager, "rm enabled", `rm enabled; f=systemd/user/memohd.service; mv "$f" previous; cp -p previous "$f"`, 1))
	if err := m.run(t.Context(), unregister, nil, io.Discard); !errors.Is(err, errUnit) {
		t.Fatal("did not reject replaced unit", err)
	}
	if _, err := os.Lstat(m.unit); err != nil {
		t.Fatal("deleted replacement service", err)
	}
}

func TestRegistrationRejectsImplicitStateInsideProject(t *testing.T) {
	m, args, _ := fixture(t)
	t.Setenv("HOME", args[5])
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(args[5], "config"))
	if err := m.run(t.Context(), register, args, io.Discard); !errors.Is(err, errInvalid) {
		t.Fatal("unsafe default state", err)
	}
}

func (m manager) run(ctx context.Context, action string, args []string, stdout io.Writer) error {
	cmd, err := Parse(action, args)
	if err != nil {
		return err
	}
	return m.execute(ctx, cmd, stdout)
}

func TestRegistrationUsesOneNormalizedTarget(t *testing.T) {
	m, args, _ := fixture(t)
	input := slices.Clone(args)
	input[1] = "HTTPS://EXAMPLE.INVALID:443/"
	cmd, err := Parse(register, input)
	if err != nil {
		t.Fatal(err)
	}
	origin, id, root := cmd.Pairing()
	if origin != args[1] || id != args[3] || root != "" {
		t.Fatal("credential target differs from the canonical registration")
	}
	if err = m.execute(t.Context(), cmd, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err = m.run(t.Context(), register, args, io.Discard); err != nil {
		t.Fatal("equivalent URL changed the installed command", err)
	}
	for _, bad := range []string{"http://localhost.attacker.example:8080", "http://192.168.1.25:8080", "https://0.0.0.0", "https://[::]", "https://example.invalid:0443", "https://127.1", "https://example.invalid/a", "https://user@example.invalid"} {
		input[1] = bad
		if _, e := Parse(register, input); e == nil {
			t.Errorf("accepted %q for autostart", bad)
		}
	}
}

func TestSetupChecksSystemdBeforeRegistration(t *testing.T) {
	m, args, root := fixture(t)
	plan, err := Prepare(args[1], args[5], filepath.Join(root, "state"), true)
	if err != nil {
		t.Fatal(err)
	}
	run := func(cmd Command) error { return m.execute(t.Context(), cmd, io.Discard) }
	if err = run(plan); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Lstat(m.unit); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preflight created a service")
	}
	for _, action := range []string{register, stop, start, restart} {
		cmd := Command{action: stop}
		if action != stop {
			cmd, err = plan.Bind(args[3], action)
			if err != nil {
				t.Fatal(err)
			}
		}
		if err = run(cmd); err != nil {
			t.Fatal(action, err)
		}
		if err = run(plan); !errors.Is(err, errExisting) {
			t.Fatal("existing service accepted for enrollment", err)
		}
	}
}

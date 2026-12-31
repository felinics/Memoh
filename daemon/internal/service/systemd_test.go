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
	return m, []string{serverFlag, "https://example.invalid", workspaceFlag, "wks_01j9bjq7rkf0tbgt3a5c7w2ncd", workdirFlag, project, fileRootFlag, project}, root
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
		args[2:], args[:4], args[:6],
		append(slices.Clone(args[:6]), "--file-root", "relative"),
		append(slices.Clone(args[:6]), "--file-root", filepath.Dir(args[5])),
		append(slices.Clone(args), "--state-dir", root+"/state --flag"),
		append(slices.Clone(args), "--state-dir", root+"/mc_enr_dummy"),
		append(slices.Clone(args), "--token", "mc_wk_dummy"),
		append(slices.Clone(args), "--state-dir=/tmp/mc_wk_dummy"),
		append(slices.Clone(args), "--launcher", m.launcher),
		append(slices.Clone(args), serverFlag, "https://duplicate.invalid"),
		append(slices.Clone(args[:6]), "--file-root=/tmp/x\nExecStart=/other"),
		append(slices.Clone(args[:6]), "--file-root=/tmp/%h"),
		append(slices.Clone(args[:6]), "--file-root=/tmp/${HOME}"),
		{"--server=https://user@example.invalid", "--workspace=wks_one", "--workdir", args[5], "--file-root", args[5]},
		{"--server=https://example.invalid/?key=value", "--workspace=wks_one", "--workdir", args[5], "--file-root", args[5]},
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
				args[5], args[7] = root, root
			case "file-root":
				args[7] = root
			case "directory alias":
				alias := filepath.Join(root, "alias")
				if err := os.Symlink(root, alias); err != nil {
					t.Fatal(err)
				}
				args[5], args[7] = alias, alias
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
	m, args, root := fixture(t)
	// Keep HOME distinct from the project directory so this checks non-HOME
	// rejection across XDG_CONFIG_HOME (Linux) and ~/Library/Application Support (macOS).
	project := filepath.Join(root, "Library")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	args[5], args[7] = project, project
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(project, "config"))
	if err := m.run(t.Context(), register, args, io.Discard); !errors.Is(err, errInvalid) {
		t.Fatal("unsafe default state", err)
	}
}

func homeSystemdFixture(t *testing.T) (manager, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	if err = os.MkdirAll(filepath.Join(home, ".local", "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	m := manager{
		launcher:  filepath.Join(home, ".local", "bin", "memoh"),
		unit:      filepath.Join(home, "systemd/user", unitName),
		systemctl: filepath.Join(home, "systemctl"),
		env:       []string{"HOME=" + home, "PATH=/usr/bin:/bin"},
	}
	writeFixture(t, m.launcher, "#!/bin/sh\nexit 1\n")
	writeFixture(t, m.systemctl, fakeManager)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", "")
	return m, home
}

func TestUserServiceAllowsHomeWorkdirAndFutureState(t *testing.T) {
	t.Run("implicit future config", func(t *testing.T) {
		m, home := homeSystemdFixture(t)
		args := []string{serverFlag, "https://example.invalid", workspaceFlag, "wks_01j9bjq7rkf0tbgt3a5c7w2ncd", workdirFlag, home, fileRootFlag, home}
		cmd, err := Parse(register, args)
		if err != nil {
			t.Fatal(err)
		}
		run := func(action string) error { cmd.action = action; return m.execute(t.Context(), cmd, io.Discard) }
		if err = run(preflight); err != nil {
			t.Fatal(err)
		}
		if _, err = os.Lstat(m.unit); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("preflight created a unit")
		}
		for _, action := range []string{register, start, restart} {
			if err = run(action); err != nil {
				t.Fatal(action, err)
			}
		}
		unit, err := os.ReadFile(m.unit)
		want := "ExecStart=" + m.launcher + " daemon run " + strings.Join(args, " ")
		if err != nil || !strings.Contains(string(unit), want) {
			t.Fatalf("unexpected unit: %s (%v)", unit, err)
		}
	})
	t.Run("explicit future state", func(t *testing.T) {
		m, home := homeSystemdFixture(t)
		stateBase := filepath.Join(home, ".config", "memohd", "service")
		plan, err := Prepare("https://example.invalid", home, stateBase)
		if err != nil {
			t.Fatal(err)
		}
		run := func(cmd Command) error { return m.execute(t.Context(), cmd, io.Discard) }
		if err = run(plan); err != nil {
			t.Fatal(err)
		}
		const id = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
		for _, action := range []string{register, start, restart} {
			cmd, bindErr := plan.Bind(id, action)
			if bindErr != nil {
				t.Fatal(action, bindErr)
			}
			if err = run(cmd); err != nil {
				t.Fatal(action, err)
			}
		}
		want := "ExecStart=" + m.launcher + " daemon run " + strings.Join([]string{
			serverFlag, "https://example.invalid",
			workspaceFlag, id,
			workdirFlag, home,
			fileRootFlag, home,
			stateFlag, filepath.Join(stateBase, id),
		}, " ")
		unit, err := os.ReadFile(m.unit)
		if err != nil || !strings.Contains(string(unit), want) {
			t.Fatalf("unexpected unit: %s (%v)", unit, err)
		}
	})
	t.Run("rejects unsafe home paths", func(t *testing.T) {
		m, home := homeSystemdFixture(t)
		args := []string{serverFlag, "https://example.invalid", workspaceFlag, "wks_01j9bjq7rkf0tbgt3a5c7w2ncd", workdirFlag, home, fileRootFlag, home}
		if _, err := Parse(register, append(slices.Clone(args[:4]), workdirFlag, "/", fileRootFlag, "/")); err == nil {
			t.Fatal("accepted root as workdir")
		}
		if _, err := Parse(register, append(slices.Clone(args[:6]), fileRootFlag, "/")); err == nil {
			t.Fatal("accepted root as file root")
		}
		if err := m.run(t.Context(), register, append(slices.Clone(args), stateFlag, home), io.Discard); !errors.Is(err, errInvalid) {
			t.Fatal("accepted home itself as state dir", err)
		}
		rootUnit := m
		rootUnit.unit = filepath.Join(home, unitName)
		if err := rootUnit.run(t.Context(), register, args, io.Discard); !errors.Is(err, errInvalid) {
			t.Fatal("accepted unit directly in home root", err)
		}
		rootLauncher := m
		rootLauncher.launcher = filepath.Join(home, "memoh")
		writeFixture(t, rootLauncher.launcher, "#!/bin/sh\nexit 1\n")
		if err := rootLauncher.run(t.Context(), register, args, io.Discard); !errors.Is(err, errInvalid) {
			t.Fatal("accepted launcher directly in home root", err)
		}
		if _, err := os.Stat(filepath.Join(home, "calls")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("unsafe registration reached systemd")
		}
	})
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
	if origin != args[1] || id != args[3] || root != args[5] {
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
	plan, err := Prepare(args[1], args[5], filepath.Join(root, "state"))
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

func TestUserServiceDefaultUnitOmitsXDGStateHome(t *testing.T) {
	m, args, root := fixture(t)
	base := filepath.Dir(root)
	t.Setenv("HOME", filepath.Join(base, "user-home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "user-config"))
	t.Setenv("XDG_STATE_HOME", "")
	ctx := t.Context()
	if err := m.run(ctx, register, args, io.Discard); err != nil {
		t.Fatal(err)
	}
	unit, err := os.ReadFile(m.unit)
	want := unitHeader + unitExecPrefix + m.launcher + " daemon run " + strings.Join(args, " ") + unitEnd
	if err != nil || string(unit) != want || strings.Contains(string(unit), "Environment=") {
		t.Fatalf("unexpected default unit: %q (want %q, err=%v)", unit, want, err)
	}
	parsed, valid := parseUnit(string(unit), m.launcher)
	if !valid || parsed.xdgStateHome != "" {
		t.Fatalf("unexpected parsed default unit: valid=%t stateHome=%q", valid, parsed.xdgStateHome)
	}
}

func TestUserServiceCustomXDGStateHome(t *testing.T) {
	const id = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
	for _, tc := range []struct {
		name string
		prep func(t *testing.T) (manager, string, string, string)
	}{
		{
			name: "inside home",
			prep: func(t *testing.T) (manager, string, string, string) {
				t.Helper()
				m, home := homeSystemdFixture(t)
				return m, home, filepath.Join(home, ".config", "memohd", "service"), filepath.Join(home, ".local", "custom-state")
			},
		},
		{
			name: "outside home",
			prep: func(t *testing.T) (manager, string, string, string) {
				t.Helper()
				m, args, root := fixture(t)
				base := filepath.Dir(root)
				t.Setenv("HOME", filepath.Join(base, "user-home"))
				t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "user-config"))
				return m, args[5], filepath.Join(root, "state"), filepath.Join(base, "custom-state")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, workdir, stateBase, custom := tc.prep(t)
			t.Setenv("XDG_STATE_HOME", custom)
			plan, err := Prepare("https://example.invalid", workdir, stateBase)
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			if err = m.execute(ctx, plan, io.Discard); err != nil {
				t.Fatal(err)
			}
			if _, statErr := os.Lstat(m.unit); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("preflight created unit: %v", statErr)
			}
			for _, action := range []string{register, start, restart} {
				cmd, bindErr := plan.Bind(id, action)
				if bindErr != nil {
					t.Fatal(action, bindErr)
				}
				if err = m.execute(ctx, cmd, io.Discard); err != nil {
					t.Fatal(action, err)
				}
			}
			var out bytes.Buffer
			if err = m.run(ctx, status, nil, &out); err != nil || !strings.Contains(out.String(), ": active (enabled)") {
				t.Fatalf("unexpected status: %q (%v)", out.String(), err)
			}
			unitBytes, err := os.ReadFile(m.unit)
			if err != nil {
				t.Fatal(err)
			}
			unit := string(unitBytes)
			wantFlags := strings.Join([]string{
				serverFlag, "https://example.invalid",
				workspaceFlag, id,
				workdirFlag, workdir,
				fileRootFlag, workdir,
				stateFlag, filepath.Join(stateBase, id),
			}, " ")
			want := unitHeader + unitEnvPrefix + custom + "\n" + unitExecPrefix + m.launcher + " daemon run " + wantFlags + unitEnd
			if unit != want || credentialWord.MatchString(unit) {
				t.Fatalf("unexpected unit: %q (want %q)", unit, want)
			}
			readText, info, err := m.read()
			if err != nil || info == nil || readText != want {
				t.Fatalf("read round-trip failed: text=%q err=%v", readText, err)
			}
			parsed, valid := parseUnit(readText, m.launcher)
			otherLauncher := filepath.Join(filepath.Dir(m.launcher), "memoh-next")
			if !valid || parsed.xdgStateHome != custom || !strings.Contains(parsed.text(otherLauncher), unitEnvPrefix+custom+"\n") {
				t.Fatalf("parseUnit did not preserve XDG_STATE_HOME: valid=%t stateHome=%q", valid, parsed.xdgStateHome)
			}
			verifyXDGStateHomeMismatch(t, m, plan, id, want, custom+"-other")
			t.Setenv("XDG_STATE_HOME", "")
			out.Reset()
			if err = m.run(ctx, status, nil, &out); err != nil || !strings.Contains(out.String(), ": active (enabled)") {
				t.Fatalf("status failed without XDG_STATE_HOME: %q (%v)", out.String(), err)
			}
			if err = m.run(ctx, unregister, nil, io.Discard); err != nil {
				t.Fatal(err)
			}
			if _, statErr := os.Lstat(m.unit); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("unit was not removed: %v", statErr)
			}
		})
	}
}

func verifyXDGStateHomeMismatch(t *testing.T, m manager, plan Command, id, want, other string) {
	t.Helper()
	ctx := t.Context()
	for _, mismatch := range []string{"", other} {
		t.Setenv("XDG_STATE_HOME", mismatch)
		for _, action := range []string{register, start, restart} {
			cmd, bindErr := plan.Bind(id, action)
			if bindErr != nil {
				t.Fatal(action, bindErr)
			}
			if m.execute(ctx, cmd, io.Discard) == nil {
				t.Fatalf("action %s accepted mismatched XDG_STATE_HOME %q", action, mismatch)
			}
		}
		current, err := os.ReadFile(m.unit)
		if err != nil || string(current) != want {
			t.Fatalf("mismatched XDG_STATE_HOME %q modified unit: %q (%v)", mismatch, current, err)
		}
	}
}

func TestUserServiceRejectsInvalidXDGStateHome(t *testing.T) {
	m, args, root := fixture(t)
	base := filepath.Dir(root)
	t.Setenv("HOME", filepath.Join(base, "user-home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "user-config"))
	realDir := filepath.Join(base, "real-state")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(base, "link-state")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(base, "not-a-dir")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	plan, err := Prepare(args[1], args[5], filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for _, bad := range []string{
		"relative/state",
		"/",
		filepath.Join(base, "state") + "/",
		base + "/a/../b",
		filepath.Join(base, "%h", "state"),
		filepath.Join(base, "bad state"),
		filepath.Join(base, `bad"state`),
		filepath.Join(base, "bad\nEnvironment=FOO=bar"),
		filepath.Join(base, "mc_wk_dummy"),
		filepath.Join(base, "mc_enr_dummy"),
		linkDir,
		filepath.Join(linkDir, "nested", "state"),
		filePath,
		args[5],
		filepath.Join(args[5], "state"),
	} {
		t.Setenv("XDG_STATE_HOME", bad)
		if execErr := m.execute(ctx, plan, io.Discard); !errors.Is(execErr, errInvalid) || strings.Contains(execErr.Error(), "mc_wk_dummy") || strings.Contains(execErr.Error(), "mc_enr_dummy") {
			t.Fatalf("preflight accepted or leaked invalid XDG_STATE_HOME %q: %v", bad, execErr)
		}
		cmd, bindErr := plan.Bind(args[3], register)
		if bindErr != nil {
			t.Fatal(bindErr)
		}
		if execErr := m.execute(ctx, cmd, io.Discard); !errors.Is(execErr, errInvalid) || strings.Contains(execErr.Error(), "mc_wk_dummy") || strings.Contains(execErr.Error(), "mc_enr_dummy") {
			t.Fatalf("register accepted or leaked invalid XDG_STATE_HOME %q: %v", bad, execErr)
		}
	}
	if _, statErr := os.Lstat(m.unit); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("invalid XDG_STATE_HOME wrote unit: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(root, "calls")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("invalid XDG_STATE_HOME called systemd: %v", statErr)
	}
}

func TestUserServiceReadRejectsTamperedEnvironment(t *testing.T) {
	m, args, root := fixture(t)
	base := filepath.Dir(root)
	custom := filepath.Join(base, "custom-state")
	t.Setenv("HOME", filepath.Join(base, "user-home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "user-config"))
	t.Setenv("XDG_STATE_HOME", custom)
	ctx := t.Context()
	if err := m.run(ctx, register, args, io.Discard); err != nil {
		t.Fatal(err)
	}
	origBytes, err := os.ReadFile(m.unit)
	if err != nil {
		t.Fatal(err)
	}
	orig := string(origBytes)
	envLine := unitEnvPrefix + custom + "\n"
	for _, tc := range []struct {
		name string
		text string
	}{
		{"wrong key", strings.Replace(orig, envLine, "Environment=FOO=bar\n", 1)},
		{"second env line", strings.Replace(orig, envLine, envLine+"Environment=FOO=bar\n", 1)},
		{"duplicate env line", strings.Replace(orig, envLine, envLine+envLine, 1)},
		{"empty value", strings.Replace(orig, envLine, unitEnvPrefix+"\n", 1)},
		{"relative value", strings.Replace(orig, envLine, unitEnvPrefix+"relative/state\n", 1)},
		{"root value", strings.Replace(orig, envLine, unitEnvPrefix+"/\n", 1)},
		{"trailing slash", strings.Replace(orig, envLine, unitEnvPrefix+custom+"/\n", 1)},
		{"specifier value", strings.Replace(orig, envLine, unitEnvPrefix+"/tmp/%h\n", 1)},
		{"space value", strings.Replace(orig, envLine, unitEnvPrefix+"/tmp/bad state\n", 1)},
		{"quote value", strings.Replace(orig, envLine, unitEnvPrefix+"/tmp/bad\"state\n", 1)},
		{"credential value", strings.Replace(orig, envLine, unitEnvPrefix+"/tmp/mc_wk_dummy\n", 1)},
		{"crlf value", strings.Replace(orig, envLine, unitEnvPrefix+custom+"\r\n", 1)},
		{"env after exec", strings.Replace(orig, unitEnd, "\n"+envLine+"\n[Install]\nWantedBy=default.target\n", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if writeErr := os.WriteFile(m.unit, []byte(tc.text), 0o600); writeErr != nil {
				t.Fatal(writeErr)
			}
			if _, _, readErr := m.read(); !errors.Is(readErr, errUnit) {
				t.Fatalf("read accepted tampered unit %s: %v", tc.name, readErr)
			}
			if statusErr := m.run(ctx, status, nil, io.Discard); !errors.Is(statusErr, errUnit) {
				t.Fatalf("status accepted tampered unit %s: %v", tc.name, statusErr)
			}
		})
	}
}

func TestLegacyUnitWithoutFileRootCanInspectStopUnregisterButNotActivate(t *testing.T) {
	for _, tc := range []struct {
		name         string
		legacyRoot   func(project string) string
		wantFileRoot func(project string) string
	}{
		{
			name:         "missing file root",
			legacyRoot:   func(string) string { return "" },
			wantFileRoot: func(string) string { return "" },
		},
		{
			name:         "mismatched file root",
			legacyRoot:   filepath.Dir,
			wantFileRoot: filepath.Dir,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, args, root := fixture(t)
			ctx := t.Context()
			subProject := filepath.Join(args[5], "sub")
			if err := os.Mkdir(subProject, 0o700); err != nil {
				t.Fatal(err)
			}
			legacyReg := registration{
				server:    args[1],
				workspace: args[3],
				workdir:   subProject,
				fileRoot:  tc.legacyRoot(subProject),
			}
			legacyText := legacyReg.text(m.launcher)
			if err := publishUnit(m.unit, legacyText); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "enabled"), nil, 0o600); err != nil {
				t.Fatal(err)
			}

			parsed, valid := parseUnit(legacyText, m.launcher)
			if !valid || parsed.fileRoot != tc.wantFileRoot(subProject) {
				t.Fatalf("parseUnit altered legacy file root: valid=%t fileRoot=%q", valid, parsed.fileRoot)
			}

			var out bytes.Buffer
			if err := m.run(ctx, status, nil, &out); err != nil || !strings.Contains(out.String(), ": active (enabled)") {
				t.Fatalf("legacy status failed: %q (%v)", out.String(), err)
			}

			plan, err := Prepare(args[1], subProject, filepath.Join(root, "state"))
			if err != nil {
				t.Fatal(err)
			}
			if _, _, pairingRoot := plan.Pairing(); pairingRoot != subProject {
				t.Fatalf("Prepare file root = %q, want %q", pairingRoot, subProject)
			}
			if err = m.execute(ctx, plan, io.Discard); !errors.Is(err, errExisting) {
				t.Fatalf("preflight accepted legacy unit: %v", err)
			}
			if err = m.execute(ctx, CheckAbsent(), io.Discard); !errors.Is(err, errExisting) {
				t.Fatalf("CheckAbsent accepted legacy unit: %v", err)
			}
			activeArgs := []string{serverFlag, args[1], workspaceFlag, args[3], workdirFlag, subProject, fileRootFlag, subProject}
			if err = m.run(ctx, register, activeArgs, io.Discard); err == nil {
				t.Fatal("register overwrote legacy unit")
			}
			for _, action := range []string{register, start, restart} {
				cmd, bindErr := plan.Bind(args[3], action)
				if bindErr != nil {
					t.Fatal(action, bindErr)
				}
				if execErr := m.execute(ctx, cmd, io.Discard); execErr == nil {
					t.Fatalf("active %s succeeded against legacy unit", action)
				}
			}
			for _, action := range []string{preflight, register, start, restart} {
				if execErr := m.execute(ctx, Command{action: action, registration: legacyReg}, io.Discard); !errors.Is(execErr, errInvalid) {
					t.Fatalf("legacy %s was not rejected as invalid: %v", action, execErr)
				}
			}
			if _, parseErr := Parse(register, []string{serverFlag, args[1], workspaceFlag, args[3], workdirFlag, subProject}); !errors.Is(parseErr, errInvalid) {
				t.Fatalf("Parse accepted missing file root: %v", parseErr)
			}
			if _, parseErr := Parse(register, []string{serverFlag, args[1], workspaceFlag, args[3], workdirFlag, subProject, fileRootFlag, args[5]}); !errors.Is(parseErr, errInvalid) {
				t.Fatalf("Parse accepted mismatched file root: %v", parseErr)
			}

			current, err := os.ReadFile(m.unit)
			if err != nil || string(current) != legacyText {
				t.Fatalf("legacy unit was modified: %q (%v)", current, err)
			}

			if err = m.run(ctx, stop, nil, io.Discard); err != nil {
				t.Fatalf("legacy stop failed: %v", err)
			}
			if _, err = os.Lstat(filepath.Join(root, "enabled")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("legacy stop did not clear active state: %v", err)
			}
			if current, err = os.ReadFile(m.unit); err != nil || string(current) != legacyText {
				t.Fatalf("legacy stop modified unit: %q (%v)", current, err)
			}
			// Re-arm the fake manager's enabled marker because fake disable expects it.
			if err = os.WriteFile(filepath.Join(root, "enabled"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err = m.run(ctx, unregister, nil, io.Discard); err != nil {
				t.Fatalf("legacy unregister failed: %v", err)
			}
			if _, err = os.Lstat(m.unit); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("legacy unit remained after unregister: %v", err)
			}
		})
	}
}

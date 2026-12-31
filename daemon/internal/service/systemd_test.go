//go:build linux || darwin

package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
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

func TestCanonicalStateDir(t *testing.T) {
	const validID = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
	base, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	got, err := CanonicalStateDir(validID)
	if err != nil {
		t.Fatalf("CanonicalStateDir(%q) failed: %v", validID, err)
	}
	want := filepath.Join(base, "memohd", "service", validID)
	if got != want {
		t.Fatalf("CanonicalStateDir(%q) = %q, want %q", validID, got, want)
	}
	project := t.TempDir()
	plan, err := Prepare("https://example.invalid", project, filepath.Join(base, "memohd", "service"))
	if err != nil {
		t.Fatal(err)
	}
	bound, err := plan.Bind(validID, register)
	if err != nil {
		t.Fatal(err)
	}
	if bound.stateDir != got {
		t.Fatalf("Bind stateDir = %q, CanonicalStateDir = %q", bound.stateDir, got)
	}
	for _, bad := range []string{
		"",
		"usr_01j9bjq7rkf0tbgt3a5c7w2ncd",
		"wks_invalid",
		"../escape",
		validID + "/nested",
		"mc_wk_01j9bjq7rkf0tbgt3a5c7w2ncd",
	} {
		if dir, badErr := CanonicalStateDir(bad); !errors.Is(badErr, errInvalid) || dir != "" {
			t.Fatalf("CanonicalStateDir(%q) = (%q, %v), want errInvalid", bad, dir, badErr)
		}
	}
}

func probeFixture(t *testing.T) (probeSpec, []string, string) {
	t.Helper()
	m, args, root := fixture(t)
	runtimeDir := filepath.Join(root, "run")
	return probeSpec{manager: m, runtimeDir: runtimeDir}, args, root
}

func TestProbeUserManagerAvailableAbsentAndOwned(t *testing.T) {
	t.Run("absent read only", func(t *testing.T) {
		spec, _, root := probeFixture(t)
		res := spec.probe(t.Context())
		if res.Status != UserManagerAvailable || res.UnitOwnership != UnitAbsent || res.ActiveState != systemdInactive || res.MainPID != "0" || res.Err != nil {
			t.Fatalf("unexpected probe result: %+v", res)
		}
		if _, err := os.Lstat(filepath.Dir(spec.manager.unit)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("probe created unit directory: %v", err)
		}
		calls, err := os.ReadFile(filepath.Join(root, "calls"))
		if err != nil {
			t.Fatal(err)
		}
		wantCall := "show " + showProperties + " " + unitName + "\n"
		if string(calls) != wantCall {
			t.Fatalf("probe calls = %q, want %q", calls, wantCall)
		}
	})

	t.Run("owned active and inactive", func(t *testing.T) {
		spec, args, root := probeFixture(t)
		ctx := t.Context()
		if err := spec.manager.run(ctx, register, args, io.Discard); err != nil {
			t.Fatal(err)
		}
		res := spec.probe(ctx)
		if res.Status != UserManagerAvailable || res.UnitOwnership != UnitOwned || res.ActiveState != systemdActive || res.MainPID == "" || res.MainPID == "0" || res.Err != nil {
			t.Fatalf("unexpected active probe result: %+v", res)
		}
		if err := os.Remove(filepath.Join(root, "enabled")); err != nil {
			t.Fatal(err)
		}
		res = spec.probe(ctx)
		if res.Status != UserManagerAvailable || res.UnitOwnership != UnitOwned || res.ActiveState != systemdInactive || res.Err != nil {
			t.Fatalf("unexpected inactive probe result: %+v", res)
		}
	})
}

func TestProbeUserManagerUnitOwnershipConflicts(t *testing.T) {
	cases := []struct {
		name          string
		setup         func(t *testing.T, spec *probeSpec, args []string, root string)
		wantOwnership UnitOwnership
	}{
		{
			name:          "foreign content",
			wantOwnership: UnitForeign,
			setup: func(t *testing.T, spec *probeSpec, _ []string, _ string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(spec.manager.unit), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(spec.manager.unit, []byte("[Service]\nExecStart=/bin/true\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:          "symlink to valid unit",
			wantOwnership: UnitForeign,
			setup: func(t *testing.T, spec *probeSpec, args []string, _ string) {
				t.Helper()
				if err := spec.manager.run(t.Context(), register, args, io.Discard); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(spec.manager.unit, spec.manager.unit+".real"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(spec.manager.unit+".real", spec.manager.unit); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:          "dangling symlink",
			wantOwnership: UnitForeign,
			setup: func(t *testing.T, spec *probeSpec, _ []string, _ string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(spec.manager.unit), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(spec.manager.unit+".missing", spec.manager.unit); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:          "directory at unit path",
			wantOwnership: UnitForeign,
			setup: func(t *testing.T, spec *probeSpec, _ []string, _ string) {
				t.Helper()
				if err := os.MkdirAll(spec.manager.unit, 0o700); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:          "unreadable unit file",
			wantOwnership: UnitForeign,
			setup: func(t *testing.T, spec *probeSpec, args []string, _ string) {
				t.Helper()
				if err := spec.manager.run(t.Context(), register, args, io.Discard); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(spec.manager.unit, 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(spec.manager.unit, 0o600) })
			},
		},
		{
			name:          "legacy unit missing file root",
			wantOwnership: UnitForeign,
			setup: func(t *testing.T, spec *probeSpec, args []string, _ string) {
				t.Helper()
				legacy := registration{server: args[1], workspace: args[3], workdir: args[5]}
				if err := publishUnit(spec.manager.unit, legacy.text(spec.manager.launcher)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:          "legacy unit mismatched file root",
			wantOwnership: UnitForeign,
			setup: func(t *testing.T, spec *probeSpec, args []string, _ string) {
				t.Helper()
				sub := filepath.Join(args[5], "sub")
				if err := os.Mkdir(sub, 0o700); err != nil {
					t.Fatal(err)
				}
				legacy := registration{server: args[1], workspace: args[3], workdir: sub, fileRoot: args[5]}
				if err := publishUnit(spec.manager.unit, legacy.text(spec.manager.launcher)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:          "unit parent path is regular file",
			wantOwnership: UnitUnknown,
			setup: func(t *testing.T, spec *probeSpec, _ []string, _ string) {
				t.Helper()
				parent := filepath.Dir(spec.manager.unit)
				if err := os.MkdirAll(filepath.Dir(parent), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(parent, []byte("not-a-dir"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:          "unit directory unreadable",
			wantOwnership: UnitUnknown,
			setup: func(t *testing.T, spec *probeSpec, _ []string, _ string) {
				t.Helper()
				parent := filepath.Dir(spec.manager.unit)
				if err := os.MkdirAll(parent, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(parent, 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(parent, 0o700) }) //nolint:gosec // G302: restore owner-only directory mode for temp dir cleanup.
			},
		},
		{
			name:          "invalid launcher",
			wantOwnership: UnitUnknown,
			setup: func(t *testing.T, spec *probeSpec, _ []string, root string) {
				t.Helper()
				spec.manager.launcher = filepath.Join(root, "bin", "not-memoh")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, args, root := probeFixture(t)
			tc.setup(t, &spec, args, root)
			// Even when systemctl is absent, unit conflicts must never degrade to unavailable.
			_ = os.Remove(spec.manager.systemctl)
			res := spec.probe(t.Context())
			if res.Status != UserManagerError || res.UnitOwnership != tc.wantOwnership {
				t.Fatalf("probe = %+v, want Status=%s UnitOwnership=%s", res, UserManagerError, tc.wantOwnership)
			}
		})
	}
}

func TestProbeUserManagerSystemctlBinaryAndSockets(t *testing.T) {
	t.Run("missing systemctl without sockets is unavailable", func(t *testing.T) {
		spec, _, _ := probeFixture(t)
		if err := os.Remove(spec.manager.systemctl); err != nil {
			t.Fatal(err)
		}
		res := spec.probe(t.Context())
		if res.Status != UserManagerUnavailable || res.Reason != "systemctl_missing" || res.UnitOwnership != UnitAbsent {
			t.Fatalf("probe = %+v, want unavailable/systemctl_missing", res)
		}
	})

	t.Run("missing systemctl with non-socket DBUS path stays unavailable", func(t *testing.T) {
		spec, _, root := probeFixture(t)
		if err := os.Remove(spec.manager.systemctl); err != nil {
			t.Fatal(err)
		}
		regular := filepath.Join(root, "not-a-socket")
		if err := os.WriteFile(regular, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		spec.dbusAddr = fmt.Sprintf("unix:path=%s;unix:path=%s", filepath.Join(root, "missing.sock"), regular)
		res := spec.probe(t.Context())
		if res.Status != UserManagerUnavailable || res.Reason != "systemctl_missing" {
			t.Fatalf("probe = %+v, want unavailable/systemctl_missing", res)
		}
	})

	t.Run("missing systemctl with owned unit is error", func(t *testing.T) {
		spec, args, _ := probeFixture(t)
		if err := spec.manager.run(t.Context(), register, args, io.Discard); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(spec.manager.systemctl); err != nil {
			t.Fatal(err)
		}
		res := spec.probe(t.Context())
		if res.Status != UserManagerError || res.UnitOwnership != UnitOwned {
			t.Fatalf("probe = %+v, want error with owned unit", res)
		}
	})

	t.Run("missing systemctl with systemd private socket is error", func(t *testing.T) {
		spec, _, _ := probeFixture(t)
		if err := os.Remove(spec.manager.systemctl); err != nil {
			t.Fatal(err)
		}
		priv := filepath.Join(spec.runtimeDir, "systemd", "private")
		if err := os.MkdirAll(filepath.Dir(priv), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(priv, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		res := spec.probe(t.Context())
		if res.Status != UserManagerError || res.UnitOwnership != UnitAbsent {
			t.Fatalf("probe = %+v, want error when systemd private socket exists", res)
		}
	})

	t.Run("missing systemctl with runtime bus socket is error", func(t *testing.T) {
		spec, _, _ := probeFixture(t)
		if err := os.Remove(spec.manager.systemctl); err != nil {
			t.Fatal(err)
		}
		bus := filepath.Join(spec.runtimeDir, "bus")
		if err := os.MkdirAll(filepath.Dir(bus), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bus, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		res := spec.probe(t.Context())
		if res.Status != UserManagerError || res.UnitOwnership != UnitAbsent {
			t.Fatalf("probe = %+v, want error when runtime bus exists", res)
		}
	})

	t.Run("broken symlink and non-executable systemctl are error", func(t *testing.T) {
		spec, _, _ := probeFixture(t)
		if err := os.Remove(spec.manager.systemctl); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(spec.manager.systemctl+".missing", spec.manager.systemctl); err != nil {
			t.Fatal(err)
		}
		if res := spec.probe(t.Context()); res.Status != UserManagerError {
			t.Fatalf("broken symlink probe = %+v, want error", res)
		}
		if err := os.Remove(spec.manager.systemctl); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(spec.manager.systemctl, []byte("#!/bin/sh\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if res := spec.probe(t.Context()); res.Status != UserManagerError {
			t.Fatalf("non-executable probe = %+v, want error", res)
		}
	})
}

func TestProbeUserManagerShowOutputConflicts(t *testing.T) {
	t.Run("absent unit conflicts", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			output string
		}{
			{"drop-in present", "LoadState=not-found\nDropInPaths=/other/override.conf\nActiveState=inactive\nMainPID=0\n"},
			{"masked load state", "LoadState=masked\nActiveState=inactive\nMainPID=0\n"},
			{"empty output", ""},
			{"not-found needs daemon reload", "LoadState=not-found\nNeedDaemonReload=yes\nActiveState=inactive\nMainPID=0\n"},
			{"not-found with fragment", "LoadState=not-found\nFragmentPath=/other/memohd.service\nActiveState=inactive\nMainPID=0\n"},
			{"not-found active", "LoadState=not-found\nActiveState=active\nMainPID=0\n"},
			{"not-found nonzero pid", "LoadState=not-found\nActiveState=inactive\nMainPID=42\n"},
			{"loaded with foreign fragment", "LoadState=loaded\nFragmentPath=/other/memohd.service\nNeedDaemonReload=no\nActiveState=active\nMainPID=42\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				spec, _, root := probeFixture(t)
				writeFixture(t, filepath.Join(root, "missing-state"), tc.output)
				res := spec.probe(t.Context())
				if res.Status != UserManagerError || res.UnitOwnership != UnitForeign {
					t.Fatalf("probe = %+v, want error/foreign", res)
				}
			})
		}
	})

	t.Run("loaded on systemd but missing on disk", func(t *testing.T) {
		spec, _, root := probeFixture(t)
		out := fmt.Sprintf("LoadState=loaded\nFragmentPath=%s\nNeedDaemonReload=no\nActiveState=active\nMainPID=42\n", spec.manager.unit)
		writeFixture(t, filepath.Join(root, "missing-state"), out)
		res := spec.probe(t.Context())
		if res.Status != UserManagerError || res.UnitOwnership != UnitForeign {
			t.Fatalf("probe = %+v, want error/foreign", res)
		}
	})

	t.Run("owned unit conflicts", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			output        string
			wantOwnership UnitOwnership
		}{
			{"drop-in override", "LoadState=loaded\nFragmentPath=%s\nDropInPaths=/other/override.conf\nNeedDaemonReload=no\nActiveState=active\nMainPID=42\n", UnitForeign},
			{"foreign fragment", "LoadState=loaded\nFragmentPath=/other/memohd.service\nNeedDaemonReload=no\nActiveState=active\nMainPID=42\n", UnitForeign},
			{"needs daemon reload", "LoadState=loaded\nFragmentPath=%s\nNeedDaemonReload=yes\nActiveState=active\nMainPID=42\n", UnitForeign},
			{"not loaded in systemd", "LoadState=not-found\nActiveState=inactive\nMainPID=0\n", UnitOwned},
		} {
			t.Run(tc.name, func(t *testing.T) {
				spec, args, root := probeFixture(t)
				if err := spec.manager.run(t.Context(), register, args, io.Discard); err != nil {
					t.Fatal(err)
				}
				out := tc.output
				if strings.Contains(out, "%s") {
					out = fmt.Sprintf(out, spec.manager.unit)
				}
				writeFixture(t, filepath.Join(root, "missing-state"), out)
				res := spec.probe(t.Context())
				if res.Status != UserManagerError || res.UnitOwnership != tc.wantOwnership {
					t.Fatalf("probe = %+v, want error/%s", res, tc.wantOwnership)
				}
			})
		}
	})
}

func TestProbeUserManagerSystemctlErrorsAndStderrClassification(t *testing.T) {
	allowlisted := []string{
		"Failed to connect to bus: No medium found",
		"Failed to connect to bus: No such file or directory",
		"Failed to connect to user scope bus via local transport: No such file or directory",
		"Failed to connect to user scope bus via local transport: No medium found",
		"Failed to connect to bus: $DBUS_SESSION_BUS_ADDRESS and $XDG_RUNTIME_DIR not defined",
		"Failed to connect to bus: $DBUS_SESSION_BUS_ADDRESS and $XDG_RUNTIME_DIR not defined (consider using --machine=user@.host --user to connect to bus of other user)",
		"System has not been booted with systemd as init system (PID 1). Can't operate.",
		"Failed to connect to bus: Host is down",
		"System has not been booted with systemd as init system (PID 1). Can't operate.\nFailed to connect to bus: Host is down",
	}
	for _, stderr := range allowlisted {
		t.Run("allowlisted/"+stderr[:min(len(stderr), 40)], func(t *testing.T) {
			spec, _, root := probeFixture(t)
			if err := os.WriteFile(filepath.Join(root, "stderr-msg"), []byte(stderr+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			writeFixture(t, spec.manager.systemctl, "#!/bin/sh\ncat \"$HOME/stderr-msg\" >&2\nexit 1\n")
			res := spec.probe(t.Context())
			if res.Status != UserManagerUnavailable || res.UnitOwnership != UnitAbsent {
				t.Fatalf("stderr %q -> %+v, want unavailable/absent", stderr, res)
			}
		})
	}

	t.Run("host is down with runtime bus socket is error", func(t *testing.T) {
		spec, _, _ := probeFixture(t)
		bus := filepath.Join(spec.runtimeDir, "bus")
		if err := os.MkdirAll(filepath.Dir(bus), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bus, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		writeFixture(t, spec.manager.systemctl, "#!/bin/sh\necho 'Failed to connect to bus: Host is down' >&2\nexit 1\n")
		res := spec.probe(t.Context())
		if res.Status != UserManagerError || res.UnitOwnership != UnitAbsent {
			t.Fatalf("probe = %+v, want error when bus socket exists", res)
		}
	})

	t.Run("allowlisted stderr with systemd private socket is error", func(t *testing.T) {
		spec, _, _ := probeFixture(t)
		priv := filepath.Join(spec.runtimeDir, "systemd", "private")
		if err := os.MkdirAll(filepath.Dir(priv), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(priv, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		writeFixture(t, spec.manager.systemctl, "#!/bin/sh\necho 'Failed to connect to bus: No medium found' >&2\nexit 1\n")
		res := spec.probe(t.Context())
		if res.Status != UserManagerError || res.UnitOwnership != UnitAbsent {
			t.Fatalf("probe = %+v, want error when systemd private socket exists", res)
		}
	})

	t.Run("allowlisted stderr with owned unit on disk is error", func(t *testing.T) {
		spec, args, _ := probeFixture(t)
		if err := spec.manager.run(t.Context(), register, args, io.Discard); err != nil {
			t.Fatal(err)
		}
		writeFixture(t, spec.manager.systemctl, "#!/bin/sh\necho 'Failed to connect to bus: No medium found' >&2\nexit 1\n")
		res := spec.probe(t.Context())
		if res.Status != UserManagerError || res.UnitOwnership != UnitOwned {
			t.Fatalf("probe = %+v, want error/owned", res)
		}
	})

	for _, tc := range []struct {
		name       string
		stderr     string
		wantStatus UserManagerStatus
	}{
		{"permission denied", "Failed to connect to bus: Permission denied", UserManagerError},
		{"access denied", "Access denied by policy", UserManagerError},
		{"operation not permitted", "Operation not permitted", UserManagerError},
		{"authentication", "Interactive authentication required.", UserManagerError},
		{"connection refused", "Failed to connect to bus: Connection refused", UserManagerError},
		{"connection reset", "Failed to connect to bus: Connection reset by peer", UserManagerError},
		{"mixed allowlisted and denial", "Failed to connect to bus: No medium found\nPermission denied", UserManagerError},
		{"loose not found", "Unit memohd.service not found.", UserManagerUnknown},
		{"unrecognized stderr", "unexpected systemctl failure", UserManagerUnknown},
		{"mixed allowlisted and unrecognized", "Failed to connect to bus: No medium found\nunexpected error", UserManagerUnknown},
		{"empty stderr", "", UserManagerUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, _, root := probeFixture(t)
			if err := os.WriteFile(filepath.Join(root, "stderr-msg"), []byte(tc.stderr+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			writeFixture(t, spec.manager.systemctl, "#!/bin/sh\ncat \"$HOME/stderr-msg\" >&2\nexit 1\n")
			res := spec.probe(t.Context())
			if res.Status != tc.wantStatus || res.Status == UserManagerUnavailable {
				t.Fatalf("stderr %q -> %+v, want Status=%s", tc.stderr, res, tc.wantStatus)
			}
		})
	}

	t.Run("context timeout returns unknown", func(t *testing.T) {
		spec, _, _ := probeFixture(t)
		writeFixture(t, spec.manager.systemctl, "#!/bin/sh\nsleep 5\n")
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		res := spec.probe(ctx)
		if res.Status != UserManagerUnknown || res.UnitOwnership != UnitAbsent {
			t.Fatalf("timeout probe = %+v, want unknown/absent", res)
		}
	})

	t.Run("exec failure returns error", func(t *testing.T) {
		spec, _, _ := probeFixture(t)
		writeFixture(t, spec.manager.systemctl, "#!/nonexistent/interpreter/for/memoh-test\n")
		res := spec.probe(t.Context())
		if res.Status != UserManagerError || res.UnitOwnership != UnitAbsent {
			t.Fatalf("exec failure probe = %+v, want error/absent", res)
		}
	})
}

func TestCheckOwnedActive(t *testing.T) {
	m, args, root := fixture(t)
	ctx := t.Context()
	if err := m.checkOwnedActive(ctx, 0); !errors.Is(err, errUnit) {
		t.Fatalf("absent unit checkOwnedActive = %v, want errUnit", err)
	}
	if err := m.run(ctx, register, args, io.Discard); err != nil {
		t.Fatal(err)
	}
	pid := os.Getpid()
	if err := m.checkOwnedActive(ctx, 0); err != nil {
		t.Fatalf("active unit checkOwnedActive(0) failed: %v", err)
	}
	if err := m.checkOwnedActive(ctx, pid); err != nil {
		t.Fatalf("active unit checkOwnedActive(%d) failed: %v", pid, err)
	}
	if err := m.checkOwnedActive(ctx, pid+1); err == nil {
		t.Fatal("mismatched expectedPID accepted")
	}

	// Drop-in override rejected.
	override := filepath.Join(root, "override")
	writeFixture(t, override, "")
	if err := m.checkOwnedActive(ctx, pid); !errors.Is(err, errUnit) {
		t.Fatalf("drop-in override checkOwnedActive = %v, want errUnit", err)
	}
	if err := os.Remove(override); err != nil {
		t.Fatal(err)
	}

	// Inactive service rejected.
	if err := os.Remove(filepath.Join(root, "enabled")); err != nil {
		t.Fatal(err)
	}
	if err := m.checkOwnedActive(ctx, 0); err == nil {
		t.Fatal("inactive unit accepted")
	}

	// Zero MainPID rejected even when ActiveState=active.
	zeroPID := fmt.Sprintf("LoadState=loaded\nFragmentPath=%s\nNeedDaemonReload=no\nActiveState=active\nMainPID=0\n", m.unit)
	writeFixture(t, filepath.Join(root, "missing-state"), zeroPID)
	if err := m.checkOwnedActive(ctx, 0); err == nil {
		t.Fatal("zero MainPID accepted")
	}
	if err := os.Remove(filepath.Join(root, "missing-state")); err != nil {
		t.Fatal(err)
	}

	// Legacy unit without file-root rejected.
	if err := os.WriteFile(filepath.Join(root, "enabled"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	legacy := registration{server: args[1], workspace: args[3], workdir: args[5]}
	if err := os.WriteFile(m.unit, []byte(legacy.text(m.launcher)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.checkOwnedActive(ctx, 0); !errors.Is(err, errUnit) {
		t.Fatalf("legacy unit checkOwnedActive = %v, want errUnit", err)
	}

	// Invalid launcher rejected.
	badLauncher := m
	badLauncher.launcher = filepath.Join(root, "bin", "other-"+strconv.Itoa(pid))
	if err := badLauncher.checkOwnedActive(ctx, 0); !errors.Is(err, errInvalid) {
		t.Fatalf("invalid launcher checkOwnedActive = %v, want errInvalid", err)
	}
}

func TestProbeLiveDBusSocket(t *testing.T) {
	spec, _, _ := probeFixture(t)
	if err := os.Remove(spec.manager.systemctl); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(t.TempDir(), "b")
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	spec.dbusAddr = "unix:path=" + sockPath + ",guid=1234"
	res := spec.probe(t.Context())
	if res.Status != UserManagerError || res.UnitOwnership != UnitAbsent {
		t.Fatalf("probe = %+v, want error when DBUS unix socket exists", res)
	}
}

func TestInspectSnapshotSystemd(t *testing.T) {
	ctx := t.Context()

	t.Run("absent-with-available-manager", func(t *testing.T) {
		spec, _, _ := probeFixture(t)
		snap, err := spec.inspectSnapshot(ctx)
		if err != nil || snap.State != SnapshotAbsent || snap.Running {
			t.Fatalf("inspectSnapshot(absent) = (%+v, %v); want absent, nil", snap, err)
		}
	})

	t.Run("absent-with-unavailable-manager", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			setup func(*testing.T, probeSpec)
		}{
			{
				name: "missing-systemctl",
				setup: func(t *testing.T, spec probeSpec) {
					t.Helper()
					if err := os.Remove(spec.manager.systemctl); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "no-systemd-pid1",
				setup: func(t *testing.T, spec probeSpec) {
					t.Helper()
					writeFixture(t, spec.manager.systemctl, "#!/bin/sh\necho \"System has not been booted with systemd as init system (PID 1). Can't operate.\" >&2\nexit 1\n")
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				spec, _, _ := probeFixture(t)
				tc.setup(t, spec)
				snap, err := spec.inspectSnapshot(ctx)
				if err != nil || snap.State != SnapshotAbsent {
					t.Fatalf("inspectSnapshot(%s) = (%+v, %v); want absent, nil", tc.name, snap, err)
				}
			})
		}
	})

	t.Run("absent-with-manager-error-returns-unknown", func(t *testing.T) {
		spec, _, _ := probeFixture(t)
		writeFixture(t, spec.manager.systemctl, "#!/bin/sh\necho 'Failed to connect to bus: Permission denied' >&2\nexit 1\n")
		snap, err := spec.inspectSnapshot(ctx)
		if err == nil || snap.State != SnapshotUnknown || snap.Err == nil {
			t.Fatalf("inspectSnapshot(permission denied) = (%+v, %v); want unknown, err", snap, err)
		}
	})

	t.Run("invalid-launcher-returns-unknown", func(t *testing.T) {
		spec, _, root := probeFixture(t)
		spec.manager.launcher = filepath.Join(root, "bin", "not-memoh")
		snap, err := spec.inspectSnapshot(ctx)
		if !errors.Is(err, errInvalid) || snap.State != SnapshotUnknown {
			t.Fatalf("inspectSnapshot(invalid launcher) = (%+v, %v); want unknown, errInvalid", snap, err)
		}
	})

	t.Run("owned-running-stopped-and-matches-binding", func(t *testing.T) {
		spec, args, root := probeFixture(t)
		stateDir := filepath.Join(root, "service-state", args[3])
		fullArgs := append(slices.Clone(args), stateFlag, stateDir)
		if err := spec.manager.run(ctx, register, fullArgs, io.Discard); err != nil {
			t.Fatal(err)
		}
		snap, err := spec.inspectSnapshot(ctx)
		if err != nil {
			t.Fatalf("inspectSnapshot(running) error: %v", err)
		}
		if snap.State != SnapshotOwned || !snap.Running || snap.Launcher != spec.manager.launcher ||
			snap.Server != args[1] || snap.WorkspaceID != args[3] || snap.Workdir != args[5] ||
			snap.FileRoot != args[5] || snap.StateDir != stateDir || snap.LegacyNoFiles {
			t.Fatalf("unexpected owned running snapshot: %+v", snap)
		}
		if !snap.MatchesBinding(args[1], args[3], args[5], stateDir, false) {
			t.Fatal("MatchesBinding rejected exact match")
		}
		if !snap.MatchesBinding("https://example.invalid:443", args[3], args[5], stateDir, false) {
			t.Fatal("MatchesBinding rejected equivalent normalized connector")
		}
		if snap.MatchesBinding("https://other.invalid", args[3], args[5], stateDir, false) ||
			snap.MatchesBinding(args[1], "wks_01j9bjq7rkf0tbgt3a5c7w2nce", args[5], stateDir, false) ||
			snap.MatchesBinding(args[1], args[3], filepath.Dir(args[5]), stateDir, false) ||
			snap.MatchesBinding(args[1], args[3], args[5], filepath.Join(root, "other-state"), false) ||
			snap.MatchesBinding(args[1], args[3], args[5], "", false) ||
			snap.MatchesBinding(args[1], args[3], args[5], stateDir, true) {
			t.Fatal("MatchesBinding accepted mismatched binding")
		}

		if err = os.Remove(filepath.Join(root, "enabled")); err != nil {
			t.Fatal(err)
		}
		stoppedSnap, err := spec.inspectSnapshot(ctx)
		if err != nil || stoppedSnap.State != SnapshotOwned || stoppedSnap.Running {
			t.Fatalf("inspectSnapshot(stopped) = (%+v, %v); want owned/not-running", stoppedSnap, err)
		}
	})

	t.Run("owned-legacy-no-files-and-parent-file-root", func(t *testing.T) {
		spec, args, root := probeFixture(t)
		stateDir := filepath.Join(root, "service-state", args[3])
		legacy := registration{
			server:    args[1],
			workspace: args[3],
			workdir:   args[5],
			stateDir:  stateDir,
		}
		if err := publishUnit(spec.manager.unit, legacy.text(spec.manager.launcher)); err != nil {
			t.Fatal(err)
		}
		snap, err := spec.inspectSnapshot(ctx)
		if err != nil || snap.State != SnapshotOwned || !snap.LegacyNoFiles || snap.FileRoot != "" {
			t.Fatalf("inspectSnapshot(legacy no-files) = (%+v, %v); want owned LegacyNoFiles=true", snap, err)
		}
		if !snap.MatchesBinding(args[1], args[3], args[5], stateDir, true) {
			t.Fatal("MatchesBinding rejected matching legacy no-files binding")
		}
		if snap.MatchesBinding(args[1], args[3], args[5], stateDir, false) {
			t.Fatal("MatchesBinding accepted legacy no-files when active binding expected")
		}

		// Mismatched parent file root is owned, not LegacyNoFiles, and never matches active workdir binding.
		subProject := filepath.Join(args[5], "sub")
		if err = os.Mkdir(subProject, 0o700); err != nil {
			t.Fatal(err)
		}
		parentRoot := registration{
			server:    args[1],
			workspace: args[3],
			workdir:   subProject,
			fileRoot:  args[5],
			stateDir:  stateDir,
		}
		if err = os.WriteFile(spec.manager.unit, []byte(parentRoot.text(spec.manager.launcher)), 0o600); err != nil {
			t.Fatal(err)
		}
		parentSnap, err := spec.inspectSnapshot(ctx)
		if err != nil || parentSnap.State != SnapshotOwned || parentSnap.LegacyNoFiles || parentSnap.FileRoot != args[5] {
			t.Fatalf("inspectSnapshot(parent file-root) = (%+v, %v)", parentSnap, err)
		}
		if parentSnap.MatchesBinding(args[1], args[3], subProject, stateDir, false) ||
			parentSnap.MatchesBinding(args[1], args[3], subProject, stateDir, true) {
			t.Fatal("MatchesBinding accepted mismatched parent file-root")
		}
	})

	t.Run("foreign-conditions", func(t *testing.T) {
		for _, tc := range []string{"edited", "symlink", "drop-in", "foreign-fragment", "need-reload", "loaded-without-file"} {
			t.Run(tc, func(t *testing.T) {
				spec, args, root := probeFixture(t)
				if err := spec.manager.run(ctx, register, args, io.Discard); err != nil {
					t.Fatal(err)
				}
				switch tc {
				case "edited":
					writeFixture(t, spec.manager.unit, "[Service]\nExecStart=/bin/true\n")
				case "symlink":
					if err := os.Rename(spec.manager.unit, spec.manager.unit+".other"); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(spec.manager.unit+".other", spec.manager.unit); err != nil {
						t.Fatal(err)
					}
				case "drop-in":
					writeFixture(t, filepath.Join(root, "override"), "")
				case "foreign-fragment":
					writeFixture(t, filepath.Join(root, "foreign"), "")
				case "need-reload":
					writeFixture(t, filepath.Join(root, "missing-state"),
						fmt.Sprintf("LoadState=loaded\nFragmentPath=%s\nNeedDaemonReload=yes\nActiveState=active\nMainPID=42\n", spec.manager.unit))
				case "loaded-without-file":
					if err := os.Remove(spec.manager.unit); err != nil {
						t.Fatal(err)
					}
					writeFixture(t, filepath.Join(root, "missing-state"),
						fmt.Sprintf("LoadState=loaded\nFragmentPath=%s\nNeedDaemonReload=no\nActiveState=active\nMainPID=42\n", spec.manager.unit))
				}
				snap, err := spec.inspectSnapshot(ctx)
				if err != nil || snap.State != SnapshotForeign || !errors.Is(snap.Err, errUnit) {
					t.Fatalf("inspectSnapshot(%s) = (%+v, %v); want foreign/errUnit, nil", tc, snap, err)
				}
				if snap.MatchesBinding(args[1], args[3], args[5], "", false) {
					t.Fatal("foreign snapshot matched binding")
				}
			})
		}
	})
}

func TestReplacingAndSnapshotUnregisterSystemd(t *testing.T) {
	ctx := t.Context()
	spec, args, root := probeFixture(t)
	m := spec.manager
	stateBase := filepath.Join(root, "service-state")
	if err := os.MkdirAll(stateBase, 0o700); err != nil {
		t.Fatal(err)
	}

	// CheckAbsent remains directly comparable.
	absentA, absentB := CheckAbsent(), CheckAbsent()
	if absentA != absentB {
		t.Fatal("CheckAbsent() is not comparable")
	}

	ws1 := args[3]
	ws2 := "wks_01j9bjq7rkf0tbgt3a5c7w2nce"
	project1 := args[5]
	project2 := filepath.Join(root, "project-two")
	if err := os.Mkdir(project2, 0o700); err != nil {
		t.Fatal(err)
	}

	plan1, err := Prepare(args[1], project1, stateBase)
	if err != nil {
		t.Fatal(err)
	}
	reg1, err := plan1.Bind(ws1, register)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.execute(ctx, reg1, io.Discard); err != nil {
		t.Fatalf("initial register failed: %v", err)
	}
	snap1, err := spec.inspectSnapshot(ctx)
	if err != nil || snap1.State != SnapshotOwned {
		t.Fatalf("inspectSnapshot(ws1) = (%+v, %v)", snap1, err)
	}

	plan2, err := Prepare("https://replacement.invalid", project2, stateBase)
	if err != nil {
		t.Fatal(err)
	}

	// Plain preflight rejects existing service; Replacing(snap1) accepts exact owned match.
	if err = m.execute(ctx, plan2, io.Discard); !errors.Is(err, errExisting) {
		t.Fatalf("plain preflight = %v; want errExisting", err)
	}
	if err = m.execute(ctx, plan2.Replacing(snap1), io.Discard); err != nil {
		t.Fatalf("Replacing(snap1) preflight failed: %v", err)
	}

	// Non-owned, absent, foreign, unknown, zero, or forged snapshots are rejected by Replacing and Unregister.
	for _, bad := range []struct {
		name string
		snap Snapshot
	}{
		{"zero", Snapshot{}},
		{"foreign", Snapshot{State: SnapshotForeign, Err: errUnit}},
		{"unknown", Snapshot{State: SnapshotUnknown, Err: errManager}},
		{"forged-owned", Snapshot{State: SnapshotOwned, Launcher: m.launcher, Server: args[1], WorkspaceID: ws1, Workdir: project1}},
	} {
		if execErr := m.execute(ctx, plan2.Replacing(bad.snap), io.Discard); execErr == nil {
			t.Fatalf("preflight Replacing(%s) unexpectedly succeeded", bad.name)
		}
		if execErr := m.execute(ctx, bad.snap.Unregister(), io.Discard); execErr == nil {
			t.Fatalf("%s.Unregister() unexpectedly succeeded", bad.name)
		}
	}
	if execErr := m.execute(ctx, (Snapshot{State: SnapshotAbsent}).Unregister(), io.Discard); execErr == nil {
		t.Fatal("SnapshotAbsent.Unregister() unexpectedly succeeded")
	}
	if execErr := m.execute(ctx, plan2.Replacing(Snapshot{State: SnapshotAbsent}), io.Discard); !errors.Is(execErr, errExisting) {
		t.Fatalf("preflight Replacing(absent) while unit present = %v; want errExisting", execErr)
	}

	// Bind(ws2, register) inherits Replacing(snap1) and atomically replaces ws1 with ws2.
	reg2, err := plan2.Replacing(snap1).Bind(ws2, register)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.execute(ctx, reg2, io.Discard); err != nil {
		t.Fatalf("Replacing(snap1) register ws2 failed: %v", err)
	}
	snap2, err := spec.inspectSnapshot(ctx)
	if err != nil || snap2.State != SnapshotOwned || !snap2.Running ||
		!snap2.MatchesBinding("https://replacement.invalid", ws2, project2, filepath.Join(stateBase, ws2), false) {
		t.Fatalf("inspectSnapshot after replace = (%+v, %v)", snap2, err)
	}

	// Stale snap1 must now be rejected by both Replacing preflight and Unregister (refusing drift).
	if err = m.execute(ctx, plan2.Replacing(snap1), io.Discard); !errors.Is(err, errExisting) {
		t.Fatalf("stale Replacing(snap1) preflight = %v; want errExisting", err)
	}
	if err = m.execute(ctx, snap1.Unregister(), io.Discard); !errors.Is(err, errUnit) {
		t.Fatalf("stale snap1.Unregister() = %v; want errUnit", err)
	}
	if _, statErr := os.Lstat(m.unit); statErr != nil {
		t.Fatalf("stale snap1.Unregister deleted replacement unit: %v", statErr)
	}

	// Same content copied onto a new inode is also rejected as drift.
	unitBytes, err := os.ReadFile(m.unit)
	if err != nil {
		t.Fatal(err)
	}
	copyFile, err := os.CreateTemp(filepath.Dir(m.unit), ".copy-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = copyFile.Write(unitBytes); err != nil {
		t.Fatal(err)
	}
	if err = copyFile.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(copyFile.Name(), m.unit); err != nil {
		t.Fatal(err)
	}
	if err = m.execute(ctx, snap2.Unregister(), io.Discard); !errors.Is(err, errUnit) {
		t.Fatalf("inode-drifted snap2.Unregister() = %v; want errUnit", err)
	}
	snap2Fresh, err := spec.inspectSnapshot(ctx)
	if err != nil || snap2Fresh.State != SnapshotOwned {
		t.Fatalf("re-inspect after inode swap = (%+v, %v)", snap2Fresh, err)
	}

	// Exact-match Unregister removes the unit and is idempotent once absent.
	if err = m.execute(ctx, snap2Fresh.Unregister(), io.Discard); err != nil {
		t.Fatalf("exact snap2Fresh.Unregister() failed: %v", err)
	}
	if _, statErr := os.Lstat(m.unit); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unit remained after exact Unregister: %v", statErr)
	}
	if err = m.execute(ctx, snap2Fresh.Unregister(), io.Discard); err != nil {
		t.Fatalf("repeat snap2Fresh.Unregister() on absent unit = %v; want nil", err)
	}
}

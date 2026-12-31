package service

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Work only relative to the fixture executable. Never use HOME, the login
// session or the real launchctl, even when simulating manager failures.
const fakeLaunchctl = `#!/bin/sh
set -eu
cd "${0%/*}"
target=gui/501/ai.memoh.client
plist="$PWD/Library/LaunchAgents/ai.memoh.client.plist"
test -z "${MEMOH_TEST_UNTRUSTED_ENV+x}"
printf '%s\n' "$1" >> calls
case "$1" in
  print)
    test "$#" = 2 && test "$2" = "$target" || exit 2
    if test -e unavailable; then echo 'domain unavailable: private-value' >&2; exit 113; fi
    if test -e conflict; then cp conflict "$plist"; fi
    if ! test -e loaded; then
      echo 'Could not find service "ai.memoh.client" in domain for user gui: 501' >&2
      exit 113
    fi
    cat loaded ;;
  bootstrap)
    test "$#" = 3 && test "$2" = gui/501 && test "$3" = "$plist" && test ! -e loaded || exit 2
    /usr/bin/plutil -lint -- "$plist"
    if test -e fail; then echo 'private-value' >&2; exit 5; fi
    cp running loaded ;;
  kickstart)
    if test "$2" = -k; then shift; fi
    test "$#" = 2 && test "$2" = "$target" && test -f loaded || exit 2
    cp running loaded ;;
  bootout)
    if test "$2" = -k; then shift; fi
    test "$#" = 2 && test "$2" = "$target" && test -f loaded || exit 2
    if test -e fail; then echo 'private-value' >&2; exit 5; fi
    if test -e swap; then mv swap "$plist"; fi
    if ! test -e pending; then rm loaded; fi ;;
  *) exit 2 ;;
esac
`

func writeAgentFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readAgentFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func agentFixture(t *testing.T) (launchAgent, []string, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root = filepath.Join(root, "private account")
	a := launchAgent{
		launcher:  filepath.Join(root, "Client & Co/bin/memoh"),
		plist:     filepath.Join(root, "Library/LaunchAgents/ai.memoh.client.plist"),
		domain:    "gui/501",
		launchctl: filepath.Join(root, "fake-launchctl"),
	}
	workdir := filepath.Join(root, `a <string> & "quotes" $(false) 'project'`)
	for _, dir := range []string{filepath.Dir(a.launcher), filepath.Join(root, "Library"), workdir} {
		if err = os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range map[string]string{a.launcher: "#!/bin/sh\nexit 1\n", a.launchctl: fakeLaunchctl} {
		if err = os.WriteFile(name, []byte(data), 0o700); err != nil { //nolint:gosec // G306: owner-only executable fixtures in a private temporary directory.
			t.Fatal(err)
		}
	}
	args := []string{
		"--server", "https://example.invalid", "--workspace", "wks_01j9bjq7rkf0tbgt3a5c7w2ncd", "--workdir", workdir,
		"--file-root", workdir, "--state-dir", filepath.Join(root, "private state"),
	}
	argv := append([]string{a.launcher, "daemon", "run"}, args...)
	text := fmt.Sprintf("gui/501/ai.memoh.client = {\n\tactive count = 1\n\tpath = %s\n\ttype = LaunchAgent\n\tstate = running\n\n\tprogram = %s\n\targuments = {\n", a.plist, a.launcher)
	text += "\t\t" + strings.Join(argv, "\n\t\t") + "\n"
	writeAgentFile(t, filepath.Join(root, "running"), text+"\t}\n\tenvironment = {\n\t\tEXAMPLE => private-value\n\t}\n}\n")
	return a, args, root
}

func TestLaunchAgentLifecycle(t *testing.T) {
	t.Setenv("MEMOH_TEST_UNTRUSTED_ENV", "private-value")
	a, args, root := agentFixture(t)
	ctx := t.Context()
	var out bytes.Buffer
	if a.run(ctx, status, nil, &out) == nil {
		t.Fatal("missing agent reported as running")
	}
	reordered := append(slices.Clone(args[4:]), "--workspace=wks_01j9bjq7rkf0tbgt3a5c7w2ncd", "--server=https://example.invalid")
	for _, options := range [][]string{reordered, args} {
		if err := a.run(ctx, register, options, &out); err != nil {
			t.Fatal(err)
		}
	}
	checkAgentPlist(t, a, args)
	plistText := readAgentFile(t, a.plist)
	for _, forbidden := range []string{
		"EnvironmentVariables",
		"XDG_STATE_HOME",
		"MEMOHD_TOKEN",
		"MEMOH_SETUP_TOKEN",
		"MEMOHD_SETUP_TOKEN",
		"mc_wk_",
		"mc_enr_",
		"credentials",
	} {
		if strings.Contains(plistText, forbidden) {
			t.Fatalf("LaunchAgent plist leaked forbidden entry %q", forbidden)
		}
	}
	if err := a.run(ctx, status, nil, &out); err != nil || out.String() != "ai.memoh.client: running\n" {
		t.Fatalf("unexpected status output %q (%v)", out.String(), err)
	}
	changed := slices.Clone(args)
	changed[1] = "https://other.invalid"
	if a.run(ctx, register, changed, &out) == nil {
		t.Fatal("silently changed an installed workspace")
	}
	loaded := filepath.Join(root, "loaded")
	writeAgentFile(t, loaded, strings.Replace(readAgentFile(t, loaded), "state = running", "state = not running", 1))
	if a.run(ctx, status, nil, &out) == nil {
		t.Fatal("stopped agent reported as running")
	}
	if err := a.run(ctx, register, args, &out); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(args[5]); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := a.run(ctx, unregister, nil, &out); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(a.plist); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("agent not removed")
	}
	calls := readAgentFile(t, filepath.Join(root, "calls"))
	if strings.ReplaceAll(calls, "print\n", "") != "bootstrap\nkickstart\nbootout\n" {
		t.Fatalf("unexpected launchctl actions: %q", calls)
	}
}

func checkAgentPlist(t *testing.T, a launchAgent, args []string) {
	t.Helper()
	// Use Apple's parser, not the production decoder, to check argument boundaries.
	cmd := exec.CommandContext(t.Context(), "/usr/bin/plutil", "-convert", "json", "-o", "-", "--", "-")
	cmd.Stdin = strings.NewReader(readAgentFile(t, a.plist))
	data, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var job struct {
		Label            string
		RunAtLoad        bool
		KeepAlive        struct{ Crashed bool }
		Umask            int
		ProgramArguments []string
	}
	if err = json.Unmarshal(data, &job, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	if job.Label != "ai.memoh.client" || !job.RunAtLoad || !job.KeepAlive.Crashed || job.Umask != 0o077 ||
		!slices.Equal(job.ProgramArguments, append([]string{a.launcher, "daemon", "run"}, args...)) {
		t.Fatalf("unexpected login item: %s", data)
	}
}

func TestLaunchAgentRejectsUnsafeRegistration(t *testing.T) {
	a, args, root := agentFixture(t)
	for _, bad := range [][]string{
		args[:4], args[:6],
		append(slices.Clone(args[:6]), "--file-root", filepath.Dir(args[5])),
		append(slices.Clone(args), "--server", "https://another.invalid"),
		append(slices.Clone(args), "--token", "mc_wk_private-value"),
		append(slices.Clone(args), "--external-helper", a.launcher),
		append(slices.Clone(args[:4]), "--workdir", root, "--file-root", root),
		append(slices.Clone(args[:4]), "--workdir", filepath.Join(root, "Library"), "--file-root", filepath.Join(root, "Library")),
		append(slices.Clone(args[:4]), "--workdir", root+"/bad\n</string>", "--file-root", root+"/bad\n</string>"),
		append(slices.Clone(args[:8]), "--state-dir", root+"/mc_enr_private-value"),
	} {
		if err := a.run(t.Context(), register, bad, io.Discard); err == nil || strings.Contains(err.Error(), "private-value") {
			t.Fatal("accepted or disclosed an unsafe registration")
		}
	}
	for _, action := range []string{status, unregister} {
		if a.run(t.Context(), action, args, io.Discard) == nil {
			t.Fatal("accepted unexpected arguments")
		}
	}
	alias := a
	alias.launcher = filepath.Join(filepath.Dir(a.launcher), "other-launcher")
	if err := os.Rename(a.launcher, alias.launcher); err != nil {
		t.Fatal(err)
	}
	if alias.run(t.Context(), register, args, io.Discard) == nil {
		t.Fatal("registered a renamed launcher")
	}
	for _, path := range []string{a.plist, filepath.Join(root, "calls")} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected side effects at %s: %v", path, err)
		}
	}
}

func TestLaunchAgentRefusesConflicts(t *testing.T) {
	for _, conflict := range []string{"foreign path", "foreign program", "foreign arguments", "ambiguous", "missing plist", "extra key", "symlink", "hard link", "public", "unavailable"} {
		t.Run(conflict, func(t *testing.T) {
			t.Parallel()
			a, args, root := agentFixture(t)
			ctx := t.Context()
			if err := a.run(ctx, register, args, io.Discard); err != nil {
				t.Fatal(err)
			}
			loaded := filepath.Join(root, "loaded")
			text := readAgentFile(t, loaded)
			config := readAgentFile(t, a.plist)
			switch conflict {
			case "foreign path":
				text = strings.Replace(text, a.plist, "/other.plist", 1)
			case "foreign program":
				text = strings.Replace(text, a.launcher, "/other", 1)
			case "foreign arguments":
				text = strings.Replace(text, args[1], "https://different.invalid", 1)
			case "ambiguous":
				text += "\tpath = /other.plist\n"
			case "missing plist":
				if err := os.Remove(a.plist); err != nil {
					t.Fatal(err)
				}
			case "extra key":
				config = strings.Replace(config, "<dict>", "<dict><key>Program</key><string>/other</string>", 1)
				writeAgentFile(t, a.plist, config)
			case "symlink":
				if err := os.Rename(a.plist, a.plist+".real"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(a.plist+".real", a.plist); err != nil {
					t.Fatal(err)
				}
			case "hard link":
				if err := os.Link(a.plist, a.plist+".link"); err != nil {
					t.Fatal(err)
				}
			case "public":
				if err := os.Chmod(a.plist, 0o644); err != nil { //nolint:gosec // G302: simulate a public plist inside the private fixture.
					t.Fatal(err)
				}
			case "unavailable":
				writeAgentFile(t, filepath.Join(root, "unavailable"), "")
			}
			writeAgentFile(t, loaded, text)
			var out bytes.Buffer
			for action, options := range map[string][]string{register: args, status: nil, unregister: nil} {
				if err := a.run(ctx, action, options, &out); err == nil || strings.Contains(err.Error(), "private-value") || out.Len() > 0 {
					t.Fatalf("%s accepted a conflict or exposed diagnostics: %v, %s", action, err, &out)
				}
			}
			calls := readAgentFile(t, filepath.Join(root, "calls"))
			if strings.ReplaceAll(calls, "print\n", "") != "bootstrap\n" || readAgentFile(t, loaded) != text {
				t.Fatalf("modified a conflicting service: %s", calls)
			}
			if conflict == "missing plist" {
				if _, err := os.Lstat(a.plist); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("recreated a missing plist over a loaded service")
				}
			} else if readAgentFile(t, a.plist) != config {
				t.Fatal("modified a conflicting file")
			}
		})
	}
}

func TestLaunchAgentPreservesFilesAcrossManagerCalls(t *testing.T) {
	t.Run("failed bootstrap", func(t *testing.T) {
		a, args, root := agentFixture(t)
		ctx := t.Context()
		writeAgentFile(t, filepath.Join(root, "fail"), "")
		if err := a.run(ctx, register, args, io.Discard); !errors.Is(err, errLaunchctl) {
			t.Fatalf("unexpected bootstrap result: %v", err)
		}
		if _, err := os.Lstat(a.plist); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("failed installation left a new login item")
		}
	})
	t.Run("concurrent install", func(t *testing.T) {
		a, args, root := agentFixture(t)
		if err := os.Mkdir(filepath.Dir(a.plist), 0o700); err != nil {
			t.Fatal(err)
		}
		writeAgentFile(t, filepath.Join(root, "conflict"), "another installation")
		if a.run(t.Context(), register, args, io.Discard) == nil || readAgentFile(t, a.plist) != "another installation" {
			t.Fatal("overwrote a concurrent installation")
		}
	})
	for _, scenario := range []string{"fail", "pending", "swap"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			a, args, root := agentFixture(t)
			ctx := t.Context()
			if err := a.run(ctx, register, args, io.Discard); err != nil {
				t.Fatal(err)
			}
			// Even a byte-identical replacement while bootout runs belongs
			// to a different registration and must not be deleted.
			original := readAgentFile(t, a.plist)
			writeAgentFile(t, filepath.Join(root, scenario), original)
			if err := a.run(ctx, unregister, nil, io.Discard); err == nil || strings.Contains(err.Error(), "private-value") {
				t.Fatalf("unexpected bootout result: %v", err)
			}
			if readAgentFile(t, a.plist) != original {
				t.Fatal("lost the file after uncertain removal")
			}
		})
	}
}

func (a launchAgent) run(ctx context.Context, action string, args []string, stdout io.Writer) error {
	cmd, err := Parse(action, args)
	if err != nil {
		return err
	}
	return a.execute(ctx, cmd, stdout)
}

func TestLoginServicePreflightAndRestart(t *testing.T) {
	a, args, root := agentFixture(t)
	cmd, err := Parse(register, args)
	if err != nil {
		t.Fatal(err)
	}
	run := func(action string) error { cmd.action = action; return a.execute(t.Context(), cmd, io.Discard) }
	if err = run(preflight); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Lstat(a.plist); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preflight created an agent")
	}
	for _, action := range []string{register, stop, start, restart} {
		if err = run(action); err != nil {
			t.Fatal(action, err)
		}
		if err = run(preflight); !errors.Is(err, errExisting) {
			t.Fatal("existing agent accepted for enrollment", err)
		}
		_, err = os.Lstat(filepath.Join(root, "loaded"))
		if (err == nil) != (action != stop) {
			t.Fatal("unexpected agent state", action, err)
		}
	}
}

func TestLaunchAgentAllowsHomeWorkdirAndFutureState(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	a := launchAgent{
		launcher:  filepath.Join(home, ".local/bin/memoh"),
		plist:     filepath.Join(home, "Library/LaunchAgents/ai.memoh.client.plist"),
		domain:    "gui/501",
		launchctl: filepath.Join(home, "fake-launchctl"),
	}
	for _, dir := range []string{filepath.Dir(a.launcher), filepath.Join(home, "Library")} {
		if err = os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range map[string]string{a.launcher: "#!/bin/sh\nexit 1\n", a.launchctl: fakeLaunchctl} {
		if err = os.WriteFile(name, []byte(data), 0o700); err != nil { //nolint:gosec // G306: owner-only executable fixtures in a private temporary directory.
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	state := filepath.Join(home, ".config/memohd/service")
	args := []string{
		serverFlag, "https://example.invalid",
		workspaceFlag, "wks_01j9bjq7rkf0tbgt3a5c7w2ncd",
		workdirFlag, home,
		fileRootFlag, home,
		stateFlag, state,
	}
	argv := append([]string{a.launcher, "daemon", "run"}, args...)
	text := fmt.Sprintf("gui/501/ai.memoh.client = {\n\tactive count = 1\n\tpath = %s\n\ttype = LaunchAgent\n\tstate = running\n\n\tprogram = %s\n\targuments = {\n", a.plist, a.launcher)
	text += "\t\t" + strings.Join(argv, "\n\t\t") + "\n"
	writeAgentFile(t, filepath.Join(home, "running"), text+"\t}\n\tenvironment = {\n\t\tEXAMPLE => private-value\n\t}\n}\n")

	cmd, err := Parse(register, args)
	if err != nil {
		t.Fatal(err)
	}
	run := func(action string) error { cmd.action = action; return a.execute(t.Context(), cmd, io.Discard) }
	if err = run(preflight); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Lstat(a.plist); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preflight created an agent")
	}
	for _, action := range []string{register, stop, start, restart} {
		if err = run(action); err != nil {
			t.Fatal(action, err)
		}
		_, err = os.Lstat(filepath.Join(home, "loaded"))
		if (err == nil) != (action != stop) {
			t.Fatal("unexpected agent state", action, err)
		}
	}
	checkAgentPlist(t, a, args)
	plistText := readAgentFile(t, a.plist)
	for _, forbidden := range []string{
		"EnvironmentVariables",
		"XDG_STATE_HOME",
		"MEMOHD_TOKEN",
		"MEMOH_SETUP_TOKEN",
		"MEMOHD_SETUP_TOKEN",
		"mc_wk_",
		"mc_enr_",
		"credentials",
	} {
		if strings.Contains(plistText, forbidden) {
			t.Fatalf("LaunchAgent plist leaked forbidden entry %q", forbidden)
		}
	}

	if _, err = Parse(register, append(slices.Clone(args[:4]), workdirFlag, "/", fileRootFlag, "/")); err == nil {
		t.Fatal("accepted root as workdir")
	}
	if _, err = Parse(register, append(slices.Clone(args[:6]), fileRootFlag, "/")); err == nil {
		t.Fatal("accepted root as file root")
	}
	homeState := append(slices.Clone(args[:8]), stateFlag, home)
	if err = a.run(t.Context(), register, homeState, io.Discard); err == nil {
		t.Fatal("accepted home itself as state dir")
	}
	rootPlist := a
	rootPlist.plist = filepath.Join(home, agentLabel+".plist")
	if err = rootPlist.run(t.Context(), register, args, io.Discard); err == nil {
		t.Fatal("accepted plist directly in home root")
	}
	rootLauncher := a
	rootLauncher.launcher = filepath.Join(home, "memoh")
	if err = os.WriteFile(rootLauncher.launcher, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil { //nolint:gosec // G306: owner-only executable fixture in a private temporary directory.
		t.Fatal(err)
	}
	if err = rootLauncher.run(t.Context(), register, args, io.Discard); err == nil {
		t.Fatal("accepted launcher directly in home root")
	}
}

func TestLegacyLaunchAgentWithoutFileRootCanInspectStopUnregisterButNotActivate(t *testing.T) {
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
			a, args, root := agentFixture(t)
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
				stateDir:  args[9],
			}
			if err := os.MkdirAll(filepath.Dir(a.plist), 0o700); err != nil {
				t.Fatal(err)
			}
			legacyArgv := a.command(legacyReg)
			legacyPlist, err := encodePlist(legacyArgv)
			if err != nil {
				t.Fatal(err)
			}
			writeAgentFile(t, a.plist, legacyPlist)
			loadedDump := fmt.Sprintf("gui/501/ai.memoh.client = {\n\tactive count = 1\n\tpath = %s\n\ttype = LaunchAgent\n\tstate = running\n\n\tprogram = %s\n\targuments = {\n\t\t%s\n\t}\n}\n",
				a.plist, a.launcher, strings.Join(legacyArgv, "\n\t\t"))
			writeAgentFile(t, filepath.Join(root, "loaded"), loadedDump)

			gotPlist, err := a.read()
			if err != nil || gotPlist.info == nil || gotPlist.reg.fileRoot != tc.wantFileRoot(subProject) {
				t.Fatalf("read altered legacy file root: err=%v fileRoot=%q", err, gotPlist.reg.fileRoot)
			}

			var out bytes.Buffer
			if err = a.run(ctx, status, nil, &out); err != nil || out.String() != "ai.memoh.client: running\n" {
				t.Fatalf("legacy status failed: %q (%v)", out.String(), err)
			}

			plan, err := Prepare(args[1], subProject, filepath.Join(root, "service-state"))
			if err != nil {
				t.Fatal(err)
			}
			if _, _, pairingRoot := plan.Pairing(); pairingRoot != subProject {
				t.Fatalf("Prepare file root = %q, want %q", pairingRoot, subProject)
			}
			if err = a.execute(ctx, plan, io.Discard); !errors.Is(err, errExisting) {
				t.Fatalf("preflight accepted legacy LaunchAgent: %v", err)
			}
			if err = a.execute(ctx, CheckAbsent(), io.Discard); !errors.Is(err, errExisting) {
				t.Fatalf("CheckAbsent accepted legacy LaunchAgent: %v", err)
			}
			activeArgs := []string{serverFlag, args[1], workspaceFlag, args[3], workdirFlag, subProject, fileRootFlag, subProject, stateFlag, args[9]}
			if err = a.run(ctx, register, activeArgs, io.Discard); err == nil {
				t.Fatal("register overwrote legacy LaunchAgent")
			}
			for _, action := range []string{register, start, restart} {
				cmd, bindErr := plan.Bind(args[3], action)
				if bindErr != nil {
					t.Fatal(action, bindErr)
				}
				if execErr := a.execute(ctx, cmd, io.Discard); execErr == nil {
					t.Fatalf("active %s succeeded against legacy LaunchAgent", action)
				}
			}
			for _, action := range []string{preflight, register, start, restart} {
				if execErr := a.execute(ctx, Command{action: action, registration: legacyReg}, io.Discard); !errors.Is(execErr, errInvalid) {
					t.Fatalf("legacy %s was not rejected as invalid: %v", action, execErr)
				}
			}
			if readAgentFile(t, a.plist) != legacyPlist {
				t.Fatal("rejected activation modified legacy plist")
			}

			if err = a.run(ctx, stop, nil, io.Discard); err != nil {
				t.Fatalf("legacy stop failed: %v", err)
			}
			if _, err = os.Lstat(filepath.Join(root, "loaded")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("legacy stop did not unload service: %v", err)
			}
			if readAgentFile(t, a.plist) != legacyPlist {
				t.Fatal("stop modified legacy plist")
			}

			writeAgentFile(t, filepath.Join(root, "loaded"), loadedDump)
			if err = a.run(ctx, unregister, nil, io.Discard); err != nil {
				t.Fatalf("legacy unregister failed: %v", err)
			}
			if _, err = os.Lstat(a.plist); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("legacy plist remained after unregister: %v", err)
			}
		})
	}
}

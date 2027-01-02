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
	"time"
)

// Work only relative to the fixture executable. Never use HOME, the login
// session or the real launchctl, even when simulating manager failures.
const fakeLaunchctl = `#!/bin/sh
set -eu
cd "${0%/*}"
target=gui/501/ai.memoh.client
plist="$PWD/Library/LaunchAgents/ai.memoh.client.plist"
test -z "${MEMOH_TEST_UNTRUSTED_ENV+x}"
if test "$1" = kickstart && test "${2:-}" = -k; then
  printf 'kickstart -k\n' >> calls
else
  printf '%s\n' "$1" >> calls
fi
case "$1" in
  print)
    test "$#" = 2 && test "$2" = "$target" || exit 2
    if test -e rollback && test -e interrupt_print; then : > cancel_now; exec sleep 30; fi
    if test -e unavailable; then echo 'domain unavailable: private-value' >&2; exit 113; fi
    if test -e conflict; then cp conflict "$plist"; fi
    if test -e exiting; then
      if test -e hang_print; then exec sleep 30; fi
      if test -e print_transient; then rm print_transient; echo private-value >&2; exit 5; fi
      if test -e print_error; then cat print_error >&2; exit 113; fi
      if test -e malformed_exit; then cat malformed_exit; exit 0; fi
      if test -e delay; then mv delay terminating; cat loaded; exit 0; fi
      test ! -e terminating || {
        sed 's/state = running/state = terminating/' loaded
        rm terminating loaded
        exit 0
      }
    fi
    if test -e rollback && test -e takeover; then mv takeover "$plist"; fi
    if test -e exiting && test -e fail_rename; then
      rm "${plist%/*}"/.memoh-upd-*
      mv fail_rename rollback
    fi
    if ! test -e loaded; then
      if test -e swap_absent; then mv swap_absent "$plist"; fi
      echo 'Could not find service "ai.memoh.client" in domain for user gui: 501' >&2
      if test -e cancel_absent; then : > cancel_now; fi
      exit 113
    fi
    if test -e starting; then
      if test -e start_cancel; then : > cancel_now; fi
      if test -e start_drift; then mv start_drift "$plist"; fi
      if test -e start_foreign; then mv start_foreign loaded; rm -f starting; cat loaded; exit 0; fi
      if test -e start_unloaded; then rm -f loaded starting; echo 'Could not find service "ai.memoh.client" in domain for user gui: 501' >&2; exit 113; fi
      if test -e start_print_transient; then rm start_print_transient; echo private-value >&2; exit 5; fi
      if test -e start_old_pid; then mv start_old_pid start_phase1; cat loaded; exit 0; fi
      if test -e start_drop_fields; then mv start_drop_fields start_phase1; grep -vE '^\t(pid|runs) = ' loaded; exit 0; fi
      if test -e start_same_runs_forever; then cat loaded; exit 0; fi
      if test -e start_unidentified_then_transition; then mv start_unidentified_then_transition start_phase1; cat loaded; exit 0; fi
      if test -e start_phase1; then mv start_phase1 start_phase2; sed 's/state = running/state = spawn scheduled/' running; exit 0; fi
      if test -e start_phase2; then rm start_phase2 starting; cp running loaded; sed 's/state = running/state = not running/' running; exit 0; fi
      if test -e start_never_running; then sed 's/state = running/state = spawn scheduled/' running; exit 0; fi
      :
    fi
    cat loaded ;;
  bootstrap)
    test "$#" = 3 && test "$2" = gui/501 && test "$3" = "$plist" && test ! -e loaded || exit 2
    if test -e rollback && test -e interrupt_bootstrap; then : > cancel_now; exec sleep 30; fi
    /usr/bin/plutil -lint -- "$plist"
    if test -e fail; then echo 'private-value' >&2; exit 5; fi
    rm -f exiting
    if test -e bootstrap_delay; then
      rm bootstrap_delay
      : > starting
      : > start_phase1
      sed 's/state = running/state = spawn scheduled/' running > loaded
    else
      cp running loaded
    fi ;;
  kickstart)
    if test "$2" = -k; then shift; fi
    test "$#" = 2 && test "$2" = "$target" && test -f loaded || exit 2
    if test -e kickstart_fail; then echo 'private-value' >&2; exit 5; fi
    if test -e kickstart_hang_cancel; then : > cancel_now; exec sleep 30; fi
    if test -e kickstart_hang; then exec sleep 30; fi
    if test -e kickstart_throttle; then rm kickstart_throttle; sleep 0.2; fi
    if test -e kickstart_delay; then
      rm kickstart_delay
      : > starting
      : > start_phase1
      sed 's/state = running/state = spawn scheduled/' running > loaded
    elif test -e kickstart_never; then
      : > starting
      : > start_never_running
      sed 's/state = running/state = not running/' running > loaded
    elif test -e kickstart_unloaded; then
      : > starting
      : > start_unloaded
    elif test -e kickstart_drift; then
      : > starting
      if test -e start_drift_payload; then
        mv start_drift_payload start_drift
      else
        printf '<plist version="1.0"><dict><key>Label</key><string>other</string></dict></plist>\n' > start_drift
      fi
    elif test -e kickstart_old_pid; then
      rm kickstart_old_pid
      : > starting
      : > start_old_pid
    elif test -e kickstart_drop_fields; then
      rm kickstart_drop_fields
      : > starting
      : > start_drop_fields
    elif test -e kickstart_same_runs_forever; then
      : > starting
      : > start_same_runs_forever
    elif test -e kickstart_unidentified_transition; then
      rm kickstart_unidentified_transition
      : > starting
      : > start_unidentified_then_transition
    elif test -e kickstart_foreign; then
      : > starting
      sed 's|program = .*|program = /other/bin|' running > start_foreign
    elif test -e kickstart_cancel; then
      : > starting
      : > start_never_running
      : > start_cancel
    else
      cp running loaded
    fi ;;
  bootout)
    if test "$2" = -k; then shift; fi
    test "$#" = 2 && test "$2" = "$target" && test -f loaded || exit 2
    : > exiting
    if test -e hang_bootout; then exec sleep 30; fi
    if test -e fail; then echo 'private-value' >&2; exit 5; fi
    if test -e swap; then mv swap "$plist"; fi
    if ! test -e pending && ! test -e delay; then rm loaded; fi
    if test -e bootout_fail_unloaded; then echo private-value >&2; exit 5; fi ;;
  *) exit 2 ;;
esac
`

// Cancel on the first context check after the fake publishes a result.
// This also exercises cancellation after the child has already exited.
type cancelOnFile struct {
	context.Context
	cancel context.CancelFunc
	path   string
}

func (c cancelOnFile) Err() error {
	if _, err := os.Stat(c.path); err == nil {
		c.cancel()
	}
	return c.Context.Err()
}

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
		launcher:           filepath.Join(root, "Client & Co/bin/memoh"),
		plist:              filepath.Join(root, "Library/LaunchAgents/ai.memoh.client.plist"),
		domain:             "gui/501",
		launchctl:          filepath.Join(root, "fake-launchctl"),
		controlTimeout:     2 * time.Second,
		kickstartTimeout:   2 * time.Second,
		bootoutTimeout:     250 * time.Millisecond,
		startTimeout:       250 * time.Millisecond,
		bootoutPollInitial: 5 * time.Millisecond,
		bootoutPollMax:     20 * time.Millisecond,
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

func TestLaunchAgentTimeoutDefaults(t *testing.T) {
	var a launchAgent
	if a.cmdControlTimeout() != 10*time.Second || a.bootoutWaitTimeout() != 10*time.Second ||
		a.kickstartControlTimeout() != 20*time.Second || a.startWaitTimeout() != 20*time.Second ||
		a.bootoutInitialPoll() != 25*time.Millisecond || a.bootoutMaxPoll() != 200*time.Millisecond {
		t.Fatal("unexpected launchctl timeout or polling defaults")
	}
}

func loadedAgent(t *testing.T) (launchAgent, string) {
	t.Helper()
	a, args, root := agentFixture(t)
	if err := a.run(t.Context(), register, args, io.Discard); err != nil {
		t.Fatal(err)
	}
	writeAgentFile(t, filepath.Join(root, "calls"), "")
	return a, root
}

func checkBootoutCalls(t *testing.T, root string, wantPolls int) {
	t.Helper()
	calls := readAgentFile(t, filepath.Join(root, "calls"))
	_, after, ok := strings.Cut(calls, "bootout\n")
	if !ok || strings.Contains(after, "bootout") || (wantPolls >= 0 && after != strings.Repeat("print\n", wantPolls)) {
		t.Fatalf("unexpected launchctl sequence: %q", calls)
	}
}

func checkDelayedReplacement(t *testing.T, root string) {
	t.Helper()
	// Three observations until unloaded, then one more before activation.
	want := "print\nbootout\n" + strings.Repeat("print\n", 4) + "bootstrap\nprint\n"
	if calls := readAgentFile(t, filepath.Join(root, "calls")); calls != want {
		t.Fatalf("unexpected replacement sequence: %q", calls)
	}
}

func TestLaunchAgentWaitsForAbsence(t *testing.T) {
	for _, tc := range []struct {
		action, mode string
		polls        int
	}{
		{stop, "delay", 3},
		{unregister, "delay", 3},
		{unregister, "bootout_fail_unloaded", 1},
		{unregister, "print_transient", 2},
	} {
		t.Run(tc.action+"/"+tc.mode, func(t *testing.T) {
			a, root := loadedAgent(t)
			before := readAgentFile(t, a.plist)
			writeAgentFile(t, filepath.Join(root, tc.mode), "")
			var out bytes.Buffer
			if err := a.run(t.Context(), tc.action, nil, &out); err != nil || out.Len() != 0 {
				t.Fatalf("unexpected result: %v, output size %d", err, out.Len())
			}
			checkBootoutCalls(t, root, tc.polls)
			if tc.action == stop {
				if readAgentFile(t, a.plist) != before {
					t.Fatal("stop changed the plist")
				}
			} else if _, err := os.Stat(a.plist); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unregister left the plist: %v", err)
			}
		})
	}
}

func TestLaunchAgentUnloadedSnapshotNeedsNoBootout(t *testing.T) {
	a, root := loadedAgent(t)
	if err := os.Remove(filepath.Join(root, "loaded")); err != nil {
		t.Fatal(err)
	}
	snap, err := a.inspectSnapshot(t.Context())
	if err != nil || snap.State != SnapshotOwned || snap.Running {
		t.Fatalf("unexpected snapshot: %+v, %v", snap, err)
	}
	for _, cmd := range []Command{snap.Unregister(), CheckAbsent()} {
		if err = a.execute(t.Context(), cmd, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	if calls := readAgentFile(t, filepath.Join(root, "calls")); calls != strings.Repeat("print\n", 3) {
		t.Fatalf("unexpected manager calls: %q", calls)
	}
}

func TestLaunchAgentBootoutContext(t *testing.T) {
	for _, tc := range []struct {
		mode, marker string
		want         error
	}{
		{"delay", "terminating", context.Canceled},
		{"cancel_absent", "cancel_now", context.Canceled},
		{"hang_print", "", context.DeadlineExceeded},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			a, root := loadedAgent(t)
			a.bootoutTimeout = 2 * time.Second
			before := readAgentFile(t, a.plist)
			writeAgentFile(t, filepath.Join(root, tc.mode), "")
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			if tc.marker != "" {
				ctx = cancelOnFile{ctx, cancel, filepath.Join(root, tc.marker)}
			}
			if err := a.run(ctx, unregister, nil, io.Discard); !errors.Is(err, tc.want) {
				t.Fatalf("unregister returned %v, want %v", err, tc.want)
			}
			checkBootoutCalls(t, root, 1)
			if readAgentFile(t, a.plist) != before {
				t.Fatal("interrupted removal changed the plist")
			}
		})
	}
}

func TestLaunchAgentInterruptedIdentityCheck(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed=%t", changed), func(t *testing.T) {
			a, root := loadedAgent(t)
			p, err := a.read()
			if err != nil {
				t.Fatal(err)
			}
			before := readAgentFile(t, a.plist)
			if changed {
				swap := filepath.Join(root, "other")
				writeAgentFile(t, swap, before)
				if err = os.Rename(swap, a.plist); err != nil {
					t.Fatal(err)
				}
			}
			// The first context check in remove follows the identity read.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if err = a.remove(cancelOnFile{ctx, cancel, a.plist}, p); !errors.Is(err, context.Canceled) {
				t.Fatalf("interrupted unlink returned %v", err)
			}
			expired, stop := context.WithDeadline(t.Context(), time.Now())
			defer stop()
			if err = a.remove(expired, p); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expired unlink returned %v", err)
			}
			if readAgentFile(t, a.plist) != before {
				t.Fatal("interrupted unlink changed the plist")
			}
		})
	}
}

func TestLaunchAgentInterruptedFinalObservation(t *testing.T) {
	a, root := loadedAgent(t)
	before := readAgentFile(t, a.plist)
	writeAgentFile(t, filepath.Join(root, "swap_absent"), before)
	writeAgentFile(t, filepath.Join(root, "cancel_absent"), "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Let the first check after print pass. Interrupt the identity recheck.
	observed := false
	ctx = cancelOnFile{ctx, func() {
		if observed {
			cancel()
		}
		observed = true
	}, filepath.Join(root, "cancel_now")}
	if err := a.run(ctx, unregister, nil, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted observation returned %v", err)
	}
	checkBootoutCalls(t, root, 1)
	if readAgentFile(t, a.plist) != before {
		t.Fatal("interrupted observation changed the plist")
	}
}

func TestLaunchAgentControlContext(t *testing.T) {
	a, root := loadedAgent(t)
	writeAgentFile(t, filepath.Join(root, "exiting"), "")
	writeAgentFile(t, filepath.Join(root, "hang_print"), "")
	a.controlTimeout = 100 * time.Millisecond
	target := a.domain + "/" + agentLabel
	if out, err := a.control(t.Context(), "print", target); out != "" || !errors.Is(err, errLaunchctl) {
		t.Fatalf("command timeout returned %v, output size %d", err, len(out))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if out, err := a.control(ctx, "print", target); out != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled command returned %v, output size %d", err, len(out))
	}
	if calls := readAgentFile(t, filepath.Join(root, "calls")); calls != "print\n" {
		t.Fatalf("unexpected calls: %q", calls)
	}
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
}

func TestLaunchAgentRefusesUncertainRemoval(t *testing.T) {
	const missing = `Could not find service "ai.memoh.client"`
	for _, tc := range []struct {
		name, file, content string
		want                error
	}{
		{"fail", "fail", "", errLaunchctl},
		{"pending", "pending", "", errLaunchctl},
		{"swap", "swap", "", errAgent},
		{"swap at absence", "swap_absent", "", errAgent},
		{"hang bootout", "hang_bootout", "", errLaunchctl},
		{"hang print", "hang_print", "", errLaunchctl},
		{"unavailable", "print_error", "domain unavailable: private-value", errLaunchctl},
		{"mixed", "print_error", "permission denied: private-value\n" + missing, errLaunchctl},
		{"wrong label", "print_error", `Could not find service "ai.memoh.client.other"`, errLaunchctl},
		{"wrong domain", "print_error", missing + " in domain for user gui: 502", errLaunchctl},
		{"empty", "print_error", "", errLaunchctl},
		{"incomplete", "malformed_exit", "gui/501/ai.memoh.client = {\n\tstate = exiting\n", errAgent},
		{"ambiguous", "malformed_exit", "\tstate = terminating\n", errAgent},
		{"foreign", "malformed_exit", "", errAgent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, root := loadedAgent(t)
			original := readAgentFile(t, a.plist)
			content := tc.content
			switch tc.name {
			case "swap", "swap at absence":
				content = original
			case "ambiguous":
				content = readAgentFile(t, filepath.Join(root, "loaded")) + content
			case "foreign":
				content = strings.Replace(readAgentFile(t, filepath.Join(root, "loaded")), a.launcher, "/other", 1)
			}
			writeAgentFile(t, filepath.Join(root, tc.file), content)
			var out bytes.Buffer
			err := a.run(t.Context(), unregister, nil, &out)
			if !errors.Is(err, tc.want) || strings.Contains(err.Error(), "private-value") || out.Len() != 0 {
				t.Fatalf("unexpected bootout result: %v, output size %d", err, out.Len())
			}
			checkBootoutCalls(t, root, -1)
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

func TestLaunchAgentInspectSnapshotReplacingAndUnregister(t *testing.T) {
	ctx := t.Context()
	a, args, root := agentFixture(t)

	// Absent plist and absent launchd job returns SnapshotAbsent.
	snap, err := a.inspectSnapshot(ctx)
	if err != nil || snap.State != SnapshotAbsent || snap.Running {
		t.Fatalf("inspectSnapshot(absent) = (%+v, %v); want absent, nil", snap, err)
	}

	// Launchctl domain unavailable returns SnapshotUnknown + error.
	unavail := filepath.Join(root, "unavailable")
	writeAgentFile(t, unavail, "")
	if uSnap, uErr := a.inspectSnapshot(ctx); uErr == nil || uSnap.State != SnapshotUnknown {
		t.Fatalf("inspectSnapshot(unavailable) = (%+v, %v); want unknown, err", uSnap, uErr)
	}
	if err = os.Remove(unavail); err != nil {
		t.Fatal(err)
	}

	// Install service 1 and verify owned running snapshot and MatchesBinding.
	ws1 := args[3]
	ws2 := "wks_01j9bjq7rkf0tbgt3a5c7w2nce"
	project1 := args[5]
	stateBase := filepath.Join(root, "service-state")
	if err = os.MkdirAll(stateBase, 0o700); err != nil {
		t.Fatal(err)
	}
	state1 := filepath.Join(stateBase, ws1)
	plan1, err := Prepare(args[1], project1, stateBase)
	if err != nil {
		t.Fatal(err)
	}
	reg1, err := plan1.Bind(ws1, register)
	if err != nil {
		t.Fatal(err)
	}
	// Update fake launchctl running template for state1.
	runningPath := filepath.Join(root, "running")
	writeAgentFile(t, runningPath, strings.ReplaceAll(readAgentFile(t, runningPath), args[9], state1))

	if err = a.execute(ctx, reg1, io.Discard); err != nil {
		t.Fatalf("initial LaunchAgent register failed: %v", err)
	}
	snap1, err := a.inspectSnapshot(ctx)
	if err != nil {
		t.Fatalf("inspectSnapshot(running) error: %v", err)
	}
	if snap1.State != SnapshotOwned || !snap1.Running || snap1.Launcher != a.launcher ||
		snap1.Server != args[1] || snap1.WorkspaceID != ws1 || snap1.Workdir != project1 ||
		snap1.FileRoot != project1 || snap1.StateDir != state1 || snap1.LegacyNoFiles {
		t.Fatalf("unexpected darwin owned snapshot: %+v", snap1)
	}
	if !snap1.MatchesBinding(args[1], ws1, project1, state1, false) {
		t.Fatal("MatchesBinding rejected exact darwin match")
	}
	if snap1.MatchesBinding(args[1], ws2, project1, state1, false) ||
		snap1.MatchesBinding(args[1], ws1, project1, state1, true) {
		t.Fatal("MatchesBinding accepted mismatched darwin binding")
	}

	// Stopped/unloaded LaunchAgent still inspects as owned with Running=false.
	if err = a.run(ctx, stop, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	stoppedSnap, err := a.inspectSnapshot(ctx)
	if err != nil || stoppedSnap.State != SnapshotOwned || stoppedSnap.Running {
		t.Fatalf("inspectSnapshot(stopped) = (%+v, %v); want owned/not-running", stoppedSnap, err)
	}
	// Restart service 1 for replacement test.
	if err = a.execute(ctx, reg1, io.Discard); err != nil {
		t.Fatal(err)
	}

	// Preflight with Replacing(snap1) accepts exact prior service and rejects invalid snapshots.
	project2 := filepath.Join(root, "project two")
	if err = os.Mkdir(project2, 0o700); err != nil {
		t.Fatal(err)
	}
	plan2, err := Prepare("https://replacement.invalid", project2, stateBase)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.execute(ctx, plan2, io.Discard); !errors.Is(err, errExisting) {
		t.Fatalf("plain preflight = %v; want errExisting", err)
	}
	if err = a.execute(ctx, plan2.Replacing(snap1), io.Discard); err != nil {
		t.Fatalf("Replacing(snap1) preflight failed: %v", err)
	}
	if err = a.execute(ctx, plan2.Replacing(Snapshot{State: SnapshotForeign, Err: errAgent}), io.Discard); err == nil {
		t.Fatal("Replacing(foreign) preflight unexpectedly succeeded")
	}
	if err = a.execute(ctx, (Snapshot{State: SnapshotForeign}).Unregister(), io.Discard); err == nil {
		t.Fatal("foreign Snapshot.Unregister unexpectedly succeeded")
	}

	// Update fake launchctl running template for ws2, then replace via Bind(ws2, register).
	state2 := filepath.Join(stateBase, ws2)
	reg2Args := []string{
		serverFlag, "https://replacement.invalid", workspaceFlag, ws2,
		workdirFlag, project2, fileRootFlag, project2, stateFlag, state2,
	}
	argv2 := append([]string{a.launcher, "daemon", "run"}, reg2Args...)
	running2 := fmt.Sprintf("gui/501/ai.memoh.client = {\n\tactive count = 1\n\tpath = %s\n\ttype = LaunchAgent\n\tstate = running\n\n\tprogram = %s\n\targuments = {\n\t\t%s\n\t}\n}\n",
		a.plist, a.launcher, strings.Join(argv2, "\n\t\t"))
	writeAgentFile(t, runningPath, running2)

	reg2, err := plan2.Replacing(snap1).Bind(ws2, register)
	if err != nil {
		t.Fatal(err)
	}
	writeAgentFile(t, filepath.Join(root, "calls"), "")
	writeAgentFile(t, filepath.Join(root, "delay"), "")
	if err = a.execute(ctx, reg2, io.Discard); err != nil {
		t.Fatalf("Replacing(snap1) register ws2 failed: %v", err)
	}
	checkDelayedReplacement(t, root)
	snap2, err := a.inspectSnapshot(ctx)
	if err != nil || snap2.State != SnapshotOwned || !snap2.Running ||
		!snap2.MatchesBinding("https://replacement.invalid", ws2, project2, state2, false) {
		t.Fatalf("inspectSnapshot(ws2) = (%+v, %v)", snap2, err)
	}

	// Stale snap1 is rejected by Replacing preflight and Unregister.
	if err = a.execute(ctx, plan2.Replacing(snap1), io.Discard); !errors.Is(err, errExisting) {
		t.Fatalf("stale Replacing(snap1) preflight = %v; want errExisting", err)
	}
	if err = a.execute(ctx, snap1.Unregister(), io.Discard); !errors.Is(err, errAgent) {
		t.Fatalf("stale snap1.Unregister() = %v; want errAgent", err)
	}
	if _, statErr := os.Lstat(a.plist); statErr != nil {
		t.Fatalf("stale snap1.Unregister deleted replacement plist: %v", statErr)
	}

	// Exact snap2.Unregister removes the plist and is idempotent on repeat.
	if err = a.execute(ctx, snap2.Unregister(), io.Discard); err != nil {
		t.Fatalf("exact snap2.Unregister() failed: %v", err)
	}
	if _, statErr := os.Lstat(a.plist); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("plist remained after exact Unregister: %v", statErr)
	}
	if err = a.execute(ctx, snap2.Unregister(), io.Discard); err != nil {
		t.Fatalf("repeat snap2.Unregister() on absent plist = %v; want nil", err)
	}

	// Legacy no-files plist inspects as owned with LegacyNoFiles=true; edited plist inspects as foreign.
	legacyReg := registration{server: args[1], workspace: ws1, workdir: project1, stateDir: state1}
	legacyPlist, err := encodePlist(a.command(legacyReg))
	if err != nil {
		t.Fatal(err)
	}
	writeAgentFile(t, a.plist, legacyPlist)
	legacySnap, err := a.inspectSnapshot(ctx)
	if err != nil || legacySnap.State != SnapshotOwned || !legacySnap.LegacyNoFiles || legacySnap.Running {
		t.Fatalf("inspectSnapshot(legacy) = (%+v, %v); want owned/LegacyNoFiles/not-running", legacySnap, err)
	}
	if !legacySnap.MatchesBinding(args[1], ws1, project1, state1, true) {
		t.Fatal("MatchesBinding rejected legacy darwin binding")
	}

	writeAgentFile(t, a.plist, "<plist version=\"1.0\"><dict><key>Label</key><string>other</string></dict></plist>\n")
	foreignSnap, err := a.inspectSnapshot(ctx)
	if err != nil || foreignSnap.State != SnapshotForeign || !errors.Is(foreignSnap.Err, errAgent) {
		t.Fatalf("inspectSnapshot(foreign) = (%+v, %v); want foreign/errAgent, nil", foreignSnap, err)
	}
}

func TestLaunchAgentWaitForRunning(t *testing.T) {
	ctx := t.Context()
	bindAction := func(t *testing.T, args []string, action string) Command {
		t.Helper()
		cmd, err := Parse(register, args)
		if err != nil {
			t.Fatal(err)
		}
		cmd.action = action
		return cmd
	}

	t.Run("restart waits through spawn scheduled and not running then status passes", func(t *testing.T) {
		a, args, root := agentFixture(t)
		a.startTimeout = 2 * time.Second
		reg, err := Parse("register", args)
		if err != nil {
			t.Fatal(err)
		}
		if err = a.execute(ctx, reg, io.Discard); err != nil {
			t.Fatal(err)
		}

		writeAgentFile(t, filepath.Join(root, "calls"), "")
		writeAgentFile(t, filepath.Join(root, "kickstart_delay"), "")
		writeAgentFile(t, filepath.Join(root, "start_print_transient"), "")
		restartCmd := bindAction(t, args, restart)
		if err = a.execute(ctx, restartCmd, io.Discard); err != nil {
			t.Fatalf("restart during transient launchd startup failed: %v", err)
		}
		calls := readAgentFile(t, filepath.Join(root, "calls"))
		if got := strings.Count(calls, "kickstart -k\n"); got != 1 {
			t.Fatalf("kickstart -k invocations = %d; want 1 (%q)", got, calls)
		}
		if got := strings.Count(calls, "print\n"); got < 5 {
			t.Fatalf("expected bounded print polling through transient error/spawn scheduled/not running/running, got %q", calls)
		}
		var out bytes.Buffer
		statusCmd, err := Parse("status", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = a.execute(ctx, statusCmd, &out); err != nil || out.String() != agentLabel+": running\n" {
			t.Fatalf("immediate status after restart = (%q, %v)", out.String(), err)
		}
	})

	t.Run("restart waits past still-exiting old pid until new pid enters running", func(t *testing.T) {
		a, args, root := agentFixture(t)
		a.startTimeout = 2 * time.Second
		runningPath := filepath.Join(root, "running")
		baseRunning := readAgentFile(t, runningPath)
		oldRunning := strings.TrimSuffix(baseRunning, "}\n") + "\tpid = 19185\n\truns = 1\n}\n"
		newRunning := strings.TrimSuffix(baseRunning, "}\n") + "\tpid = 27559\n\truns = 2\n}\n"
		writeAgentFile(t, runningPath, oldRunning)

		reg, err := Parse("register", args)
		if err != nil {
			t.Fatal(err)
		}
		if err = a.execute(ctx, reg, io.Discard); err != nil {
			t.Fatal(err)
		}

		// Update running template to new PID while loaded still holds old PID 19185.
		writeAgentFile(t, runningPath, newRunning)
		writeAgentFile(t, filepath.Join(root, "calls"), "")
		writeAgentFile(t, filepath.Join(root, "kickstart_old_pid"), "")
		restartCmd := bindAction(t, args, restart)
		if err = a.execute(ctx, restartCmd, io.Discard); err != nil {
			t.Fatalf("restart waiting for old pid teardown failed: %v", err)
		}
		if loaded := readAgentFile(t, filepath.Join(root, "loaded")); !strings.Contains(loaded, "pid = 27559") {
			t.Fatalf("expected waitForRunning to observe new pid 27559, loaded = %q", loaded)
		}
		calls := readAgentFile(t, filepath.Join(root, "calls"))
		if got := strings.Count(calls, "kickstart -k\n"); got != 1 {
			t.Fatalf("kickstart -k invocations = %d; want 1 (%q)", got, calls)
		}
	})

	t.Run("restart identity edge cases", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			oldFields string
			newFields string
			marker    string
			wantToken string
		}{
			{
				name:      "runs without pid waits for runs increment",
				oldFields: "\truns = 1\n",
				newFields: "\truns = 2\n",
				marker:    "kickstart_old_pid",
				wantToken: "runs = 2",
			},
			{
				name:      "dropped pid/runs fields on first poll do not prematurely confirm",
				oldFields: "\tpid = 19185\n\truns = 1\n",
				newFields: "\tpid = 27559\n\truns = 2\n",
				marker:    "kickstart_drop_fields",
				wantToken: "pid = 27559",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, args, root := agentFixture(t)
				a.startTimeout = 2 * time.Second
				runningPath := filepath.Join(root, "running")
				base := readAgentFile(t, runningPath)
				writeAgentFile(t, runningPath, strings.TrimSuffix(base, "}\n")+tc.oldFields+"}\n")
				reg, err := Parse("register", args)
				if err != nil {
					t.Fatal(err)
				}
				if err = a.execute(ctx, reg, io.Discard); err != nil {
					t.Fatal(err)
				}
				writeAgentFile(t, runningPath, strings.TrimSuffix(base, "}\n")+tc.newFields+"}\n")
				writeAgentFile(t, filepath.Join(root, "calls"), "")
				writeAgentFile(t, filepath.Join(root, tc.marker), "")
				if err = a.execute(ctx, bindAction(t, args, restart), io.Discard); err != nil {
					t.Fatalf("%s failed: %v", tc.name, err)
				}
				if loaded := readAgentFile(t, filepath.Join(root, "loaded")); !strings.Contains(loaded, tc.wantToken) {
					t.Fatalf("%s: loaded missing %q:\n%s", tc.name, tc.wantToken, loaded)
				}
			})
		}

		t.Run("reused pid without runs succeeds after observing non-running transition", func(t *testing.T) {
			a, args, root := agentFixture(t)
			a.startTimeout = 2 * time.Second
			runningPath := filepath.Join(root, "running")
			base := readAgentFile(t, runningPath)
			samePID := strings.TrimSuffix(base, "}\n") + "\tpid = 19185\n}\n"
			writeAgentFile(t, runningPath, samePID)
			reg, err := Parse("register", args)
			if err != nil {
				t.Fatal(err)
			}
			if err = a.execute(ctx, reg, io.Discard); err != nil {
				t.Fatal(err)
			}
			writeAgentFile(t, filepath.Join(root, "calls"), "")
			writeAgentFile(t, filepath.Join(root, "kickstart_old_pid"), "")
			if err = a.execute(ctx, bindAction(t, args, restart), io.Discard); err != nil {
				t.Fatalf("reused pid after transition should succeed, got %v", err)
			}
			if got := strings.Count(readAgentFile(t, filepath.Join(root, "calls")), "print\n"); got < 5 {
				t.Fatalf("expected polling past stale pid + transition, got %d prints", got)
			}
		})

		t.Run("new pid with missing runs confirms immediately without intermediate transition", func(t *testing.T) {
			a, args, root := agentFixture(t)
			a.startTimeout = 2 * time.Second
			runningPath := filepath.Join(root, "running")
			base := readAgentFile(t, runningPath)
			writeAgentFile(t, runningPath, strings.TrimSuffix(base, "}\n")+"\tpid = 19185\n\truns = 1\n}\n")
			reg, err := Parse("register", args)
			if err != nil {
				t.Fatal(err)
			}
			if err = a.execute(ctx, reg, io.Discard); err != nil {
				t.Fatal(err)
			}
			// New instance omits runs entirely and enters running with new PID 27559 without observable transition.
			writeAgentFile(t, runningPath, strings.TrimSuffix(base, "}\n")+"\tpid = 27559\n}\n")
			writeAgentFile(t, filepath.Join(root, "calls"), "")
			if err = a.execute(ctx, bindAction(t, args, restart), io.Discard); err != nil {
				t.Fatalf("restart with new pid and missing runs failed: %v", err)
			}
			calls := readAgentFile(t, filepath.Join(root, "calls"))
			if got := strings.Count(calls, "print\n"); got != 2 {
				t.Fatalf("expected immediate confirmation on new pid (2 prints), got %q", calls)
			}
			if loaded := readAgentFile(t, filepath.Join(root, "loaded")); !strings.Contains(loaded, "pid = 27559") {
				t.Fatalf("expected loaded pid = 27559, got %q", loaded)
			}
		})

		t.Run("unidentified prior requires confirmation tick and catches delayed transition", func(t *testing.T) {
			a, args, root := agentFixture(t)
			a.startTimeout = 2 * time.Second
			reg, err := Parse("register", args)
			if err != nil {
				t.Fatal(err)
			}
			if err = a.execute(ctx, reg, io.Discard); err != nil {
				t.Fatal(err)
			}
			writeAgentFile(t, filepath.Join(root, "calls"), "")
			writeAgentFile(t, filepath.Join(root, "kickstart_unidentified_transition"), "")
			if err = a.execute(ctx, bindAction(t, args, restart), io.Discard); err != nil {
				t.Fatalf("unidentified prior delayed transition failed: %v", err)
			}
			if got := strings.Count(readAgentFile(t, filepath.Join(root, "calls")), "print\n"); got < 5 {
				t.Fatalf("expected confirmation re-check to catch delayed transition, got %d prints", got)
			}
		})

		t.Run("old instance with unchanged runs staying running fails closed on timeout", func(t *testing.T) {
			a, args, root := agentFixture(t)
			a.startTimeout = 120 * time.Millisecond
			runningPath := filepath.Join(root, "running")
			base := readAgentFile(t, runningPath)
			writeAgentFile(t, runningPath, strings.TrimSuffix(base, "}\n")+"\truns = 1\n}\n")
			reg, err := Parse("register", args)
			if err != nil {
				t.Fatal(err)
			}
			if err = a.execute(ctx, reg, io.Discard); err != nil {
				t.Fatal(err)
			}
			writeAgentFile(t, filepath.Join(root, "calls"), "")
			writeAgentFile(t, filepath.Join(root, "kickstart_same_runs_forever"), "")
			err = a.execute(ctx, bindAction(t, args, restart), io.Discard)
			if !errors.Is(err, errNotRunning) {
				t.Fatalf("stuck old instance err = %v; want errNotRunning", err)
			}
			if got := strings.Count(readAgentFile(t, filepath.Join(root, "calls")), "print\n"); got < 3 {
				t.Fatalf("expected repeated bounded polling before timeout, got %d prints", got)
			}
		})
	})

	t.Run("start from non-running waits for running", func(t *testing.T) {
		a, args, root := agentFixture(t)
		a.startTimeout = 2 * time.Second
		reg, err := Parse("register", args)
		if err != nil {
			t.Fatal(err)
		}
		if err = a.execute(ctx, reg, io.Discard); err != nil {
			t.Fatal(err)
		}
		loaded := strings.Replace(readAgentFile(t, filepath.Join(root, "running")), "state = running", "state = not running", 1)
		writeAgentFile(t, filepath.Join(root, "loaded"), loaded)
		writeAgentFile(t, filepath.Join(root, "calls"), "")
		writeAgentFile(t, filepath.Join(root, "kickstart_delay"), "")
		startCmd := bindAction(t, args, start)
		if err = a.execute(ctx, startCmd, io.Discard); err != nil {
			t.Fatalf("start from non-running failed: %v", err)
		}
		calls := readAgentFile(t, filepath.Join(root, "calls"))
		if got := strings.Count(calls, "kickstart\n"); got != 1 || strings.Contains(calls, "kickstart -k") {
			t.Fatalf("start must call kickstart without -k exactly once, got %q", calls)
		}
		if got := strings.Count(calls, "print\n"); got < 4 {
			t.Fatalf("start must poll until running, got %q", calls)
		}
		if curLoaded := readAgentFile(t, filepath.Join(root, "loaded")); !strings.Contains(curLoaded, "state = running") {
			t.Fatalf("expected loaded state = running after start returned, got %q", curLoaded)
		}
	})

	t.Run("bootstrap waits when launchd initially reports spawn scheduled", func(t *testing.T) {
		a, args, root := agentFixture(t)
		a.startTimeout = 2 * time.Second
		writeAgentFile(t, filepath.Join(root, "bootstrap_delay"), "")
		reg, err := Parse("register", args)
		if err != nil {
			t.Fatal(err)
		}
		if err = a.execute(ctx, reg, io.Discard); err != nil {
			t.Fatalf("register during delayed bootstrap failed: %v", err)
		}
		calls := readAgentFile(t, filepath.Join(root, "calls"))
		if got := strings.Count(calls, "bootstrap\n"); got != 1 {
			t.Fatalf("bootstrap invocations = %d; want 1 (%q)", got, calls)
		}
		if got := strings.Count(calls, "print\n"); got < 4 {
			t.Fatalf("expected bounded print polling after bootstrap, got %q", calls)
		}
	})

	t.Run("restart timeout when daemon never enters running fails closed", func(t *testing.T) {
		a, args, root := agentFixture(t)
		a.startTimeout = 120 * time.Millisecond
		reg, err := Parse("register", args)
		if err != nil {
			t.Fatal(err)
		}
		if err = a.execute(ctx, reg, io.Discard); err != nil {
			t.Fatal(err)
		}
		writeAgentFile(t, filepath.Join(root, "calls"), "")
		writeAgentFile(t, filepath.Join(root, "kickstart_never"), "")
		restartCmd := bindAction(t, args, restart)
		err = a.execute(ctx, restartCmd, io.Discard)
		if !errors.Is(err, errNotRunning) {
			t.Fatalf("restart never-running err = %v; want errNotRunning", err)
		}
		calls := readAgentFile(t, filepath.Join(root, "calls"))
		if got := strings.Count(calls, "kickstart -k\n"); got != 1 {
			t.Fatalf("kickstart -k must never be retried, got %d (%q)", got, calls)
		}
		if got := strings.Count(calls, "print\n"); got < 3 {
			t.Fatalf("expected multiple bounded observation polls before timeout, got %q", calls)
		}
	})

	t.Run("restart fails immediately if service is unloaded during wait", func(t *testing.T) {
		a, args, root := agentFixture(t)
		a.startTimeout = 2 * time.Second
		reg, err := Parse("register", args)
		if err != nil {
			t.Fatal(err)
		}
		if err = a.execute(ctx, reg, io.Discard); err != nil {
			t.Fatal(err)
		}
		writeAgentFile(t, filepath.Join(root, "calls"), "")
		writeAgentFile(t, filepath.Join(root, "kickstart_unloaded"), "")
		restartCmd := bindAction(t, args, restart)
		err = a.execute(ctx, restartCmd, io.Discard)
		if !errors.Is(err, errNotRunning) {
			t.Fatalf("restart unloaded err = %v; want errNotRunning", err)
		}
		calls := readAgentFile(t, filepath.Join(root, "calls"))
		if got := strings.Count(calls, "print\n"); got != 2 {
			t.Fatalf("unloaded service must fail on first post-kickstart observation without extra polls, got %q", calls)
		}
	})

	t.Run("restart detects plist ownership drift and foreign label takeover", func(t *testing.T) {
		for _, marker := range []string{"kickstart_drift", "kickstart_foreign"} {
			t.Run(marker, func(t *testing.T) {
				a, args, root := agentFixture(t)
				a.startTimeout = 2 * time.Second
				reg, err := Parse("register", args)
				if err != nil {
					t.Fatal(err)
				}
				if err = a.execute(ctx, reg, io.Discard); err != nil {
					t.Fatal(err)
				}
				writeAgentFile(t, filepath.Join(root, marker), "")
				restartCmd := bindAction(t, args, restart)
				err = a.execute(ctx, restartCmd, io.Discard)
				if !errors.Is(err, errAgent) {
					t.Fatalf("%s err = %v; want errAgent", marker, err)
				}
			})
		}
	})

	t.Run("restart honors context cancellation during wait", func(t *testing.T) {
		a, args, root := agentFixture(t)
		a.startTimeout = 5 * time.Second
		reg, err := Parse("register", args)
		if err != nil {
			t.Fatal(err)
		}
		if err = a.execute(ctx, reg, io.Discard); err != nil {
			t.Fatal(err)
		}
		writeAgentFile(t, filepath.Join(root, "kickstart_cancel"), "")
		restartCmd := bindAction(t, args, restart)
		baseCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		cancelCtx := cancelOnFile{Context: baseCtx, cancel: cancel, path: filepath.Join(root, "cancel_now")}
		err = a.execute(cancelCtx, restartCmd, io.Discard) //nolint:contextcheck // cancelOnFile wraps baseCtx derived from t.Context().
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled restart err = %v; want context.Canceled", err)
		}
	})
	t.Run("kickstart command failure fails closed without leaking stderr", func(t *testing.T) {
		a, args, root := agentFixture(t)
		reg, err := Parse("register", args)
		if err != nil {
			t.Fatal(err)
		}
		if err = a.execute(ctx, reg, io.Discard); err != nil {
			t.Fatal(err)
		}
		writeAgentFile(t, filepath.Join(root, "kickstart_fail"), "")
		restartCmd := bindAction(t, args, restart)
		err = a.execute(ctx, restartCmd, io.Discard)
		if !errors.Is(err, errLaunchctl) || strings.Contains(err.Error(), "private-value") {
			t.Fatalf("kickstart fail err = %v; want errLaunchctl without private-value", err)
		}
	})

	t.Run("restart survives launchd throttle window exceeding cmdControlTimeout using kickstartTimeout", func(t *testing.T) {
		a, args, root := agentFixture(t)
		runningPath := filepath.Join(root, "running")
		base := readAgentFile(t, runningPath)
		writeAgentFile(t, runningPath, strings.TrimSuffix(base, "}\n")+"\tpid = 13530\n\truns = 1\n}\n")

		reg, err := Parse("register", args)
		if err != nil {
			t.Fatal(err)
		}
		if err = a.execute(ctx, reg, io.Discard); err != nil {
			t.Fatal(err)
		}

		// First restart: runs 1 -> 2.
		writeAgentFile(t, runningPath, strings.TrimSuffix(base, "}\n")+"\tpid = 14022\n\truns = 2\n}\n")
		a.startTimeout = 2 * time.Second
		if err = a.execute(ctx, bindAction(t, args, restart), io.Discard); err != nil {
			t.Fatalf("first restart failed: %v", err)
		}

		// Second back-to-back restart: simulate launchd's 10s ThrottleInterval exceeding
		// cmdControlTimeout (100ms) while staying inside kickstartTimeout (2s) and startTimeout (2s).
		a.controlTimeout = 100 * time.Millisecond
		a.kickstartTimeout = 2 * time.Second
		writeAgentFile(t, runningPath, strings.TrimSuffix(base, "}\n")+"\tpid = 14115\n\truns = 3\n}\n")
		writeAgentFile(t, filepath.Join(root, "calls"), "")
		writeAgentFile(t, filepath.Join(root, "kickstart_throttle"), "")
		writeAgentFile(t, filepath.Join(root, "kickstart_delay"), "")
		if err = a.execute(ctx, bindAction(t, args, restart), io.Discard); err != nil {
			t.Fatalf("throttled second restart failed: %v", err)
		}
		calls := readAgentFile(t, filepath.Join(root, "calls"))
		if got := strings.Count(calls, "kickstart -k\n"); got != 1 {
			t.Fatalf("throttled restart must invoke kickstart -k exactly once, got %q", calls)
		}
		if loaded := readAgentFile(t, filepath.Join(root, "loaded")); !strings.Contains(loaded, "pid = 14115") || !strings.Contains(loaded, "runs = 3") {
			t.Fatalf("expected throttled restart to converge on pid=14115/runs=3, got %q", loaded)
		}
	})

	t.Run("kickstart exceeding kickstartTimeout fails closed without retry", func(t *testing.T) {
		a, args, root := agentFixture(t)
		reg, err := Parse("register", args)
		if err != nil {
			t.Fatal(err)
		}
		if err = a.execute(ctx, reg, io.Discard); err != nil {
			t.Fatal(err)
		}
		a.kickstartTimeout = 100 * time.Millisecond
		writeAgentFile(t, filepath.Join(root, "calls"), "")
		writeAgentFile(t, filepath.Join(root, "kickstart_hang"), "")
		err = a.execute(ctx, bindAction(t, args, restart), io.Discard)
		if !errors.Is(err, errLaunchctl) {
			t.Fatalf("kickstart hang err = %v; want errLaunchctl", err)
		}
		calls := readAgentFile(t, filepath.Join(root, "calls"))
		if got := strings.Count(calls, "kickstart -k\n"); got != 1 {
			t.Fatalf("kickstart -k must not be retried on timeout, got %q", calls)
		}
	})

	t.Run("restart honors context cancellation while kickstart is blocked in throttle window", func(t *testing.T) {
		a, args, root := agentFixture(t)
		reg, err := Parse("register", args)
		if err != nil {
			t.Fatal(err)
		}
		if err = a.execute(ctx, reg, io.Discard); err != nil {
			t.Fatal(err)
		}
		a.kickstartTimeout = 5 * time.Second
		writeAgentFile(t, filepath.Join(root, "kickstart_hang_cancel"), "")
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				if _, statErr := os.Stat(filepath.Join(root, "cancel_now")); statErr == nil {
					cancel()
					return
				}
				select {
				case <-runCtx.Done():
					return
				case <-time.After(5 * time.Millisecond):
				}
			}
		}()
		err = a.execute(runCtx, bindAction(t, args, restart), io.Discard)
		cancel()
		<-done
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled throttled kickstart err = %v; want context.Canceled", err)
		}
	})
}

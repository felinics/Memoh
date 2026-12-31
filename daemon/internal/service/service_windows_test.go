package service

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestPersonalTaskDefinition(t *testing.T) {
	const sid = "S-1-5-21-11-22-33-1001"
	const launcher = `C:\Users\Alice\Memoh App\bin\memoh.exe`
	active := registration{server: "https://example.test", workspace: workspaceID, workdir: projectDir, fileRoot: projectDir, stateDir: stateDir}
	task := scheduledTask{launcher: launcher, sid: sid, expected: taskArguments(active)}
	data, err := taskXML(launcher, filepath.Dir(launcher), sid, task.expected)
	if err != nil || !task.accepts(data) {
		t.Fatal("expected the current launcher and registration", err)
	}
	task.expected = ""
	if !task.accepts(data) {
		t.Fatal("status must recognize the installed task")
	}
	if parsed, _, ok := task.activeRegistration(data); !ok || parsed.fileRoot != projectDir {
		t.Fatalf("activeRegistration rejected active task: ok=%t fileRoot=%q", ok, parsed.fileRoot)
	}
	task.expected = "different flags"
	if task.accepts(data) {
		t.Fatal("registration must not replace a different workspace")
	}

	// Legacy tasks without --file-root or with a parent --file-root remain
	// recognizable for read-only inspection, stop, and unregister, but must
	// never auto-fill fileRoot or pass active activation checks.
	for _, tc := range []struct {
		name     string
		fileRoot string
	}{
		{"missing file root", ""},
		{"mismatched parent file root", `C:\Projects`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacy := registration{server: "https://example.test", workspace: workspaceID, workdir: projectDir, fileRoot: tc.fileRoot, stateDir: stateDir}
			legacyXML, xmlErr := taskXML(launcher, filepath.Dir(launcher), sid, taskArguments(legacy))
			if xmlErr != nil {
				t.Fatal(xmlErr)
			}
			inspect := scheduledTask{launcher: launcher, sid: sid}
			if !inspect.accepts(legacyXML) {
				t.Fatal("read-only inspection must recognize legacy task")
			}
			parsed, _, ok := inspect.parseRegistration(legacyXML, false)
			if !ok || parsed.fileRoot != tc.fileRoot {
				t.Fatalf("legacy parse altered fileRoot: ok=%t fileRoot=%q want %q", ok, parsed.fileRoot, tc.fileRoot)
			}
			if _, _, ok = inspect.activeRegistration(legacyXML); ok {
				t.Fatal("activeRegistration accepted legacy task")
			}
			activeCheck := scheduledTask{launcher: launcher, sid: sid, expected: taskArguments(active)}
			if activeCheck.accepts(legacyXML) {
				t.Fatal("active registration accepted legacy task for reuse or overwrite")
			}
		})
	}

	plan, err := Prepare("https://example.test", projectDir, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if origin, id, root := plan.Pairing(); origin != "https://example.test" || id != "" || root != projectDir {
		t.Fatalf("Prepare Pairing = (%q, %q, %q)", origin, id, root)
	}
	if _, err = Parse(register, []string{serverFlag, "https://example.test", workspaceFlag, workspaceID, workdirFlag, projectDir}); !errors.Is(err, errInvalid) {
		t.Fatalf("Parse accepted missing file root: %v", err)
	}
	if _, err = Parse(register, []string{serverFlag, "https://example.test", workspaceFlag, workspaceID, workdirFlag, projectDir, fileRootFlag, `C:\Projects`}); !errors.Is(err, errInvalid) {
		t.Fatalf("Parse accepted mismatched file root: %v", err)
	}
}

func TestWindowsConfigureTaskAllowsHomeWorkdir(t *testing.T) {
	const (
		sid         = "S-1-5-21-11-22-33-1001"
		expectedErr = "expected a trusted server and a safe absolute local working directory"
	)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	appData := filepath.Join(home, "AppData", "Roaming")
	localState := filepath.Join(home, "AppData", "Local", "Memoh")
	launcherDir := filepath.Join(home, "App", "bin")
	launcher := filepath.Join(launcherDir, "memoh.exe")
	homeRootLauncher := filepath.Join(home, "memoh.exe")
	nonHome := filepath.Join(home, "Projects")
	otherState := filepath.Join(base, "state")
	for _, dir := range []string{appData, launcherDir, nonHome, otherState} {
		if err = os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, exe := range []string{launcher, homeRootLauncher} {
		if err = os.WriteFile(exe, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("USERPROFILE", home)
	t.Setenv("AppData", appData)

	defaultState := filepath.Join(appData, "memohd")
	args := []string{serverFlag, "https://example.test:9443", workspaceFlag, workspaceID, workdirFlag, home, fileRootFlag, home}
	cmd, err := Parse(register, args)
	if err != nil {
		t.Fatal(err)
	}
	cmd.action = preflight
	got, err := cmd.configureTask(&scheduledTask{sid: sid, name: taskLabel + "-" + sid, launcher: launcher})
	if err != nil {
		t.Fatalf("preflight configureTask failed: %v", err)
	}
	wantDefault := taskArguments(registration{server: "https://example.test:9443", workspace: workspaceID, workdir: home, fileRoot: home, stateDir: defaultState})
	if got.expected != wantDefault {
		t.Fatalf("preflight configureTask expected=%q want=%q", got.expected, wantDefault)
	}

	explicitArgs := append(slices.Clone(args), stateFlag, localState)
	explicitCmd, err := Parse(register, explicitArgs)
	if err != nil {
		t.Fatal(err)
	}
	got, err = explicitCmd.configureTask(&scheduledTask{sid: sid, name: taskLabel + "-" + sid, launcher: launcher})
	if err != nil {
		t.Fatalf("register configureTask failed: %v", err)
	}
	wantExplicit := taskArguments(registration{server: "https://example.test:9443", workspace: workspaceID, workdir: home, fileRoot: home, stateDir: localState})
	if got.expected != wantExplicit {
		t.Fatalf("register configureTask expected=%q want=%q", got.expected, wantExplicit)
	}

	volumeRoot := filepath.VolumeName(home) + `\`
	for _, tc := range []struct {
		name     string
		launcher string
		reg      registration
	}{
		{"missing file root", launcher, registration{server: "https://example.test:9443", workspace: workspaceID, workdir: home, stateDir: localState}},
		{"mismatched file root", launcher, registration{server: "https://example.test:9443", workspace: workspaceID, workdir: nonHome, fileRoot: home, stateDir: localState}},
		{"volume root", launcher, registration{server: "https://example.test:9443", workspace: workspaceID, workdir: volumeRoot, fileRoot: volumeRoot, stateDir: otherState}},
		{"state equals home", launcher, registration{server: "https://example.test:9443", workspace: workspaceID, workdir: home, fileRoot: home, stateDir: home}},
		{"reverse containment", launcher, registration{server: "https://example.test:9443", workspace: workspaceID, workdir: home, fileRoot: home, stateDir: filepath.Dir(home)}},
		{"non-home overlap", launcher, registration{server: "https://example.test:9443", workspace: workspaceID, workdir: nonHome, fileRoot: nonHome, stateDir: filepath.Join(nonHome, "state")}},
		{"install state overlap", launcher, registration{server: "https://example.test:9443", workspace: workspaceID, workdir: home, fileRoot: home, stateDir: filepath.Join(launcherDir, "state")}},
		{"launcher in home root", homeRootLauncher, registration{server: "https://example.test:9443", workspace: workspaceID, workdir: home, fileRoot: home, stateDir: otherState}},
		{"launcher dir as project", launcher, registration{server: "https://example.test:9443", workspace: workspaceID, workdir: launcherDir, fileRoot: launcherDir, stateDir: localState}},
	} {
		bad := Command{action: register, registration: tc.reg}
		if _, err = bad.configureTask(&scheduledTask{sid: sid, name: taskLabel + "-" + sid, launcher: tc.launcher}); err == nil || err.Error() != expectedErr {
			t.Fatalf("case %q: got err=%v, want %q", tc.name, err, expectedErr)
		}
	}
}

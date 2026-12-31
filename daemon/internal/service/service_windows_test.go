package service

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestPersonalTaskDefinition(t *testing.T) {
	const sid = "S-1-5-21-11-22-33-1001"
	const launcher = `C:\Users\Alice\Memoh App\bin\memoh.exe`
	r := registration{server: "https://example.test", workspace: workspaceID, workdir: projectDir, stateDir: stateDir}
	task := scheduledTask{launcher: launcher, sid: sid, expected: taskArguments(r)}
	data, err := taskXML(launcher, filepath.Dir(launcher), sid, task.expected)
	if err != nil || !task.accepts(data) {
		t.Fatal("expected the current launcher and registration", err)
	}
	task.expected = ""
	if !task.accepts(data) {
		t.Fatal("status must recognize the installed task")
	}
	task.expected = "different flags"
	if task.accepts(data) {
		t.Fatal("registration must not replace a different workspace")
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
		{"volume root", launcher, registration{server: "https://example.test:9443", workspace: workspaceID, workdir: volumeRoot, stateDir: otherState}},
		{"state equals home", launcher, registration{server: "https://example.test:9443", workspace: workspaceID, workdir: home, stateDir: home}},
		{"reverse containment", launcher, registration{server: "https://example.test:9443", workspace: workspaceID, workdir: home, stateDir: filepath.Dir(home)}},
		{"non-home overlap", launcher, registration{server: "https://example.test:9443", workspace: workspaceID, workdir: nonHome, stateDir: filepath.Join(nonHome, "state")}},
		{"install state overlap", launcher, registration{server: "https://example.test:9443", workspace: workspaceID, workdir: home, stateDir: filepath.Join(launcherDir, "state")}},
		{"launcher in home root", homeRootLauncher, registration{server: "https://example.test:9443", workspace: workspaceID, workdir: home, stateDir: otherState}},
		{"launcher dir as project", launcher, registration{server: "https://example.test:9443", workspace: workspaceID, workdir: launcherDir, stateDir: localState}},
	} {
		bad := Command{action: register, registration: tc.reg}
		if _, err = bad.configureTask(&scheduledTask{sid: sid, name: taskLabel + "-" + sid, launcher: tc.launcher}); err == nil || err.Error() != expectedErr {
			t.Fatalf("case %q: got err=%v, want %q", tc.name, err, expectedErr)
		}
	}
}

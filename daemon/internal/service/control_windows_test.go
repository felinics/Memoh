package service

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
)

const (
	workspaceID = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
	projectDir  = `C:\Projects\Example Repo`
	stateDir    = `C:\Users\Alice\AppData\Local\Memoh`
)

type fakeTask struct {
	states                 []string
	calls                  []string
	foreign, changedOnStop bool
}

func (f *fakeTask) matches() bool { return !f.foreign }
func (f *fakeTask) state() (string, error) {
	if len(f.states) == 0 {
		return "", errTask
	}
	st := f.states[0]
	if len(f.states) > 1 {
		f.states = f.states[1:]
	}
	return st, nil
}

func (f *fakeTask) start() error {
	f.calls = append(f.calls, "start")
	return nil
}

func (f *fakeTask) stop() error {
	f.calls = append(f.calls, "stop")
	f.foreign = f.changedOnStop
	return nil
}

func (f *fakeTask) remove() error {
	f.calls = append(f.calls, "delete")
	return nil
}

func TestWindowsTaskControls(t *testing.T) {
	for _, tc := range []struct {
		name, action string
		service      *fakeTask
		calls        []string
		failure      bool
	}{
		{"restart without deleting", restart, &fakeTask{states: []string{running, stopped, starting, running}}, []string{"stop", "start"}, false},
		{"stop without deleting", stop, &fakeTask{states: []string{running, stopped}}, []string{"stop"}, false},
		{"restart changed task", restart, &fakeTask{states: []string{running, stopped}, changedOnStop: true}, []string{"stop"}, true},
		{"start once", register, &fakeTask{states: []string{stopped, stopped, starting, running}}, []string{"start"}, false},
		{"already starting", register, &fakeTask{states: []string{starting, running}}, nil, false},
		{"start failed", register, &fakeTask{states: []string{stopped, starting, stopped}}, []string{"start"}, true},
		{"foreign task", register, &fakeTask{foreign: true, states: []string{stopped}}, nil, true},
		{"foreign task removal", unregister, &fakeTask{foreign: true, states: []string{running}}, nil, true},
		{"wait for shutdown", unregister, &fakeTask{states: []string{running, running, stopped}}, []string{"stop", "delete"}, false},
		{"already stopped", unregister, &fakeTask{states: []string{stopped}}, []string{"delete"}, false},
		{"stalled shutdown", unregister, &fakeTask{states: []string{running, running}}, []string{"stop"}, true},
		{"changed after stop", unregister, &fakeTask{states: []string{running, stopped}, changedOnStop: true}, []string{"stop"}, true},
		{"unknown state", unregister, &fakeTask{states: []string{"unknown"}}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				err := control(t.Context(), tc.service, tc.action, io.Discard)
				if (err != nil) != tc.failure || !slices.Equal(tc.service.calls, tc.calls) {
					t.Fatalf("control: %v; calls: %v", err, tc.service.calls)
				}
			})
		})
	}
}

func TestWindowsStatusOnlyReportsState(t *testing.T) {
	var out strings.Builder
	if !errors.Is(control(t.Context(), nil, status, &out), errMissing) || control(t.Context(), nil, unregister, &out) != nil {
		t.Fatal("an absent service must not be reported as running or require removal")
	}
	for _, state := range []string{running, stopped, starting} {
		out.Reset()
		s := &fakeTask{states: []string{state}}
		err := control(t.Context(), s, status, &out)
		if (err == nil) != (state == running) || out.String() != "Memoh: "+state+"\n" || len(s.calls) > 0 {
			t.Fatalf("status: %q, %v; calls: %v", out.String(), err, s.calls)
		}
	}
}

func TestWindowsRegistrationRejectsSecretsAndAmbiguousPaths(t *testing.T) {
	legacyArgs := []string{"--server=https://example.test:9443", workspaceFlag, workspaceID, workdirFlag, projectDir}
	if _, ok := taskRegistration(legacyArgs, stateDir); ok {
		t.Fatal("active taskRegistration accepted missing file root")
	}
	legacy, ok := installedTaskRegistration(legacyArgs, stateDir)
	if !ok || legacy.fileRoot != "" || !slices.Equal(legacy.flags(), []string{serverFlag, "https://example.test:9443", workspaceFlag, workspaceID, workdirFlag, projectDir, stateFlag, stateDir}) {
		t.Fatalf("unexpected legacy stored flags: ok=%t fileRoot=%q flags=%v", ok, legacy.fileRoot, legacy.flags())
	}
	parentRoot := append(slices.Clone(legacyArgs), fileRootFlag, `C:\Projects`, stateFlag, `D:\State`)
	if _, ok = taskRegistration(parentRoot, stateDir); ok {
		t.Fatal("active taskRegistration accepted mismatched parent file root")
	}
	legacyParent, ok := installedTaskRegistration(parentRoot, stateDir)
	if !ok || legacyParent.fileRoot != `C:\Projects` || legacyParent.stateDir != `D:\State` {
		t.Fatal("legacy installedTaskRegistration lost explicit state or parent file root")
	}

	args := append(slices.Clone(legacyArgs), fileRootFlag, projectDir)
	r, ok := taskRegistration(args, stateDir)
	if !ok || !slices.Equal(r.flags(), []string{serverFlag, "https://example.test:9443", workspaceFlag, workspaceID, workdirFlag, projectDir, fileRootFlag, projectDir, stateFlag, stateDir}) {
		t.Fatalf("unexpected stored flags: %v", r.flags())
	}
	custom := append(slices.Clone(args), stateFlag, `D:\State`)
	r, ok = taskRegistration(custom, stateDir)
	if !ok || r.fileRoot != projectDir || r.stateDir != `D:\State` {
		t.Fatal("lost explicit state or file root")
	}
	ordinary := `C:\Projects\amc_enr_tools\jwt_tools`
	if _, ok = taskRegistration(append(slices.Clone(legacyArgs[:4]), ordinary, fileRootFlag, ordinary), stateDir); !ok {
		t.Fatal("rejected ordinary project name")
	}
	for _, tail := range [][]string{
		{workspaceFlag, workspaceID},
		{serverFlag, "https://other.test"},
		{"--external-helper", `C:\tool.exe`},
		{"--profile", "dev"},
		{"--token=mc_wk_fake"},
		{"--"},
		{"unexpected"},
		{stateFlag},
		{stateFlag, ""},
		{stateFlag, projectDir + `\state`},
		{stateFlag, `c:\projects`},
	} {
		if _, ok = taskRegistration(append(slices.Clone(args), tail...), stateDir); ok {
			t.Fatalf("accepted invalid service flags: %q", tail)
		}
	}
	for _, tail := range [][]string{
		{fileRootFlag, `C:\Project`},
		{fileRootFlag, `C:\Projects`, stateFlag, `C:\Projects\sibling`},
	} {
		if _, ok = taskRegistration(append(slices.Clone(legacyArgs), tail...), stateDir); ok {
			t.Fatalf("accepted invalid file-root flags: %q", tail)
		}
		if _, ok = installedTaskRegistration(append(slices.Clone(legacyArgs), tail...), stateDir); ok {
			t.Fatalf("installedTaskRegistration accepted invalid file-root flags: %q", tail)
		}
	}
	for _, bad := range []string{
		`C:\`, `C:local`, `..\repo`, `C:\work\..\repo`, `C:\work\\repo`, `C:\Path.`, `C:\Path `,
		`C:\temp\NUL.txt`, `C:\temp\con`, `C:\COM1`, `C:\app:stream`, `C:\short~1`, `\\server\share`, `\\?\C:\path`,
		`C:\%USERPROFILE%`, `C:\a" --token`, `D:\mc_enr_secret`, `C:\mc_wk_secret`, "C:\\bad\nnext",
	} {
		if _, ok = taskRegistration(append(slices.Clone(legacyArgs[:4]), bad, fileRootFlag, bad), stateDir); ok {
			t.Fatalf("accepted unsafe path %q", bad)
		}
	}
	for _, bad := range []string{"http://localhost.attacker.example", "http://192.168.1.25", "https://user:pass@host", "https://host/path", "https://host?", "https://host#secret", "https://[host]", "https://host:65536", "https://host:0", "https://"} {
		if _, ok = taskRegistration(append([]string{serverFlag, bad}, args[1:]...), stateDir); ok {
			t.Fatalf("accepted unsafe origin %q", bad)
		}
	}
	for _, omitted := range [][]string{args[1:], args[:3], {args[0], workdirFlag, projectDir, fileRootFlag, projectDir}, {args[0], workspaceFlag, "wks_invalid", workdirFlag, projectDir, fileRootFlag, projectDir}} {
		if _, ok = taskRegistration(omitted, stateDir); ok {
			t.Fatal("accepted incomplete service registration")
		}
	}
}

func TestWindowsRegistrationAllowsHomeState(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	appData := filepath.Join(home, "AppData", "Local", "Memoh")
	futureState := filepath.Join(home, "AppData", "Roaming", "memohd")
	nonHome := filepath.Join(home, "Projects")
	otherState := filepath.Join(base, "state")
	for _, dir := range []string{appData, nonHome, otherState} {
		if err = os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("USERPROFILE", home)

	legacyArgs := []string{serverFlag, "https://example.test:9443", workspaceFlag, workspaceID, workdirFlag, home}
	if _, ok := taskRegistration(legacyArgs, appData); ok {
		t.Fatal("active taskRegistration accepted home registration without file root")
	}
	legacy, ok := installedTaskRegistration(legacyArgs, appData)
	wantLegacy := []string{serverFlag, "https://example.test:9443", workspaceFlag, workspaceID, workdirFlag, home, stateFlag, appData}
	if !ok || legacy.fileRoot != "" || !slices.Equal(legacy.flags(), wantLegacy) {
		t.Fatalf("unexpected legacy home flags: ok=%v flags=%v", ok, legacy.flags())
	}

	args := append(slices.Clone(legacyArgs), fileRootFlag, home)
	r, ok := taskRegistration(args, appData)
	want := []string{serverFlag, "https://example.test:9443", workspaceFlag, workspaceID, workdirFlag, home, fileRootFlag, home, stateFlag, appData}
	if !ok || !slices.Equal(r.flags(), want) {
		t.Fatalf("unexpected default home flags: ok=%v flags=%v", ok, r.flags())
	}
	if r, ok = taskRegistration(args, futureState); !ok || r.stateDir != futureState {
		t.Fatalf("rejected future state dir inside home: ok=%v state=%q", ok, r.stateDir)
	}
	withState := append(slices.Clone(args), stateFlag, appData)
	if r, ok = taskRegistration(withState, futureState); !ok || r.fileRoot != home || r.stateDir != appData {
		t.Fatalf("rejected explicit home file root and state: ok=%v root=%q state=%q", ok, r.fileRoot, r.stateDir)
	}
	repoInsideHome := []string{serverFlag, "https://example.test:9443", workspaceFlag, workspaceID, workdirFlag, filepath.Join(home, "repo"), fileRootFlag, home, stateFlag, appData}
	if _, ok = taskRegistration(repoInsideHome, futureState); ok {
		t.Fatal("active taskRegistration accepted mismatched workdir and file root")
	}
	if _, ok = installedTaskRegistration(repoInsideHome, futureState); !ok {
		t.Fatal("legacy installedTaskRegistration rejected repo workdir inside home file root with home state")
	}
	if _, ok = taskRegistration(append(slices.Clone(args), stateFlag, otherState), futureState); !ok {
		t.Fatal("rejected separate state dir with home workdir")
	}

	volumeRoot := filepath.VolumeName(home) + `\`
	for _, bad := range [][]string{
		{serverFlag, "https://example.test:9443", workspaceFlag, workspaceID, workdirFlag, volumeRoot, fileRootFlag, volumeRoot, stateFlag, otherState},
		append(slices.Clone(args), stateFlag, home),
		append(slices.Clone(args), stateFlag, strings.ToLower(home)),
		append(slices.Clone(args), stateFlag, filepath.Dir(home)),
		append(slices.Clone(legacyArgs), fileRootFlag, nonHome, stateFlag, appData),
		{serverFlag, "https://example.test:9443", workspaceFlag, workspaceID, workdirFlag, nonHome, fileRootFlag, nonHome, stateFlag, filepath.Join(nonHome, "state")},
	} {
		if _, ok = taskRegistration(bad, futureState); ok {
			t.Fatalf("accepted invalid home registration: %q", bad)
		}
	}
}

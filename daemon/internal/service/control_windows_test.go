package service

import (
	"errors"
	"io"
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
	args := []string{"--server=https://example.test:9443", workspaceFlag, workspaceID, workdirFlag, projectDir}
	r, ok := taskRegistration(args, stateDir)
	if !ok || !slices.Equal(r.flags(), []string{serverFlag, "https://example.test:9443", workspaceFlag, workspaceID, workdirFlag, projectDir, stateFlag, stateDir}) {
		t.Fatalf("unexpected stored flags: %v", r.flags())
	}
	custom := append(slices.Clone(args), fileRootFlag, `C:\Projects`, stateFlag, `D:\State`)
	r, ok = taskRegistration(custom, stateDir)
	if !ok || r.fileRoot != `C:\Projects` || r.stateDir != `D:\State` {
		t.Fatal("lost explicit state or file root")
	}
	if _, ok = taskRegistration(append(slices.Clone(args[:4]), `C:\Projects\amc_enr_tools\jwt_tools`), stateDir); !ok {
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
		{fileRootFlag, `C:\Project`},
		{fileRootFlag, `C:\Projects`, stateFlag, `C:\Projects\sibling`},
	} {
		if _, ok = taskRegistration(append(slices.Clone(args), tail...), stateDir); ok {
			t.Fatalf("accepted invalid service flags: %q", tail)
		}
	}
	for _, bad := range []string{
		`C:\`, `C:local`, `..\repo`, `C:\work\..\repo`, `C:\work\\repo`, `C:\Path.`, `C:\Path `,
		`C:\temp\NUL.txt`, `C:\temp\con`, `C:\COM1`, `C:\app:stream`, `C:\short~1`, `\\server\share`, `\\?\C:\path`,
		`C:\%USERPROFILE%`, `C:\a" --token`, `D:\mc_enr_secret`, `C:\mc_wk_secret`, "C:\\bad\nnext",
	} {
		if _, ok = taskRegistration(append(slices.Clone(args[:4]), bad), stateDir); ok {
			t.Fatalf("accepted unsafe path %q", bad)
		}
	}
	for _, bad := range []string{"http://localhost.attacker.example", "http://192.168.1.25", "https://user:pass@host", "https://host/path", "https://host?", "https://host#secret", "https://[host]", "https://host:65536", "https://host:0", "https://"} {
		if _, ok = taskRegistration(append([]string{serverFlag, bad}, args[1:]...), stateDir); ok {
			t.Fatalf("accepted unsafe origin %q", bad)
		}
	}
	for _, omitted := range [][]string{args[1:], args[:3], {args[0], workdirFlag, projectDir}, {args[0], workspaceFlag, "wks_invalid", workdirFlag, projectDir}} {
		if _, ok = taskRegistration(omitted, stateDir); ok {
			t.Fatal("accepted incomplete service registration")
		}
	}
}

//go:build windows

package service

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestOneShotTaskXMLUsesLeastPrivilege(t *testing.T) {
	data, err := oneShotTaskXML(`C:\Users\Alice\AppData\Roaming\memohd\service\update\0123456789abcdef\memoh.exe`, `C:\Users\Alice\AppData\Roaming\memohd\service\update\0123456789abcdef`, "S-1-5-21-11-22-33-1001", "__self-update --transaction 0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"<LogonType>InteractiveToken</LogonType>",
		"<RunLevel>LeastPrivilege</RunLevel>",
		"<ExecutionTimeLimit>PT15M</ExecutionTimeLimit>",
		"<MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>",
	} {
		if !strings.Contains(data, want) {
			t.Fatalf("one-shot task XML missing %s:\n%s", want, data)
		}
	}
	if strings.Contains(data, "<LogonTrigger>") {
		t.Fatalf("one-shot update task must not register a LogonTrigger:\n%s", data)
	}
}

func TestWindowsUpdateActiveRegistrationRejectsLegacyTasks(t *testing.T) {
	const (
		sid      = "S-1-5-21-11-22-33-1001"
		launcher = `C:\Users\Alice\Memoh App\bin\memoh.exe`
	)
	task := &scheduledTask{sid: sid, name: taskLabel + "-" + sid, launcher: launcher}
	for _, tc := range []struct {
		name     string
		fileRoot string
		wantOK   bool
	}{
		{"active matching file root", projectDir, true},
		{"legacy missing file root", "", false},
		{"legacy parent file root", `C:\Projects`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := registration{
				server:    "https://example.test",
				workspace: workspaceID,
				workdir:   projectDir,
				fileRoot:  tc.fileRoot,
				stateDir:  stateDir,
			}
			args := taskArguments(reg)
			xmlData, err := taskXML(launcher, filepath.Dir(launcher), sid, args)
			if err != nil {
				t.Fatal(err)
			}
			gotReg, gotArgs, ok := task.activeRegistration(xmlData)
			if ok != tc.wantOK {
				t.Fatalf("activeRegistration ok=%t, want %t", ok, tc.wantOK)
			}
			if tc.wantOK && (gotArgs != args || gotReg.fileRoot != projectDir) {
				t.Fatalf("activeRegistration returned args=%q fileRoot=%q", gotArgs, gotReg.fileRoot)
			}
			if !task.accepts(xmlData) {
				t.Fatal("read-only accepts must still recognize valid installed task")
			}
		})
	}
}

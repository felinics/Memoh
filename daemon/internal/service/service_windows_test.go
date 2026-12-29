package service

import (
	"path/filepath"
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

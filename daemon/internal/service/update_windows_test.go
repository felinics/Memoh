//go:build windows

package service

import (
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

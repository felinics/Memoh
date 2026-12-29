package service

import (
	"strings"
	"testing"
)

func TestLogonTaskBindsUserAndAction(t *testing.T) {
	const (
		sid      = "S-1-5-21-11-22-33-1001"
		dir      = `C:\Users\Alice\Memoh App\bin`
		launcher = dir + `\memoh.exe`
		args     = `daemon run --workdir "C:\Users\Alice\Code"`
	)
	data, err := taskXML(launcher, dir, sid, args)
	if err != nil || !strings.Contains(data, "<LogonTrigger>") || !strings.Contains(data, "<RunLevel>LeastPrivilege</RunLevel>") || !strings.Contains(data, "<ExecutionTimeLimit>PT0S</ExecutionTimeLimit>") {
		t.Fatal("invalid logon definition", err)
	}
	if got, ok := checkedTaskArguments("\ufeff"+`<?xml version="1.0" encoding="UTF-16"?>`+data, launcher, dir, sid); !ok || got != args {
		t.Fatal("failed logon task round trip", data)
	}
	for _, pair := range [][2]string{
		{sid, "S-1-5-18"},
		{"InteractiveToken", "Password"},
		{"LeastPrivilege", "HighestAvailable"},
		{"daemon run", "daemon connect"},
		{"</Actions>", "<ComHandler/></Actions>"},
		{"</Triggers>", "<BootTrigger/></Triggers>"},
		{"PT0S", "PT72H"},
		{"<StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>", ""},
		{"<DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>", ""},
		{"</Settings>", "<Enabled>false</Enabled></Settings>"},
		{"</Settings>", "<RunOnlyIfIdle>true</RunOnlyIfIdle></Settings>"},
		{"memoh.exe", "other.exe"},
		{"--workdir", "--profile"},
		{"ai.memoh.logon:", "foreign:"},
	} {
		if _, ok := checkedTaskArguments(strings.Replace(data, pair[0], pair[1], 1), launcher, dir, sid); ok {
			t.Errorf("accepted modified %s", pair[0])
		}
	}
}

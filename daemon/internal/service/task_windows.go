package service

import (
	"path/filepath"

	"golang.org/x/sys/windows"
)

func taskArguments(r registration) string {
	return windows.ComposeCommandLine(append([]string{"daemon", "run"}, r.flags()...))
}

func (t *scheduledTask) accepts(raw string) bool {
	arguments, ok := checkedTaskArguments(raw, t.launcher, filepath.Dir(t.launcher), t.sid)
	if !ok {
		return false
	}
	if t.expected != "" {
		return arguments == t.expected
	}
	args, err := windows.DecomposeCommandLine(arguments)
	if err != nil || len(args) < 2 || args[0] != "daemon" || args[1] != "run" {
		return false
	}
	r, ok := taskRegistration(args[2:], "")
	return ok && taskArguments(r) == arguments
}

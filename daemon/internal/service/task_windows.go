package service

import (
	"path/filepath"

	"golang.org/x/sys/windows"
)

func taskArguments(r registration) string {
	return windows.ComposeCommandLine(append([]string{"daemon", "run"}, r.flags()...))
}

func (t *scheduledTask) parseRegistration(raw string, requireActive bool) (registration, string, bool) {
	arguments, ok := checkedTaskArguments(raw, t.launcher, filepath.Dir(t.launcher), t.sid)
	if !ok {
		return registration{}, "", false
	}
	args, err := windows.DecomposeCommandLine(arguments)
	if err != nil || len(args) < 2 || args[0] != "daemon" || args[1] != "run" {
		return registration{}, "", false
	}
	var r registration
	if requireActive {
		r, ok = taskRegistration(args[2:], "")
	} else {
		r, ok = installedTaskRegistration(args[2:], "")
	}
	if !ok || taskArguments(r) != arguments {
		return registration{}, "", false
	}
	return r, arguments, true
}

func (t *scheduledTask) activeRegistration(raw string) (registration, string, bool) {
	return t.parseRegistration(raw, true)
}

func (t *scheduledTask) accepts(raw string) bool {
	if t.expected != "" {
		arguments, ok := checkedTaskArguments(raw, t.launcher, filepath.Dir(t.launcher), t.sid)
		return ok && arguments == t.expected
	}
	_, _, ok := t.parseRegistration(raw, false)
	return ok
}

func (t *scheduledTask) snapshotFromXML(raw, state string) Snapshot {
	r, args, ok := t.parseRegistration(raw, false)
	if !ok {
		return Snapshot{State: SnapshotForeign, Err: errForeign}
	}
	return Snapshot{
		State:         SnapshotOwned,
		Running:       state == running,
		Launcher:      t.launcher,
		Server:        r.server,
		WorkspaceID:   r.workspace,
		Workdir:       r.workdir,
		FileRoot:      r.fileRoot,
		StateDir:      r.stateDir,
		LegacyNoFiles: r.fileRoot == "",
		definition:    args,
	}
}

func (t *scheduledTask) matchesPriorXML(raw string) bool {
	if !t.prior.validOwned(t.launcher) {
		return false
	}
	_, args, ok := t.parseRegistration(raw, false)
	return ok && args == t.prior.definition
}

func (t *scheduledTask) preflightExisting(rawXML string, hasXML bool) error {
	if !t.prior.active || t.prior.absent {
		return errExisting
	}
	if !hasXML {
		return errForeign
	}
	if t.matchesPriorXML(rawXML) {
		return nil
	}
	if _, _, owned := t.parseRegistration(rawXML, false); owned {
		return errExisting
	}
	return errForeign
}

//go:build linux || darwin

package proc

import (
	"errors"
	"strings"
)

// ScriptSpec builds a fixed-size PTY Spec that runs script through /bin/sh -c.
func ScriptSpec(script string, env, overrides []string, dir string) (Spec, error) {
	return ScriptSpecWithInterpreter(script, defaultPosixShell, env, overrides, dir)
}

// ScriptSpecWithInterpreter builds a fixed-size PTY Spec that runs script
// through the requested interpreter (defaulting to /bin/sh when empty).
func ScriptSpecWithInterpreter(script, interpreter string, env, overrides []string, dir string) (Spec, error) {
	if script == "" {
		return Spec{}, errEmptyCommand
	}
	if strings.ContainsRune(script, 0) {
		return Spec{}, errors.New("proc: script contains NUL byte")
	}
	var args []string
	trimmed := strings.TrimSpace(interpreter)
	if trimmed == "" || trimmed == defaultPosixShell {
		args = []string{defaultPosixShell, "-c", script}
	} else {
		resolved, err := ResolveInterpreter(trimmed)
		if err != nil {
			return Spec{}, err
		}
		args = make([]string, 0, len(resolved.Args)+2)
		args = append(args, resolved.Executable)
		args = append(args, resolved.Args...)
		args = append(args, script)
	}
	size := DefaultPTYSize
	return Spec{
		Args:      args,
		Env:       env,
		Overrides: overrides,
		Dir:       dir,
		TTY:       &size,
	}, nil
}

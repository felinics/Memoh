//go:build linux || darwin

package proc

import (
	"errors"
	"strings"
)

// ScriptSpecWithInterpreter builds a Spec that runs script through the requested
// interpreter (defaulting to /bin/sh when empty). With tty it uses a fixed-size
// PTY; otherwise it has a writable input pipe and the caller supplies the
// output files.
func ScriptSpecWithInterpreter(script, interpreter string, tty bool, env, overrides []string, dir string) (Spec, error) {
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
	return withStreams(Spec{Args: args, Env: env, Overrides: overrides, Dir: dir}, tty), nil
}

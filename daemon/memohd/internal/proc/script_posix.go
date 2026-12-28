//go:build linux || darwin

package proc

import (
	"errors"
	"strings"
)

// ScriptSpec builds a fixed-size PTY Spec that runs script through /bin/sh -c.
func ScriptSpec(script string, env, overrides []string, dir string) (Spec, error) {
	if script == "" {
		return Spec{}, errEmptyCommand
	}
	if strings.ContainsRune(script, 0) {
		return Spec{}, errors.New("proc: script contains NUL byte")
	}
	size := DefaultPTYSize
	return Spec{
		Args:      []string{"/bin/sh", "-c", script},
		Env:       env,
		Overrides: overrides,
		Dir:       dir,
		TTY:       &size,
	}, nil
}

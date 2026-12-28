//go:build windows

package proc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

const maxWindowsCmdLine = 32767

// ScriptSpec builds a fixed-size ConPTY Spec that passes script natively to
// the system cmd.exe via /D /S /C without falling back to stdin piping.
func ScriptSpec(script string, env, overrides []string, dir string) (Spec, error) {
	if script == "" {
		return Spec{}, errEmptyCommand
	}
	if strings.ContainsAny(script, "\x00\r\n") {
		return Spec{}, errors.New("proc: Windows cmd.exe script cannot contain NUL or newline characters")
	}
	sysDir, err := windows.GetSystemDirectory()
	if err != nil {
		return Spec{}, fmt.Errorf("proc: locate system directory: %w", err)
	}
	cmdExe := filepath.Join(sysDir, "cmd.exe")
	info, err := os.Stat(cmdExe)
	if err != nil || !info.Mode().IsRegular() {
		return Spec{}, &StartError{Reason: ReasonProgramNotFound, Err: fmt.Errorf("proc: locate cmd.exe: %w", err)}
	}
	rawCmdLine, err := windowsScriptCommandLine(cmdExe, script)
	if err != nil {
		return Spec{}, err
	}
	size := DefaultPTYSize
	return Spec{
		Args:       []string{cmdExe, "/D", "/S", "/C", script},
		RawCmdLine: rawCmdLine,
		Env:        env,
		Overrides:  overrides,
		Dir:        dir,
		TTY:        &size,
	}, nil
}

// /S makes cmd.exe strip only the outer quotes and run the inner text verbatim.
func windowsScriptCommandLine(cmdExe, script string) (string, error) {
	line := `"` + cmdExe + `" /D /S /C "` + script + `"`
	if len(utf16.Encode([]rune(line))) >= maxWindowsCmdLine {
		return "", errors.New("proc: Windows command line exceeds length limit")
	}
	return line, nil
}

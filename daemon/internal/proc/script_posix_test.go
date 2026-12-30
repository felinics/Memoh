//go:build linux || darwin

package proc_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/daemon/internal/proc"
	"github.com/felinics/memoh/v2/daemon/internal/proc/proctest"
)

func TestScriptSpecRejectsEmptyAndNUL(t *testing.T) {
	t.Parallel()
	if _, err := proc.ScriptSpecWithInterpreter("", "", false, nil, nil, ""); err == nil {
		t.Fatal("accepted empty script")
	}
	if _, err := proc.ScriptSpecWithInterpreter("echo hi\x00bye", "", false, nil, nil, ""); err == nil {
		t.Fatal("accepted script containing NUL")
	}
}

func TestScriptSpecRunsVerbatimScriptInFixedPTY(t *testing.T) {
	t.Parallel()
	script := "printf 'size='; stty size\nprintf 'q=%s\\n' \"hello 'world'\"\nread -r name\nprintf 'hi=%s\\n' \"$name\"\n"
	spec, err := proc.ScriptSpecWithInterpreter(script, "", true, proc.Environment(t.TempDir()), nil, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(spec.Args, []string{"/bin/sh", "-c", script}) {
		t.Fatalf("unexpected Args: %q", spec.Args)
	}
	if spec.TTY == nil || *spec.TTY != (proc.Size{Rows: 24, Cols: 80}) {
		t.Fatalf("unexpected PTY size: %+v", spec.TTY)
	}
	p := startHeld(t, spec)
	out := proctest.Collect(p.PTY())
	if err := p.Release(); err != nil {
		t.Fatal(err)
	}
	if !out.WaitFor("size=24 80", settleTimeout) {
		t.Fatalf("missing initial size in output: %q", out.String())
	}
	if !out.WaitFor("q=hello 'world'", settleTimeout) {
		t.Fatalf("quotes corrupted in output: %q", out.String())
	}
	if _, err := p.PTY().Write([]byte("Ada\n")); err != nil {
		t.Fatal(err)
	}
	if !out.WaitFor("hi=Ada", settleTimeout) {
		t.Fatalf("stdin line not echoed by script: %q", out.String())
	}
	if !proctest.ExitsWithin(p, settleTimeout) || p.Wait() != nil || p.ExitStatus().Code != 0 {
		t.Fatalf("script exit mismatch: status=%+v out=%q", p.ExitStatus(), out.String())
	}
	if !strings.Contains(out.String(), "hi=Ada") {
		t.Fatalf("missing expected output: %q", out.String())
	}
}

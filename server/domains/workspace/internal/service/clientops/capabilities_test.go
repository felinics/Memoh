package clientops

import (
	"testing"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestCapabilitiesRequireProcessAndPTYForExecution(t *testing.T) {
	t.Parallel()
	env := public.EnvironmentInfo{Availability: public.Online, Files: true, Process: true, PTY: true, ProcessInspection: true, OutputHistory: true}
	want := sessionpub.WorkspaceCapabilities{CanStart: true, CanInspect: true, CanReadOutput: true, CanStop: true, CanWriteStdin: true, CanPatch: true}
	for _, platform := range []string{"windows", "", "linux", "darwin"} {
		env.OS = platform
		if got := capabilities(env); got != want {
			t.Fatalf("platform %q: got %+v, want %+v", platform, got, want)
		}
	}
	env.PTY = false
	want.CanStart, want.CanWriteStdin = false, false
	if got := capabilities(env); got != want {
		t.Fatalf("no-PTY machine: got %+v, want %+v", got, want)
	}
	env.Process = false
	if got := capabilities(env); got != (sessionpub.WorkspaceCapabilities{CanPatch: true}) {
		t.Fatalf("file-only machine: %+v", got)
	}
	env = public.EnvironmentInfo{Availability: public.Online, OS: "linux", Process: true, PTY: true}
	if got := capabilities(env); got != (sessionpub.WorkspaceCapabilities{CanStart: true, CanStop: true, CanWriteStdin: true}) {
		t.Fatalf("process-only machine: %+v", got)
	}
}

package clientops

import (
	"context"
	"testing"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

type commandAccess struct {
	spi.MemberReader
	process.TerminalStore
	process.ToolIndex
	actor  iampub.TenantActor
	grants map[authctx.Permission]bool
}

func (*commandAccess) Enabled() bool { return true }

func (a *commandAccess) HasMemberPermissionTx(_ context.Context, _ db.Reader, actor iampub.TenantActor, required authctx.Permission) (bool, error) {
	return a.actor == actor && a.grants[required], nil
}

func TestCommandCapabilitiesRequireRegistrationLiveMemberAndUsableTerminal(t *testing.T) {
	t.Parallel()
	tenant, member := uuid.NewV7(), uuid.NewV7()
	a := &commandAccess{
		actor:  iampub.TenantActor{TenantID: iampub.TenantIDFromUUID(tenant), ActorID: iampub.UserIDFromUUID(member)},
		grants: map[authctx.Permission]bool{sessionpub.PermChatUse: true, sessionpub.PermProvidersRead: true},
	}
	svc := process.New(process.Dependencies{
		Base:      shared.New(shared.Deps{Members: a, TenantTx: dbtest.NewFakeTransactor(), Store: store.New()}),
		Terminals: a, ToolIndex: a,
	})
	h := &Handler{processes: svc}
	check := func(cli, start, ask, agent, read, write bool) {
		t.Helper()
		caps := sessionpub.WorkspaceCapabilities{CanStart: start, CanInspect: true, CanReadOutput: true}
		h.commandCapabilities(t.Context(), &caps, cli, tenant, member)
		if caps.CanAsk != ask || caps.CanAgent != agent || caps.CanReadProviders != read || caps.CanWriteProviders != write {
			t.Fatalf("unexpected command capabilities: %+v", caps)
		}
	}
	check(true, true, false, false, false, false)
	h.ManagedAsksEnabled = true
	check(true, true, true, false, false, false)
	h.ManagedCommandsEnabled = true
	check(true, true, true, true, true, false)
	a.grants[sessionpub.PermProvidersRead], a.grants[sessionpub.PermProvidersWrite] = false, true
	check(true, true, true, true, false, true)
	check(false, true, false, false, false, false)
	check(true, false, false, false, false, false)
	delete(a.grants, sessionpub.PermChatUse)
	check(true, true, false, false, false, false)
}

func TestCapabilitiesRequireProcessAndPTYForExecution(t *testing.T) {
	t.Parallel()
	env := public.EnvironmentInfo{Availability: public.Online, Files: true, Process: true, PTY: true, ProcessInspection: true, OutputHistory: true}
	want := sessionpub.WorkspaceCapabilities{CanStart: true, CanInspect: true, CanReadOutput: true, CanStop: true, CanWriteStdin: true, CanPatch: true}
	for _, platform := range []string{"windows", "", "linux", "darwin"} {
		env.OS = platform
		want.Shell = map[string]string{"windows": "cmd.exe", "linux": "/bin/sh", "darwin": "/bin/sh"}[platform]
		if got := capabilities(env); got != want {
			t.Fatalf("platform %q: got %+v, want %+v", platform, got, want)
		}
	}
	env.PTY = false
	want.Shell = ""
	want.CanStart, want.CanWriteStdin = false, false
	if got := capabilities(env); got != want {
		t.Fatalf("no-PTY machine: got %+v, want %+v", got, want)
	}
	env.Process = false
	if got := capabilities(env); got != (sessionpub.WorkspaceCapabilities{CanPatch: true}) {
		t.Fatalf("file-only machine: %+v", got)
	}
	env = public.EnvironmentInfo{Availability: public.Online, OS: "linux", Process: true, PTY: true}
	if got := capabilities(env); got != (sessionpub.WorkspaceCapabilities{Shell: "/bin/sh", CanStart: true, CanStop: true, CanWriteStdin: true}) {
		t.Fatalf("process-only machine: %+v", got)
	}
}

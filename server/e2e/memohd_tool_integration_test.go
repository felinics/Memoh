//go:build linux || darwin

package e2e_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	ws "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/e2e/harness/workspacedevice"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestMemohdToolCLIOutsideAgent(t *testing.T) {
	f := newMemohdFixture(t)
	env := workspaceToolEnv(t, f.tenant)
	daemon := f.start(t)
	// The bundled command must beat both an old management binary named
	// memoh and a separately installed managed CLI on the supplied PATH.
	const script = `set -eu
test -S "$MEMOHD_TOOL_SOCKET"
test -n "$MEMOHD_EXECUTION_ID"
test "$MEMOH_NO_PROFILE" = 1
bundled=${MEMOHD_TOOL_SOCKET%/*}/memoh
test "${PATH%%:*}" = "${MEMOHD_TOOL_SOCKET%/*}"
test "$(command -v memoh)" = "$bundled"
test "$LEGACY_MEMOH" -ef "$(command -v memoh-legacy)"
test ! "$MANAGED_CLI" -ef "$bundled"
memoh tool list
"$MANAGED_CLI" tool list --json
require_denied() {
  rc=0
  denial=$("$@" 2>&1) || rc=$?
  test "$rc" -eq 77
  test "$denial" = 'Tool access denied.'
}
for entry in memoh "$MANAGED_CLI"; do
  require_denied "$entry" ask list
  require_denied "$entry" schedule list
done
rc=0
"$LEGACY_MEMOH" auth login >/dev/null 2>&1 || rc=$?
test "$rc" -eq 64
rc=0
"$LEGACY_MEMOH" config login >/dev/null 2>&1 || rc=$?
test "$rc" -eq 64
exec memoh tool list --token=argument-canary`
	req := &pb.SpawnProcessRequest{
		WorkspaceId: f.workspaceID, Env: env, TimeoutNanos: int64(10 * time.Second),
		Script: script,
	}
	machine := workspacev1connect.NewProcessControlServiceClient(rpckit.NewClient(f.app.Public.Client(), f.app.Public.URL))
	toolClient := workspacev1connect.NewToolServiceClient(rpckit.NewClient(f.app.Public.Client(), f.app.Public.URL))
	before := f.processCount(t)
	peer, err := f.workspaces.RegisterMachine(f.asOwner(), &pb.RegisterMachineRequest{Name: "tool-boundary"})
	_, ticket := workspacedevice.LinkTicket(t, f.browser, f.tenant, harness.Must(t, peer, err).GetWorkspace().GetId())
	_, err = machine.SpawnProcess(harness.MachineContext(t.Context(), ticket, ""), req)
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	if f.processCount(t) != before {
		t.Fatal("a machine credential registered a customer command")
	}

	id := f.createWhenOnline(t, daemon, req).GetExecutionId()
	f.requireToolOutput(t, id, clikit.ExitUsage, "help\nlist\n[\"help\",\"list\"]\n")

	// Neither the machine credential nor ordinary customer credentials may call ToolService directly.
	runReq := &pb.RunRequest{ExecutionId: id, Args: []string{"list"}, WorkspaceId: f.workspaceID, TenantId: f.tenant}
	if _, err = toolClient.Run(harness.MachineContext(t.Context(), ticket, ""), runReq); err == nil {
		t.Fatal("machine credential called ToolService.Run directly")
	}
	ownerTool := workspacev1connect.NewToolServiceClient(rpckit.NewClient(f.browser.Client, f.app.Public.URL))
	if _, err = ownerTool.Run(f.asOwner(), runReq); err == nil {
		t.Fatal("customer session called ToolService.Run directly")
	}

	member, _ := inviteWorkspaceMember(t, f.app, f.browser, f.tenant, "reader")
	f.checkToolTerminal(t, daemon, member, env)
	_, wid := f.workspaceIDs(t)
	login, cancel := context.WithTimeout(workspaceBrowserActor(t, f.app, member, f.tenant), memohdTimeout)
	defer cancel()
	w, err := f.app.Assembly.Workspace.API().Open(login, wid)
	if err != nil {
		t.Fatal(err)
	}
	goCmd := w.Command(`memoh tool list; printf 'list\n' | memoh tool help --stdin`)
	goCmd.Env = env
	data, err := goCmd.Output(login)
	if err != nil || normalizePTY(data) != "help\nlist\nUsage: memoh tool list [--json]\nList available commands, one per line or as a JSON array.\n" {
		t.Fatalf("authenticated Go shell did not return fixed list and help output: %q %T", data, err)
	}

	// Membership and a user ID suffice for ordinary Go commands, not for
	// issuing a tool credential without a real session. A profile cannot fill it in.
	ctx, handle := f.openExecutionWorkspace(t, memohdTimeout)
	cmd := handle.Command(`set -e
test -z "${MEMOHD_TOOL_SOCKET+x}"
test "$MEMOH_NO_PROFILE" = 1
test ! "$(command -v memoh)" -ef "$LEGACY_MEMOH"
rc=0
MEMOHD_TOOL_SOCKET= memoh tool list || rc=$?
test "$rc" -eq 69
exec memoh ask list`)
	// The diagnostic goes to stderr. A PTY merges it into the captured output.
	cmd.Env, cmd.TTY = env, true
	out, err := cmd.Output(ctx)
	exit, ok := errors.AsType[*ws.ExitError](err)
	if !ok || exit.ExitCode != clikit.ExitUnavailable || len(out) == 0 {
		t.Fatal("a Go command without session evidence did not refuse tool access")
	}
	requireToolDiagnostic(t, []byte(normalizePTY(out)), f.workspaceID, ticket)
	if f.processCount(t) != 4 {
		t.Fatal("tool calls registered additional executions")
	}
	if daemon.stop(t) != 0 {
		t.Fatal("daemon failed to stop cleanly")
	}
	if log := daemon.stderr.String(); containsNativeSecret(log) || strings.Contains(log, "mc_pat_") || strings.Contains(log, "wt_") || strings.Contains(log, "-canary") {
		t.Fatal("daemon exposed a credential or argument")
	}
}

func (f *memohdFixture) checkToolTerminal(t *testing.T, daemon *workspaceTestProcess, peer harness.Browser, env map[string]string) {
	t.Helper()
	memberProcs := workspacev1connect.NewProcessControlServiceClient(rpckit.NewClient(peer.Client, f.app.Public.URL))
	asMember := harness.BrowserTenantContext(t.Context(), peer, f.tenant)
	pty := f.createWhenOnline(t, daemon, &pb.SpawnProcessRequest{
		Tty:         true,
		WorkspaceId: f.workspaceID, Env: env, TimeoutNanos: int64(memohdTimeout),
		Script: `stty -echo; memoh tool list --json; IFS= read -r arg; exec memoh tool "$arg"`,
	})
	if !pty.GetCanInput() {
		t.Fatal("expected writable terminal for owner")
	}
	id := pty.GetExecutionId()
	memberView, err := memberProcs.GetProcess(asMember, &pb.GetProcessRequest{WorkspaceId: f.workspaceID, ExecutionId: id})
	if harness.Must(t, memberView, err).GetProcess().GetCanInput() {
		t.Fatal("non-initiator member advertised can_input=true")
	}
	memberReady := awaitOutputContains(asMember, t, memberProcs, f.workspaceID, id, 0, "[\"help\",\"list\"]\n")
	if memberReady.eof {
		t.Fatal("terminal exited before owner input")
	}
	_, err = memberProcs.SendInput(asMember, &pb.SendInputRequest{WorkspaceId: f.workspaceID, ExecutionId: id, Data: []byte("foreign\n")})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	ownerReady := awaitOutputContains(f.asOwner(), t, f.processes, f.workspaceID, id, 0, "[\"help\",\"list\"]\n")
	if outcome := sendPTYInput(f.asOwner(), t, f.processes, f.workspaceID, id, "list\n"); outcome != pb.OperationOutcome_OPERATION_OUTCOME_OK {
		t.Fatalf("owner input outcome = %v, want OK", outcome)
	}
	tail := drainOutput(f.asOwner(), t, f.processes, f.workspaceID, id, ownerReady.nextOffset)
	if tail.sawGap || !tail.eof || normalizePTY(tail.data) != "help\nlist\n" {
		t.Fatalf("unexpected terminal tool output after owner input: %q (gap=%t eof=%t)", tail.data, tail.sawGap, tail.eof)
	}
	requireProcessExit(t, f.waitForProcess(t, id), 0)
}

func (f *memohdFixture) requireToolOutput(t *testing.T, id string, code int32, prefix string) {
	t.Helper()
	done := f.waitForProcess(t, id)
	requireProcessExit(t, done, code)
	outcome := done.GetOutcome()
	if outcome.GetOutputMayBeIncomplete() || outcome.StdoutOffset == nil {
		t.Fatal("incomplete tool output")
	}
	out := drainOutput(f.asOwner(), t, f.processes, f.workspaceID, id, 0)
	if out.sawGap || !out.eof || out.nextOffset != outcome.GetStdoutOffset() {
		t.Fatalf("incomplete CLI output: next=%d want=%d gap=%t eof=%t", out.nextOffset, outcome.GetStdoutOffset(), out.sawGap, out.eof)
	}
	text := normalizePTY(out.data)
	rest, ok := strings.CutPrefix(text, prefix)
	if !ok {
		t.Fatalf("tool output %q missing expected prefix %q", text, prefix)
	}
	if code == 0 {
		if len(rest) != 0 {
			t.Fatalf("unexpected tool diagnostic: %q", rest)
		}
		return
	}
	requireToolDiagnostic(t, []byte(rest), f.tenant, f.actorID.String(), f.workspaceID, id)
}

func TestMemohdToolCLIReconnect(t *testing.T) {
	f := newMemohdFixture(t)
	const name = "operator"
	member, uid := inviteWorkspaceMember(t, f.app, f.browser, f.tenant, name)
	ctx := harness.BrowserTenantContext(t.Context(), member, f.tenant)
	control := workspacev1connect.NewProcessControlServiceClient(rpckit.NewClient(member.Client, f.app.Public.URL))
	project := t.TempDir()
	gate := workspaceOperationGate(t, project)
	server, disconnect := f.interruptibleToolLink(t)
	daemon := f.startAt(t, server, "--workdir", project)
	waitRoute := func(want pb.EnvironmentAvailability) {
		t.Helper()
		waitFor(t, want.String(), func() bool {
			info, err := f.workspaces.GetWorkspace(f.asOwner(), &pb.GetWorkspaceRequest{WorkspaceId: f.workspaceID})
			return harness.Must(t, info, err).GetWorkspace().GetEnvironment().GetAvailability() == want
		})
	}
	waitRoute(pb.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE)
	// The FIFO works even with the Link down. Only the initiator can send the
	// command name after reconnecting. All calls use the same socket.
	const script = `stty -echo
exec 3<gate
printf x >> starts
memoh tool list
ln -s "$MEMOHD_TOOL_SOCKET" original
read -r offline <&3
rc=0
memoh tool help 2>unavailable || rc=$?
printf '%s\n' "$rc" > status.tmp
mv status.tmp status
IFS= read -r command
memoh tool "$command" --json
: > resumed
read -r revoked <&3
exec memoh tool list`
	started, err := control.SpawnProcess(ctx, &pb.SpawnProcessRequest{
		WorkspaceId: f.workspaceID, Script: script, Tty: true, TimeoutNanos: int64(memohdTimeout),
	})
	id := harness.Must(t, started, err).GetProcess().GetExecutionId()
	if started.GetOutcome() != pb.OperationOutcome_OPERATION_OUTCOME_OK || id == "" || !started.GetProcess().GetCanInput() {
		t.Fatal("unconfirmed member shell")
	}
	waitFile := func(name string) {
		t.Helper()
		waitFor(t, name, func() bool {
			_, statErr := os.Stat(filepath.Join(project, name))
			if statErr != nil && f.ownerProcess(t, id).GetOutcome() != nil {
				t.Fatalf("shell exited before %s", name)
			}
			return statErr == nil
		})
	}
	waitFile("original")
	// Another real execution cannot borrow this live socket, even on the same machine.
	other := f.create(t, daemon, `set -e; socket=$(readlink original); test -S "$socket"; MEMOHD_TOOL_SOCKET=$socket exec memoh tool list`)
	f.requireToolOutput(t, other.GetExecutionId(), clikit.ExitNoPerm, "")
	func() {
		resume := disconnect()
		defer resume()
		waitRoute(pb.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_OFFLINE)
		if _, writeErr := gate.WriteString("offline\n"); writeErr != nil {
			t.Fatal(writeErr)
		}
		waitFile("status")
		if string(readToolFile(t, project, "status")) != "69\n" {
			t.Fatal("the disconnected call did not return unavailable before reconnect")
		}
		requireToolDiagnostic(t, readToolFile(t, project, "unavailable"), f.tenant, f.workspaceID, uid.String(), id)
	}()
	waitRoute(pb.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE)
	input := &pb.SendInputRequest{WorkspaceId: f.workspaceID, ExecutionId: id, Data: []byte("list\n")}
	_, err = f.processes.SendInput(f.asOwner(), input)
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	sent, err := control.SendInput(ctx, input)
	if harness.Must(t, sent, err).GetOutcome() != pb.OperationOutcome_OPERATION_OUTCOME_OK {
		t.Fatal("the original member could not write after reconnect")
	}
	waitFile("resumed")
	logout, err := member.Logout(harness.BrowserContext(t.Context(), member), &iamv1.LogoutRequest{})
	harness.Must(t, logout, err)
	// Even a new login for the same member cannot replace the original session.
	second := f.app.NewBrowser(t)
	login, err := second.LoginWithPassword(harness.BrowserContext(t.Context(), second), &iamv1.LoginWithPasswordRequest{
		Email: name + "@example.com", Password: selfHostMemberPassword,
	})
	if harness.Must(t, login, err).GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED || login.GetUser().GetId() != uid.String() {
		t.Fatal("expected a fresh login for the original operator")
	}
	if _, writeErr := gate.WriteString("revoked\n"); writeErr != nil {
		t.Fatal(writeErr)
	}
	f.requireToolOutput(t, id, clikit.ExitNoPerm, "help\nlist\n[\"help\",\"list\"]\n")
	if string(readToolFile(t, project, "starts")) != "x" || f.processCount(t) != 2 {
		t.Fatal("reconnecting or calling the tool repeated a launch")
	}
}

// Give only the daemon a separate listener. Cut its actual WebSocket and
// hold every new handshake while the browser checks the public route.
func (f *memohdFixture) interruptibleToolLink(t *testing.T) (string, func() func()) {
	t.Helper()
	paused, resume := make(chan struct{}), make(chan struct{})
	links := make(chan net.Conn, 1)
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-paused:
			select {
			case <-resume:
			case <-r.Context().Done():
				return
			}
		default:
		}
		f.app.Servers.Public.Handler.ServeHTTP(w, r)
	}))
	srv.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateHijacked {
			select {
			case links <- conn:
			default:
			}
		}
	}
	srv.Start()
	return srv.URL, func() func() {
		t.Helper()
		select {
		case conn := <-links:
			close(paused)
			if err := conn.Close(); err != nil {
				close(resume)
				t.Fatal(err)
			}
		default:
			t.Fatal("no daemon WebSocket to interrupt")
		}
		return func() { close(resume) }
	}
}

func requireToolDiagnostic(t *testing.T, data []byte, private ...string) {
	t.Helper()
	if len(bytes.TrimSpace(data)) == 0 || len(data) > 512 {
		t.Fatal("expected a short nonempty CLI diagnostic")
	}
	for _, value := range append(private, "-canary", "mc_pat_", "mc_wk_", "mc_ng_", "mc_nta_", "mc_ntc_", "mc_ntl_", "wt_", "MEMOHD_", "MEMOH_TOKEN", "/tmp/", "http://", "https://", "exec_", "ws_", "ses_", "usr_", "pat_", "tak_", "@example.com") {
		if bytes.Contains(data, []byte(value)) {
			t.Fatal("CLI diagnostic exposed input or private context")
		}
	}
}

func workspaceToolEnv(t *testing.T, tenant string) map[string]string {
	t.Helper()
	bin := buildWorkspaceBinary(t, "./cli/memoh")
	legacyDir := t.TempDir()
	legacy := filepath.Join(legacyDir, "memoh")
	legacyAlias := filepath.Join(legacyDir, "memoh-legacy")
	if err := os.Symlink(bin, legacy); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bin, legacyAlias); err != nil {
		t.Fatal(err)
	}
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("memoh tool attempted an HTTP fallback")
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(fallback.Close)
	env := map[string]string{
		"PATH":            legacyDir + ":" + filepath.Dir(bin) + ":/usr/bin:/bin",
		"LEGACY_MEMOH":    legacy,
		"MANAGED_CLI":     bin,
		"XDG_CONFIG_HOME": t.TempDir(),
		"MEMOH_SERVER":    fallback.URL,
	}
	store, err := clikit.NewStore("memoh", func(key string) string { return env[key] })
	if err != nil {
		t.Fatal("cannot create isolated CLI store")
	}
	cfg := &clikit.Config{}
	*cfg.Profile("") = clikit.Profile{Server: fallback.URL, TenantID: tenant, Token: "mc_pat_profile_canary"}
	if err = store.Save(cfg); err != nil {
		t.Fatal("cannot configure isolated CLI profile")
	}
	return env
}

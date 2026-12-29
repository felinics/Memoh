package transport_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/cli/toolcli"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

type managedTool struct {
	*stubToolAuth
	handler *transport.Handler
	auth    authctx.AuthContext
	caller  toolcli.Caller
	bound   op.ManagedAskCaller
	probe   func(string) error
	run     func(context.Context, op.ManagedAskRequest) error
	runs    int
}

func newManagedTool() *managedTool {
	member, tenant := uuid.NewV7(), iampub.NewTenantID()
	ws, id, session := public.NewWorkspaceID(), public.NewExecutionID(), sessionpub.NewSessionID()
	m := &managedTool{
		stubToolAuth: &stubToolAuth{},
		handler:      transport.NewHandler(&fakeService{}, nil),
		auth: authctx.AuthContext{
			Plane: authctx.PlaneMachine, CredentialKind: authctx.CredentialMachine,
			CredentialID: transport.ToolCredentialIDPrefix + id.String(), ActorID: id.UUID(),
			TenantID: tenant.UUID(), TenantStatus: string(iampub.TenantActive), Permissions: []authctx.Permission{public.PermTool},
		},
		caller: toolcli.Caller{
			TenantID: tenant.UUID(), WorkspaceID: ws.UUID(), ExecutionID: id.UUID(),
			PrincipalID: member, MemberID: member, Origin: "agent", AgentSessionID: session.String(),
		},
		bound: op.ManagedAskCaller{
			TenantID: tenant.UUID(), ActorID: member, WorkspaceID: ws.String(), ExecutionID: id.String(), SessionID: session.String(),
		},
	}
	m.fn = func(_ context.Context, gotTenant uuid.UUID, gotWS public.WorkspaceID, gotID domain.ExecutionID) (toolcli.Caller, error) {
		if gotTenant != tenant.UUID() || gotWS != ws || gotID != id {
			return toolcli.Caller{}, shared.Forbidden()
		}
		return m.caller, m.check("execution")
	}
	m.handler.SetToolAuthorizer(m)
	m.handler.SetManagedAsks(m)
	return m
}

func (m *managedTool) CheckToolChat(_ context.Context, caller toolcli.Caller) error {
	if caller != m.caller || caller.MemberID != m.bound.ActorID {
		return shared.Forbidden()
	}
	return m.check("chat")
}

func (m *managedTool) CheckManagedAsk(_ context.Context, caller op.ManagedAskCaller) error {
	if caller != m.bound {
		return shared.Forbidden()
	}
	return m.check("session")
}

func (m *managedTool) ManagedAsk(ctx context.Context, caller op.ManagedAskCaller, req op.ManagedAskRequest) (op.ManagedAskResult, error) {
	m.runs++
	if caller != m.bound {
		return op.ManagedAskResult{}, shared.Forbidden()
	}
	if m.run != nil {
		if err := m.run(ctx, req); err != nil {
			return op.ManagedAskResult{}, err
		}
	}
	return op.ManagedAskResult{RevertClock: 4, Items: []op.ManagedAskItem{{AskID: 17, Status: "pending"}}}, nil
}

func (m *managedTool) check(stage string) error {
	if m.probe == nil {
		return nil
	}
	return m.probe(stage)
}

func (m *managedTool) request(args ...string) *pb.RunRequest {
	return &pb.RunRequest{
		TenantId: iampub.TenantIDFromUUID(m.bound.TenantID).String(), WorkspaceId: m.bound.WorkspaceID,
		ExecutionId: m.bound.ExecutionID, Args: args,
	}
}

func (m *managedTool) invoke(ctx context.Context, args ...string) (*pb.RunResponse, error) {
	server := connect.NewServer()
	workspacev1connect.RegisterToolServiceHandler(server, m.handler)
	client := workspacev1connect.NewToolServiceClient(connect.NewClient(connectinprocess.New(server)))
	return client.Run(toolClientContext(authctx.WithContext(ctx, m.auth), "1"), m.request(args...))
}

func toolClientContext(ctx context.Context, values ...string) context.Context {
	ctx, info := connect.NewClientContext(ctx)
	for _, value := range values {
		info.RequestHeader().Add(toolipc.AskCapabilityHeader, value)
	}
	return ctx
}

func requireToolResult(t *testing.T, resp *pb.RunResponse, err error, want toolcli.Result) {
	t.Helper()
	if err != nil || resp == nil || int(resp.GetExitCode()) != want.ExitCode ||
		string(resp.GetStdout()) != string(want.Stdout) || string(resp.GetStderr()) != string(want.Stderr) {
		t.Fatal("wrong or unredacted managed tool response")
	}
}

func TestManagedAskRequiresExplicitClientSupport(t *testing.T) {
	t.Parallel()
	m := newManagedTool()
	client := workspacev1connect.NewToolServiceClient(customerClient(t, m.handler, authenticatedAuth(m.auth)))
	for _, args := range [][]string{{"list", "--json"}, {"help"}, {"--help"}, {"help", "ask"}} {
		resp, err := client.Run(t.Context(), m.request(args...))
		requireToolResult(t, resp, err, toolcli.Run(t.Context(), m.caller, args, nil))
	}
	for _, values := range [][]string{nil, {""}, {"0"}, {"true"}, {"1, 1"}, {"1", "1"}, {"1", "0"}, {"0", "1"}} {
		before := m.calls
		resp, err := client.Run(toolClientContext(t.Context(), values...), m.request("list"))
		requireToolResult(t, resp, err, toolcli.Result{Stdout: []byte("help\nlist\n")})
		resp, err = client.Run(toolClientContext(t.Context(), values...), m.request("ask", "list"))
		requireToolResult(t, resp, err, toolcli.Denied())
		if m.calls-before != 4 || m.runs != 0 {
			t.Fatal("legacy requests must recheck execution without entering ask authorization")
		}
	}
	// The same authorized execution can discover ask on a newer client.
	for _, args := range [][]string{{"help"}, {"help", "ask"}} {
		resp, err := client.Run(toolClientContext(t.Context(), "1"), m.request(args...))
		if err != nil || resp == nil || resp.GetExitCode() != 0 || !strings.Contains(string(resp.GetStdout()), "memoh ask create") {
			t.Fatal("explicit client support did not enable managed help")
		}
	}
	resp, err := client.Run(t.Context(), m.request("list"))
	requireToolResult(t, resp, err, toolcli.Result{Stdout: []byte("help\nlist\n")})
}

func TestManagedAskClientSupportDoesNotGrantAccess(t *testing.T) {
	t.Parallel()
	m := newManagedTool()
	m.probe = func(stage string) error {
		if stage == "chat" {
			return shared.Forbidden()
		}
		return nil
	}
	client := workspacev1connect.NewToolServiceClient(customerClient(t, m.handler, authenticatedAuth(m.auth)))
	resp, err := client.Run(toolClientContext(t.Context(), "1"), m.request("list"))
	requireToolResult(t, resp, err, toolcli.Result{Stdout: []byte("help\nlist\n")})
	resp, err = client.Run(toolClientContext(t.Context(), "1"), m.request("ask", "list"))
	requireToolResult(t, resp, err, toolcli.Denied())
	if m.runs != 0 || m.calls != 8 {
		t.Fatal("client support bypassed authorization or delivery checks")
	}
}

func TestManagedAskUsesOnlyTheVerifiedAgentExecution(t *testing.T) {
	t.Parallel()
	m := newManagedTool()
	message := uuid.NewV7().String()
	m.run = func(ctx context.Context, req op.ManagedAskRequest) error {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > toolipc.Timeout || req.MessageID != message || req.Action != "create" ||
			len(req.Form.Questions) != 1 || req.Form.Questions[0].Question != "private-input" {
			return errors.New("private-input")
		}
		return nil
	}
	client := workspacev1connect.NewToolServiceClient(customerClient(t, m.handler, authenticatedAuth(m.auth)))
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"list"}, "ask\nhelp\nlist\n"},
		{[]string{"list", "--json"}, "[\"ask\",\"help\",\"list\"]\n"},
		{[]string{"ask", "create", "--message-id", message, "--json", `{"questions":[{"id":"q","question":"private-input"}]}`}, "{\"ask_id\":\"17\",\"status\":\"pending\",\"revert_clock\":4}\n"},
	} {
		resp, err := client.Run(toolClientContext(t.Context(), "1"), m.request(tc.args...))
		requireToolResult(t, resp, err, toolcli.Result{Stdout: []byte(tc.want)})
	}
	if m.runs != 1 || m.calls != 12 {
		t.Fatal("creation must run exactly once with fresh execution checks on both sides of each lookup")
	}
	wrong := m.request("ask", "list")
	wrong.ExecutionId = public.NewExecutionID().String()
	resp, err := client.Run(toolClientContext(t.Context(), "1"), wrong)
	if connect.CodeOf(err) != connect.CodePermissionDenied || resp != nil || m.runs != 1 || m.calls != 12 {
		t.Fatal("the restricted credential authorized another execution")
	}
}

func TestManagedAskCannotBorrowUserOrMachineAuthority(t *testing.T) {
	t.Parallel()
	for _, origin := range []string{"session", "pat", "tenant_api_key", "missing operator", "missing chat check", "other member", "other session"} {
		t.Run(origin, func(t *testing.T) {
			m := newManagedTool()
			switch origin {
			case "missing operator":
				m.handler.SetManagedAsks(nil)
			case "missing chat check":
				m.handler.SetToolAuthorizer(m.stubToolAuth)
			case "other member":
				m.caller.PrincipalID = uuid.NewV7()
			case "other session":
				m.caller.AgentSessionID = sessionpub.NewSessionID().String()
			default:
				m.caller.Origin, m.caller.AgentSessionID = origin, ""
			}
			resp, err := m.invoke(t.Context(), "list")
			requireToolResult(t, resp, err, toolcli.Result{Stdout: []byte("help\nlist\n")})
			resp, err = m.invoke(t.Context(), "help", "ask")
			if err != nil || resp == nil || resp.GetExitCode() != 64 || len(resp.GetStdout()) != 0 || strings.Contains(string(resp.GetStderr()), "ask") {
				t.Fatal("discovery disclosed session commands")
			}
			resp, err = m.invoke(t.Context(), "ask", "list")
			requireToolResult(t, resp, err, toolcli.Denied())
			if m.runs != 0 {
				t.Fatal("unauthorized command reached the operator")
			}
		})
	}
}

func TestManagedAskRechecksExecutionAfterBlockedLookup(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"chat", "session"} {
		for _, failure := range []error{nil, shared.Forbidden(), errors.New("private-input")} {
			m := newManagedTool()
			blocked, release := make(chan struct{}), make(chan struct{})
			checks, revoked := 0, false
			m.probe = func(check string) error {
				if check == "execution" && revoked {
					return shared.Forbidden()
				}
				if check != stage {
					return nil
				}
				checks++
				if checks == 2 {
					close(blocked)
					<-release
				}
				return failure
			}
			ctx, cancel := context.WithTimeout(t.Context(), toolipc.Timeout)
			done := make(chan struct{})
			var resp *pb.RunResponse
			var err error
			go func() {
				defer close(done)
				resp, err = m.invoke(ctx, "list")
			}()
			select {
			case <-blocked:
				revoked = true
			case <-ctx.Done():
			case <-done:
			}
			close(release)
			<-done
			cancel()
			if !revoked || m.calls != 4 || m.runs != 0 || resp != nil || connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatal("delivery failed to recheck the execution after a blocking authorization lookup")
			}
		}
	}
}

func TestManagedAskLookupRecoveryNeverUpgradesEarlierResults(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"chat", "session"} {
		for _, first := range []struct {
			err  error
			want toolcli.Result
		}{
			{errors.New("private-input"), toolcli.Unavailable()},
			{shared.Forbidden(), toolcli.Denied()},
		} {
			for _, args := range [][]string{{"list"}, {"help"}, {"ask", "list"}} {
				m := newManagedTool()
				probes := 0
				m.probe = func(check string) error {
					if check == stage {
						probes++
						if probes == 1 {
							return first.err
						}
					}
					return nil
				}
				want := toolcli.Run(t.Context(), m.caller, args, nil)
				if args[0] == "ask" {
					want = first.want
				}
				resp, err := m.invoke(t.Context(), args...)
				requireToolResult(t, resp, err, want)
				if probes != 2 || m.calls != 4 || m.runs != 0 {
					t.Fatal("recovery bypassed authorization or replayed a command")
				}
			}
		}
	}
}

func TestManagedAskWithholdsExtendedResultsOnDeliveryFailure(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"chat", "session"} {
		for _, args := range [][]string{{"list"}, {"help", "ask"}, {"ask", "get", "17"}} {
			for _, failure := range []error{shared.Forbidden(), errors.New("private-input")} {
				m := newManagedTool()
				m.probe = func(check string) error {
					if check == stage && m.calls == 3 {
						return failure
					}
					return nil
				}
				want := toolcli.Unavailable()
				if _, ok := errors.AsType[*apperr.Error](failure); ok {
					want = toolcli.Denied()
				}
				resp, err := m.invoke(t.Context(), args...)
				requireToolResult(t, resp, err, want)
				if m.calls != 4 || toolcli.IsAsk(args) && m.runs != 1 || !toolcli.IsAsk(args) && m.runs != 0 {
					t.Fatal("delivery repeated a command or skipped the final check")
				}
			}
		}
	}
}

func TestManagedAskCannotDeliverAcrossExecutionChanges(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"stopped", "new caller", "transient lookup"} {
		t.Run(change, func(t *testing.T) {
			m := newManagedTool()
			want := connect.CodePermissionDenied
			m.run = func(context.Context, op.ManagedAskRequest) error {
				switch change {
				case "stopped":
					m.probe = func(string) error { return shared.Forbidden() }
				case "new caller":
					m.caller.AgentSessionID = sessionpub.NewSessionID().String()
				case "transient lookup":
					want = connect.CodeUnavailable
					m.probe = func(string) error {
						return apperr.New(apperr.KindDependency, public.CodeDaemonFailed, "private-input")
					}
				}
				return nil
			}
			resp, err := m.invoke(t.Context(), "ask", "get", "17")
			if resp != nil || connect.CodeOf(err) != want || strings.Contains(err.Error(), "private-input") || m.runs != 1 {
				t.Fatal("a stale receipt or private diagnostic escaped the final execution check")
			}
		})
	}
}

func TestManagedAskLostReceiptIsNeverSuccess(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newManagedTool()
		m.run = func(context.Context, op.ManagedAskRequest) error {
			return apperr.New(apperr.KindDependency, op.CodeManagedAskOutcomeUnknown, "private-input")
		}
		args := []string{"ask", "create", "--message-id", uuid.NewV7().String(), "--json", `{"questions":[{"id":"q","question":"private-input"}]}`}
		resp, err := m.invoke(t.Context(), args...)
		requireToolResult(t, resp, err, toolcli.Result{ExitCode: 69, Stderr: []byte("Ask outcome unknown.\n")})
		if m.runs != 1 {
			t.Fatal("replayed an uncertain creation")
		}
		m.run = func(ctx context.Context, _ op.ManagedAskRequest) error {
			<-ctx.Done()
			return nil
		}
		start := time.Now()
		resp, err = m.invoke(t.Context(), args...)
		if m.runs != 2 || resp != nil || connect.CodeOf(err) != connect.CodeUnavailable || time.Since(start) != toolipc.Timeout {
			t.Fatal("a late result was delivered, retried or allowed to exceed the original deadline")
		}
	})
}

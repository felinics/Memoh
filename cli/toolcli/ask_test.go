package toolcli_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/cli/toolcli"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const testForm = `{"questions":[{"id":"q1","question":"private-input","isSecret":true}]}`

func agentCaller() toolcli.Caller {
	c := testCaller("agent", "asess_01jqq5keq0f00b72qj1z9ar44e")
	c.PrincipalID = c.MemberID
	return c
}

func TestManagedAskDirectoryAndMinimalOutput(t *testing.T) {
	t.Parallel()
	caller := agentCaller()
	id := uuid.NewV7().String()
	var calls []op.ManagedAskRequest
	run := func(stdin string, args ...string) string {
		t.Helper()
		got := toolcli.RunWithAsk(t.Context(), caller, args, []byte(stdin), func(_ context.Context, req op.ManagedAskRequest) (op.ManagedAskResult, error) {
			calls = append(calls, req)
			result := op.ManagedAskResult{RevertClock: 9, Items: []op.ManagedAskItem{{
				AskID:           123,
				Status:          "pending",
				ResolvedEventID: "ask:asess_01jqq5keq0f00b72qj1z9ar44e:123:answered",
			}}}
			switch req.Action {
			case "create":
				if req.MessageID != id || len(req.Form.Questions) != 1 || req.Form.Questions[0].Question != "private-input" || !req.Form.Questions[0].IsSecret {
					t.Fatal("create did not forward the original message and form")
				}
			case "get":
				if req.AskID != 123 || req.MessageID != "" {
					t.Fatal("unexpected get request")
				}
				result.Items[0].Status = "answered"
			case "list":
				if req.MessageID != "" {
					t.Fatal("list supplied a message ID")
				}
				switch req.After {
				case 123:
					result.Items = nil
				case 0:
					result.NextAfter = 123
				default:
					t.Fatal("unexpected cursor")
				}
			default:
				t.Fatal("unexpected action")
			}
			return result, nil
		})
		if got.ExitCode != 0 || len(got.Stderr) != 0 || strings.Contains(string(got.Stdout), "private-input") {
			t.Fatal("unexpected failure or unredacted output")
		}
		return string(got.Stdout)
	}
	if run("", "list") != "ask\nhelp\nlist\n" || run("", "list", "--json") != "[\"ask\",\"help\",\"list\"]\n" {
		t.Fatal("missing ask group")
	}
	help := run("", "help", "ask")
	overview := run("", "--help")
	for _, line := range []string{
		"memoh ask create [--message-id <UUID>] (--json <AskForm> | --file <PATH>) [--wait]",
		"memoh ask wait <id>",
		"memoh ask get (<id> | <child>:<id>)",
		"memoh ask list [--agent <child>] [--after <id>]",
		"memoh ask answer <child>:<id> [--message-id <UUID>] (--json <AskResponse> | --file <PATH>) [--expected-revert-clock <N>]",
	} {
		if !strings.Contains(help, line) || !strings.Contains(overview, line) || strings.Contains(help+overview, "memoh tool ask") {
			t.Fatal("ask must be a top-level command in managed help")
		}
	}
	if !strings.Contains(help, `{"questions":[{"id":"q1","question":"Continue?"}]}`) || run("ask\r\n", "help", "--stdin") != help ||
		!strings.Contains(help, "resolved_event_id") || !strings.Contains(help, "await_event") ||
		!strings.Contains(overview, "ask create") || len(calls) != 0 {
		t.Fatal("discovery should explain the form without executing a request")
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"create", "--message-id", id, "--json", testForm}, `{"ask_id":"123","status":"pending","resolved_event_id":"ask:asess_01jqq5keq0f00b72qj1z9ar44e:123:answered","revert_clock":9}`},
		{[]string{"get", "123"}, `{"ask_id":"123","status":"answered","resolved_event_id":"ask:asess_01jqq5keq0f00b72qj1z9ar44e:123:answered","revert_clock":9}`},
		{[]string{"list"}, `{"items":[{"ask_id":"123","status":"pending","resolved_event_id":"ask:asess_01jqq5keq0f00b72qj1z9ar44e:123:answered"}],"revert_clock":9,"next_after":"123"}`},
		{[]string{"list", "--after", "0"}, `{"items":[{"ask_id":"123","status":"pending","resolved_event_id":"ask:asess_01jqq5keq0f00b72qj1z9ar44e:123:answered"}],"revert_clock":9,"next_after":"123"}`},
		{[]string{"list", "--after", "123"}, `{"items":[],"revert_clock":9}`},
	} {
		before := len(calls)
		if got := run("", append([]string{"ask"}, tc.args...)...); got != tc.want+"\n" || len(calls) != before+1 {
			t.Fatalf("unexpected %s receipt or dispatch count", tc.args[0])
		}
	}

	t.Run("optional message-id, file input, and wait", func(t *testing.T) {
		t.Parallel()
		var gotReq op.ManagedAskRequest
		ans := op.AskResponse{Answers: map[string]op.QuestionAnswer{"q1": {UserNote: new("yes")}}}
		form := op.AskForm{Questions: []op.AskQuestion{{ID: "q1", Question: "Proceed?"}}}
		got := toolcli.RunWithAsk(t.Context(), caller, []string{"ask", "create", "--file", "-", "--wait"}, []byte(`{"questions":[{"id":"q1","question":"Proceed?"}]}`),
			func(_ context.Context, req op.ManagedAskRequest) (op.ManagedAskResult, error) {
				gotReq = req
				return op.ManagedAskResult{
					RevertClock: 3,
					Items:       []op.ManagedAskItem{{AskID: 7, Status: "answered", Form: &form, Response: &ans}},
				}, nil
			})
		if got.ExitCode != 0 || !gotReq.Wait || gotReq.MessageID == "" || len(gotReq.Form.Questions) != 1 {
			t.Fatalf("ask create --file --wait failed: got=%+v req=%+v", got, gotReq)
		}
		if !strings.Contains(string(got.Stdout), `"status":"answered"`) || !strings.Contains(string(got.Stdout), `"user_note":"yes"`) {
			t.Fatalf("unexpected wait stdout: %s", got.Stdout)
		}

		waitOut := toolcli.RunWithAsk(t.Context(), caller, []string{"ask", "wait", "7"}, nil,
			func(_ context.Context, req op.ManagedAskRequest) (op.ManagedAskResult, error) {
				if req.Action != "wait" || req.AskID != 7 {
					t.Fatalf("unexpected wait req: %+v", req)
				}
				return op.ManagedAskResult{
					RevertClock: 3,
					Items:       []op.ManagedAskItem{{AskID: 7, Status: "answered", Form: &form, Response: &ans}},
				}, nil
			})
		if waitOut.ExitCode != 0 || !strings.Contains(string(waitOut.Stdout), `"ask_id":"7"`) {
			t.Fatalf("ask wait failed: %+v", waitOut)
		}
		if !toolcli.IsAskWait([]string{"ask", "wait", "7"}) || !toolcli.IsAskWait([]string{"ask", "create", "--json", testForm, "--wait"}) ||
			toolcli.IsAskWait([]string{"ask", "create", "--json", `{"questions":[{"id":"q1","question":"--wait"}]}`}) {
			t.Fatal("IsAskWait misclassified args")
		}
	})

	t.Run("snake_case aliases and help fields", func(t *testing.T) {
		t.Parallel()
		if !strings.Contains(help, "isMultiSelect") || !strings.Contains(help, "is_multi_select") || !strings.Contains(help, "is_secret") {
			t.Fatalf("ask help missing schema fields: %q", help)
		}
		var gotReq op.ManagedAskRequest
		snakeForm := `{"questions":[{"id":"q1","header":"Env","question":"Pick","options":[{"label":"A","description":"Option A"}],"is_multi_select":true,"is_secret":true}]}`
		got := toolcli.RunWithAsk(t.Context(), caller, []string{"ask", "create", "--json", snakeForm}, nil,
			func(_ context.Context, req op.ManagedAskRequest) (op.ManagedAskResult, error) {
				gotReq = req
				return op.ManagedAskResult{RevertClock: 1, Items: []op.ManagedAskItem{{AskID: 1, Status: "pending"}}}, nil
			})
		if got.ExitCode != 0 || len(gotReq.Form.Questions) != 1 || !gotReq.Form.Questions[0].IsMultiSelect || !gotReq.Form.Questions[0].IsSecret {
			t.Fatalf("snake_case ask create failed: got=%+v req=%+v", got, gotReq)
		}
		conflict := `{"questions":[{"id":"q1","question":"Pick","isSecret":true,"is_secret":false}]}`
		bad := toolcli.RunWithAsk(t.Context(), caller, []string{"ask", "create", "--json", conflict}, nil,
			func(context.Context, op.ManagedAskRequest) (op.ManagedAskResult, error) {
				t.Fatal("conflicting aliases reached operator")
				return op.ManagedAskResult{}, nil
			})
		if bad.ExitCode != 64 {
			t.Fatalf("expected exit 64 for conflicting aliases, got %+v", bad)
		}
	})
}

func TestManagedAskRejectsUntrustedArguments(t *testing.T) {
	t.Parallel()
	caller := agentCaller()
	id := uuid.NewV7().String()
	never := func(context.Context, op.ManagedAskRequest) (op.ManagedAskResult, error) {
		t.Fatal("invalid request reached session operator")
		return op.ManagedAskResult{}, nil
	}
	for _, args := range [][]string{
		{},
		{"answer"},
		{"get"},
		{"get", "0"},
		{"get", "01"},
		{"get", "+1"},
		{"get", "1", "--session", "private-input"},
		{"list", "--after", "-1"},
		{"list", "--after", "01"},
		{"list", "--after", "9223372036854775808"},
		{"list", "--after", "0", "--after", "1"},
		{"list", "--server", "private-input"},
		{"get", "1", "--message-id", id},
		{"create", "--message-id", uuid.Nil().String(), "--json", testForm},
		{"create", "--message-id", "private-input", "--json", testForm},
		{"create", "--message-id", id, "--message-id", id},
		{"create", "--json", testForm, "--json", testForm},
		{"create", "--message-id", id, "--json", testForm, "--actor", "private-input"},
		{"create", "--message-id", id, "--json", `{"questions":[]}`},
		{"create", "--message-id", id, "--json", `{"questions":[{"id":"q","question":"one","question":"private-input"}]}`},
		{"create", "--message-id", id, "--json", `{"questions":[{"id":"q","question":"one","session":"private-input"}]}`},
		{"create", "--message-id", id, "--json", testForm + `{}`},
	} {
		got := toolcli.RunWithAsk(t.Context(), caller, append([]string{"ask"}, args...), nil, never)
		if got.ExitCode != 64 || len(got.Stdout) != 0 || string(got.Stderr) != "Usage: memoh tool --help\n" {
			t.Fatal("malformed arguments must produce only a fixed usage hint")
		}
	}
	got := toolcli.RunWithAsk(t.Context(), caller, []string{"ask", "list"}, []byte("private-input"), never)
	if got.ExitCode != 65 || len(got.Stdout) != 0 || string(got.Stderr) != "Unexpected input.\n" {
		t.Fatal("accepted or reflected stdin")
	}
	for _, origin := range []string{"session", "tenant_api_key", "pat"} {
		c := testCaller(origin, "")
		if r := toolcli.RunWithAsk(t.Context(), c, []string{"list"}, nil, never); string(r.Stdout) != "help\nlist\n" {
			t.Fatal("disclosed a session group to a direct start")
		}
		if r := toolcli.RunWithAsk(t.Context(), c, []string{"ask", "list"}, nil, never); r.ExitCode != 77 || len(r.Stdout) != 0 {
			t.Fatal("direct start reached ask")
		}
	}
}

func TestManagedAskNeverEchoesFailureOrUnverifiedReceipt(t *testing.T) {
	t.Parallel()
	unknown := apperr.New(apperr.KindDependency, op.CodeManagedAskOutcomeUnknown, "private-input")
	read := toolcli.RunWithAsk(t.Context(), agentCaller(), []string{"ask", "list"}, nil, func(context.Context, op.ManagedAskRequest) (op.ManagedAskResult, error) {
		return op.ManagedAskResult{}, context.DeadlineExceeded
	})
	if read.ExitCode != 69 || len(read.Stdout) != 0 || string(read.Stderr) != "Tool unavailable.\n" {
		t.Fatal("a failed read must not imply an unconfirmed question")
	}
	for _, tc := range []struct {
		err    error
		status string
		want   string
	}{
		{unknown, "pending", "Ask outcome unknown.\n"},
		{context.DeadlineExceeded, "pending", "Ask outcome unknown.\n"},
		{nil, "private-input", "Ask outcome unknown.\n"},
		{errors.New("private-input"), "answered", "Tool unavailable.\n"},
	} {
		calls := 0
		args := []string{"ask", "create", "--message-id", uuid.NewV7().String(), "--json", testForm}
		got := toolcli.RunWithAsk(t.Context(), agentCaller(), args, nil, func(context.Context, op.ManagedAskRequest) (op.ManagedAskResult, error) {
			calls++
			return op.ManagedAskResult{Items: []op.ManagedAskItem{{AskID: 1, Status: tc.status}}}, tc.err
		})
		if calls != 1 || got.ExitCode != 69 || len(got.Stdout) != 0 || string(got.Stderr) != tc.want {
			t.Fatal("unconfirmed create was retried, disclosed or reported successful")
		}
	}
}

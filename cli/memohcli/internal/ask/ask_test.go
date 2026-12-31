package ask_test

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/ask"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

type fakeAskServer struct {
	agentsessionv1connect.UnimplementedAgentChatServiceHandler
	agentsessionv1connect.UnimplementedAgentObservationServiceHandler
	lastGet    *pb.GetConversationRequest
	lastSubmit *pb.SubmitControlRequest
}

func (s *fakeAskServer) GetConversation(_ context.Context, req *pb.GetConversationRequest) (*pb.GetConversationResponse, error) {
	s.lastGet = req
	return &pb.GetConversationResponse{}, nil
}

func (s *fakeAskServer) GetConversationState(_ context.Context, _ *pb.GetConversationStateRequest) (*pb.GetConversationStateResponse, error) {
	return &pb.GetConversationStateResponse{State: &pb.ConversationState{TurnClock: 9, RevertClock: 2}}, nil
}

func (s *fakeAskServer) SubmitControl(_ context.Context, req *pb.SubmitControlRequest) (*pb.SubmitControlResponse, error) {
	s.lastSubmit = req
	return &pb.SubmitControlResponse{ConversationId: req.GetConversationId(), MessageId: req.GetMessageId()}, nil
}

func TestAskDualAddressingAndOutputJSONSeparation(t *testing.T) {
	t.Parallel()
	svc := &fakeAskServer{}
	cs := connect.NewServer()
	agentsessionv1connect.RegisterAgentChatServiceHandler(cs, svc)
	agentsessionv1connect.RegisterAgentObservationServiceHandler(cs, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	convID := uuid.NewV7().String()
	msgID := uuid.NewV7().String()
	payload := `{"q1":{"answers":["Yes"]}}`

	run := func(args ...string) (int, string, string) {
		rt := runtime.New(runtime.Config{})
		app := clikit.NewApp(runtime.AppName, "")
		app.GlobalFlags = rt.GlobalFlags()
		app.Root.Add(ask.NewCommand(rt))
		if err := clikit.Validate(app); err != nil {
			t.Fatalf("clikit.Validate: %v", err)
		}
		var out, diag bytes.Buffer
		app.Stdout, app.Stderr = &out, &diag
		app.Getenv = func(key string) string {
			if key == "XDG_CONFIG_HOME" {
				return dir
			}
			return ""
		}
		full := slices.Concat([]string{"--server", srv.URL, "--token", "mc_pat_test", "--team", "tnt_1"}, args)
		code := app.Run(t.Context(), full)
		return code, out.String(), diag.String()
	}

	// ask list accepts --agent and --session synonym.
	for _, flag := range []string{"--agent", "--session"} {
		if code, _, diag := run("ask", "list", flag, convID); code != clikit.ExitOK {
			t.Fatalf("ask list %s exit=%d stderr=%s", flag, code, diag)
		}
		if svc.lastGet.GetConversationId() != convID {
			t.Fatalf("ask list %s convID = %q, want %q", flag, svc.lastGet.GetConversationId(), convID)
		}
	}
	if code, _, _ := run("ask", "list", "--agent", convID, "--session", convID); code != clikit.ExitUsage {
		t.Fatalf("expected conflict rejection for --agent + --session, got %d", code)
	}
	if code, _, _ := run("ask", "list"); code != clikit.ExitUsage {
		t.Fatalf("expected missing target error, got %d", code)
	}

	// ask answer supports <local> --agent, <local> --session, and <uuid>:<local>,
	// preserving clocks, idempotency, and keeping global --json strictly as output format.
	for _, args := range [][]string{
		{"ask", "answer", "7", "--agent", convID, "--answers", payload, "--message-id", msgID, "--json"},
		{"ask", "answer", "7", "--session", convID, "--answers", payload, "--message-id", msgID, "--json"},
		{"ask", "answer", convID + ":7", "--answers", payload, "--message-id", msgID, "--json"},
	} {
		code, out, diag := run(args...)
		if code != clikit.ExitOK {
			t.Fatalf("%v exit=%d stderr=%s", args, code, diag)
		}
		if svc.lastSubmit.GetConversationId() != convID ||
			svc.lastSubmit.GetMessageId() != msgID ||
			svc.lastSubmit.GetExpectedTurnClock() != 9 ||
			svc.lastSubmit.GetSubmitAskResponse().GetAskId() != 7 ||
			svc.lastSubmit.GetSubmitAskResponse().GetExpectedRevertClock() != 2 {
			t.Fatalf("%v sent unexpected submit: %+v", args, svc.lastSubmit)
		}
		var rendered map[string]any
		if err := json.Unmarshal([]byte(out), &rendered); err != nil {
			t.Fatalf("%v --json did not produce JSON output: %v\n%s", args, err, out)
		}
	}

	// Reject conflicting composite + flag and malformed composite forms.
	for _, bad := range [][]string{
		{"ask", "answer", convID + ":7", "--agent", convID, "--answers", payload},
		{"ask", "answer", convID + ":7", "--session", convID, "--answers", payload},
		{"ask", "answer", "not-a-uuid:7", "--answers", payload},
		{"ask", "answer", convID + ":0", "--answers", payload},
		{"ask", "answer", convID + ":7:extra", "--answers", payload},
		{"ask", "answer", "7", "--answers", payload},
		{"ask", "answer", "7", "--agent", convID, "--session", convID, "--answers", payload},
	} {
		if code, _, _ := run(bad...); code != clikit.ExitUsage {
			t.Errorf("invalid %v exit=%d, want %d", bad, code, clikit.ExitUsage)
		}
	}
}

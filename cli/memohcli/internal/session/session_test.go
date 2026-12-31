package session_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/agent"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/session"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

type paritySQLServer struct {
	agentsessionv1connect.UnimplementedAgentObservationServiceHandler
	seen []*pb.QuerySessionSQLRequest
}

type sessionParityServer struct {
	agentsessionv1connect.UnimplementedAgentObservationServiceHandler
	agentsessionv1connect.UnimplementedAgentChatServiceHandler
	reqs []proto.Message
}

func (s *paritySQLServer) QuerySessionSQL(_ context.Context, req *pb.QuerySessionSQLRequest) (*pb.QuerySessionSQLResponse, error) {
	s.seen = append(s.seen, req)
	data := `{"error":{"code":"DENIED"}}`
	switch {
	case req.GetSchema():
		data = `{"relations":{"sessions":{}}}`
	case req.GetQuery() == "SELECT 1":
		data = `{"columns":["x"],"rows":[[1]],"elapsed_ms":0,"truncated":false}`
	}
	return &pb.QuerySessionSQLResponse{ResultJson: []byte(data)}, nil
}

func TestAgentSQLAndSessionSQLAreEquivalent(t *testing.T) {
	t.Parallel()
	handler := &paritySQLServer{}
	cs := connect.NewServer()
	agentsessionv1connect.RegisterAgentObservationServiceHandler(cs, handler)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	sqlFile := filepath.Join(dir, "query.sql")
	if err := os.WriteFile(sqlFile, []byte("SELECT 1"), 0o600); err != nil {
		t.Fatal(err)
	}

	run := func(group string, flags ...string) (int, string) {
		rt := runtime.New(runtime.Config{})
		app := clikit.NewApp(runtime.AppName, "")
		app.GlobalFlags = rt.GlobalFlags()
		app.Root.Add(agent.NewCommand(rt), session.NewCommand(rt))
		if err := clikit.Validate(app); err != nil {
			t.Fatalf("clikit.Validate failed: %v", err)
		}
		var out, diag bytes.Buffer
		app.Stdout, app.Stderr = &out, &diag
		app.Getenv = func(key string) string {
			if key == "XDG_CONFIG_HOME" {
				return dir
			}
			return ""
		}
		args := slices.Concat([]string{"--server", srv.URL, "--token", "mc_pat_test", "--team", "tnt_1", group, "sql"}, flags)
		code := app.Run(t.Context(), args)
		return code, out.String()
	}

	for _, tc := range []struct {
		flags []string
		exit  int
	}{
		{[]string{"--schema"}, clikit.ExitOK},
		{[]string{"--query", "SELECT 1"}, clikit.ExitOK},
		{[]string{"--file", sqlFile}, clikit.ExitOK},
		{[]string{"--query", "DELETE FROM sessions"}, clikit.ExitFailure},
		{nil, clikit.ExitUsage},
		{[]string{"--schema", "--query", "SELECT 1"}, clikit.ExitUsage},
	} {
		aCode, aOut := run("agent", tc.flags...)
		sCode, sOut := run("session", tc.flags...)
		if aCode != tc.exit || sCode != tc.exit || aOut != sOut {
			t.Fatalf("flags=%v mismatch: agent=(%d, %q) session=(%d, %q)", tc.flags, aCode, aOut, sCode, sOut)
		}
	}
	if len(handler.seen) != 8 {
		t.Fatalf("expected 8 RPC calls across agent and session sql, got %d", len(handler.seen))
	}
}

func (s *sessionParityServer) SpawnSubagent(_ context.Context, req *pb.SpawnSubagentRequest) (*pb.SpawnSubagentResponse, error) {
	s.reqs = append(s.reqs, req)
	return &pb.SpawnSubagentResponse{
		ConversationId:       uuid.NewV7().String(),
		ParentConversationId: req.GetParentConversationId(),
		MessageId:            req.GetMessageId(),
	}, nil
}

func (s *sessionParityServer) SubmitControl(_ context.Context, req *pb.SubmitControlRequest) (*pb.SubmitControlResponse, error) {
	s.reqs = append(s.reqs, req)
	return &pb.SubmitControlResponse{ConversationId: req.GetConversationId(), MessageId: req.GetMessageId()}, nil
}

func (s *sessionParityServer) GetConversationState(_ context.Context, req *pb.GetConversationStateRequest) (*pb.GetConversationStateResponse, error) {
	s.reqs = append(s.reqs, req)
	return &pb.GetConversationStateResponse{State: &pb.ConversationState{TurnClock: 4, RevertClock: 1}}, nil
}

func (s *sessionParityServer) GetConversationUsage(_ context.Context, req *pb.GetConversationUsageRequest) (*pb.GetConversationUsageResponse, error) {
	s.reqs = append(s.reqs, req)
	return &pb.GetConversationUsageResponse{RequestCount: 2, TotalTokens: 150}, nil
}

func (s *sessionParityServer) RenameConversation(_ context.Context, req *pb.RenameConversationRequest) (*pb.RenameConversationResponse, error) {
	s.reqs = append(s.reqs, req)
	return &pb.RenameConversationResponse{}, nil
}

func (s *sessionParityServer) SetConversationArchived(_ context.Context, req *pb.SetConversationArchivedRequest) (*pb.SetConversationArchivedResponse, error) {
	s.reqs = append(s.reqs, req)
	return &pb.SetConversationArchivedResponse{}, nil
}

func TestCustomerSessionCanonicalLeavesAndPositionalCompat(t *testing.T) {
	t.Parallel()
	handler := &sessionParityServer{}
	cs := connect.NewServer()
	agentsessionv1connect.RegisterAgentObservationServiceHandler(cs, handler)
	agentsessionv1connect.RegisterAgentChatServiceHandler(cs, handler)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	convID := uuid.NewV7().String()
	parentID := uuid.NewV7().String()

	run := func(args ...string) (int, string) {
		rt := runtime.New(runtime.Config{})
		app := clikit.NewApp(runtime.AppName, "")
		app.GlobalFlags = rt.GlobalFlags()
		app.Root.Add(agent.NewCommand(rt), session.NewCommand(rt))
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
		return code, diag.String()
	}

	// Customer CLI must not expose no-target `session note`.
	if session.NewCommand(runtime.New(runtime.Config{})).Find("note") != nil {
		t.Fatal("customer session group must not expose no-target note subcommand")
	}

	// 1. session delegate reuses SpawnSubagent and rejects missing/empty parent or name.
	if code, diag := run("session", "delegate", "--parent", parentID, "--name", "worker", "--message", "analyze logs"); code != clikit.ExitOK {
		t.Fatalf("session delegate exit=%d stderr=%s", code, diag)
	}
	spawnReq, ok := handler.reqs[len(handler.reqs)-1].(*pb.SpawnSubagentRequest)
	if !ok || spawnReq.GetParentConversationId() != parentID || spawnReq.GetName() != "worker" || spawnReq.GetText() != "analyze logs" {
		t.Fatalf("unexpected SpawnSubagentRequest: %+v", handler.reqs[len(handler.reqs)-1])
	}
	for _, bad := range [][]string{
		{"session", "delegate", "--name", "worker", "--message", "hi"},
		{"session", "delegate", "--parent", parentID, "--message", "hi"},
		{"session", "delegate", "--parent", parentID, "--name", "   ", "--message", "hi"},
		{"session", "delegate", "--parent", "not-a-uuid", "--name", "worker", "--message", "hi"},
		{"session", "delegate", "--parent", parentID, "--name", "worker"},
	} {
		if code, _ := run(bad...); code != clikit.ExitUsage {
			t.Errorf("invalid %v exit=%d, want %d", bad, code, clikit.ExitUsage)
		}
	}

	// 2. session send is text-only (no --media) and reuses SubmitControl.
	if code, diag := run("session", "send", convID, "--message", "hello", "--expected-turn-clock", "4"); code != clikit.ExitOK {
		t.Fatalf("session send exit=%d stderr=%s", code, diag)
	}
	sendReq, ok := handler.reqs[len(handler.reqs)-1].(*pb.SubmitControlRequest)
	if !ok || sendReq.GetConversationId() != convID || sendReq.GetInput().GetText() != "hello" {
		t.Fatalf("unexpected session send request: %+v", handler.reqs[len(handler.reqs)-1])
	}
	if code, _ := run("session", "send", convID, "--media", "photo.png"); code != clikit.ExitUsage {
		t.Fatalf("session send must reject unsupported --media, exit=%d", code)
	}

	// 3. session resume, session compact (preserving nil/true/false --resume), session config set, session usage.
	if code, diag := run("session", "resume", convID, "--expected-turn-clock", "4"); code != clikit.ExitOK {
		t.Fatalf("session resume exit=%d stderr=%s", code, diag)
	}
	if req, isCtrl := handler.reqs[len(handler.reqs)-1].(*pb.SubmitControlRequest); !isCtrl || req.GetConversationId() != convID || req.GetResume() == nil {
		t.Fatalf("unexpected session resume request: %+v", handler.reqs[len(handler.reqs)-1])
	}

	for _, tc := range []struct {
		args []string
		want *bool
	}{
		{[]string{"session", "compact", convID, "--expected-turn-clock", "4"}, nil},
		{[]string{"session", "compact", convID, "--expected-turn-clock", "4", "--resume=true"}, new(true)},
		{[]string{"session", "compact", convID, "--expected-turn-clock", "4", "--resume=false"}, new(false)},
	} {
		if code, diag := run(tc.args...); code != clikit.ExitOK {
			t.Fatalf("%v exit=%d stderr=%s", tc.args, code, diag)
		}
		req, isCtrl := handler.reqs[len(handler.reqs)-1].(*pb.SubmitControlRequest)
		if !isCtrl || req.GetCompact() == nil || !reflect.DeepEqual(req.GetCompact().Resume, tc.want) {
			t.Fatalf("%v sent compact=%+v, want resume=%v", tc.args, req, tc.want)
		}
	}

	if code, diag := run("session", "config", "set", convID, "--model", "gpt-5", "--expected-turn-clock", "4"); code != clikit.ExitOK {
		t.Fatalf("session config set exit=%d stderr=%s", code, diag)
	}
	cfgReq, ok := handler.reqs[len(handler.reqs)-1].(*pb.SubmitControlRequest)
	if !ok || cfgReq.GetConversationId() != convID || cfgReq.GetConfig().GetModel() != "gpt-5" || cfgReq.GetConfig().Resume != nil {
		t.Fatalf("unexpected session config set request: %+v", cfgReq)
	}

	if code, diag := run("session", "usage", convID, "--from", "1", "--to", "5"); code != clikit.ExitOK {
		t.Fatalf("session usage exit=%d stderr=%s", code, diag)
	}
	usageReq, ok := handler.reqs[len(handler.reqs)-1].(*pb.GetConversationUsageRequest)
	if !ok || usageReq.GetConversationId() != convID || usageReq.GetAfterCommitIndex() != 0 || usageReq.GetUpToCommitIndex() != 5 {
		t.Fatalf("unexpected session usage request: %+v", usageReq)
	}

	// 4. Positional <uuid> and --agent compat on rename/archive/unarchive, rejecting conflict.
	for _, okArgs := range [][]string{
		{"session", "rename", convID, "--name", "Positional"},
		{"session", "rename", "--agent", convID, "--name", "Flag"},
		{"session", "archive", convID},
		{"session", "archive", "--agent", convID},
		{"session", "unarchive", convID},
		{"session", "unarchive", "--agent", convID},
	} {
		if code, diag := run(okArgs...); code != clikit.ExitOK {
			t.Fatalf("%v exit=%d stderr=%s", okArgs, code, diag)
		}
	}
	for _, conflict := range [][]string{
		{"session", "rename", convID, "--agent", convID, "--name", "Both"},
		{"session", "rename", convID, "--agent", parentID, "--name", "Both"},
		{"session", "rename", "--name", "Neither"},
		{"session", "archive", convID, "--agent", convID},
		{"session", "archive"},
		{"session", "unarchive", convID, "--agent", convID},
		{"session", "unarchive"},
	} {
		if code, _ := run(conflict...); code != clikit.ExitUsage {
			t.Errorf("conflicting/missing %v exit=%d, want %d", conflict, code, clikit.ExitUsage)
		}
	}
}

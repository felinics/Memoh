package session_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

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

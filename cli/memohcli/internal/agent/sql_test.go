package agent

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

type sqlTestServer struct {
	agentsessionv1connect.UnimplementedAgentObservationServiceHandler
	seen []*pb.QuerySessionSQLRequest
}

func (s *sqlTestServer) QuerySessionSQL(_ context.Context, req *pb.QuerySessionSQLRequest) (*pb.QuerySessionSQLResponse, error) {
	s.seen = append(s.seen, req)
	data := `{"error":{"code":"DENIED"}}`
	switch {
	case req.GetSchema():
		data = `{"relations":{}}`
	case req.GetQuery() == "SELECT 1":
		data = `{"columns":["x"],"rows":[[1]],"elapsed_ms":0,"truncated":false}`
	}
	return &pb.QuerySessionSQLResponse{ResultJson: []byte(data)}, nil
}

func TestAgentSQLCommandSharesSessionSQLBehavior(t *testing.T) {
	t.Parallel()
	handler := &sqlTestServer{}
	cs := connect.NewServer()
	agentsessionv1connect.RegisterAgentObservationServiceHandler(cs, handler)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	path := filepath.Join(dir, "query.sql")
	if err := os.WriteFile(path, []byte("SELECT 1"), 0o600); err != nil {
		t.Fatal(err)
	}

	base := []string{"--server", srv.URL, "--token", "mc_pat_test", "--team", "tnt_1", "agent", "sql"}
	for _, tc := range []struct {
		flags []string
		exit  int
		want  string
	}{
		{[]string{"--schema"}, clikit.ExitOK, `"relations"`},
		{[]string{"--query", "SELECT 1"}, clikit.ExitOK, `"rows":[[1]]`},
		{[]string{"--file", path}, clikit.ExitOK, `"rows":[[1]]`},
		{[]string{"--query", "DELETE FROM sessions"}, clikit.ExitFailure, `"code":"DENIED"`},
		{nil, clikit.ExitUsage, ""},
		{[]string{"--schema", "--query", "SELECT 1"}, clikit.ExitUsage, ""},
		{[]string{"--query", "SELECT 1", "--file", path}, clikit.ExitUsage, ""},
		{[]string{"--query", strings.Repeat("x", maxQueryBytes+1)}, clikit.ExitUsage, ""},
	} {
		rt := runtime.New(runtime.Config{})
		app := clikit.NewApp(runtime.AppName, "")
		app.GlobalFlags = rt.GlobalFlags()
		app.Root.Add(NewCommand(rt))
		var out, diag bytes.Buffer
		app.Stdout, app.Stderr = &out, &diag
		app.Getenv = func(key string) string {
			if key == "XDG_CONFIG_HOME" {
				return dir
			}
			return ""
		}
		if code := app.Run(t.Context(), slices.Concat(base, tc.flags)); code != tc.exit || !strings.Contains(out.String(), tc.want) {
			t.Fatalf("flags=%v: exit=%d (want %d) stdout=%q stderr=%q", tc.flags, code, tc.exit, out.String(), diag.String())
		}
	}
	if len(handler.seen) != 4 {
		t.Fatalf("expected 4 RPC calls, got %d", len(handler.seen))
	}
}

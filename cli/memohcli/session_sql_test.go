package memohcli_test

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
	"github.com/felinics/memoh/v2/cli/memohcli"
)

type sqlServer struct {
	agentsessionv1connect.UnimplementedAgentObservationServiceHandler
}

func (sqlServer) QuerySessionSQL(_ context.Context, req *pb.QuerySessionSQLRequest) (*pb.QuerySessionSQLResponse, error) {
	data := `{"error":{"code":"DENIED"}}`
	switch {
	case req.GetSchema():
		data = `{"relations":{}}`
	case req.GetQuery() == "SELECT 1":
		data = `{"columns":["x"],"rows":[[1]],"elapsed_ms":0,"truncated":false}`
	}
	return &pb.QuerySessionSQLResponse{ResultJson: []byte(data)}, nil
}

func TestSessionSQLCommand(t *testing.T) {
	t.Parallel()
	cs := connect.NewServer()
	agentsessionv1connect.RegisterAgentObservationServiceHandler(cs, sqlServer{})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	path := filepath.Join(dir, "query.sql")
	if err := os.WriteFile(path, []byte("SELECT 1"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := []string{"--server", srv.URL, "--token", "mc_pat_test", "--team", "tnt_1", "session", "sql"}
	for _, tc := range []struct {
		flags []string
		exit  int
		want  string
	}{
		{[]string{"--schema"}, 0, `"relations"`},
		{[]string{"--query", "SELECT 1"}, 0, `"rows":[[1]]`},
		{[]string{"--file", path}, 0, `"rows":[[1]]`},
		{[]string{"--query", "DELETE FROM sessions"}, 1, `"code":"DENIED"`},
		{nil, clikit.ExitUsage, ""},
		{[]string{"--schema", "--query", "SELECT 1"}, clikit.ExitUsage, ""},
		{[]string{"--query", "SELECT 1", "--file", path}, clikit.ExitUsage, ""},
		{[]string{"--query", strings.Repeat("x", 65537)}, clikit.ExitUsage, ""},
	} {
		app := memohcli.NewApp()
		var out, diag bytes.Buffer
		app.Stdout, app.Stderr = &out, &diag
		app.Getenv = func(key string) string {
			if key == "XDG_CONFIG_HOME" {
				return dir
			}
			return ""
		}
		if code := app.Run(t.Context(), slices.Concat(base, tc.flags)); code != tc.exit || !strings.Contains(out.String(), tc.want) {
			t.Fatalf("exit %d, stdout=%s stderr=%s", code, &out, &diag)
		}
	}
}

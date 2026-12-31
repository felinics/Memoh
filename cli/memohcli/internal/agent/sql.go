package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	v1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const maxQueryBytes = 64 << 10

// NewSQLCommand builds the shared read-only session SQL command mounted under
// both the agent and session command groups.
func NewSQLCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name: "sql", Short: "Query your own sessions (choose --schema, --query or --file)",
		Flags: []clikit.FlagSpec{
			{Name: "schema", Type: clikit.FlagBool, Description: "Show public relations, budgets and examples"},
			{Name: "query", Type: clikit.FlagString, Description: "One SELECT, optionally with WITH"},
			{Name: flagFile, Type: clikit.FlagString, Description: "Local UTF-8 SQL file (up to 64 KiB)"},
		},
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			req, err := sqlInput(inv)
			if err != nil {
				return err
			}
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			res, err := agentsessionv1connect.NewAgentObservationServiceClient(rpc.Conn()).QuerySessionSQL(ctx, req)
			if err != nil {
				return err
			}
			return printSQL(inv, res.GetResultJson())
		},
	}
}

func sqlInput(inv *clikit.Invocation) (*v1.QuerySessionSQLRequest, error) {
	n := 0
	for _, name := range []string{"query", flagFile, "schema"} {
		if inv.FlagSet(name) {
			n++
		}
	}
	if n != 1 {
		return nil, clikit.Usagef("pass exactly one of --schema, --query or --file")
	}
	if inv.Bool("schema") {
		return &v1.QuerySessionSQLRequest{Schema: true}, nil
	}
	q := inv.String("query")
	if inv.FlagSet(flagFile) {
		data, err := readSQLFile(inv.String(flagFile))
		if err != nil {
			return nil, err
		}
		q = string(data)
	}
	if len(q) > maxQueryBytes || strings.TrimSpace(q) == "" || !utf8.ValidString(q) || strings.IndexByte(q, 0) >= 0 {
		return nil, clikit.Usagef("expected nonempty UTF-8 SQL up to 65536 bytes without NUL")
	}
	return &v1.QuerySessionSQLRequest{Query: q}, nil
}

func readSQLFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxQueryBytes {
		return nil, clikit.Usagef("expected a regular SQL file up to 65536 bytes")
	}
	f, err := os.Open(path) //nolint:gosec // Explicit local CLI input, never a server-supplied path.
	if err != nil {
		return nil, clikit.Usagef("could not open SQL file")
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxQueryBytes+1))
}

func printSQL(inv *clikit.Invocation, data []byte) error {
	var result struct {
		Error jsontext.Value `json:"error"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return errors.New("invalid session SQL response")
	}
	if err := clikit.WriteCompactJSON(inv.Stdout, jsontext.Value(data)); err != nil {
		return err
	}
	if result.Error != nil {
		return errors.New("session SQL failed")
	}
	return nil
}

package clikit_test

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"flag"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/kernel/clikit"
)

func TestStoreSaveLoadPermissionsAndAtomicity(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	store, err := clikit.NewStore("sample-cli", func(key string) string {
		if key == "XDG_CONFIG_HOME" {
			return dir
		}
		return ""
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	wantPath := filepath.Join(dir, "sample-cli", "config.json")
	if store.Path != wantPath {
		t.Fatalf("store.Path = %q, want %q", store.Path, wantPath)
	}

	// Loading missing config returns empty Config.
	cfg, err := store.Load()
	if err != nil {
		t.Fatalf("Load missing: %v", err)
	}
	if len(cfg.Profiles) != 0 {
		t.Fatalf("expected empty profiles, got %v", cfg.Profiles)
	}

	exp := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	err = store.Update(func(c *clikit.Config) error {
		c.CurrentProfile = "prod"
		p := c.Profile("prod")
		p.Server = "https://api.example.test"
		p.Token = "tok_secret_value"
		p.Team = "team_123"
		p.Subject = "alice@example.test"
		p.ExpiresAt = exp
		p.Extra = map[string]string{"env": "live"}
		return nil
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}

	info, err := os.Stat(store.Path)
	if err != nil {
		t.Fatalf("Stat config: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("config file mode = %04o, want 0600", perm)
	}

	dirInfo, err := os.Stat(filepath.Dir(store.Path))
	if err != nil {
		t.Fatalf("Stat dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("config dir mode = %04o, want 0700", perm)
	}

	// Verify no leftover temp files remain.
	entries, err := os.ReadDir(filepath.Dir(store.Path))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "config.json" {
		t.Fatalf("unexpected directory entries after atomic save: %v", entries)
	}

	reloaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load saved: %v", err)
	}
	if reloaded.CurrentProfile != "prod" {
		t.Fatalf("CurrentProfile = %q, want prod", reloaded.CurrentProfile)
	}
	p := reloaded.Profile("")
	if p.Server != "https://api.example.test" || p.Token != "tok_secret_value" || !p.ExpiresAt.Equal(exp) {
		t.Fatalf("unexpected reloaded profile: %+v", p)
	}

	// Corrupt JSON yields ExitConfig.
	if writeErr := os.WriteFile(store.Path, []byte("{bad"), fs.FileMode(0o600)); writeErr != nil {
		t.Fatalf("WriteFile corrupt: %v", writeErr)
	}
	_, err = store.Load()
	if got := clikit.ExitCode(err); got != clikit.ExitConfig {
		t.Fatalf("corrupt config ExitCode = %d, want %d", got, clikit.ExitConfig)
	}
}

func TestExitCodeAndErrorRendering(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want int
	}{
		{"nil", nil, clikit.ExitOK},
		{"usage", clikit.Usagef("missing arg"), clikit.ExitUsage},
		{"config", clikit.Configf("no profile"), clikit.ExitConfig},
		{"invalid_arg", connect.NewError(connect.CodeInvalidArgument, "bad input"), clikit.ExitDataErr},
		{"failed_precondition", connect.NewError(connect.CodeFailedPrecondition, "precond"), clikit.ExitDataErr},
		{"already_exists", connect.NewError(connect.CodeAlreadyExists, "dup"), clikit.ExitDataErr},
		{"unavailable", connect.NewError(connect.CodeUnavailable, "down"), clikit.ExitUnavailable},
		{"resource_exhausted", connect.NewError(connect.CodeResourceExhausted, "rate limit"), clikit.ExitTempFail},
		{"unauthenticated", connect.NewError(connect.CodeUnauthenticated, "no auth"), clikit.ExitNoPerm},
		{"permission_denied", connect.NewError(connect.CodePermissionDenied, "denied"), clikit.ExitNoPerm},
		{"deadline", context.DeadlineExceeded, clikit.ExitTempFail},
	}
	for _, tc := range cases {
		if got := clikit.ExitCode(tc.err); got != tc.want {
			t.Errorf("%s: ExitCode = %d, want %d", tc.name, got, tc.want)
		}
	}

	// Connect error with ErrorDetail renders code, violations, request_id, and trace_id.
	ce := connect.NewError(connect.CodeInvalidArgument, "invalid request")
	detail, err := connectproto.NewErrorDetail(&commonv1.ErrorDetail{
		Code:      "iam.invalid_email",
		RequestId: "req_abc",
		TraceId:   "trc_xyz",
		FieldViolations: []*commonv1.FieldViolation{
			{Field: "email", Code: "invalid_format", Description: "must be a valid email"},
		},
	})
	if err != nil {
		t.Fatalf("NewErrorDetail: %v", err)
	}
	ce = ce.WithDetail(detail)

	var textBuf bytes.Buffer
	clikit.WriteError(&textBuf, ce, clikit.ResponseMeta{}, clikit.FormatTable)
	gotText := textBuf.String()
	for _, sub := range []string{"[invalid_argument]", "invalid request", "iam.invalid_email", "email: must be a valid email [invalid_format]", "request_id=req_abc", "trace_id=trc_xyz"} {
		if !strings.Contains(gotText, sub) {
			t.Errorf("text error missing %q:\n%s", sub, gotText)
		}
	}

	var jsonBuf bytes.Buffer
	clikit.WriteError(&jsonBuf, ce, clikit.ResponseMeta{}, clikit.FormatJSON)
	var parsed map[string]clikit.ErrorReport
	if err := json.Unmarshal(jsonBuf.Bytes(), &parsed); err != nil {
		t.Fatalf("Unmarshal JSON error: %v\n%s", err, jsonBuf.String())
	}
	rep := parsed["error"]
	if rep.Code != "invalid_argument" || rep.Reason != "iam.invalid_email" || rep.RequestID != "req_abc" || rep.TraceID != "trc_xyz" || rep.ExitCode != clikit.ExitDataErr {
		t.Fatalf("unexpected JSON error report: %+v", rep)
	}
	if len(rep.FieldViolations) != 1 || rep.FieldViolations[0].Field != "email" {
		t.Fatalf("unexpected field violations: %+v", rep.FieldViolations)
	}
}

func TestPrinterTableJSONAndColor(t *testing.T) {
	t.Parallel()

	tbl := &clikit.Table{
		Columns: []string{"id", "display name"},
		Rows: [][]string{
			{"u_1", "Alice"},
			{"u_2", "Bob"},
		},
	}

	var tableBuf bytes.Buffer
	p := &clikit.Printer{W: &tableBuf, Format: clikit.FormatTable, Color: false}
	if err := p.Print(tbl); err != nil {
		t.Fatalf("Print table: %v", err)
	}
	out := tableBuf.String()
	if !strings.Contains(out, "ID   DISPLAY NAME") || !strings.Contains(out, "u_1  Alice") || strings.Contains(out, "\x1b[") {
		t.Fatalf("unexpected table output:\n%s", out)
	}

	var jsonBuf bytes.Buffer
	pj := &clikit.Printer{W: &jsonBuf, Format: clikit.FormatJSON}
	if err := pj.Print(tbl); err != nil {
		t.Fatalf("Print json: %v", err)
	}
	var rows []map[string]string
	if err := json.Unmarshal(jsonBuf.Bytes(), &rows); err != nil {
		t.Fatalf("Unmarshal json table: %v\n%s", err, jsonBuf.String())
	}
	if len(rows) != 2 || rows[0]["display_name"] != "Alice" {
		t.Fatalf("unexpected json rows: %+v", rows)
	}

	if clikit.ColorEnabled(&tableBuf, func(string) string { return "" }) {
		t.Fatalf("expected ColorEnabled false for non-TTY buffer")
	}
	if clikit.ColorEnabled(os.Stdout, func(k string) string {
		if k == "NO_COLOR" {
			return "1"
		}
		return ""
	}) {
		t.Fatalf("expected ColorEnabled false when NO_COLOR is set")
	}
}

func TestRPCClientHeadersAndResponseMeta(t *testing.T) {
	t.Parallel()

	var gotAuth, gotExtra, gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotExtra = r.Header.Get("X-Custom-Header")
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("X-Request-ID", "req_999")
		w.Header().Set("X-Trace-Id", "trc_888")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	rpc, err := clikit.NewRPC(clikit.ClientConfig{
		BaseURL:   srv.URL,
		Token:     "tok_123",
		UserAgent: "sample-cli/1.0",
		Headers:   map[string]string{"X-Custom-Header": "actor-42"},
	})
	if err != nil {
		t.Fatalf("NewRPC: %v", err)
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rpc.BaseURL()+"/ping", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := rpc.HTTPClient().Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	_ = resp.Body.Close()

	if gotAuth != "Bearer tok_123" || gotExtra != "actor-42" || gotUA != "sample-cli/1.0" {
		t.Fatalf("headers = (%q, %q, %q)", gotAuth, gotExtra, gotUA)
	}
	meta := rpc.LastResponse()
	if meta.RequestID != "req_999" || meta.TraceID != "trc_888" || meta.Status != http.StatusOK {
		t.Fatalf("unexpected LastResponse: %+v", meta)
	}
}

func TestPKCEAndUnaryPagination(t *testing.T) {
	t.Parallel()

	pkce, err := clikit.NewPKCE()
	if err != nil {
		t.Fatalf("NewPKCE: %v", err)
	}
	if len(pkce.Verifier) != 43 || pkce.Method != "S256" || pkce.Challenge != clikit.PKCEChallenge(pkce.Verifier) {
		t.Fatalf("unexpected PKCE: %+v", pkce)
	}

	// Test Unary builder with keyset pagination (--page-size, --page-token, --all) and interleaved flags.
	var seenTokens []string
	var seenPageSize int32
	fakeClient := func(context.Context, *clikit.Invocation) (struct{}, error) { return struct{}{}, nil }
	fakeMethod := func(_ struct{}, _ context.Context, req *iamv1.ListTeamMembersRequest) (*iamv1.ListTeamMembersResponse, error) {
		seenTokens = append(seenTokens, req.GetPageToken())
		seenPageSize = req.GetPageSize()
		if req.GetPageToken() == "" {
			return &iamv1.ListTeamMembersResponse{
				Items: []*iamv1.TeamMember{
					{UserId: "u_1", Email: "a@example.test", Role: "OWNER", JoinedAt: timestamppb.Now()},
				},
				NextPageToken: "cur_2",
			}, nil
		}
		return &iamv1.ListTeamMembersResponse{
			Items: []*iamv1.TeamMember{
				{UserId: "u_2", Email: "b@example.test", Role: "MEMBER", JoinedAt: timestamppb.Now()},
			},
			PrevPageToken: "cur_1",
		}, nil
	}

	var stdout, stderr bytes.Buffer
	var profile string
	app := clikit.NewApp("sample", "sample cli")
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.Globals = func(fs *flag.FlagSet) {
		fs.StringVar(&profile, "profile", "default", "profile name")
	}
	app.Root.Add(clikit.Unary("members", "list members", fakeClient, fakeMethod))

	code := app.Run(t.Context(), []string{"--profile", "ops", "members", "--page-size", "10", "--all", "--json"})
	if code != clikit.ExitOK {
		t.Fatalf("Run exit=%d stderr=%s", code, stderr.String())
	}
	if profile != "ops" || seenPageSize != 10 || len(seenTokens) != 2 || seenTokens[0] != "" || seenTokens[1] != "cur_2" {
		t.Fatalf("unexpected pagination state: profile=%q page_size=%d tokens=%v", profile, seenPageSize, seenTokens)
	}
	if !strings.Contains(stdout.String(), "u_1") || !strings.Contains(stdout.String(), "u_2") {
		t.Fatalf("expected merged pages in output:\n%s", stdout.String())
	}
	if strings.Contains(stdout.String(), "cur_1") || strings.Contains(stdout.String(), "cur_2") {
		t.Fatalf("expected merged --all output to clear page tokens:\n%s", stdout.String())
	}

	// Verify --cursor alias works on a second execution without leaking previous --all state.
	stdout.Reset()
	stderr.Reset()
	seenTokens = nil
	code = app.Run(t.Context(), []string{"members", "--cursor", "cur_2"})
	if code != clikit.ExitOK {
		t.Fatalf("Run cursor exit=%d stderr=%s", code, stderr.String())
	}
	if len(seenTokens) != 1 || seenTokens[0] != "cur_2" {
		t.Fatalf("expected single cursor call, got %v", seenTokens)
	}
	if !strings.Contains(stdout.String(), "b@example.test") || strings.Contains(stdout.String(), "a@example.test") {
		t.Fatalf("unexpected table output:\n%s", stdout.String())
	}
}

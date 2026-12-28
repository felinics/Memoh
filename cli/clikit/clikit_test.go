package clikit_test

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
)

func TestNewStoreUsesOnlyDirectorySettings(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	store, err := clikit.NewStore("sample-cli", func(key string) string {
		switch key {
		case "XDG_CONFIG_HOME":
			return ""
		case "HOME":
			return home
		default:
			t.Fatalf("unexpected setting lookup: %s", key)
			return ""
		}
	})
	if err != nil || store.Path != filepath.Join(home, ".config", "sample-cli", "config.json") {
		t.Fatalf("store=%v err=%v", store, err)
	}
}

func TestStoreSaveLoadProfileHelpersAndAtomicity(t *testing.T) {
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

	cfg, err := store.Load()
	if err != nil {
		t.Fatalf("Load missing: %v", err)
	}
	if len(cfg.Profiles) != 0 {
		t.Fatalf("expected empty profiles, got %v", cfg.Profiles)
	}
	if _, ok := cfg.LookupProfile("prod"); ok {
		t.Fatal("expected LookupProfile false on empty config")
	}

	exp := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	err = store.Update(func(c *clikit.Config) error {
		c.CurrentProfile = "prod"
		p := c.Profile("prod")
		p.Server = "https://api.example.test"
		p.Token = "tok_secret_value"
		p.TenantID = "tnt_123"
		p.Subject = "alice@example.test"
		p.ExpiresAt = exp
		p.Extra = map[string]string{"env": "live"}
		c.Profile("dev").Server = "http://127.0.0.1:18080"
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

	entries, err := os.ReadDir(filepath.Dir(store.Path))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "config.json" {
		t.Fatalf("unexpected directory entries after atomic save: %v", entries)
	}

	rawConfig, err := os.ReadFile(store.Path)
	if err != nil {
		t.Fatalf("ReadFile config: %v", err)
	}
	if !strings.Contains(string(rawConfig), `"tenant_id":"tnt_123"`) || strings.Contains(string(rawConfig), `"team"`) {
		t.Fatalf("expected neutral tenant_id JSON key on disk, got:\n%s", string(rawConfig))
	}

	reloaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load saved: %v", err)
	}
	if got := reloaded.ProfileNames(); !slices.Equal(got, []string{"dev", "prod"}) {
		t.Fatalf("ProfileNames = %v, want [dev prod]", got)
	}
	p, ok := reloaded.LookupProfile("")
	if !ok || p.Server != "https://api.example.test" || p.Token != "tok_secret_value" || p.TenantID != "tnt_123" || !p.ExpiresAt.Equal(exp) {
		t.Fatalf("unexpected LookupProfile: ok=%v profile=%+v", ok, p)
	}
	if !reloaded.DeleteProfile("prod") || reloaded.CurrentProfile != "" {
		t.Fatalf("expected DeleteProfile to clear CurrentProfile, got %q", reloaded.CurrentProfile)
	}
	if reloaded.DeleteProfile("missing") {
		t.Fatal("expected DeleteProfile false for missing profile")
	}

	if writeErr := os.WriteFile(store.Path, []byte("{bad"), fs.FileMode(0o600)); writeErr != nil {
		t.Fatalf("WriteFile corrupt: %v", writeErr)
	}
	_, err = store.Load()
	if got := clikit.ExitCode(err); got != clikit.ExitConfig {
		t.Fatalf("corrupt config ExitCode = %d, want %d", got, clikit.ExitConfig)
	}
}

func TestExitCodeAndErrorRenderingWithHints(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want int
	}{
		{"nil", nil, clikit.ExitOK},
		{"usage", clikit.Usagef("missing arg"), clikit.ExitUsage},
		{"usage_hint", clikit.UsageWithHint("bad flag", "try --help"), clikit.ExitUsage},
		{"config", clikit.Configf("no profile"), clikit.ExitConfig},
		{"config_hint", clikit.ConfigWithHint("not signed in", "run login"), clikit.ExitConfig},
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

	var hintText bytes.Buffer
	clikit.WriteError(&hintText, clikit.UsageWithHint("bad flag", "did you mean \"--page-size\"?"), clikit.ResponseMeta{}, clikit.FormatTable)
	if !strings.Contains(hintText.String(), "hint: did you mean \"--page-size\"?") {
		t.Fatalf("expected hint in text output:\n%s", hintText.String())
	}

	var jsonlBuf bytes.Buffer
	clikit.WriteError(&jsonlBuf, clikit.ConfigWithHint("missing token", "run auth login"), clikit.ResponseMeta{}, clikit.FormatJSONL)
	lines := strings.Split(strings.TrimSuffix(jsonlBuf.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected single-line JSONL error, got %d lines:\n%s", len(lines), jsonlBuf.String())
	}
	var parsed map[string]clikit.ErrorReport
	if err := json.Unmarshal([]byte(lines[0]), &parsed); err != nil {
		t.Fatalf("Unmarshal JSONL error: %v\n%s", err, lines[0])
	}
	if rep := parsed["error"]; rep.Code != "config" || rep.Hint != "run auth login" || rep.ExitCode != clikit.ExitConfig {
		t.Fatalf("unexpected JSONL error report: %+v", rep)
	}
}

func TestRPCClientHeadersAndInvocationResponseRecorder(t *testing.T) {
	t.Parallel()

	var gotAuth, gotExtra, gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotExtra = r.Header.Get("X-Custom-Header")
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("X-Request-ID", "req_999")
		w.Header().Set("X-Trace-Id", "trc_888")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	var stdout, stderr bytes.Buffer
	app := clikit.NewApp("sample", "sample cli")
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.Root.Add(&clikit.Command{
		Name:  "ping",
		Short: "Ping endpoint",
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			rpc, err := inv.NewRPC(clikit.ClientConfig{
				BaseURL:   srv.URL,
				Token:     "tok_123",
				UserAgent: "sample-cli/1.0",
				Headers:   map[string]string{"X-Custom-Header": "actor-42"},
			})
			if err != nil {
				return err
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, rpc.BaseURL()+"/ping", nil)
			if err != nil {
				return err
			}
			resp, err := rpc.HTTPClient().Do(req)
			if err != nil {
				return err
			}
			_ = resp.Body.Close()
			return connect.NewError(connect.CodeUnavailable, "backend down")
		},
	})

	code := app.Run(t.Context(), []string{"ping", "--json"})
	if code != clikit.ExitUnavailable {
		t.Fatalf("exit=%d, want %d; stderr=%s", code, clikit.ExitUnavailable, stderr.String())
	}
	if gotAuth != "Bearer tok_123" || gotExtra != "actor-42" || gotUA != "sample-cli/1.0" {
		t.Fatalf("headers = (%q, %q, %q)", gotAuth, gotExtra, gotUA)
	}
	var parsed map[string]clikit.ErrorReport
	if err := json.Unmarshal(stderr.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal stderr: %v\n%s", err, stderr.String())
	}
	if rep := parsed["error"]; rep.RequestID != "req_999" || rep.TraceID != "trc_888" {
		t.Fatalf("expected invocation response metadata in error report, got %+v", rep)
	}
}

func TestPKCEAndPrimitives(t *testing.T) {
	t.Parallel()

	pkce, err := clikit.NewPKCE()
	if err != nil {
		t.Fatalf("NewPKCE: %v", err)
	}
	if len(pkce.Verifier) != 43 || pkce.Method != "S256" || pkce.Challenge != clikit.PKCEChallenge(pkce.Verifier) {
		t.Fatalf("unexpected PKCE: %+v", pkce)
	}

	k1 := clikit.NewIdempotencyKey("create")
	k2 := clikit.NewIdempotencyKey("create")
	if !strings.HasPrefix(k1, "create_") || len(k1) != len("create_")+32 || k1 == k2 {
		t.Fatalf("unexpected idempotency keys: %q vs %q", k1, k2)
	}
	if k3 := clikit.NewIdempotencyKey(""); len(k3) != 32 || strings.Contains(k3, "_") {
		t.Fatalf("unexpected unprefixed key: %q", k3)
	}

	if got := clikit.SplitCSV(" a, ,b , c "); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("SplitCSV = %v", got)
	}
	if got := clikit.SplitCSV(" , "); len(got) != 0 {
		t.Fatalf("expected empty SplitCSV, got %v", got)
	}

	target := filepath.Join(t.TempDir(), "nested", "data.txt")
	if writeErr := clikit.WriteFileAtomic(target, []byte("hello"), 0o600); writeErr != nil {
		t.Fatalf("WriteFileAtomic: %v", writeErr)
	}
	raw, err := os.ReadFile(target)
	if err != nil || string(raw) != "hello" {
		t.Fatalf("ReadFile = (%q, %v)", string(raw), err)
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("WriteFileAtomic perm = %v, err = %v", info.Mode().Perm(), err)
	}
}

func TestProfileEnvResolution(t *testing.T) {
	t.Parallel()

	if got := clikit.ResolveSetting("", " env ", "prof", "fallback"); got != "env" {
		t.Fatalf("ResolveSetting = %q, want env", got)
	}
	if got := clikit.ResolveSetting("  ", "", " prof ", "fallback"); got != "prof" {
		t.Fatalf("ResolveSetting = %q, want prof", got)
	}

	cfg := &clikit.Config{
		CurrentProfile: "prod",
		Profiles: map[string]*clikit.Profile{
			"prod": {
				Server:   "https://prod.example.test",
				Token:    "tok_prod",
				TenantID: "tnt_prod",
				Extra:    map[string]string{"actor": "ops-1"},
			},
			"stage": {
				Server:   "https://stage.example.test",
				Token:    "tok_stage",
				TenantID: "tnt_stage",
			},
		},
	}

	env := clikit.ProfileEnv{
		ProfileFlag:   "profile",
		ProfileEnv:    "SAMPLE_PROFILE",
		ServerFlag:    "server",
		ServerEnv:     "SAMPLE_SERVER",
		DefaultServer: "http://127.0.0.1:18080",
		TokenFlag:     "token",
		TokenEnv:      "SAMPLE_TOKEN",
		TenantFlag:    "tenant",
		TenantEnv:     "SAMPLE_TENANT",
	}

	var gotServer, gotToken, gotTenant, gotProfile, gotExtra string
	app := clikit.NewApp("sample", "sample")
	app.GlobalFlags = []clikit.FlagSpec{
		{Name: "profile", EnvVar: "SAMPLE_PROFILE"},
		{Name: "server", EnvVar: "SAMPLE_SERVER"},
		{Name: "token", EnvVar: "SAMPLE_TOKEN"},
		{Name: "tenant", EnvVar: "SAMPLE_TENANT"},
		{Name: "actor"},
	}
	app.Getenv = func(k string) string {
		if k == "SAMPLE_TOKEN" {
			return "tok_from_env"
		}
		return ""
	}
	app.Root.Add(&clikit.Command{
		Name:  "check",
		Short: "Check profile",
		Run: func(_ context.Context, inv *clikit.Invocation) error {
			gotProfile, _ = env.ActiveProfile(inv, cfg)
			gotServer = env.ServerURL(inv, cfg)
			gotToken = env.Token(inv, cfg)
			gotTenant = env.TenantID(inv, cfg)
			gotExtra = env.Extra(inv, cfg, "actor", "", "actor", "default-actor")
			return nil
		},
	})

	if err := app.Execute(t.Context(), []string{"check", "--server", "https://flag.example.test"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if gotProfile != "prod" || gotServer != "https://flag.example.test" || gotToken != "tok_from_env" || gotTenant != "tnt_prod" || gotExtra != "ops-1" {
		t.Fatalf("unexpected resolved profile: profile=%q server=%q token=%q tenant=%q extra=%q", gotProfile, gotServer, gotToken, gotTenant, gotExtra)
	}

	if err := app.Execute(t.Context(), []string{"check", "--profile", "stage"}); err != nil {
		t.Fatalf("Execute stage: %v", err)
	}
	if gotProfile != "stage" || gotServer != "https://stage.example.test" || gotTenant != "tnt_stage" || gotExtra != "default-actor" {
		t.Fatalf("unexpected stage profile: profile=%q server=%q tenant=%q extra=%q", gotProfile, gotServer, gotTenant, gotExtra)
	}
}

func TestNoInputGuardrailsAndReadSecretInput(t *testing.T) {
	t.Parallel()

	// Non-TTY stdin triggers inv.NoInput automatically and fails fast on Prompt / PromptSecret.
	var stdout, stderr bytes.Buffer
	app := clikit.NewApp("sample", "sample")
	app.Stdin = strings.NewReader("ignored\n")
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.Root.Add(&clikit.Command{
		Name:  "ask",
		Short: "Prompt user",
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			if !inv.NoInput {
				return errors.New("expected inv.NoInput true for non-TTY stdin")
			}
			if _, err := inv.Prompt("Email: "); clikit.ExitCode(err) != clikit.ExitUsage {
				return errors.New("expected ExitUsage from Prompt")
			}
			_, err := inv.PromptSecret(ctx, "Secret: ")
			return err
		},
	})

	code := app.Run(t.Context(), []string{"ask", "--json"})
	if code != clikit.ExitUsage {
		t.Fatalf("ask exit=%d, want %d; stderr=%s", code, clikit.ExitUsage, stderr.String())
	}
	if !strings.Contains(stderr.String(), `"hint"`) {
		t.Fatalf("expected actionable hint on non-interactive prompt error:\n%s", stderr.String())
	}

	// ReadSecretInput: --stdin, positional arg, conflict, oversize, and interactive fallback.
	invStdin := &clikit.Invocation{
		Stdin:   strings.NewReader("  tok_from_stdin \n"),
		Stderr:  &bytes.Buffer{},
		NoInput: true,
	}
	got, err := clikit.ReadSecretInput(t.Context(), invStdin, true, 0, "Token: ", 64)
	if err != nil || got != "tok_from_stdin" {
		t.Fatalf("ReadSecretInput stdin = (%q, %v)", got, err)
	}

	invConflict := &clikit.Invocation{
		Args:    []string{"pos_tok"},
		Stdin:   strings.NewReader("stdin_tok"),
		Stderr:  &bytes.Buffer{},
		NoInput: true,
	}
	if _, conflictErr := clikit.ReadSecretInput(t.Context(), invConflict, true, 0, "Token: ", 64); clikit.ExitCode(conflictErr) != clikit.ExitUsage {
		t.Fatalf("expected ExitUsage for --stdin + positional conflict, got %v", conflictErr)
	}

	invOversize := &clikit.Invocation{
		Stdin:   strings.NewReader("123456789"),
		Stderr:  &bytes.Buffer{},
		NoInput: true,
	}
	if _, sizeErr := clikit.ReadSecretInput(t.Context(), invOversize, true, 0, "Token: ", 4); clikit.ExitCode(sizeErr) != clikit.ExitUsage {
		t.Fatalf("expected ExitUsage for oversize stdin, got %v", sizeErr)
	}

	invArg := &clikit.Invocation{
		Args:    []string{"tok_from_arg"},
		Stderr:  &bytes.Buffer{},
		NoInput: true,
	}
	got, err = clikit.ReadSecretInput(t.Context(), invArg, false, 0, "Token: ", 64)
	if err != nil || got != "tok_from_arg" {
		t.Fatalf("ReadSecretInput arg = (%q, %v)", got, err)
	}

	invInteractive := &clikit.Invocation{
		Stdin:   strings.NewReader("tok_interactive\n"),
		Stderr:  &bytes.Buffer{},
		NoInput: false,
	}
	got, err = clikit.ReadSecretInput(t.Context(), invInteractive, false, 0, "Token: ", 64)
	if err != nil || got != "tok_interactive" {
		t.Fatalf("ReadSecretInput interactive = (%q, %v)", got, err)
	}

	invBlocked := &clikit.Invocation{
		Stdin:   strings.NewReader("never_read\n"),
		Stderr:  &bytes.Buffer{},
		NoInput: true,
	}
	if _, err := clikit.ReadSecretInput(t.Context(), invBlocked, false, 0, "Token: ", 64); clikit.ExitCode(err) != clikit.ExitUsage {
		t.Fatalf("expected ExitUsage when NoInput blocks interactive fallback, got %v", err)
	}
}

func TestPollDeviceToken(t *testing.T) {
	t.Parallel()

	// Succeeds after pending + slow_down.
	attempts := 0
	var timestamps []time.Time
	tok, err := clikit.PollDeviceToken(t.Context(), clikit.DevicePollConfig{
		Interval:          5 * time.Millisecond,
		SlowDownIncrement: 10 * time.Millisecond,
		ExpiresIn:         2 * time.Second,
	}, func(context.Context) (string, string, error) {
		attempts++
		timestamps = append(timestamps, time.Now())
		switch attempts {
		case 1:
			return "", clikit.DevicePollPending, nil
		case 2:
			return "", clikit.DevicePollSlowDown, nil
		default:
			return "tok_approved", "", nil
		}
	})
	if err != nil || tok != "tok_approved" || attempts != 3 {
		t.Fatalf("PollDeviceToken = (%q, %v) attempts=%d", tok, err, attempts)
	}
	if gap := timestamps[2].Sub(timestamps[1]); gap < 10*time.Millisecond {
		t.Fatalf("expected slow_down to increase interval, got gap %v", gap)
	}

	// Times out with ExitConfig.
	_, err = clikit.PollDeviceToken(t.Context(), clikit.DevicePollConfig{
		Interval:       5 * time.Millisecond,
		ExpiresIn:      20 * time.Millisecond,
		TimeoutMessage: "custom timeout",
	}, func(context.Context) (string, string, error) {
		return "", "authorization_pending", nil
	})
	if clikit.ExitCode(err) != clikit.ExitConfig || !strings.Contains(err.Error(), "custom timeout") {
		t.Fatalf("expected ExitConfig timeout, got %v", err)
	}

	// Honors context cancellation.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = clikit.PollDeviceToken(ctx, clikit.DevicePollConfig{
		Interval:  50 * time.Millisecond,
		ExpiresIn: time.Second,
	}, func(context.Context) (string, string, error) {
		return "", clikit.DevicePollPending, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestValidateCommandTree(t *testing.T) {
	t.Parallel()

	// Valid app passes.
	good := clikit.NewApp("sample", "sample cli")
	good.GlobalFlags = []clikit.FlagSpec{
		{Name: "profile", Short: "p", Type: clikit.FlagString, Default: "default"},
	}
	good.Root.Add(&clikit.Command{
		Name:    "items",
		Aliases: []string{"it"},
		Short:   "List items",
		Flags: []clikit.FlagSpec{
			{Name: "limit", Short: "l", Type: clikit.FlagInt, Default: "10"},
		},
		Args: []clikit.ArgSpec{
			{Name: "scope", Required: true},
			{Name: "tags", Required: false, Variadic: true},
		},
		Run: func(context.Context, *clikit.Invocation) error { return nil },
	})
	if err := clikit.Validate(good); err != nil {
		t.Fatalf("Validate(good) unexpected error: %v", err)
	}

	// Nil / empty checks.
	if err := clikit.Validate(nil); err == nil {
		t.Fatal("expected error for nil app")
	}
	if err := clikit.Validate(&clikit.App{}); err == nil {
		t.Fatal("expected error for empty app")
	}

	// Tree with every defect category.
	bad := clikit.NewApp("sample", "sample")
	bad.GlobalFlags = []clikit.FlagSpec{
		{Name: "output"},                // collides with built-in --output
		{Name: "dup-short", Short: "o"}, // collides with built-in -o
	}
	bad.Root.Add(
		&clikit.Command{Name: "", Short: "missing name"},
		&clikit.Command{Name: "dup", Aliases: []string{"d"}},
		&clikit.Command{Name: "other", Aliases: []string{"d"}},
		&clikit.Command{
			Name: "broken",
			Flags: []clikit.FlagSpec{
				{Name: "profile", Short: "badshort"},
				{Name: "bad-type", Type: clikit.FlagType("bogus")},
				{Name: "bad-def", Type: clikit.FlagInt, Default: "notanint"},
				{Name: "x", Short: "x"},
				{Name: "y", Short: "x"},
			},
			Args: []clikit.ArgSpec{
				{Name: "opt", Required: false, Variadic: true},
				{Name: "req", Required: true},
			},
		},
	)
	err := clikit.Validate(bad)
	if err == nil {
		t.Fatal("expected Validate(bad) to report errors")
	}
	msg := err.Error()
	for _, want := range []string{
		"duplicate flag --output",
		"duplicate short flag -o",
		"invalid command name",
		"duplicate sibling alias",
		"invalid short alias",
		"unknown type",
		"invalid default",
		"duplicate short flag -x",
		"cannot follow an optional argument",
		"must be the final argument",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("Validate error missing %q:\n%s", want, msg)
		}
	}
}

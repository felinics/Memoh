package clikit_test

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
)

func TestStrictGroupHelpWithoutDefaultGlobals(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	app := clikit.NewApp("sample", "")
	app.Strict, app.DisableDefaultGlobalFlags, app.Stdout = true, true, &out
	app.Root.Add((&clikit.Command{Name: "group"}).Add(&clikit.Command{
		Name: "visible", Run: func(context.Context, *clikit.Invocation) error { return errors.New("unexpected execution") },
	}))
	for _, args := range []string{"group", "help group", "group --help"} {
		out.Reset()
		if err := app.Execute(t.Context(), strings.Fields(args)); err != nil || !strings.Contains(out.String(), "visible") || strings.Contains(out.String(), "--output") {
			t.Fatalf("%s: err=%v help=%q", args, err, out.String())
		}
	}
	if err := app.Execute(t.Context(), []string{"schema"}); clikit.ExitCode(err) != clikit.ExitUsage {
		t.Fatalf("unexpected built-in schema command: %v", err)
	}
}

func TestHelpWriteFailureCompatibility(t *testing.T) {
	t.Parallel()
	r, w := io.Pipe()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	app := clikit.NewApp("sample", "")
	app.Stdout, app.Stderr = w, io.Discard
	args := []string{"--help"}
	if code := app.Run(t.Context(), args); code != clikit.ExitOK {
		t.Fatalf("static Run returned %d", code)
	}
	if err := app.Execute(t.Context(), args); err != nil {
		t.Fatalf("static Execute returned %v", err)
	}
	app.Strict = true
	if err := app.Execute(t.Context(), args); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("strict Execute returned %v", err)
	}
	if code := app.Run(t.Context(), args); code != clikit.ExitFailure {
		t.Fatalf("strict Run returned %d", code)
	}
}

func TestStrictRejectsNUL(t *testing.T) {
	t.Parallel()
	app := clikit.NewApp("sample", "")
	app.Strict = true
	app.Stdout = io.Discard
	app.Root.Add(&clikit.Command{
		Name: "show", Aliases: []string{"view"}, Flags: []clikit.FlagSpec{{Name: "name"}},
		Run: func(context.Context, *clikit.Invocation) error { return errors.New("unexpected execution") },
	})
	for _, args := range [][]string{{"view", "--name=bad\x00value"}, {"view", "--help", "bad\x00value"}, {"bad\x00command"}} {
		err := app.Execute(t.Context(), args)
		if usage, ok := errors.AsType[*clikit.UsageError](err); !ok || !strings.Contains(usage.Message, "NUL") || usage.Hint == "" {
			t.Fatalf("%q: expected NUL usage error with hint, got %v", args, err)
		}
	}
}

func TestStrictDefaultsMatchExecution(t *testing.T) {
	t.Parallel()
	for _, spec := range []clikit.FlagSpec{
		{Name: "toggle", Type: clikit.FlagBool, Default: "yes"},
		{Name: "limit", Type: clikit.FlagInt32, Default: " 7 "},
		{Name: "labels", Type: clikit.FlagStringList, Default: "a,,b"},
	} {
		for _, global := range []bool{true, false} {
			app := clikit.NewApp("sample", "")
			cmd := &clikit.Command{Name: "show", Run: func(context.Context, *clikit.Invocation) error { return nil }}
			app.Root.Add(cmd)
			if global {
				app.GlobalFlags = []clikit.FlagSpec{spec}
			} else {
				cmd.Flags = []clikit.FlagSpec{spec}
			}
			for _, strict := range []bool{true, false} {
				app.Strict = strict
				validation := clikit.Validate(app)
				execution := app.Execute(t.Context(), []string{"show"})
				if (validation != nil) != strict || (execution != nil) != strict {
					t.Fatalf("%s strict=%t global=%t: validation=%v execution=%v", spec.Name, strict, global, validation, execution)
				}
			}
		}
	}
}

func TestStrictShortFlagsAndLabels(t *testing.T) {
	t.Parallel()
	app := clikit.NewApp("sample", "")
	app.Strict = true
	var out bytes.Buffer
	app.Stdout = &out
	app.Root.Add(&clikit.Command{
		Name: "show",
		Flags: []clikit.FlagSpec{
			{Name: "toggle", Short: "t", Type: clikit.FlagBool, ValueName: "IGNORED"},
			{Name: "limit", Short: "n", Type: clikit.FlagInt32, ValueName: "COUNT"},
			{Name: "wide", Type: clikit.FlagInt64},
		},
		Args: []clikit.ArgSpec{{Name: "item", Required: true}},
		Run: func(_ context.Context, inv *clikit.Invocation) error {
			if !inv.Bool("toggle") || inv.Int32("limit") != -2147483648 || inv.Int32("wide") != 0 || inv.Args[0] != "item" {
				t.Fatal("incorrect strict invocation")
			}
			return nil
		},
	})
	if err := app.Execute(t.Context(), []string{"show", "-h"}); err != nil || strings.Contains(out.String(), "IGNORED") || !strings.Contains(out.String(), "--limit COUNT") {
		t.Fatalf("help: %q err=%v", out.String(), err)
	}
	if err := app.Execute(t.Context(), []string{"show", "-t", "-n", "-2147483648", "--wide=2147483648", "item"}); err != nil {
		t.Fatal(err)
	}
	for _, arg := range []string{"-tt", "-n1", "-n=1", "-t=false", "-x"} {
		err := app.Execute(t.Context(), []string{"show", arg, "item"})
		if usage, ok := errors.AsType[*clikit.UsageError](err); !ok || usage.Hint != "" {
			t.Fatalf("%s: expected usage error without a suggestion, got %+v", arg, usage)
		}
	}
}

func TestExplicitBoolRequiresLiteralValue(t *testing.T) {
	t.Parallel()
	app := clikit.NewApp("sample", "")
	app.Root.Add(&clikit.Command{
		Name: "set", Flags: []clikit.FlagSpec{{Name: "enabled", Type: clikit.FlagExplicitBool, Required: true}},
		Run: func(_ context.Context, inv *clikit.Invocation) error {
			_, err := fmt.Fprint(inv.Stdout, inv.Bool("enabled"))
			return err
		},
	})
	for args, want := range map[string]string{"set --enabled true": "true", "set --enabled=false": "false"} {
		var out bytes.Buffer
		app.Stdout = &out
		if err := app.Execute(t.Context(), strings.Fields(args)); err != nil || out.String() != want {
			t.Fatalf("%s: %v %q", args, err, out.String())
		}
	}
	for _, arg := range []string{"--enabled", "--enabled=", "--enabled=1", "--enabled=yes", "--no-enabled"} {
		if err := app.Execute(t.Context(), []string{"set", arg}); clikit.ExitCode(err) != clikit.ExitUsage {
			t.Fatalf("%s: %v", arg, err)
		}
	}
	doc, err := clikit.BuildCommandSchema(app, []string{"set"})
	if err != nil || doc.Properties["enabled"] == nil || doc.Properties["enabled"].Type != "boolean" {
		t.Fatalf("schema=%+v err=%v", doc, err)
	}
}

func TestInterleavedFlagParsingTypesAndNegation(t *testing.T) {
	t.Parallel()

	type captured struct {
		name     string
		verbose  bool
		color    bool
		count    int
		big      int64
		ratio    float64
		timeout  time.Duration
		since    time.Time
		tags     []string
		labels   map[string]string
		args     []string
		countSet bool
		nameSet  bool
	}
	var got captured

	app := clikit.NewApp("sample", "sample cli")
	app.Stdout = io.Discard
	app.Stderr = io.Discard
	app.Getenv = func(k string) string {
		if k == "SAMPLE_NAME" {
			return "from-env"
		}
		return ""
	}
	app.Root.Add(&clikit.Command{
		Name:  "run",
		Short: "Run task",
		Flags: []clikit.FlagSpec{
			{Name: "name", Short: "n", Type: clikit.FlagString, EnvVar: "SAMPLE_NAME", Default: "fallback"},
			{Name: "verbose", Short: "v", Type: clikit.FlagBool},
			{Name: "color", Short: "c", Type: clikit.FlagBool, Default: "true"},
			{Name: "count", Type: clikit.FlagInt},
			{Name: "big", Type: clikit.FlagInt64},
			{Name: "ratio", Type: clikit.FlagFloat},
			{Name: "timeout", Type: clikit.FlagDuration},
			{Name: "since", Type: clikit.FlagTimestamp},
			{Name: "tag", Short: "t", Type: clikit.FlagStringList},
			{Name: "label", Type: clikit.FlagStringMap},
		},
		Args: []clikit.ArgSpec{
			{Name: "target", Required: true},
			{Name: "extra", Variadic: true},
		},
		Run: func(_ context.Context, inv *clikit.Invocation) error {
			got = captured{
				name:     inv.String("name"),
				verbose:  inv.Bool("verbose"),
				color:    inv.Bool("color"),
				count:    inv.Int("count"),
				big:      inv.Int64("big"),
				ratio:    inv.Float("ratio"),
				timeout:  inv.Duration("timeout"),
				since:    inv.Timestamp("since"),
				tags:     inv.Strings("tag"),
				labels:   inv.StringMap("label"),
				args:     slices.Clone(inv.Args),
				countSet: inv.FlagSet("count"),
				nameSet:  inv.FlagSet("name"),
			}
			return nil
		},
	})

	args := []string{
		"run",
		"first-pos",
		"-v",
		"--no-color",
		"--count=-5",
		"--big", "9000000000",
		"--ratio=1.5",
		"--timeout", "45s",
		"--since", "2026-01-02T03:04:05Z",
		"-t", "a,b",
		"-t=c",
		"--label", "k1=v1",
		"--label=k2=v2",
		"--",
		"-not-a-flag",
		"--also-positional",
	}
	if err := app.Execute(t.Context(), args); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got.name != "from-env" || got.nameSet {
		t.Fatalf("name = (%q, set=%v), want (from-env, false)", got.name, got.nameSet)
	}
	if !got.verbose || got.color {
		t.Fatalf("bools = (verbose=%v, color=%v), want (true, false)", got.verbose, got.color)
	}
	if got.count != -5 || !got.countSet || got.big != 9000000000 || got.ratio != 1.5 {
		t.Fatalf("numbers = (%d, %d, %v)", got.count, got.big, got.ratio)
	}
	if got.timeout != 45*time.Second || got.since.Format(time.RFC3339) != "2026-01-02T03:04:05Z" {
		t.Fatalf("time = (%v, %v)", got.timeout, got.since)
	}
	if !slices.Equal(got.tags, []string{"a", "b", "c"}) {
		t.Fatalf("tags = %v", got.tags)
	}
	if got.labels["k1"] != "v1" || got.labels["k2"] != "v2" {
		t.Fatalf("labels = %v", got.labels)
	}
	if !slices.Equal(got.args, []string{"first-pos", "-not-a-flag", "--also-positional"}) {
		t.Fatalf("args = %v", got.args)
	}
}

func TestNULByteRejectionAndTypoSuggestions(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	app := clikit.NewApp("sample", "sample cli")
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.Root.Add(&clikit.Command{
		Name:  "members",
		Short: "List members",
		Flags: []clikit.FlagSpec{
			{Name: "page-size", Type: clikit.FlagInt, Description: "Page size"},
		},
		Run: func(context.Context, *clikit.Invocation) error { return nil },
	})

	// NUL byte rejected with UsageError (even after --) and JSON envelope when --json present.
	code := app.Run(t.Context(), []string{"members", "--json", "--", "bad\x00arg"})
	if code != clikit.ExitUsage {
		t.Fatalf("NUL exit=%d, want %d; stderr=%s", code, clikit.ExitUsage, stderr.String())
	}
	var nulErr map[string]clikit.ErrorReport
	if err := json.Unmarshal(stderr.Bytes(), &nulErr); err != nil {
		t.Fatalf("expected JSON error for NUL arg: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(nulErr["error"].Message, "NUL") {
		t.Fatalf("unexpected NUL error message: %+v", nulErr["error"])
	}

	// Unknown subcommand typo -> Levenshtein hint.
	stderr.Reset()
	code = app.Run(t.Context(), []string{"membrs", "--json"})
	if code != clikit.ExitUsage {
		t.Fatalf("typo cmd exit=%d, want %d", code, clikit.ExitUsage)
	}
	var cmdErr map[string]clikit.ErrorReport
	if err := json.Unmarshal(stderr.Bytes(), &cmdErr); err != nil {
		t.Fatalf("unmarshal cmd error: %v\n%s", err, stderr.String())
	}
	if cmdErr["error"].Hint != `did you mean "members"?` {
		t.Fatalf("cmd hint = %q, want did you mean \"members\"?", cmdErr["error"].Hint)
	}

	// Unknown flag appearing BEFORE --json -> pre-scanned JSON error + typo hint!
	stderr.Reset()
	code = app.Run(t.Context(), []string{"members", "--page-siz", "10", "--json"})
	if code != clikit.ExitUsage {
		t.Fatalf("typo flag exit=%d, want %d", code, clikit.ExitUsage)
	}
	var flagErr map[string]clikit.ErrorReport
	if err := json.Unmarshal(stderr.Bytes(), &flagErr); err != nil {
		t.Fatalf("expected pre-scanned JSON error: %v\n%s", err, stderr.String())
	}
	if flagErr["error"].Hint != `did you mean "--page-size"?` {
		t.Fatalf("flag hint = %q, want did you mean \"--page-size\"?", flagErr["error"].Hint)
	}

	// Single-dash long flag typo (-json) -> suggests --json.
	stderr.Reset()
	code = app.Run(t.Context(), []string{"members", "-json"})
	if code != clikit.ExitUsage || !strings.Contains(stderr.String(), `did you mean "--json"?`) {
		t.Fatalf("expected --json hint for -json, exit=%d stderr=%s", code, stderr.String())
	}

	// OutputEnv triggers pre-scanned JSON error envelope even without --json on CLI.
	stderr.Reset()
	app.OutputEnv = "SAMPLE_OUTPUT"
	app.Getenv = func(k string) string {
		if k == "SAMPLE_OUTPUT" {
			return "json"
		}
		return ""
	}
	code = app.Run(t.Context(), []string{"--bogus-unknown-flag"})
	if code != clikit.ExitUsage {
		t.Fatalf("env json error exit=%d, want %d", code, clikit.ExitUsage)
	}
	var envErr map[string]clikit.ErrorReport
	if err := json.Unmarshal(stderr.Bytes(), &envErr); err != nil {
		t.Fatalf("expected OutputEnv JSON error: %v\n%s", err, stderr.String())
	}
	if envErr["error"].Code != "usage" || envErr["error"].ExitCode != clikit.ExitUsage {
		t.Fatalf("unexpected env error report: %+v", envErr["error"])
	}
}

func TestBeforeChainHelpVersionAndRequiredBypass(t *testing.T) {
	t.Parallel()

	var order []string
	var stdout, stderr bytes.Buffer
	app := clikit.NewApp("sample", "Sample tool")
	app.Version = "2.1.0"
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.GlobalFlags = []clikit.FlagSpec{
		{Name: "profile", Short: "p", Description: "Configuration profile", EnvVar: "SAMPLE_PROFILE", Default: "default"},
	}
	app.Before = func(_ context.Context, inv *clikit.Invocation) error {
		order = append(order, "app")
		inv.SetValue("trace", "ok")
		return nil
	}
	app.Root.Before = func(_ context.Context, _ *clikit.Invocation) error {
		order = append(order, "root")
		return nil
	}
	grp := &clikit.Command{
		Name:  "team",
		Short: "Manage teams",
		Before: func(_ context.Context, _ *clikit.Invocation) error {
			order = append(order, "group")
			return nil
		},
	}
	grp.Add(&clikit.Command{
		Name:     "create",
		Short:    "Create a team",
		Examples: []string{"sample team create --name acme"},
		Flags: []clikit.FlagSpec{
			{Name: "name", Short: "n", Required: true, Description: "Team name"},
			{Name: "tier", Enum: []string{"free", "pro"}, Default: "free", Description: "Plan tier"},
		},
		Before: func(_ context.Context, _ *clikit.Invocation) error {
			order = append(order, "leaf")
			return nil
		},
		Run: func(_ context.Context, inv *clikit.Invocation) error {
			val, ok := inv.Value("trace")
			if !ok || val != "ok" {
				return fmt.Errorf("missing invocation value: %v %v", val, ok)
			}
			order = append(order, "run:"+inv.String("name"))
			return nil
		},
	})
	app.Root.Add(grp)

	// Before chain executes in root -> group -> leaf -> run order.
	if err := app.Execute(t.Context(), []string{"team", "create", "--name", "acme"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	wantOrder := []string{"app", "root", "group", "leaf", "run:acme"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("order = %v, want %v", order, wantOrder)
	}

	// Grouped --help bypasses Required flag check and separates Command Flags vs Global Flags.
	stdout.Reset()
	if err := app.Execute(t.Context(), []string{"help", "team", "create"}); err != nil {
		t.Fatalf("help Execute: %v", err)
	}
	helpOut := stdout.String()
	for _, want := range []string{
		"Command Flags:",
		"Global Flags:",
		"-n, --name <string>",
		"[choices: free|pro]",
		"-p, --profile <string>",
		"[env: SAMPLE_PROFILE]",
		"(default: default)",
		"Examples:",
		"sample team create --name acme",
	} {
		if !strings.Contains(helpOut, want) {
			t.Errorf("help output missing %q:\n%s", want, helpOut)
		}
	}

	// --version works in both text and JSON modes.
	stdout.Reset()
	if err := app.Execute(t.Context(), []string{"--version"}); err != nil {
		t.Fatalf("--version: %v", err)
	}
	if strings.TrimSpace(stdout.String()) != "sample 2.1.0" {
		t.Fatalf("version text = %q", stdout.String())
	}

	stdout.Reset()
	if err := app.Execute(t.Context(), []string{"--version", "--json", "--compact"}); err != nil {
		t.Fatalf("--version --json: %v", err)
	}
	if strings.TrimSpace(stdout.String()) != `{"name":"sample","version":"2.1.0"}` {
		t.Fatalf("version json = %q", stdout.String())
	}

	// Group invoked without subcommand in JSON mode keeps stderr pure JSON.
	stderr.Reset()
	code := app.Run(t.Context(), []string{"team", "--json"})
	if code != clikit.ExitUsage {
		t.Fatalf("missing subcommand exit=%d", code)
	}
	var subErr map[string]clikit.ErrorReport
	if err := json.Unmarshal(stderr.Bytes(), &subErr); err != nil {
		t.Fatalf("stderr not valid JSON on missing subcommand: %v\n%s", err, stderr.String())
	}
}

func TestConcurrentAppExecuteRaceSafe(t *testing.T) {
	t.Parallel()

	type key int
	const reqKey key = 1

	var mu sync.Mutex
	seen := make(map[string]string)

	app := clikit.NewApp("sample", "concurrent test")
	app.Stdout = io.Discard
	app.Stderr = io.Discard
	app.GlobalFlags = []clikit.FlagSpec{
		{Name: "profile", Default: "default"},
	}
	app.Root.Add(&clikit.Command{
		Name:  "echo",
		Short: "Echo isolated values",
		Flags: []clikit.FlagSpec{
			{Name: "id", Required: true},
			{Name: "flag", Type: clikit.FlagBool},
		},
		Before: func(_ context.Context, inv *clikit.Invocation) error {
			inv.SetValue(reqKey, inv.String("id")+":"+inv.String("profile"))
			inv.RecordResponseMeta(clikit.ResponseMeta{RequestID: "req-" + inv.String("id")})
			return nil
		},
		Run: func(_ context.Context, inv *clikit.Invocation) error {
			v, _ := inv.Value(reqKey)
			meta := inv.LastResponseMeta()
			wantID := inv.String("id")
			if meta.RequestID != "req-"+wantID {
				return fmt.Errorf("request id leaked: got %q want %q", meta.RequestID, "req-"+wantID)
			}
			mu.Lock()
			seen[wantID] = fmt.Sprintf("%v|flag=%v", v, inv.Bool("flag"))
			mu.Unlock()
			return nil
		},
	})

	const workers = 32
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := fmt.Sprintf("w%02d", idx)
			prof := fmt.Sprintf("p%02d", idx)
			args := []string{"--profile", prof, "echo", "--id", id}
			if idx%2 == 0 {
				args = append(args, "--flag")
			} else {
				args = append(args, "--no-flag")
			}
			if err := app.Execute(t.Context(), args); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent Execute failed: %v", err)
	}
	if len(seen) != workers {
		t.Fatalf("seen %d results, want %d", len(seen), workers)
	}
	for i := range workers {
		id := fmt.Sprintf("w%02d", i)
		want := fmt.Sprintf("%s:p%02d|flag=%v", id, i, i%2 == 0)
		if seen[id] != want {
			t.Fatalf("worker %s got %q, want %q", id, seen[id], want)
		}
	}
}

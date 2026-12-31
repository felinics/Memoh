package cliapp

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	privateDetail = "mc_wk_private_detail"
	testWorkspace = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
	testProtocol  = linkv1.ProtocolVersion_PROTOCOL_VERSION_TERMINAL
)

type configEnv map[string]string

// Record identity requests without opening a socket. A refusal ends startup.
type identityProbe struct {
	token, authenticatedOrigin string
	requests                   int
}

func (p *identityProbe) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	p.requests++
	if req.Header.Get("Authorization") == "Bearer "+p.token && strings.HasSuffix(req.URL.Path, "/GetIdentity") {
		p.authenticatedOrigin = req.URL.Scheme + "://" + req.URL.Host
	}
	return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody, Request: req}, nil
}

func (env configEnv) lookup(name string) (string, bool) {
	value, ok := env[name]
	return value, ok
}

func (env configEnv) load(t *testing.T, args ...string) (config, error) {
	t.Helper()
	return daemonSettings(args, io.Discard, env.lookup)
}

func startupEnv(t *testing.T) configEnv {
	t.Helper()
	return configEnv{"XDG_CONFIG_HOME": t.TempDir(), serverEnv: "https://example.com", workspaceEnv: "wrk_a", stateDirEnv: t.TempDir()}
}

func credentialPipe(t *testing.T, input string) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	if _, err := w.WriteString(input); err != nil {
		_ = w.Close()
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return r
}

func machineCredential(t *testing.T) string {
	t.Helper()
	token, _, _, err := crypto.GenerateStructuredToken("mc_wk_test", 0)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func privateStateDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "private state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLauncherSetsServerAndCanOverrideWorkspaceAndState(t *testing.T) {
	home := t.TempDir()
	project := connectTestRoot(t)
	writeProfile(t, home, "")
	env := configEnv{"XDG_CONFIG_HOME": home, serverEnv: "https://env.example.com"}

	got, err := env.load(t, "--file-root", project)
	path := filepath.Join(home, appName, "config.json")
	if err != nil || got.fileRoot != project || got.server != "https://env.example.com" ||
		got.workspaceID != "wrk_profile" || got.stateDir != "/profile" || got.profilePath != path {
		t.Fatalf("expected profile settings, got %+v err=%v", got, err)
	}

	env[workspaceEnv], env[stateDirEnv] = "wrk_env", "/env"
	got, err = env.load(t, "--server", "http://127.0.0.1:18080/", "--state-dir", "/flag", "--file-root", project)
	if err != nil || got.fileRoot != project || got.server != "http://127.0.0.1:18080" ||
		got.workspaceID != "wrk_env" || got.stateDir != "/flag" || got.profilePath != path {
		t.Fatalf("expected flag and environment overrides, got %+v err=%v", got, err)
	}
}

func TestDaemonRunRejectsPipedStaticCredentialAndNeverContactsUpstream(t *testing.T) {
	home := t.TempDir()
	project := connectTestRoot(t)
	env := configEnv{
		"XDG_CONFIG_HOME": home,
		serverEnv:         "https://env.example.com",
		workspaceEnv:      testWorkspace,
		stateDirEnv:       privateStateDir(t),
	}
	probe := &identityProbe{token: machineCredential(t)}
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = probe
	stdin := credentialPipe(t, probe.token)
	var stderr strings.Builder
	code := runDaemon([]string{"--file-root", project}, stdin, &stderr, env.lookup)
	if code != clikit.ExitConfig || probe.requests != 0 {
		t.Fatalf("piped static credential must be rejected with zero upstream requests: code=%d reqs=%d stderr=%s", code, probe.requests, stderr.String())
	}
	if strings.Contains(stderr.String(), probe.token) {
		t.Fatal("startup disclosed the piped token")
	}
}

func TestUnselectedProfileCredentialBlocksStartupBeforeReadingThePipe(t *testing.T) {
	env := startupEnv(t)
	project := connectTestRoot(t)
	file := clikit.Store{Path: filepath.Join(env["XDG_CONFIG_HOME"], appName, "config.json")}
	if err := file.Save(&clikit.Config{Profiles: map[string]*clikit.Profile{
		"clean": {}, "other": {Token: privateDetail},
	}}); err != nil {
		t.Fatal(err)
	}
	cfg, err := daemonSettings([]string{"--profile=clean", "--file-root", project}, io.Discard, env.lookup)
	if clikit.ExitCode(err) != clikit.ExitConfig || cfg.workspaceID != "" || !strings.Contains(err.Error(), "stored credentials") {
		t.Fatal("expected the credential in the unselected profile to block startup")
	}
	if message := err.Error() + hintOf(err); strings.Contains(message, privateDetail) {
		t.Fatal("the error disclosed a credential")
	}
}

func TestProfileCredentialIsRefusedForEveryServer(t *testing.T) {
	home := t.TempDir()
	project := connectTestRoot(t)
	writeProfile(t, home, privateDetail)
	for name, tc := range map[string]struct {
		flag, server string
	}{
		"new host by flag":        {flag: "https://other.example.com"},
		"new port by environment": {server: "https://profile.example.com:9443"},
		"local server":            {server: "http://127.0.0.1:18080"},
		"same origin":             {flag: "https://PROFILE.example.com:443/"},
	} {
		t.Run(name, func(t *testing.T) {
			env := configEnv{"XDG_CONFIG_HOME": home, serverEnv: tc.server}
			cfg, err := env.load(t, "--server", tc.flag, "--file-root", project)
			if clikit.ExitCode(err) != clikit.ExitConfig || cfg.workspaceID != "" || !strings.Contains(err.Error(), "stored credentials") ||
				strings.Contains(err.Error()+hintOf(err), privateDetail) {
				t.Fatal("expected a profile error without the credential")
			}
		})
	}
}

func TestIncompleteConfigurationIsRefused(t *testing.T) {
	for _, missing := range []string{serverEnv, workspaceEnv, "file-root"} {
		t.Run(missing, func(t *testing.T) {
			env := startupEnv(t)
			project := connectTestRoot(t)
			delete(env, missing)
			var args []string
			if missing != "file-root" {
				args = []string{"--file-root", project}
			}
			_, err := env.load(t, args...)
			if clikit.ExitCode(err) != clikit.ExitConfig {
				t.Fatal("expected a configuration error")
			}
		})
	}
}

func TestEnvironmentCredentialBlocksStartupEvenWithAPipe(t *testing.T) {
	env := startupEnv(t)
	project := connectTestRoot(t)
	token := machineCredential(t)
	for _, value := range []string{"", " ", privateDetail} {
		env[tokenEnv] = value
		cfg, err := env.load(t, "--file-root", project)
		if clikit.ExitCode(err) != clikit.ExitConfig || cfg.workspaceID != "" || !strings.Contains(err.Error(), tokenEnv) {
			t.Fatal("expected a configuration error naming the forbidden variable")
		}
		if message := err.Error() + hintOf(err); strings.Contains(message, privateDetail) || strings.Contains(message, token) {
			t.Fatal("the error disclosed a credential")
		}
	}
}

func TestEnrollmentTokenPipeConsumesOnceAndCloses(t *testing.T) {
	code := enrollmentToken(t)
	for _, ending := range []string{"", "\n", "\r\n"} {
		stdin := credentialPipe(t, code+ending)
		got, err := readTokenPipe(stdin)
		if err != nil || got != code {
			t.Fatalf("readTokenPipe(%q) = (%q, %v), want %q", ending, got, err, code)
		}
		if _, err := stdin.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Fatal("the enrollment pipe is still open after read")
		}
	}
}

func TestInvalidCredentialInputFailsWithoutEcho(t *testing.T) {
	token := machineCredential(t)
	other, _, _, err := crypto.GenerateStructuredToken("mc_pat_test", 0)
	if err != nil {
		t.Fatal(err)
	}
	for name, input := range map[string]string{
		"empty": "", "blank": " \n", "machine_cred": token, "wrong kind": other,
		"second line": token + "\n" + token, "extra newline": token + "\n\r\n", "nul": token + "\x00",
		"overflow": token + strings.Repeat(" ", maxCredentialBytes),
	} {
		t.Run(name, func(t *testing.T) {
			raw, pipeErr := readTokenPipe(credentialPipe(t, input))
			if pipeErr == nil {
				_, err = parseEnrollmentCode(raw)
			} else {
				err = pipeErr
			}
			if err == nil {
				t.Fatal("invalid input was not rejected")
			}
			if message := err.Error() + hintOf(err); strings.Contains(message, "mc_wk_") || strings.Contains(message, other) {
				t.Fatal("the error disclosed the input")
			}
		})
	}
}

func TestCredentialCannotComeFromARedirectedFile(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "input")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if _, err := readTokenPipe(file); clikit.ExitCode(err) != clikit.ExitConfig || !strings.Contains(err.Error(), "pipe") {
		t.Fatal("expected a pipe requirement before reading the file")
	}
}

func TestCredentialIsNotAcceptedAsAnArgument(t *testing.T) {
	env := startupEnv(t)
	project := connectTestRoot(t)
	token := machineCredential(t)
	if _, err := env.load(t, "--file-root", project); err != nil {
		t.Fatal("startup without extra arguments failed", err)
	}
	for _, args := range [][]string{{"--token", token}, {"--token=" + token}, {token}} {
		_, err := env.load(t, append([]string{"--file-root", project}, args...)...)
		if clikit.ExitCode(err) != clikit.ExitUsage || strings.Contains(err.Error(), token) {
			t.Fatal("expected a usage error without the credential")
		}
		if strings.HasPrefix(args[0], "--token") && !strings.Contains(err.Error(), "not defined: -token") {
			t.Fatal("the credential flag must remain unknown")
		}
	}
}

func TestServerNormalizesHTTPAndHTTPSOrigins(t *testing.T) {
	for _, raw := range []string{
		"https://example.com",
		"https://example.com:8443",
		"http://localhost:18080",
		"http://127.0.0.1:1",
		"http://[::1]:1",
		"http://192.168.1.10",
		"http://example.com",
	} {
		if got, err := checkServer(raw); err != nil || got != raw {
			t.Errorf("checkServer(%q) = (%q, %v), want it accepted", raw, got, err)
		}
	}
	if got, err := checkServer("http://LocalHost:1"); err != nil || got != "http://localhost:1" {
		t.Errorf("checkServer in mixed case = (%q, %v), want lowercase", got, err)
	}
	for _, raw := range []string{
		"", "example.com", "ws://example.com", "ftp://example.com", "http://0.0.0.0",
		"http://[::]:18080", "http://localhost@example.com",
		"https://user:hunter2@example.com", "https://example.com/path", "https://example.com?q=1",
	} {
		_, err := checkServer(raw)
		if _, ok := errors.AsType[*clikit.ConfigError](err); !ok {
			t.Errorf("checkServer(%q) = %v, want a configuration error", raw, err)
		} else if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("checkServer(%q) repeated the password: %v", raw, err)
		}
	}
}

func writeProfile(t *testing.T, home, token string) {
	t.Helper()
	file := clikit.Store{Path: filepath.Join(home, appName, "config.json")}
	err := file.Save(&clikit.Config{Profiles: map[string]*clikit.Profile{clikit.DefaultProfile: {
		Server: "https://profile.example.com", Token: token,
		Extra: map[string]string{workspaceKey: "wrk_profile", stateDirKey: "/profile"},
	}}})
	if err != nil {
		t.Fatalf("write the configuration file: %v", err)
	}
}

func TestLegacyOutputFlagsRejected(t *testing.T) {
	for _, flag := range []string{"--output-retention=1h", "--max-output-bytes=10", "--max-stored-output-bytes=15"} {
		if _, _, err := daemonFlags([]string{flag}, io.Discard); err == nil {
			t.Fatalf("accepted removed flag %s", flag)
		}
	}
}

func TestPipeStartupRequiresExplicitValidFileRoot(t *testing.T) {
	project := connectTestRoot(t)
	home := connectTestRoot(t)
	plainFile := filepath.Join(project, "plain-file")
	if err := os.WriteFile(plainFile, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	sysRoot := filepath.VolumeName(project) + string(filepath.Separator)
	setTestHome(t, home)
	t.Chdir(project)

	for name, args := range map[string][]string{
		"omitted":      nil,
		"empty":        {"--file-root="},
		"whitespace":   {"--file-root", "   "},
		"missing dir":  {"--file-root", filepath.Join(project, "missing")},
		"regular file": {"--file-root", plainFile},
		"system root":  {"--file-root", sysRoot},
	} {
		t.Run(name, func(t *testing.T) {
			env := startupEnv(t)
			cfg, err := daemonSettings(args, io.Discard, env.lookup)
			if clikit.ExitCode(err) != clikit.ExitConfig || cfg.workspaceID != "" {
				t.Fatalf("daemonSettings(%v) = (cfg=%+v err=%v), want config error", args, cfg, err)
			}
		})
	}

	var help bytes.Buffer
	_, _, err := daemonFlags([]string{"--help"}, &help)
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("daemonFlags(--help) err = %v, want flag.ErrHelp", err)
	}
	if strings.Contains(help.String(), "does not enable file access") || strings.Contains(help.String(), "enable file access within") {
		t.Fatalf("daemon run --help still implies file access is optional: %q", help.String())
	}
}

func TestSavedConfigRequiresMatchingRegistrationAndFileRoot(t *testing.T) {
	const (
		server         = "https://api.example"
		connector      = "https://connector.example"
		otherWorkspace = "wks_01j9bjq7rkf0tbgt3a5c7w2nce"
	)
	base := connectTestRoot(t)
	home := filepath.Join(base, "home")
	project := filepath.Join(base, "project")
	otherProject := filepath.Join(base, "other-project")
	binDir := filepath.Join(base, "bin")
	stateDir := filepath.Join(base, "state")
	for _, dir := range []string{home, project, otherProject, binDir, stateDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	setTestHome(t, home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv("AppData", filepath.Join(home, "AppData"))

	serviceDir, err := defaultServiceDir()
	if err != nil {
		t.Fatal(err)
	}
	// Keep local installation open to verify savedConfig never contends on its exclusive lock.
	local, err := openInstallation(filepath.Join(binDir, "memoh"+exeSuffix), serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(local.close)

	ctx := t.Context()
	validArgs := []string{
		"--server", connector,
		"--workspace", testWorkspace,
		"--workdir", project,
		"--file-root", project,
		"--state-dir", stateDir,
	}
	if cfg, noRegErr := savedConfig(ctx, validArgs, io.Discard); clikit.ExitCode(noRegErr) != clikit.ExitConfig || cfg.workspaceID != "" {
		t.Fatalf("savedConfig without registration.json = (cfg=%+v err=%v), want config error", cfg, noRegErr)
	}

	r := registration{
		Server:    server,
		Connector: connector,
		Workspace: testWorkspace,
		Workdir:   project,
	}
	if err = local.write(r); err != nil {
		t.Fatal(err)
	}

	t.Chdir(project)
	for name, args := range map[string][]string{
		"omitted file-root":    {"--server", connector, "--workspace", testWorkspace, "--workdir", project, "--state-dir", stateDir},
		"empty file-root":      {"--server", connector, "--workspace", testWorkspace, "--workdir", project, "--file-root=", "--state-dir", stateDir},
		"relative file-root":   {"--server", connector, "--workspace", testWorkspace, "--workdir", project, "--file-root", ".", "--state-dir", stateDir},
		"missing file-root":    {"--server", connector, "--workspace", testWorkspace, "--workdir", project, "--file-root", filepath.Join(base, "missing"), "--state-dir", stateDir},
		"mismatched file-root": {"--server", connector, "--workspace", testWorkspace, "--workdir", project, "--file-root", otherProject, "--state-dir", stateDir},
		"mismatched workdir":   {"--server", connector, "--workspace", testWorkspace, "--workdir", otherProject, "--file-root", project, "--state-dir", stateDir},
		"mismatched connector": {"--server", "https://other.example", "--workspace", testWorkspace, "--workdir", project, "--file-root", project, "--state-dir", stateDir},
		"mismatched workspace": {"--server", connector, "--workspace", otherWorkspace, "--workdir", project, "--file-root", project, "--state-dir", stateDir},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, rejErr := savedConfig(ctx, args, io.Discard)
			if clikit.ExitCode(rejErr) != clikit.ExitConfig || cfg.workspaceID != "" {
				t.Fatalf("savedConfig(%s) = (cfg=%+v err=%v), want config error", name, cfg, rejErr)
			}
		})
	}

	cfg, okErr := savedConfig(ctx, validArgs, io.Discard)
	if okErr != nil || cfg.workspaceID != testWorkspace || cfg.fileRoot != project {
		t.Fatalf("savedConfig with matching registration while lock held failed: err=%v cfg=%+v", okErr, cfg)
	}
	legacyFalse := []byte(`{"server":` + jsonQuote(t, server) + `,"connector":` + jsonQuote(t, connector) + `,"workspace_id":"` + testWorkspace + `","workdir":` + jsonQuote(t, project) + `,"no_files":false}`)
	if writeErr := store.WriteAtomicPrivate(local.root, registrationFile, legacyFalse); writeErr != nil {
		t.Fatal(writeErr)
	}
	cfg, okErr = savedConfig(ctx, validArgs, io.Discard)
	if okErr != nil || cfg.workspaceID != testWorkspace {
		t.Fatalf("savedConfig rejected legacy no_files=false registration: err=%v cfg=%+v", okErr, cfg)
	}

	legacyTrue := []byte(`{"server":` + jsonQuote(t, server) + `,"connector":` + jsonQuote(t, connector) + `,"workspace_id":"` + testWorkspace + `","workdir":` + jsonQuote(t, project) + `,"no_files":true}`)
	if err = store.WriteAtomicPrivate(local.root, registrationFile, legacyTrue); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"legacy no_files with file-root":    validArgs,
		"legacy no_files without file-root": {"--server", connector, "--workspace", testWorkspace, "--workdir", project, "--state-dir", stateDir},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, legacyErr := savedConfig(ctx, args, io.Discard)
			if clikit.ExitCode(legacyErr) != clikit.ExitConfig || cfg.workspaceID != "" {
				t.Fatalf("savedConfig(%s) = (cfg=%+v err=%v), want config error", name, cfg, legacyErr)
			}
			msg := legacyErr.Error() + hintOf(legacyErr)
			if !strings.Contains(msg, "daemon unregister") || !strings.Contains(msg, "unpair") {
				t.Fatalf("unexpected legacy error/hint: %q", msg)
			}
		})
	}
}

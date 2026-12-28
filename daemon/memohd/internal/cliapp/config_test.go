package cliapp

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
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

func (env configEnv) load(t *testing.T, input string, args ...string) (config, error) {
	t.Helper()
	return loadConfig(args, credentialPipe(t, input), io.Discard, env.lookup)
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
	writeProfile(t, home, 0o600, "")
	env := configEnv{"XDG_CONFIG_HOME": home, serverEnv: "https://env.example.com"}
	first, second := machineCredential(t), machineCredential(t)

	got, err := env.load(t, first)
	path := filepath.Join(home, appName, "config.json")
	want := config{server: "https://env.example.com", workspaceID: "wrk_profile", token: first, stateDir: "/profile", profilePath: path}
	if err != nil || got != want {
		t.Fatal("expected profile settings and the supplied credential")
	}

	env[workspaceEnv], env[stateDirEnv] = "wrk_env", "/env"
	got, err = env.load(t, second, "--server", "http://127.0.0.1:18080/", "--state-dir", "/flag")
	want = config{server: "http://127.0.0.1:18080", workspaceID: "wrk_env", token: second, stateDir: "/flag", profilePath: path}
	if err != nil || got != want {
		t.Fatal("expected flag and environment overrides with a new credential")
	}
}

func TestModifiedProfileCannotDirectTheFirstCredentialRequest(t *testing.T) {
	home := t.TempDir()
	writeProfile(t, home, 0o600, "")
	file := clikit.Store{Path: filepath.Join(home, appName, "config.json")}
	if err := file.Update(func(c *clikit.Config) error {
		c.Profile("").Server = "https://changed.example.com"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, server, wantOrigin string
		args                     []string
	}{
		{name: "profile only"},
		{name: "blank settings", server: " ", args: []string{"--server="}},
		{name: "environment", server: "https://env.example.com", wantOrigin: "https://env.example.com"},
		{name: "flag", args: []string{"--server=https://flag.example.com"}, wantOrigin: "https://flag.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := configEnv{"XDG_CONFIG_HOME": home, stateDirEnv: privateStateDir(t)}
			if tc.server != "" {
				env[serverEnv] = tc.server
			}
			probe := &identityProbe{token: machineCredential(t)}
			previous := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = previous })
			http.DefaultTransport = probe
			stdin := credentialPipe(t, probe.token)
			var stderr strings.Builder
			code := runDaemon(tc.args, stdin, &stderr, env.lookup)
			if strings.Contains(stderr.String(), probe.token) {
				t.Fatal("startup disclosed the credential")
			}
			if tc.wantOrigin == "" {
				if code != clikit.ExitConfig || !strings.Contains(stderr.String(), serverEnv) || probe.requests != 0 {
					t.Fatal("expected a missing server error before any request")
				}
				if raw, err := io.ReadAll(stdin); err != nil || string(raw) != probe.token {
					t.Fatal("startup consumed the credential without a launcher-supplied server")
				}
				return
			}
			if code != clikit.ExitNoPerm || probe.requests != 1 || probe.authenticatedOrigin != tc.wantOrigin {
				t.Fatalf("expected one authenticated identity request to the launcher server, got exit %d and %d requests", code, probe.requests)
			}
		})
	}
}

func TestUnselectedProfileCredentialBlocksStartupBeforeReadingThePipe(t *testing.T) {
	env := startupEnv(t)
	file := clikit.Store{Path: filepath.Join(env["XDG_CONFIG_HOME"], appName, "config.json")}
	if err := file.Save(&clikit.Config{Profiles: map[string]*clikit.Profile{
		"clean": {}, "other": {Token: privateDetail},
	}}); err != nil {
		t.Fatal(err)
	}
	token := machineCredential(t)
	stdin := credentialPipe(t, token)
	cfg, err := loadConfig([]string{"--profile=clean"}, stdin, io.Discard, env.lookup)
	if clikit.ExitCode(err) != clikit.ExitConfig || cfg.token != "" || !strings.Contains(err.Error(), "stored credentials") {
		t.Fatal("expected the credential in the unselected profile to block startup")
	}
	if message := err.Error() + hintOf(err); strings.Contains(message, privateDetail) || strings.Contains(message, token) {
		t.Fatal("the error disclosed a credential")
	}
	if raw, err := io.ReadAll(stdin); err != nil || string(raw) != token {
		t.Fatal("startup consumed the piped credential despite a stored credential")
	}
}

func TestProfileCredentialIsRefusedForEveryServer(t *testing.T) {
	home := t.TempDir()
	writeProfile(t, home, 0o600, privateDetail)
	for name, tc := range map[string]struct {
		flag, server, input string
	}{
		"new host by flag":        {flag: "https://other.example.com"},
		"new port by environment": {server: "https://profile.example.com:9443"},
		"local server":            {server: "http://127.0.0.1:18080"},
		"same origin":             {flag: "https://PROFILE.example.com:443/"},
		"explicit new credential": {server: "https://other.example.com", input: machineCredential(t)},
	} {
		t.Run(name, func(t *testing.T) {
			env := configEnv{"XDG_CONFIG_HOME": home, serverEnv: tc.server}
			cfg, err := env.load(t, tc.input, "--server", tc.flag)
			if clikit.ExitCode(err) != clikit.ExitConfig || cfg.token != "" || !strings.Contains(err.Error(), "stored credentials") ||
				strings.Contains(err.Error()+hintOf(err), privateDetail) {
				t.Fatal("expected a profile error without the credential")
			}
		})
	}
}

func TestIncompleteConfigurationIsRefused(t *testing.T) {
	for _, missing := range []string{serverEnv, workspaceEnv, "credential"} {
		t.Run(missing, func(t *testing.T) {
			env := startupEnv(t)
			delete(env, missing)
			input := machineCredential(t)
			if missing == "credential" {
				input = ""
			}
			_, err := env.load(t, input)
			if clikit.ExitCode(err) != clikit.ExitConfig {
				t.Fatal("expected a configuration error")
			}
		})
	}
}

func TestEnvironmentCredentialBlocksStartupEvenWithAPipe(t *testing.T) {
	env := startupEnv(t)
	token := machineCredential(t)
	for _, value := range []string{"", " ", privateDetail} {
		env[tokenEnv] = value
		cfg, err := env.load(t, token)
		if clikit.ExitCode(err) != clikit.ExitConfig || cfg.token != "" || !strings.Contains(err.Error(), tokenEnv) {
			t.Fatal("expected a configuration error naming the forbidden variable")
		}
		if message := err.Error() + hintOf(err); strings.Contains(message, privateDetail) || strings.Contains(message, token) {
			t.Fatal("the error disclosed a credential")
		}
	}
}

func TestStartupConsumesOneMachineCredentialAndClosesThePipe(t *testing.T) {
	env := startupEnv(t)
	token := machineCredential(t)
	for _, ending := range []string{"", "\n", "\r\n"} {
		stdin := credentialPipe(t, token+ending)
		cfg, err := loadConfig(nil, stdin, io.Discard, env.lookup)
		if err != nil || cfg.token != token {
			t.Fatal("the credential did not reach the daemon intact")
		}
		if _, err := stdin.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Fatal("the credential pipe is still open after startup")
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
		"empty": "", "blank": " \n", "truncated": token[:len(token)-1], "wrong kind": other,
		"second line": token + "\n" + token, "extra newline": token + "\n\r\n", "nul": token + "\x00",
		"overflow": token + strings.Repeat(" ", maxCredentialBytes),
	} {
		t.Run(name, func(t *testing.T) {
			got, err := readCredential(credentialPipe(t, input))
			if clikit.ExitCode(err) != clikit.ExitConfig || got != "" {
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
	if _, err := readCredential(file); clikit.ExitCode(err) != clikit.ExitConfig || !strings.Contains(err.Error(), "pipe") {
		t.Fatal("expected a pipe requirement before reading the file")
	}
}

func TestCredentialIsNotAcceptedAsAnArgument(t *testing.T) {
	env := startupEnv(t)
	token := machineCredential(t)
	if _, err := env.load(t, token); err != nil {
		t.Fatal("startup without arguments failed")
	}
	for _, args := range [][]string{{"--token", token}, {"--token=" + token}, {token}} {
		_, err := env.load(t, token, args...)
		if clikit.ExitCode(err) != clikit.ExitUsage || strings.Contains(err.Error(), token) {
			t.Fatal("expected a usage error without the credential")
		}
		if strings.HasPrefix(args[0], "--token") && !strings.Contains(err.Error(), "not defined: -token") {
			t.Fatal("the credential flag must remain unknown")
		}
	}
}

func TestServerRequiresTLSUnlessItIsLocal(t *testing.T) {
	for _, raw := range []string{"https://example.com", "https://example.com:8443", "http://localhost:18080", "http://127.0.0.1:1", "http://[::1]:1"} {
		if got, err := checkServer(raw); err != nil || got != raw {
			t.Errorf("checkServer(%q) = (%q, %v), want it accepted", raw, got, err)
		}
	}
	if got, err := checkServer("http://LocalHost:1"); err != nil || got != "http://localhost:1" {
		t.Errorf("checkServer in mixed case = (%q, %v), want lowercase", got, err)
	}
	for _, raw := range []string{
		"", "example.com", "ws://example.com", "http://example.com", "http://192.168.1.10", "http://0.0.0.0",
		"http://localhost.example.com", "http://127.0.0.1.example.com", "http://localhost@example.com",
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

func writeProfile(t *testing.T, home string, mode os.FileMode, token string) {
	t.Helper()
	file := clikit.Store{Path: filepath.Join(home, appName, "config.json")}
	err := file.Save(&clikit.Config{Profiles: map[string]*clikit.Profile{clikit.DefaultProfile: {
		Server: "https://profile.example.com", Token: token,
		Extra: map[string]string{workspaceKey: "wrk_profile", stateDirKey: "/profile"},
	}}})
	if err == nil {
		err = os.Chmod(file.Path, mode)
	}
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

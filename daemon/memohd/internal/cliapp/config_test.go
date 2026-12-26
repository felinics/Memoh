package cliapp

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
)

func TestSettingsComeFromFlagThenEnvironmentThenProfile(t *testing.T) {
	home := t.TempDir()
	writeProfile(t, home, 0o600)
	env := map[string]string{"XDG_CONFIG_HOME": home}

	got, err := loadConfig(nil, io.Discard, func(k string) string { return env[k] })
	path := filepath.Join(home, appName, "config.json")
	want := config{server: "https://profile.example.com", workspaceID: "wrk_profile", token: "profile-token", stateDir: "/profile", profilePath: path}
	if err != nil || got != want {
		t.Fatalf("from the profile = (%+v, %v), want %+v", got, err, want)
	}

	env[serverEnv], env[workspaceEnv], env[tokenEnv], env[stateDirEnv] = "https://env.example.com", "wrk_env", "env-token", "/env"
	got, err = loadConfig([]string{"--server", "http://127.0.0.1:18080/", "--state-dir", "/flag"}, io.Discard, func(k string) string { return env[k] })
	want = config{server: "http://127.0.0.1:18080", workspaceID: "wrk_env", token: "env-token", stateDir: "/flag", profilePath: path}
	if err != nil || got != want {
		t.Fatalf("from flags and environment = (%+v, %v), want %+v", got, err, want)
	}
}

func TestProfileCredentialStaysWithItsServer(t *testing.T) {
	home := t.TempDir()
	writeProfile(t, home, 0o600)
	for name, tc := range map[string]struct {
		flag, server, token string
		wantToken           string
	}{
		"new host by flag":        {flag: "https://other.example.com"},
		"new port by environment": {server: "https://profile.example.com:9443"},
		"local server":            {server: "http://127.0.0.1:18080"},
		"same origin":             {flag: "https://PROFILE.example.com:443/", wantToken: "profile-token"},
		"explicit new credential": {server: "https://other.example.com", token: "other-token", wantToken: "other-token"},
	} {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{"XDG_CONFIG_HOME": home, serverEnv: tc.server, tokenEnv: tc.token}
			cfg, err := loadConfig([]string{"--server", tc.flag}, io.Discard, func(k string) string { return env[k] })
			if tc.wantToken == "" {
				if clikit.ExitCode(err) != clikit.ExitConfig || strings.Contains(err.Error(), "profile-token") {
					t.Fatalf("loadConfig error = %v, want a configuration error without the credential", err)
				}
			} else if err != nil || cfg.token != tc.wantToken {
				t.Fatalf("wrong credential or configuration error: %v", err)
			}
		})
	}
}

func TestIncompleteConfigurationIsRefused(t *testing.T) {
	complete := map[string]string{serverEnv: "https://example.com", workspaceEnv: "wrk_a", tokenEnv: "token"}
	for _, missing := range []string{serverEnv, workspaceEnv, tokenEnv} {
		t.Run(missing, func(t *testing.T) {
			home := t.TempDir()
			_, err := loadConfig(nil, io.Discard, func(k string) string {
				switch k {
				case "XDG_CONFIG_HOME":
					return home
				case missing:
					return ""
				default:
					return complete[k]
				}
			})
			if clikit.ExitCode(err) != clikit.ExitConfig {
				t.Fatalf("loadConfig = %v, want a configuration error", err)
			}
		})
	}
}

func TestCredentialIsNotAcceptedAsAnArgument(t *testing.T) {
	env := map[string]string{"XDG_CONFIG_HOME": t.TempDir(), serverEnv: "https://example.com", workspaceEnv: "wrk_a", tokenEnv: "token"}
	getenv := func(k string) string { return env[k] }
	if _, err := loadConfig(nil, io.Discard, getenv); err != nil {
		t.Fatalf("loadConfig without arguments: %v", err)
	}
	_, err := loadConfig([]string{"--token", "secret"}, io.Discard, getenv)
	if clikit.ExitCode(err) != clikit.ExitUsage || !strings.Contains(err.Error(), "not defined: -token") {
		t.Fatalf("loadConfig with --token = %v, want an unknown flag", err)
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

func writeProfile(t *testing.T, home string, mode os.FileMode) {
	t.Helper()
	file := clikit.Store{Path: filepath.Join(home, appName, "config.json")}
	err := file.Save(&clikit.Config{Profiles: map[string]*clikit.Profile{clikit.DefaultProfile: {
		Server: "https://profile.example.com", Token: "profile-token",
		Extra: map[string]string{workspaceKey: "wrk_profile", stateDirKey: "/profile"},
	}}})
	if err == nil {
		err = os.Chmod(file.Path, mode)
	}
	if err != nil {
		t.Fatalf("write the configuration file: %v", err)
	}
}

func TestLocalOutputPolicyIsOptInAndRejectsNegativeValues(t *testing.T) {
	for _, flag := range []string{"--output-retention=-1s", "--max-output-bytes=-1", "--max-stored-output-bytes=-1"} {
		if _, _, err := daemonFlags([]string{flag}, io.Discard); err == nil {
			t.Fatalf("accepted %s", flag)
		}
	}
	got, err := loadConfig([]string{"--server=https://local.example.com", "--workspace=wks_demo", "--max-output-bytes=10", "--max-stored-output-bytes=15", "--output-retention=1h"}, io.Discard, func(name string) string {
		if name == tokenEnv {
			return "test"
		}
		return ""
	})
	if err != nil || got.maxOutputBytes != 10 || got.maxStoredOutputBytes != 15 || got.outputRetention != time.Hour {
		t.Fatalf("output policy was not preserved: %v", err)
	}
}

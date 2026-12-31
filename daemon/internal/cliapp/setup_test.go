package cliapp

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func TestSetupRefusesUnsafeDestinationsBeforeReadingStdin(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("invalid setup made a network request")
	}))
	defer server.Close()
	t.Setenv(serverEnv, server.URL)
	args := []string{"--server", server.URL, "--name", "test computer"}
	for _, tc := range []struct {
		name string
		args []string
		code int
	}{
		{"server must be explicit", args[2:], clikit.ExitUsage},
		{"cannot redirect registration", append(args, "--workspace", testWorkspace), clikit.ExitUsage},
		{"empty name", append(args[:3:3], ""), clikit.ExitUsage},
		{"blank name", append(args[:3:3], "  "), clikit.ExitUsage},
		{"duplicate name", append(args, "--name=work"), clikit.ExitUsage},
		{"control character", append(args[:3:3], "host\x01test"), clikit.ExitUsage},
		{"name too long", append(args[:3:3], strings.Repeat("a", 121)), clikit.ExitUsage},
		{"server repeated", append(args, args[:2]...), clikit.ExitUsage},
		{"remote HTTP", []string{"--server=http://example.invalid", "--name", "test computer"}, clikit.ExitUsage},
		{"URL credentials", []string{"--server=https://user:private@example.invalid", "--name", "test computer"}, clikit.ExitUsage},
		{"connector port overflow", append(args, "--connector=https://example.invalid:65536"), clikit.ExitUsage},
		{"connector port zero", append(args, "--connector=https://example.invalid:0"), clikit.ExitUsage},
		{"connector redirect", append(args, "--connector=https://example.invalid/path"), clikit.ExitUsage},
		{"connector downgrade", []string{"--server=https://example.invalid", "--name", "test computer", "--connector", server.URL}, clikit.ExitUsage},
		{"token flag", append(args, "--token=mc_enr_private"), clikit.ExitUsage},
		{"setup-token flag", append(args, "--setup-token=mc_enr_private"), clikit.ExitUsage},
		{"code flag", append(args, "--code=mc_enr_private"), clikit.ExitUsage},
		{"secret in name", append(args[:3:3], "mc_wk_private"), clikit.ExitUsage},
	} {
		t.Run(tc.name, func(t *testing.T) { expectSetupRejected(t, tc.args, tc.code) })
	}
	for _, name := range []string{tokenEnv, "MEMOHD_SETUP_TOKEN", "MEMOH_SETUP_TOKEN", toolipc.SocketEnv, toolipc.ExecutionIDEnv} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "")
			expectSetupRejected(t, args, clikit.ExitConfig)
		})
	}
}

func expectSetupRejected(t *testing.T, args []string, want int) {
	t.Helper()
	stdin := credentialPipe(t, "unread")
	var diag bytes.Buffer
	code := runPairing("setup", args, stdin, &diag, &diag)
	raw, err := io.ReadAll(stdin)
	if code != want || err != nil || string(raw) != "unread" || strings.Contains(diag.String(), "private") {
		t.Fatalf("setup did not reject unsafe configuration before consuming stdin, exit %d", code)
	}
}

func TestSetupConsumesOnlyOneChecksummedTokenFromAPipe(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("invalid token reached the exchange")
	}))
	defer server.Close()
	args := []string{"--server=" + server.URL, "--name=test computer"}
	mint := func(prefix string, size int) string {
		t.Helper()
		token, _, _, genErr := crypto.GenerateStructuredToken(prefix, size)
		if genErr != nil {
			t.Fatal(genErr)
		}
		return token
	}
	token := mint("mc_enr_test", 0)
	badCRC := token[:len(token)-1] + "0"
	if badCRC == token {
		badCRC = token[:len(token)-1] + "1"
	}
	for name, input := range map[string]string{
		"empty": "", "no environment": mint("mc_enr", 0), "invalid environment": mint("mc_enr_TEST", 0),
		"wrong token type":   mint("mc_pat_test", 0),
		"machine credential": machineCredential(t), "invalid checksum": badCRC, "oversized": mint("mc_enr_test", 242),
		"two lines": token + "\n" + token, "extra newline": token + "\n\n", "bare CR": token + "\r", "space": " " + token,
	} {
		t.Run(name, func(t *testing.T) {
			in := credentialPipe(t, input)
			var diag bytes.Buffer
			raw, readErr := readEnrollmentInput(in, &diag)
			_, parseErr := parseEnrollmentCode(raw)
			if _, statErr := in.Stat(); !errors.Is(statErr, os.ErrClosed) || (readErr == nil && parseErr == nil) || strings.Contains(diag.String(), "mc_enr_") || strings.Contains(diag.String(), "mc_wk_") {
				t.Fatal("expected a closed pipe and a safe diagnostic without an exchange")
			}
		})
	}
	file, err := os.CreateTemp(t.TempDir(), "regular-input")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	var diag bytes.Buffer
	if _, err := readEnrollmentInput(file, &diag); err == nil || !strings.Contains(err.Error(), "pipe") {
		t.Fatal("expected a pipe requirement, not file redirection")
	}
	_ = args
}

func TestSetupDefaultsAndExplicitProject(t *testing.T) {
	base := []string{"--server", "https://api.example"}
	p, err := parsePairing(setupCommand, base)
	host, e := os.Hostname()
	if err != nil || e != nil || p.name != strings.TrimSpace(host) || p.connector != p.server || p.noFiles || p.scope != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER {
		t.Fatal("unexpected setup defaults", err, e)
	}
	root := connectTestRoot(t)
	t.Chdir(root)
	if dir, dirErr := projectDir(p.workdir); dirErr != nil || dir != root {
		t.Fatal("did not preserve original project", dir, dirErr)
	}
	p, err = parsePairing(setupCommand, append(base, "--name", "Build host", "--scope", "tenant", "--workdir", root, "--no-files", "--connector", "https://link.example"))
	if err != nil || p.workdir != root || p.name != "Build host" || p.scope != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT || !p.noFiles || p.connector != "https://link.example" {
		t.Fatal("lost explicit setup options", err)
	}
	for _, flag := range []string{"--workspace=untrusted", "--token=mc_enr_private", "--foreground", "--workdir=", "--scope=other"} {
		expectSetupRejected(t, []string{"--server", "https://api.example", flag}, clikit.ExitUsage)
	}
	t.Run("allows home and rejects invalid workdirs", func(t *testing.T) {
		parent := connectTestRoot(t)
		home := filepath.Join(parent, "home")
		if mkErr := os.MkdirAll(home, 0o700); mkErr != nil {
			t.Fatal(mkErr)
		}
		plainFile := filepath.Join(parent, "plain-file")
		if writeErr := os.WriteFile(plainFile, []byte("file"), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
		setTestHome(t, home)
		t.Chdir(home)

		defaults, parseErr := parsePairing(setupCommand, []string{"--server", "https://api.example"})
		if parseErr != nil || defaults.workdir != "" || defaults.noFiles || defaults.noFilesSet {
			t.Fatalf("unexpected default home setup options: %+v %v", defaults, parseErr)
		}
		if dir, dirErr := projectDir(defaults.workdir); dirErr != nil || dir != home {
			t.Fatalf("projectDir(\"\") = (%q, %v), want %q", dir, dirErr, home)
		}
		for _, raw := range []string{home, "~", "~/"} {
			if dir, dirErr := projectDir(raw); dirErr != nil || dir != home {
				t.Fatalf("projectDir(%q) = (%q, %v), want %q", raw, dir, dirErr, home)
			}
		}
		projects := filepath.Join(home, "Projects")
		if mkErr := os.MkdirAll(projects, 0o700); mkErr != nil {
			t.Fatal(mkErr)
		}
		if dir, dirErr := projectDir("~/Projects"); dirErr != nil || dir != projects {
			t.Fatalf("projectDir(\"~/Projects\") = (%q, %v), want %q", dir, dirErr, projects)
		}
		if runtime.GOOS == "windows" {
			if dir, dirErr := projectDir(`~\Projects`); dirErr != nil || dir != projects {
				t.Fatalf("projectDir(`~\\Projects`) = (%q, %v), want %q", dir, dirErr, projects)
			}
		}
		for _, tc := range []struct {
			raw, home, goos, want string
		}{
			{"~", "/Users/alice", "darwin", "/Users/alice"},
			{"~/", "/Users/alice", "darwin", "/Users/alice"},
			{"~/Projects", "/Users/alice", "darwin", "/Users/alice/Projects"},
			{"~/Projects ", "/Users/alice", "darwin", "/Users/alice/Projects "},
			{"~/link/..", "/Users/alice", "darwin", "/Users/alice/link/.."},
			{`~\Projects`, "/Users/alice", "darwin", `~\Projects`},
			{"~otheruser", "/Users/alice", "darwin", "~otheruser"},
			{"~otheruser/Projects", "/Users/alice", "darwin", "~otheruser/Projects"},
			{"$HOME/Projects", "/Users/alice", "darwin", "$HOME/Projects"},
			{" ~ ", "/Users/alice", "darwin", " ~ "},
			{`~\Projects`, `C:\Users\alice`, "windows", `C:\Users\alice\Projects`},
			{"~/Projects/sub", `C:\Users\alice`, "windows", `C:\Users\alice\Projects\sub`},
			{"~/Projects", `C:\Users\alice\`, "windows", `C:\Users\alice\Projects`},
			{`~\`, `C:\Users\alice`, "windows", `C:\Users\alice`},
			{"~/", `C:\Users\alice`, "windows", `C:\Users\alice`},
		} {
			if got := expandHomePrefix(tc.raw, tc.home, tc.goos); got != tc.want {
				t.Fatalf("expandHomePrefix(%q, %q, %q) = %q, want %q", tc.raw, tc.home, tc.goos, got, tc.want)
			}
		}
		if runtime.GOOS != "windows" {
			alias := filepath.Join(parent, "home-alias")
			if linkErr := os.Symlink(home, alias); linkErr != nil {
				t.Fatal(linkErr)
			}
			if dir, dirErr := projectDir(alias); dirErr != nil || dir != home {
				t.Fatalf("projectDir(alias) = (%q, %v), want %q", dir, dirErr, home)
			}
		}
		explicit, explicitErr := parsePairing(setupCommand, []string{"--server", "https://api.example", "--workdir", home})
		if explicitErr != nil || explicit.noFiles || explicit.workdir != home {
			t.Fatalf("unexpected explicit home setup options: %+v %v", explicit, explicitErr)
		}
		if dir, dirErr := projectDir(explicit.workdir); dirErr != nil || dir != home {
			t.Fatalf("projectDir(explicit home) = (%q, %v), want %q", dir, dirErr, home)
		}
		noFiles, noFilesErr := parsePairing(setupCommand, []string{"--server", "https://api.example", "--workdir", "~", "--no-files"})
		if noFilesErr != nil || !noFiles.noFiles || !noFiles.noFilesSet {
			t.Fatalf("expected --no-files to stay disabled: %+v %v", noFiles, noFilesErr)
		}
		if dir, dirErr := projectDir(noFiles.workdir); dirErr != nil || dir != home {
			t.Fatalf("projectDir(\"~\") with --no-files = (%q, %v), want %q", dir, dirErr, home)
		}
		explicitFalse, falseErr := parsePairing(setupCommand, []string{"--server", "https://api.example", "--no-files=false"})
		if falseErr != nil || explicitFalse.noFiles || !explicitFalse.noFilesSet {
			t.Fatalf("expected explicit --no-files=false to record noFilesSet: %+v %v", explicitFalse, falseErr)
		}
		sysRoot := filepath.VolumeName(home) + string(filepath.Separator)
		for name, bad := range map[string]string{
			"system root":      sysRoot,
			"regular file":     plainFile,
			"missing dir":      filepath.Join(parent, "missing"),
			"other user tilde": "~otheruser",
			"spaced tilde":     " ~ ",
			"env syntax":       "$HOME/Projects",
		} {
			if dir, dirErr := projectDir(bad); dirErr == nil {
				t.Fatalf("projectDir accepted %s (%q) -> %q", name, bad, dir)
			}
		}
		for _, badParent := range []string{parent, "~/.."} {
			if dir, dirErr := projectDir(badParent); clikit.ExitCode(dirErr) != clikit.ExitConfig {
				t.Fatalf("projectDir(%q) = (%q, %v), want config error", badParent, dir, dirErr)
			}
		}
	})
}

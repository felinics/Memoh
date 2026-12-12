package bootstrap_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/bootstrap"
)

func TestReadyzURLFromListenAddr(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		addr string
		want string
	}{
		{name: "port_only", addr: ":18080", want: "http://127.0.0.1:18080/readyz"},
		{name: "ipv4_unspecified", addr: "0.0.0.0:18090", want: "http://127.0.0.1:18090/readyz"},
		{name: "ipv6_unspecified", addr: "[::]:18080", want: "http://127.0.0.1:18080/readyz"},
		{name: "ipv4_loopback", addr: "127.0.0.1:19090", want: "http://127.0.0.1:19090/readyz"},
		{name: "localhost", addr: "localhost:18080", want: "http://127.0.0.1:18080/readyz"},
		{name: "ipv6_loopback", addr: "[::1]:18080", want: "http://[::1]:18080/readyz"},
		{name: "wildcard_star", addr: "*:18080", want: "http://127.0.0.1:18080/readyz"},
		{name: "explicit_ipv4", addr: "10.0.0.5:18080", want: "http://10.0.0.5:18080/readyz"},
		{name: "empty", addr: "", want: ""},
		{name: "missing_port", addr: "127.0.0.1:", want: ""},
		{name: "invalid_addr", addr: "not-a-listen-addr", want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := bootstrap.ReadyzURLFromListenAddr(tc.addr); got != tc.want {
				t.Fatalf("ReadyzURLFromListenAddr(%q) = %q, want %q", tc.addr, got, tc.want)
			}
		})
	}
}

func TestRunHealthcheckStatusCodes(t *testing.T) {
	t.Parallel()

	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/readyz" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	t.Cleanup(okSrv.Close)

	if err := bootstrap.RunHealthcheck(t.Context(), okSrv.URL+"/readyz"); err != nil {
		t.Fatalf("RunHealthcheck(200 OK) returned unexpected error: %v", err)
	}

	unreadySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":"not_ready"}`))
	}))
	t.Cleanup(unreadySrv.Close)

	err := bootstrap.RunHealthcheck(t.Context(), unreadySrv.URL+"/readyz")
	if err == nil {
		t.Fatal("expected error for HTTP 503 response")
	}
	if !strings.Contains(err.Error(), "503") {
		t.Fatalf("expected error to contain 503 status code, got %q", err.Error())
	}

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, okSrv.URL+"/readyz", http.StatusFound)
	}))
	t.Cleanup(redirectSrv.Close)

	err = bootstrap.RunHealthcheck(t.Context(), redirectSrv.URL+"/readyz")
	if err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("expected redirect not to be followed and report 302, got %v", err)
	}
}

func TestRunHealthcheckConnectionRefused(t *testing.T) {
	t.Parallel()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	closedAddr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close ephemeral listener: %v", err)
	}

	target := bootstrap.ReadyzURLFromListenAddr(closedAddr)
	if err := bootstrap.RunHealthcheck(t.Context(), target); err == nil {
		t.Fatalf("expected connection refused error for closed port %s", target)
	}
}

func TestRunHealthcheckTimeout(t *testing.T) {
	t.Parallel()

	blockCh := make(chan struct{})
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-blockCh:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(func() {
		close(blockCh)
		slowSrv.Close()
	})

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := bootstrap.RunHealthcheck(ctx, slowSrv.URL+"/readyz")
	if err == nil {
		t.Fatal("expected timeout error from slow healthcheck server")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("expected probe to respect context timeout quickly, took %s", elapsed)
	}
}

func TestRunHealthcheckInvalidURL(t *testing.T) {
	t.Parallel()

	badURLs := []string{
		"",
		"   ",
		"ftp://127.0.0.1:18080/readyz",
		"file:///etc/passwd",
		"http:///readyz",
		"127.0.0.1:18080/readyz",
		"://broken",
	}

	for _, raw := range badURLs {
		if err := bootstrap.RunHealthcheck(t.Context(), raw); err == nil {
			t.Errorf("expected error for invalid URL %q", raw)
		}
	}
}

func TestResolveHealthcheckURL(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "config.yaml")
	yamlContent := strings.Join([]string{
		"env: local",
		"public_http:",
		"  grpc_reflection_enabled: true",
		`  addr: "127.0.0.1:28080" # custom port`,
		"probe_http: { addr: ':28090' }",
	}, "\n") + "\n"
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}

	const envKey = "MEMOH_TEST_HEALTHCHECK_ADDR"

	// 1. Explicit URL takes highest precedence.
	t.Setenv(envKey, ":38080")
	if got := bootstrap.ResolveHealthcheckURL("http://127.0.0.1:48080/readyz", yamlPath, "public_http", envKey, ":18080"); got != "http://127.0.0.1:48080/readyz" {
		t.Fatalf("explicit URL precedence = %q, want http://127.0.0.1:48080/readyz", got)
	}

	// 2. Environment variable overrides YAML and default.
	if got := bootstrap.ResolveHealthcheckURL("", yamlPath, "public_http", envKey, ":18080"); got != "http://127.0.0.1:38080/readyz" {
		t.Fatalf("env override precedence = %q, want http://127.0.0.1:38080/readyz", got)
	}

	// 3. YAML block mapping overrides default when env is unset.
	t.Setenv(envKey, "")
	if got := bootstrap.ResolveHealthcheckURL("", yamlPath, "public_http", envKey, ":18080"); got != "http://127.0.0.1:28080/readyz" {
		t.Fatalf("yaml block mapping = %q, want http://127.0.0.1:28080/readyz", got)
	}

	// 4. YAML flow mapping overrides default when env is unset.
	if got := bootstrap.ResolveHealthcheckURL("", yamlPath, "probe_http", envKey, ":18090"); got != "http://127.0.0.1:28090/readyz" {
		t.Fatalf("yaml flow mapping = %q, want http://127.0.0.1:28090/readyz", got)
	}

	// 5. Missing config file gracefully falls back to default listen address.
	missingPath := filepath.Join(dir, "does-not-exist.yaml")
	if got := bootstrap.ResolveHealthcheckURL("", missingPath, "public_http", envKey, ":18080"); got != "http://127.0.0.1:18080/readyz" {
		t.Fatalf("missing yaml fallback = %q, want http://127.0.0.1:18080/readyz", got)
	}
}

func TestResolveHealthcheckURLYAMLEdgeCases(t *testing.T) {
	t.Parallel()

	const defaultAddr = ":18080"
	const wantDefault = "http://127.0.0.1:18080/readyz"

	cases := []struct {
		name    string
		yaml    string
		section string
		want    string
	}{
		{
			name: "flow_mapping_with_escaped_quotes_commas_braces_and_comments",
			yaml: strings.Join([]string{
				"env: production",
				"enabled: true",
				"tags: [alpha, beta]",
				`probe_http: { note: "a, b \"quoted\" } # not a comment", addr: "127.0.0.1\x3a28091" } # trailing comment`,
			}, "\n") + "\n",
			section: "probe_http",
			want:    "http://127.0.0.1:28091/readyz",
		},
		{
			name: "single_quoted_escaped_apostrophe_in_flow_mapping",
			yaml: strings.Join([]string{
				"env: staging",
				`probe_http: { note: 'it''s fine, }', addr: '[::1]:28092' }`,
			}, "\n") + "\n",
			section: "probe_http",
			want:    "http://[::1]:28092/readyz",
		},
		{
			name: "yaml_anchor_and_section_alias",
			yaml: strings.Join([]string{
				"env: production",
				"defaults: &http_defaults",
				`  addr: "127.0.0.1:28081"`,
				"  grpc_reflection_enabled: false",
				"public_http: *http_defaults",
			}, "\n") + "\n",
			section: "public_http",
			want:    "http://127.0.0.1:28081/readyz",
		},
		{
			name: "yaml_merge_key_inherits_addr_from_anchor",
			yaml: strings.Join([]string{
				"defaults: &http_defaults",
				`  addr: ":28082"`,
				"public_http:",
				"  <<: *http_defaults",
				"  grpc_reflection_enabled: true",
			}, "\n") + "\n",
			section: "public_http",
			want:    "http://127.0.0.1:28082/readyz",
		},
		{
			name: "yaml_scalar_alias_for_addr",
			yaml: strings.Join([]string{
				`shared_addr: &shared_port "0.0.0.0:28083"`,
				"public_http:",
				"  addr: *shared_port # alias with comment",
			}, "\n") + "\n",
			section: "public_http",
			want:    "http://127.0.0.1:28083/readyz",
		},
		{
			name: "non_mapping_sibling_keys_do_not_break_parsing",
			yaml: strings.Join([]string{
				"---",
				"env: production",
				"workers: 4",
				"features:",
				"  - metrics",
				"  - traces",
				"public_http:",
				"  addr: localhost:28084",
			}, "\n") + "\n",
			section: "public_http",
			want:    "http://127.0.0.1:28084/readyz",
		},
		{
			name: "missing_section_falls_back_to_default",
			yaml: strings.Join([]string{
				"env: production",
				"other_http:",
				`  addr: ":29999"`,
			}, "\n") + "\n",
			section: "public_http",
			want:    wantDefault,
		},
		{
			name: "missing_addr_and_nested_addr_ignored",
			yaml: strings.Join([]string{
				"public_http:",
				"  grpc_reflection_enabled: false",
				"  nested:",
				`    addr: ":29999"`,
			}, "\n") + "\n",
			section: "public_http",
			want:    wantDefault,
		},
		{
			name: "null_or_empty_addr_falls_back_to_default",
			yaml: strings.Join([]string{
				"public_http:",
				"  addr: null",
			}, "\n") + "\n",
			section: "public_http",
			want:    wantDefault,
		},
		{
			name: "non_mapping_target_section_falls_back_to_default",
			yaml: strings.Join([]string{
				`public_http: "not-a-mapping"`,
			}, "\n") + "\n",
			section: "public_http",
			want:    wantDefault,
		},
		{
			name: "non_scalar_addr_falls_back_to_default",
			yaml: strings.Join([]string{
				"public_http:",
				"  addr: [127.0.0.1, 28080]",
			}, "\n") + "\n",
			section: "public_http",
			want:    wantDefault,
		},
		{
			name:    "invalid_yaml_falls_back_to_default",
			yaml:    "public_http: [unterminated\n  addr: :28080\n",
			section: "public_http",
			want:    wantDefault,
		},
		{
			name:    "top_level_sequence_falls_back_to_default",
			yaml:    "- item1\n- item2\n",
			section: "public_http",
			want:    wantDefault,
		},
		{
			name:    "comments_only_yaml_falls_back_to_default",
			yaml:    "# comment only\n",
			section: "public_http",
			want:    wantDefault,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			yamlPath := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(yamlPath, []byte(tc.yaml), 0o600); err != nil {
				t.Fatalf("write temp config: %v", err)
			}
			if got := bootstrap.ResolveHealthcheckURL("", yamlPath, tc.section, "", defaultAddr); got != tc.want {
				t.Fatalf("ResolveHealthcheckURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

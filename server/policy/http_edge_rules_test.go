package policy

import (
	"slices"
	"testing"
)

func TestHTTPEdgeBoundaryRules(t *testing.T) {
	t.Parallel()

	const exampleHostModule = "github.com/example/host"

	ossRules := Rules{
		Module:      modulePath,
		ContextDirs: []string{"server/domains", "server/bootstrap"},
		ErrorDirs:   []string{"server/domains", "server/kernel", "server/bootstrap", "cli/clikit"},
	}
	hostRules := Rules{
		Module:             exampleHostModule,
		HostModulePrefixes: []string{exampleHostModule},
		ContextDirs:        []string{"server/domains", "server/bootstrap"},
		ErrorDirs:          []string{"server/domains", "server/bootstrap"},
	}

	cases := []struct {
		name     string
		rules    Rules
		files    map[string]string
		wantRule string
	}{
		{
			name:  "rejects_aliased_http_new_serve_mux_in_domain",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/transport/mux.go": `package transport
import stdhttp "net/http"
func bad() any { return stdhttp.NewServeMux() }
`,
			},
			wantRule: ruleNoRawHTTPMux,
		},
		{
			name:  "rejects_aliased_http_handle_func_in_bootstrap",
			rules: hostRules,
			files: map[string]string{
				"server/bootstrap/bad.go": `package bootstrap
import stdhttp "net/http"
func bad() { stdhttp.HandleFunc("/x", nil) }
`,
			},
			wantRule: ruleNoRawHTTPMux,
		},
		{
			name:  "rejects_composite_literal_serve_mux_in_cmd",
			rules: hostRules,
			files: map[string]string{
				"server/cmd/api/bad.go": `package main
import "net/http"
func bad() *http.ServeMux { return &http.ServeMux{} }
`,
			},
			wantRule: ruleNoRawHTTPMux,
		},
		{
			name:  "rejects_raw_serve_mux_in_daemon",
			rules: ossRules,
			files: map[string]string{
				"daemon/memohd/internal/httpbad/bad.go": `package httpbad
import "net/http"
func bad() *http.ServeMux { return http.NewServeMux() }
`,
			},
			wantRule: ruleNoRawHTTPMux,
		},
		{
			name:  "rejects_pprof_import_in_daemon",
			rules: ossRules,
			files: map[string]string{
				"daemon/memohd/bad_pprof.go": `package main
import _ "net/http/pprof"
`,
			},
			wantRule: ruleNoRawPprofImport,
		},
		{
			name:  "rejects_default_serve_mux_and_listen_and_serve",
			rules: ossRules,
			files: map[string]string{
				"server/kernel/jobs/bad.go": `package jobs
import "net/http"
func bad() error { return http.ListenAndServe(":8080", http.DefaultServeMux) }
`,
			},
			wantRule: ruleNoRawHTTPMux,
		},
		{
			name:  "rejects_dot_imported_http_new_serve_mux",
			rules: ossRules,
			files: map[string]string{
				"server/bootstrap/dot.go": `package bootstrap
import . "net/http"
func bad() any { return NewServeMux() }
`,
			},
			wantRule: ruleNoRawHTTPMux,
		},
		{
			name:  "rejects_pprof_import_outside_oss_httpkit",
			rules: ossRules,
			files: map[string]string{
				"server/bootstrap/pprof.go": `package bootstrap
import _ "net/http/pprof"
`,
			},
			wantRule: ruleNoRawPprofImport,
		},
		{
			name:  "rejects_pprof_import_in_oss_rpckit",
			rules: ossRules,
			files: map[string]string{
				"server/kernel/rpckit/pprof.go": `package rpckit
import _ "net/http/pprof"
`,
			},
			wantRule: ruleNoRawPprofImport,
		},
		{
			name:  "rejects_host_module_impersonating_kernel_httpkit",
			rules: hostRules,
			files: map[string]string{
				"server/kernel/httpkit/fake.go": `package httpkit
import _ "net/http/pprof"
`,
			},
			wantRule: ruleNoRawPprofImport,
		},
		{
			name:  "rejects_raw_connecthttp_mount_in_bootstrap",
			rules: hostRules,
			files: map[string]string{
				"server/bootstrap/mount.go": `package bootstrap
import ch "connectrpc.com/connect/v2/connecthttp"
func bad() { _ = ch.Mount }
`,
			},
			wantRule: ruleNoRawConnectMount,
		},
		{
			name:  "rejects_raw_connecthttp_mount_in_oss_httpkit",
			rules: ossRules,
			files: map[string]string{
				"server/kernel/httpkit/bad_mount.go": `package httpkit
import "connectrpc.com/connect/v2/connecthttp"
func bad() { _ = connecthttp.Mount }
`,
			},
			wantRule: ruleNoRawConnectMount,
		},
		{
			name:  "rejects_dot_imported_connecthttp_mount",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/transport/dot_mount.go": `package transport
import . "connectrpc.com/connect/v2/connecthttp"
func bad() { _ = Mount }
`,
			},
			wantRule: ruleNoRawConnectMount,
		},
		{
			name:  "allows_http_handler_and_connecthttp_options_in_bootstrap_and_cli",
			rules: ossRules,
			files: map[string]string{
				"server/bootstrap/ok.go": `package bootstrap
import (
	"net/http"
	"connectrpc.com/connect/v2/connecthttp"
)
func wrap(next http.Handler) http.Handler {
	_ = connecthttp.WithReadMaxBytes(1024)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { next.ServeHTTP(w, r) })
}
`,
				"cli/demo/client.go": `package demo
import "connectrpc.com/connect/v2/connecthttp"
func makeTransport() any { return connecthttp.NewTransport() }
`,
			},
		},
		{
			name:  "allows_oss_httpkit_pprof_and_rpckit_connect_mount",
			rules: ossRules,
			files: map[string]string{
				"server/kernel/httpkit/ok.go": `package httpkit
import (
	"net/http"
	_ "net/http/pprof"
)
func ok() *http.ServeMux { return http.NewServeMux() }
`,
				"server/kernel/rpckit/ok.go": `package rpckit
import (
	"net/http"
	"connectrpc.com/connect/v2/connecthttp"
)
func ok() {
	_ = http.NewServeMux()
	_ = connecthttp.Mount
}
`,
			},
		},
		{
			name:  "allows_tools_cmd_seed_and_test_files",
			rules: hostRules,
			files: map[string]string{
				"server/tools/bench/fake.go": `package bench
import "net/http"
func ok() *http.ServeMux { return http.NewServeMux() }
`,
				"server/cmd/seed/ok.go": `package main
import "net/http"
func ok() *http.ServeMux { return http.NewServeMux() }
`,
				"server/domains/iam/internal/transport/ok_test.go": `package transport
import (
	"net/http"
	"connectrpc.com/connect/v2/connecthttp"
)
func ok() {
	_ = http.NewServeMux()
	_ = connecthttp.Mount
}
`,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			violations, err := Check(tc.files, tc.rules)
			if err != nil {
				t.Fatalf("Check failed: %v", err)
			}
			if tc.wantRule == "" {
				if len(violations) != 0 {
					t.Fatalf("expected 0 violations, got %v", violations)
				}
				return
			}
			if !slices.ContainsFunc(violations, func(v Violation) bool { return v.Rule == tc.wantRule }) {
				t.Fatalf("expected violation %q, got %v", tc.wantRule, violations)
			}
		})
	}
}

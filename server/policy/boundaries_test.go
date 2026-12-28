package policy_test

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/policy"
)

func TestRepositoryArchitectureBoundaries(t *testing.T) {
	t.Parallel()

	files, err := loadLiveRepo("../..")
	if err != nil {
		t.Fatalf("load repository sources: %v", err)
	}

	violations, err := evaluateBoundaries(files)
	if err != nil {
		t.Fatalf("evaluate architecture boundaries: %v", err)
	}
	if len(violations) > 0 {
		var sb strings.Builder
		for _, v := range violations {
			sb.WriteString("\n  - ")
			sb.WriteString(v.String())
		}
		t.Fatalf("found %d architecture boundary violation(s):%s", len(violations), sb.String())
	}
}

func TestBoundaryRulesInMemory(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		files    map[string]string
		wantRule string
	}{
		{
			name: "rule1_valid_kernel_allows_module_import_and_header_string_literal",
			files: map[string]string{
				"server/kernel/rpckit/rpckit.go": `package rpckit

import "github.com/felinics/memoh/v2/server/kernel/apperr"

const internalTokenHeader = "X-Memoh-Internal-Token"

func check(both bool) error {
	if both {
		return apperr.New(apperr.KindUnauthenticated, "rpc.unauth", "invalid token")
	}
	return nil
}
`,
			},
		},
		{
			name: "rule1_rejects_commercial_domain_prefix_in_kernel_string_literal",
			files: map[string]string{
				"server/kernel/telemetry/bad_prefix.go": `package telemetry

var allowlist = []string{"billing.", "ops."}
`,
			},
			wantRule: "rule1_kernel_no_commercial_literals",
		},
		{
			name: "rule1_rejects_commercial_vendor_in_kernel_string_literal",
			files: map[string]string{
				"server/kernel/httpkit/bad_vendor.go": `package httpkit

const webhookPath = "/webhooks/stripe"
`,
			},
			wantRule: "rule1_kernel_no_commercial_literals",
		},
		{
			name: "rule1_rejects_support_telegram_metric_in_kernel_string_literal",
			files: map[string]string{
				"server/kernel/telemetry/bad_metric.go": `package telemetry

const metric = "support.telegram.api.duration"
`,
			},
			wantRule: "rule1_kernel_no_commercial_literals",
		},
		{
			name: "rule1_allows_benign_kernel_string_literals",
			files: map[string]string{
				"server/kernel/httpkit/ok_strings.go": `package httpkit

const (
	errCode    = "auth.invalid_audit_reason"
	unsupported = "unsupported media type"
	loopKey    = "loops.count"
)
`,
			},
		},
		{
			name: "rule2_allows_non_tx_values_in_context_with_value",
			files: map[string]string{
				"server/domains/iam/internal/transport/ctx.go": `package transport

import "context"

type reqIDKey struct{}

func attach(ctx context.Context, reqID string) context.Context {
	return context.WithValue(ctx, reqIDKey{}, reqID)
}
`,
			},
		},
		{
			name: "rule2_rejects_opaque_tx_param_in_context_with_value",
			files: map[string]string{
				"server/domains/iam/internal/service/svc.go": `package service

import (
	"context"

	"github.com/felinics/memoh/v2/server/kernel/db"
)

type txKey struct{}

func smuggle(ctx context.Context, r db.Reader) context.Context {
	return context.WithValue(ctx, txKey{}, r)
}
`,
			},
			wantRule: "rule2_no_ctx_tx",
		},
		{
			name: "rule2_rejects_write_tx_param_in_context_with_value",
			files: map[string]string{
				"server/domains/iam/internal/service/svc.go": `package service

import (
	"context"

	"github.com/felinics/memoh/v2/server/kernel/db"
)

type txKey struct{}

func smuggle(ctx context.Context, tx db.WriteTx) context.Context {
	return context.WithValue(ctx, txKey{}, tx)
}
`,
			},
			wantRule: "rule2_no_ctx_tx",
		},
		{
			name: "rule2_rejects_pgx_tx_and_pool_in_bootstrap_context_with_value",
			files: map[string]string{
				"server/bootstrap/bad.go": `package bootstrap

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

type poolKey struct{}

type Holder struct {
	dbPool *pgxpool.Pool
}

func (h *Holder) Bind(ctx context.Context) context.Context {
	return context.WithValue(ctx, poolKey{}, h.dbPool)
}
`,
			},
			wantRule: "rule2_no_ctx_tx",
		},
		{
			name: "rule3_allows_static_and_non_error_formatted_safe_messages",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/safe.go": `package auth

import (
	"fmt"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func checkLimit(cause error, limit int) error {
	if cause != nil {
		return apperr.Wrap(cause, apperr.KindInternal, "iam.db_failed", "unable to load tenant")
	}
	return apperr.FieldError("iam.limit", fmt.Sprintf("exceeded max seats (%d)", limit), "seats", apperr.ViolationMaxValue, "exceeded max seats")
}
`,
			},
		},
		{
			name: "rule3_rejects_err_error_concatenation_in_apperr_new",
			files: map[string]string{
				"server/domains/iam/internal/service/bad.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func fail(err error) error {
	return apperr.New(apperr.KindInternal, "iam.fail", "failed: "+err.Error())
}
`,
			},
			wantRule: "rule3_no_error_leak_in_apperr",
		},
		{
			name: "rule3_rejects_fmt_sprintf_with_err_in_apperr_wrap",
			files: map[string]string{
				"server/kernel/httpkit/bad_err.go": `package httpkit

import (
	"fmt"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func wrapBad(dbErr error) error {
	return apperr.Wrap(dbErr, apperr.KindDependency, "http.upstream", fmt.Sprintf("upstream error: %v", dbErr))
}
`,
			},
			wantRule: "rule3_no_error_leak_in_apperr",
		},
		{
			name: "rule3_rejects_indirect_local_var_containing_err_error",
			files: map[string]string{
				"server/domains/llm/internal/service/bad.go": `package service

import "github.com/felinics/memoh/v2/server/kernel/apperr"

func wrapIndirect(err error) error {
	msg := err.Error()
	return apperr.Wrap(err, apperr.KindInternal, "llm.err", msg)
}
`,
			},
			wantRule: "rule3_no_error_leak_in_apperr",
		},
		{
			name: "rule4_allows_store_and_approved_kernel_packages_to_import_db_raw",
			files: map[string]string{
				"server/domains/iam/internal/store/store.go": `package store

import _ "github.com/felinics/memoh/v2/server/kernel/db/raw"
`,
				"server/kernel/jobs/jobs.go": `package jobs

import _ "github.com/felinics/memoh/v2/server/kernel/db/raw"
`,
			},
		},
		{
			name: "rule4_rejects_domain_service_importing_db_raw",
			files: map[string]string{
				"server/domains/iam/internal/service/leak.go": `package service

import _ "github.com/felinics/memoh/v2/server/kernel/db/raw"
`,
			},
			wantRule: "rule4_db_raw_allowlist",
		},
		{
			name: "rule4_rejects_cmd_or_unapproved_kernel_importing_db_raw",
			files: map[string]string{
				"server/cmd/api/main.go": `package main

import _ "github.com/felinics/memoh/v2/server/kernel/db/raw"

func main() {}
`,
			},
			wantRule: "rule4_db_raw_allowlist",
		},
		{
			name: "rule4_allows_cross_domain_public_imports",
			files: map[string]string{
				"server/domains/audit/internal/service/events/svc.go": `package events
import _ "github.com/felinics/memoh/v2/server/domains/iam/public"
`,
			},
		},
		{
			name: "rule4_rejects_cross_domain_non_public_import",
			files: map[string]string{
				"server/domains/audit/internal/service/leak.go": `package service
import _ "github.com/felinics/memoh/v2/server/domains/iam"
`,
			},
			wantRule: "rule4_cross_domain_import",
		},
		{
			name: "rule4_rejects_banned_google_uuid_import",
			files: map[string]string{
				"server/domains/iam/internal/service/uuid.go": `package service
import _ "github.com/google/uuid"
`,
			},
			wantRule: "rule4_banned_import",
		},
		{
			name: "rule4_rejects_banned_structpb_import",
			files: map[string]string{
				"server/domains/iam/internal/transport/pb.go": `package transport
import _ "google.golang.org/protobuf/types/known/structpb"
`,
			},
			wantRule: "rule4_banned_import",
		},
		{
			name: "rule4_rejects_banned_legacy_encoding_json_import",
			files: map[string]string{
				"server/domains/iam/internal/transport/legacy_json.go": `package transport
import _ "encoding/json"
`,
			},
			wantRule: "rule4_banned_import",
		},
		{
			name: "rule4_rejects_public_importing_pgx_proto_or_internal",
			files: map[string]string{
				"server/domains/iam/public/bad_pgx.go": `package public
import _ "github.com/jackc/pgx/v5"
`,
				"server/domains/iam/public/bad_proto.go": `package public
import _ "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
`,
				"server/domains/iam/public/bad_internal.go": `package public
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name: "rule4_allows_service_importing_exact_store",
			files: map[string]string{
				"server/domains/iam/internal/service/ok_store.go": `package service
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/store"
`,
			},
		},
		{
			name: "rule4_rejects_service_importing_sqlcgen_transport_or_connect",
			files: map[string]string{
				"server/domains/iam/internal/service/bad_sqlcgen.go": `package service
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
`,
				"server/domains/iam/internal/service/bad_transport.go": `package service
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/transport"
`,
				"server/domains/iam/internal/service/bad_connect.go": `package service
import _ "connectrpc.com/connect"
`,
				"server/domains/iam/internal/service/bad_connect_v2.go": `package service
import _ "connectrpc.com/connect/v2"
`,
				"server/domains/iam/internal/service/bad_connecthttp_v2.go": `package service
import _ "connectrpc.com/connect/v2/connecthttp"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name: "rule4_rejects_transport_importing_store_pgx_or_db_raw",
			files: map[string]string{
				"server/domains/iam/internal/transport/bad_store.go": `package transport
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/store"
`,
				"server/domains/iam/internal/transport/bad_pgx.go": `package transport
import _ "github.com/jackc/pgx/v5"
`,
				"server/domains/iam/internal/transport/bad_raw.go": `package transport
import _ "github.com/felinics/memoh/v2/server/kernel/db/raw"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name: "rule5_allows_pure_public_and_module_constructor_with_pool",
			files: map[string]string{
				"server/domains/iam/public/events.go": `package public
type UserCreatedV1 struct { ID string }
`,
				"server/domains/audit/module.go": `package audit
import "github.com/felinics/memoh/v2/server/kernel/db"
type Module struct{}
func New(pool *db.Pool, admin db.GlobalReader) *Module { return &Module{} }
func (m *Module) ListEvents() any { return nil }
`,
			},
		},
		{
			name: "rule5_rejects_kernel_db_import_in_domain_public",
			files: map[string]string{
				"server/domains/notifications/public/api.go": `package public
import "github.com/felinics/memoh/v2/server/kernel/db"
type Enqueuer interface { Enqueue(tx db.Tx) error }
`,
			},
			wantRule: "rule5_no_cross_domain_db_tx",
		},
		{
			name: "rule5_rejects_exported_module_method_taking_db_tx",
			files: map[string]string{
				"server/domains/audit/module.go": `package audit
import (
	"context"
	"github.com/felinics/memoh/v2/server/kernel/db"
)
type Module struct{}
func (m *Module) RecordTenantEventTx(ctx context.Context, tx db.Tx) error { return nil }
`,
			},
			wantRule: "rule5_no_cross_domain_db_tx",
		},
		{
			name: "rule_no_dev_tool_imports_rejects_domain_importing_cmd_seed",
			files: map[string]string{
				"server/domains/iam/module.go": `package iam
import _ "github.com/felinics/memoh/v2/server/cmd/seed"
`,
			},
			wantRule: ruleNoDevToolImports,
		},
		{
			name: "rule_no_dev_tool_imports_rejects_bootstrap_importing_tools",
			files: map[string]string{
				"server/bootstrap/bad_tool.go": `package bootstrap
import _ "github.com/felinics/memoh/v2/server/tools/scaffold"
`,
			},
			wantRule: ruleNoDevToolImports,
		},
		{
			name: "rule_no_dev_tool_imports_rejects_kernel_importing_tools",
			files: map[string]string{
				"server/kernel/config/bad_tool.go": `package config
import _ "github.com/felinics/memoh/v2/server/tools/migrationlint"
`,
			},
			wantRule: ruleNoDevToolImports,
		},
		{
			name: "rule_no_dev_tool_imports_rejects_prod_cmd_importing_cmd_seed",
			files: map[string]string{
				"server/cmd/memoh-oss/bad_seed.go": `package main
import _ "github.com/felinics/memoh/v2/server/cmd/seed"
`,
			},
			wantRule: ruleNoDevToolImports,
		},
		{
			name: "rule_no_dev_tool_imports_rejects_daemon_importing_cmd_seed",
			files: map[string]string{
				"daemon/memohd/main.go": `package main
import _ "github.com/felinics/memoh/v2/server/cmd/seed"
`,
			},
			wantRule: ruleNoDevToolImports,
		},
		{
			name: "rule_no_dev_tool_imports_rejects_daemon_importing_tools",
			files: map[string]string{
				"daemon/memohd/internal/daemon/bad_tool.go": `package daemon
import _ "github.com/felinics/memoh/v2/server/tools/devsim"
`,
			},
			wantRule: ruleNoDevToolImports,
		},
		{
			name: "rule_no_dev_tool_imports_rejects_daemon_importing_policy",
			files: map[string]string{
				"daemon/memohd/internal/daemon/bad_policy.go": `package daemon
import _ "github.com/felinics/memoh/v2/server/policy"
`,
			},
			wantRule: ruleNoDevToolImports,
		},
		{
			name: "rule_no_dev_tool_imports_rejects_daemon_importing_e2e",
			files: map[string]string{
				"daemon/memohd/internal/daemon/bad_e2e.go": `package daemon
import _ "github.com/felinics/memoh/v2/server/e2e/harness"
`,
			},
			wantRule: ruleNoDevToolImports,
		},
		{
			name: "rule_no_dev_tool_imports_allows_tools_importing_tools",
			files: map[string]string{
				"server/tools/scaffold/ok.go": `package main
import _ "github.com/felinics/memoh/v2/server/tools/migrationlint"
`,
			},
		},
		{
			name: "rule_iam_no_notifications_import_rejects_prod_import",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_notif.go": `package auth
import _ "github.com/felinics/memoh/v2/server/domains/notifications/public"
`,
			},
			wantRule: ruleIAMNoNotificationsImport,
		},
		{
			name: "rule_iam_no_notifications_import_rejects_test_import",
			files: map[string]string{
				"server/domains/iam/internal/iamtest/bad_notif_test.go": `package iamtest
import _ "github.com/felinics/memoh/v2/server/domains/notifications/public"
`,
			},
			wantRule: ruleIAMNoNotificationsImport,
		},
		{
			name: "rule_kernel_no_domain_imports_rejects_domain_import",
			files: map[string]string{
				"server/kernel/httpkit/bad_domain.go": `package httpkit
import _ "github.com/felinics/memoh/v2/server/domains/iam/public"
`,
			},
			wantRule: "rule_kernel_no_domain_imports",
		},
		{
			name: "rule_kernel_no_domain_imports_rejects_clikit_bootstrap_import",
			files: map[string]string{
				"cli/clikit/bad_bootstrap.go": `package clikit
import _ "github.com/felinics/memoh/v2/server/bootstrap"
`,
			},
			wantRule: "rule_kernel_no_domain_imports",
		},
		{
			name: "rule_kernel_no_domain_imports_rejects_clikit_importing_daemon_internal",
			files: map[string]string{
				"cli/clikit/bad_memohd.go": `package clikit
import _ "github.com/felinics/memoh/v2/daemon/memohd/internal/daemon"
`,
			},
			wantRule: "rule_kernel_no_domain_imports",
		},
		{
			name: "rule_kernel_no_domain_imports_rejects_clikit_importing_daemon_root",
			files: map[string]string{
				"cli/clikit/bad_daemon.go": `package clikit
import _ "github.com/felinics/memoh/v2/daemon/memohd"
`,
			},
			wantRule: "rule_kernel_no_domain_imports",
		},
		{
			name: "rule_kernel_no_domain_imports_rejects_server_kernel_importing_daemon",
			files: map[string]string{
				"server/kernel/httpkit/bad_daemon.go": `package httpkit
import _ "github.com/felinics/memoh/v2/daemon/memohd"
`,
			},
			wantRule: "rule_kernel_no_domain_imports",
		},
		{
			name: "rule_kernel_no_domain_imports_rejects_server_kernel_importing_clikit",
			files: map[string]string{
				"server/kernel/httpkit/bad_clikit.go": `package httpkit
import _ "github.com/felinics/memoh/v2/cli/clikit"
`,
			},
			wantRule: "rule_kernel_no_domain_imports",
		},
		{
			name: "rule_kernel_no_domain_imports_rejects_clikit_importing_any_other_cli_package",
			files: map[string]string{
				"cli/clikit/bad_memoh.go": `package clikit
import _ "github.com/felinics/memoh/v2/cli/memoh"
`,
			},
			wantRule: "rule_kernel_no_domain_imports",
		},
		{
			name: "rule_kernel_no_domain_imports_rejects_clikit_importing_memohcli",
			files: map[string]string{
				"cli/clikit/bad_memohcli.go": `package clikit
import _ "github.com/felinics/memoh/v2/cli/memohcli"
`,
			},
			wantRule: "rule_kernel_no_domain_imports",
		},
		{
			name: "rule_kernel_no_domain_imports_rejects_tool_ipc_importing_agent_cli",
			files: map[string]string{
				"cli/clikit/toolipc/bad.go": `package toolipc
import _ "github.com/felinics/memoh/v2/cli/agentcli"
`,
			},
			wantRule: ruleKernelNoDomainImports,
		},
		{
			name: "rule_no_dev_tool_imports_rejects_agent_cli_tooling",
			files: map[string]string{
				"cli/agentcli/internal/client/bad.go": `package client
import _ "github.com/felinics/memoh/v2/server/tools/devsim/simlib"
`,
			},
			wantRule: ruleNoDevToolImports,
		},
		{
			name: "rule_agentcli_imports_allows_customer_clients_and_neutral_packages",
			files: map[string]string{
				"cli/agentcli/client.go": `package agentcli
import (
	_ "net/http"
	_ "connectrpc.com/connect/v2"
	_ "connectrpc.com/connect/v2/connecthttp"
	_ "connectrpc.com/connect/v2/connectproto"
	_ "google.golang.org/protobuf/proto"
	_ "google.golang.org/protobuf/types/known/timestamppb"
	_ "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	_ "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	_ "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	_ "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	_ "github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1/llmrequestsv1connect"
	_ "github.com/felinics/memoh/v2/cli/clikit"
	_ "github.com/felinics/memoh/v2/cli/clikit/toolipc"
	_ "github.com/felinics/memoh/v2/server/kernel/httpclient"
	_ "github.com/felinics/memoh/v2/server/kernel/httpkit"
	_ "github.com/felinics/memoh/v2/server/kernel/typeid"
)
`,
			},
		},
		{
			name: "rule_kernel_no_domain_imports_allows_clikit_importing_clikit_subpackage",
			files: map[string]string{
				"cli/clikit/ok_self.go": `package clikit
import _ "github.com/felinics/memoh/v2/cli/clikit/sub"
`,
			},
		},
		{
			name: "rule_kernel_no_domain_imports_rejects_server_kernel_prod_importing_server_db",
			files: map[string]string{
				"server/kernel/httpkit/bad_db.go": `package httpkit
import _ "github.com/felinics/memoh/v2/server/db/migrations"
`,
			},
			wantRule: "rule_kernel_no_domain_imports",
		},
		{
			name: "rule_kernel_no_domain_imports_rejects_clikit_importing_server_db",
			files: map[string]string{
				"cli/clikit/bad_db_test.go": `package clikit_test
import _ "github.com/felinics/memoh/v2/server/db/migrations"
`,
			},
			wantRule: "rule_kernel_no_domain_imports",
		},
		{
			name: "rule_kernel_no_domain_imports_rejects_server_kernel_prod_importing_domain_proto",
			files: map[string]string{
				"server/kernel/httpkit/bad_proto.go": `package httpkit
import _ "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
`,
			},
			wantRule: "rule_kernel_no_domain_imports",
		},
		{
			name: "rule_kernel_no_domain_imports_rejects_clikit_prod_importing_domain_proto",
			files: map[string]string{
				"cli/clikit/bad_proto.go": `package clikit
import _ "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
`,
			},
			wantRule: "rule_kernel_no_domain_imports",
		},
		{
			name: "rule_kernel_no_domain_imports_rejects_non_events_kernel_importing_events_proto",
			files: map[string]string{
				"server/kernel/httpkit/bad_events_proto.go": `package httpkit
import _ "github.com/felinics/memoh/v2/api/gen/go/memoh/events/ingress/v1"
`,
			},
			wantRule: "rule_kernel_no_domain_imports",
		},
		{
			name: "rule_kernel_no_domain_imports_allows_neutral_proto_and_test_fixtures",
			files: map[string]string{
				"cli/clikit/ok_common.go": `package clikit
import _ "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
`,
				"cli/clikit/ok_fixture_test.go": `package clikit_test
import _ "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
`,
				"server/kernel/events/ok_events.go": `package events
import _ "github.com/felinics/memoh/v2/api/gen/go/memoh/events/ingress/v1"
`,
				"server/kernel/events/ok_migrations_test.go": `package events_test
import _ "github.com/felinics/memoh/v2/server/db/migrations"
`,
			},
		},
		{
			name: "rule_iam_no_notifications_import_allows_iam_spi_mailer",
			files: map[string]string{
				"server/domains/iam/internal/service/auth/ok_mailer.go": `package auth
import _ "github.com/felinics/memoh/v2/server/domains/iam/spi"
`,
			},
		},
		{
			name: "rule_no_docker_in_tests_rejects_exec_docker_in_test_and_harness_packages",
			files: map[string]string{
				"server/domains/iam/internal/integration/bad_docker_test.go": `package integration_test
import (
	"os/exec"
	"testing"
)
func TestBad(t *testing.T) {
	_ = exec.Command("docker", "run", "postgres:18-alpine")
}
`,
			},
			wantRule: "rule_no_docker_in_tests",
		},
		{
			name: "rule_no_docker_in_tests_allows_bench_tool_and_non_docker_exec_in_tests",
			files: map[string]string{
				"server/tools/bench/benchlib/pgcluster.go": `package benchlib
import (
	"context"
	"os/exec"
)
func startBench(ctx context.Context) {
	_ = exec.CommandContext(ctx, "docker", "info")
}
`,
				"server/e2e/ok_exec_test.go": `package e2e_test
import (
	"context"
	"os/exec"
	"testing"
)
func TestOK(t *testing.T) {
	_ = exec.Command("git", "status")
	_ = exec.CommandContext(context.Background(), "go", "version")
}
`,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := evaluateBoundaries(tc.files)
			if err != nil {
				t.Fatalf("unexpected parse error: %v", err)
			}

			if tc.wantRule == "" {
				if len(got) > 0 {
					t.Fatalf("expected 0 violations, got %v", got)
				}
				return
			}

			matched := false
			for _, v := range got {
				if v.Rule == tc.wantRule {
					matched = true
					break
				}
			}
			if !matched {
				t.Fatalf("expected violation matching %q, got %v", tc.wantRule, got)
			}
		})
	}
}

func TestAgentCLIRejectsNonCustomerImports(t *testing.T) {
	t.Parallel()
	for _, pkg := range []string{
		ossModulePath + "/server/domains/agentsession/public",
		ossModulePath + "/server/kernel/db",
		ossModulePath + "/server/bootstrap",
		ossModulePath + "/api/gen/go/memoh/iam/authz/v1",
		ossModulePath + "/cli/toolcli",
		"example.com/api/gen/go/admin/v1/adminv1connect",
		"database/sql",
		"github.com/jackc/pgx/v5/pgxpool",
		"github.com/redis/go-redis/v9",
		"github.com/redis/rueidis",
		"github.com/redis/rueidis/rueidisotel",
		"github.com/riverqueue/river",
		"github.com/riverqueue/river/riverdriver/riverpgxv5",
		"example.com/other/client",
	} {
		files := map[string]string{
			"cli/agentcli/internal/client/unsafe_test.go": "package client\nimport _ \"" + pkg + "\"",
		}
		got, err := evaluateBoundaries(files)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, violation := range got {
			if violation.Rule == ruleAgentCLIImports {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected %s for %q, got %v", ruleAgentCLIImports, pkg, got)
		}
	}
}

func TestPublicAPINoLeakedTypes(t *testing.T) {
	t.Parallel()

	violations, err := policy.CheckExportedAPILeaks(t.Context(), "../..", "github.com/felinics/memoh/v2", true)
	if err != nil {
		t.Fatalf("check exported API leaks: %v", err)
	}
	for _, v := range violations {
		t.Error(v)
	}
}

func TestStoreAPINoPersistenceLeaks(t *testing.T) {
	t.Parallel()

	violations, err := policy.CheckStoreAPIPurity(t.Context(), "../..", "github.com/felinics/memoh/v2")
	if err != nil {
		t.Fatalf("check store API purity: %v", err)
	}
	for _, v := range violations {
		t.Error(v)
	}
}

func TestPublicAPIGoDocCoverage(t *testing.T) {
	t.Parallel()

	violations, err := policy.CheckGoDocCoverage("../..", "github.com/felinics/memoh/v2", true)
	if err != nil {
		t.Fatalf("check GoDoc coverage: %v", err)
	}
	for _, v := range violations {
		t.Error(v)
	}
}

func TestContractPurityRulesInMemory(t *testing.T) {
	t.Parallel()

	t.Run("detects_unexported_and_internal_type_leaks", func(t *testing.T) {
		t.Parallel()

		fset := token.NewFileSet()
		src := `package public

import "github.com/felinics/memoh/v2/server/policy/testdata_unused_placeholder"
`
		_ = src
		internalPkg := types.NewPackage("github.com/felinics/memoh/v2/server/domains/iam/internal/domain", "domain")
		secretObj := types.NewTypeName(token.NoPos, internalPkg, "Secret", nil)
		secretNamed := types.NewNamed(secretObj, types.Typ[types.String], nil)
		internalPkg.Scope().Insert(secretObj)
		internalPkg.MarkComplete()

		pubFile, err := parser.ParseFile(fset, "pub.go", `package public
type hidden struct{ ID string }
type Config struct {
	Hidden hidden
}
func NewHidden() *hidden { return nil }
`, 0)
		if err != nil {
			t.Fatalf("parse pub.go: %v", err)
		}
		conf := types.Config{Importer: importer.Default()}
		pubPkg, err := conf.Check("github.com/felinics/memoh/v2/server/domains/iam/public", fset, []*ast.File{pubFile}, nil)
		if err != nil {
			t.Fatalf("typecheck pub.go: %v", err)
		}
		// Add a synthetic function exposing an internal/ type to verify internal leak detection.
		sig := types.NewSignatureType(nil, nil, nil, nil, types.NewTuple(types.NewVar(token.NoPos, pubPkg, "", secretNamed)), false)
		pubPkg.Scope().Insert(types.NewFunc(token.NoPos, pubPkg, "LeakInternal", sig))

		leaks := policy.FindPackageTypeLeaks(pubPkg)
		if len(leaks) != 3 {
			t.Fatalf("expected 3 leak violations, got %d: %v", len(leaks), leaks)
		}
	})

	t.Run("detects_missing_and_valid_godoc_comments", func(t *testing.T) {
		t.Parallel()

		missing, err := policy.CheckPackageSourcesGoDoc("server/domains/demo/public", "github.com/felinics/memoh/v2/server/domains/demo/public", map[string]string{
			"api.go": `package public

type Item struct {
	ID string
}

func (i Item) Name() string { return i.ID }

func NewItem() Item { return Item{} }
`,
		})
		if err != nil {
			t.Fatalf("check missing godoc: %v", err)
		}
		if len(missing) != 4 {
			t.Fatalf("expected 4 missing GoDoc violations (type, field, method, func), got %d: %v", len(missing), missing)
		}

		clean, err := policy.CheckPackageSourcesGoDoc("server/domains/demo/public", "github.com/felinics/memoh/v2/server/domains/demo/public", map[string]string{
			"api.go": `package public

// Item represents a demo item.
type Item struct {
	// ID identifies the item.
	ID string
}

// Name returns the item's identifier.
func (i Item) Name() string { return i.ID }

// NewItem creates an empty Item.
func NewItem() Item { return Item{} }
`,
		})
		if err != nil {
			t.Fatalf("check clean godoc: %v", err)
		}
		if len(clean) != 0 {
			t.Fatalf("expected 0 GoDoc violations, got %v", clean)
		}
	})
}

func TestKernelNoCommercialLiterals(t *testing.T) {
	t.Parallel()

	files, err := loadLiveRepo("../..")
	if err != nil {
		t.Fatalf("load repository sources: %v", err)
	}
	violations, err := evaluateKernelRule1(files)
	if err != nil {
		t.Fatalf("evaluate kernel naming rule: %v", err)
	}
	for _, v := range violations {
		t.Error(v)
	}
}

func TestProtoPackageNamingAndSources(t *testing.T) {
	t.Parallel()

	for _, v := range policy.CheckProtoSources("../../api/proto", "../../api/proto-internal") {
		t.Error(v)
	}
	for _, v := range policy.CheckProtoPackagePrefixes("memoh.", []string{"memoh.cloud."}, "../../api/proto", "../../api/proto-internal") {
		t.Error(v)
	}
	for _, v := range policy.CheckProtoRootCollisions([]string{"../../api/proto"}, []string{"../../api/proto-internal"}) {
		t.Error(v)
	}
}

func TestOpenSourceDevOpsAndCIHaveNoStaffOrAdminPlaneLeaks(t *testing.T) {
	t.Parallel()

	root, err := os.OpenRoot("../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	forbiddenTokens := []string{
		":18081",
		":4210",
		"DEV_ADMIN_PORT",
		"DEV_CONSOLE_PORT",
		"__ADMIN_PORT__",
		"MEMOH_ADMIN_",
		"memoh-staff-dev",
		"iam_staff_users",
		"/admin/auth/",
		"-admin-url",
		"Admin API",
	}

	scanTargets := []string{
		"deploy",
		".mise",
		".github",
		"docs",
		"server/tools",
		"server/cmd/seed",
		"mise.toml",
		"README.md",
		"README_CN.md",
	}

	for _, target := range scanTargets {
		if _, statErr := root.Stat(target); statErr != nil {
			continue
		}
		walkErr := fs.WalkDir(root.FS(), target, func(name string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			if d.IsDir() {
				base := d.Name()
				if base == "node_modules" || base == "dist" || base == "tmp" {
					return fs.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() || path.Base(name) == ".worktree.env" {
				return nil
			}
			raw, rErr := root.ReadFile(name)
			if rErr != nil {
				return rErr
			}
			text := string(raw)
			for _, token := range forbiddenTokens {
				if strings.Contains(text, token) {
					t.Errorf("OSS file %s must not contain staff/admin-plane token %q", name, token)
				}
			}
			return nil
		})
		if walkErr != nil {
			t.Fatalf("walk %s: %v", target, walkErr)
		}
	}
}

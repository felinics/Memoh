package policy

import (
	"slices"
	"testing"
)

func TestDomainLayerAndModuleDBHandleRules(t *testing.T) {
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
	extRules := Rules{
		Module:      modulePath + "/extension",
		ContextDirs: []string{"server/domains", "server/bootstrap"},
		ErrorDirs:   []string{"server/domains", "server/bootstrap"},
	}

	cases := []struct {
		name      string
		rules     Rules
		files     map[string]string
		wantRule  string
		wantCount int
	}{
		{
			name:  "separates_managed_and_management_commands",
			rules: ossRules,
			files: map[string]string{
				"cli/toolclient/run.go":   "package toolclient\nimport _ \"" + modulePath + "/cli/memohcli/runtime\"",
				"cli/memohcli/app.go":     "package memohcli\nimport _ \"" + modulePath + "/cli/agentcli\"",
				"daemon/launcher/main.go": "package main\nimport _ \"" + modulePath + "/cli/memohcli\"",
				"daemon/launcher/cmd.go":  "package main\nimport _ \"" + modulePath + "/cli/toolclient\"",
			},
			wantRule:  ruleBannedImport,
			wantCount: 4,
		},
		{
			name:  "allows_jobs_importing_kernel_jobs_and_service",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/jobs/worker.go": `package jobs
import (
	_ "github.com/felinics/memoh/v2/server/domains/iam/internal/service/auth"
	_ "github.com/felinics/memoh/v2/server/kernel/jobs"
)
`,
			},
		},
		{
			name:  "rule_no_raw_river_allows_kernel_jobs_packages",
			rules: ossRules,
			files: map[string]string{
				"server/kernel/jobs/jobs.go": `package jobs
import (
	_ "github.com/riverqueue/river"
	_ "github.com/riverqueue/river/riverdriver/riverpgxv5"
	_ "github.com/riverqueue/river/rivertype"
)
`,
			},
		},
		{
			name:  "rule_no_raw_river_rejects_domain_jobs_importing_river",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/jobs/worker.go": `package jobs
import _ "github.com/riverqueue/river"
`,
			},
			wantRule: ruleNoRawRiver,
		},
		{
			name:  "rule_no_raw_river_rejects_domain_jobs_importing_rivertype",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/jobs/types.go": `package jobs
import _ "github.com/riverqueue/river/rivertype"
`,
			},
			wantRule: ruleNoRawRiver,
		},
		{
			name:  "rule_no_raw_river_rejects_host_domain_jobs_importing_river",
			rules: hostRules,
			files: map[string]string{
				"server/domains/orders/internal/jobs/renewals.go": `package jobs
import _ "github.com/riverqueue/river"
`,
			},
			wantRule: ruleNoRawRiver,
		},
		{
			name:  "rule_no_raw_river_rejects_kernel_events_importing_river",
			rules: ossRules,
			files: map[string]string{
				"server/kernel/events/worker.go": `package events
import _ "github.com/riverqueue/river"
`,
			},
			wantRule: ruleNoRawRiver,
		},
		{
			name:  "rule_no_raw_river_rejects_bootstrap_importing_river",
			rules: ossRules,
			files: map[string]string{
				"server/bootstrap/bootstrap.go": `package bootstrap
import _ "github.com/riverqueue/river"
`,
			},
			wantRule: ruleNoRawRiver,
		},
		{
			name:  "rule_no_raw_river_rejects_host_bootstrap_importing_river",
			rules: hostRules,
			files: map[string]string{
				"server/bootstrap/bootstrap.go": `package bootstrap
import _ "github.com/riverqueue/river"
`,
			},
			wantRule: ruleNoRawRiver,
		},
		{
			name:  "rule_no_raw_sentry_allows_oss_kernel_telemetry_packages",
			rules: ossRules,
			files: map[string]string{
				"server/kernel/telemetry/errtrack.go": `package telemetry
import _ "github.com/getsentry/sentry-go"
`,
				"server/kernel/telemetry/sub/hook.go": `package sub
import _ "github.com/getsentry/sentry-go/http"
`,
			},
		},
		{
			name:  "rule_no_raw_sentry_rejects_oss_domain_importing_sentry",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_sentry.go": `package auth
import _ "github.com/getsentry/sentry-go"
`,
			},
			wantRule: ruleNoRawSentry,
		},
		{
			name:  "rule_no_raw_sentry_rejects_oss_bootstrap_importing_sentry_subpkg",
			rules: ossRules,
			files: map[string]string{
				"server/bootstrap/bad_sentry.go": `package bootstrap
import _ "github.com/getsentry/sentry-go/http"
`,
			},
			wantRule: ruleNoRawSentry,
		},
		{
			name:  "rule_no_raw_sentry_rejects_oss_non_telemetry_kernel_and_cmd",
			rules: ossRules,
			files: map[string]string{
				"server/kernel/jobs/bad_sentry.go": `package jobs
import _ "github.com/getsentry/sentry-go"
`,
				"server/cmd/memoh-oss/bad_sentry.go": `package main
import _ "github.com/getsentry/sentry-go"
`,
			},
			wantRule:  ruleNoRawSentry,
			wantCount: 2,
		},
		{
			name:  "rule_no_raw_sentry_rejects_host_domain_bootstrap_and_fake_telemetry",
			rules: hostRules,
			files: map[string]string{
				"server/domains/orders/internal/service/checkout/bad_sentry.go": `package checkout
import _ "github.com/getsentry/sentry-go"
`,
				"server/bootstrap/bad_sentry.go": `package bootstrap
import _ "github.com/getsentry/sentry-go/http"
`,
				"server/kernel/telemetry/fake.go": `package telemetry
import _ "github.com/getsentry/sentry-go"
`,
			},
			wantRule:  ruleNoRawSentry,
			wantCount: 3,
		},
		{
			name:  "rejects_service_importing_internal_ports",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/service/bad_ports.go": `package service
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
`,
				"server/domains/iam/internal/service/auth/bad_ports.go": `package auth
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
`,
			},
			wantRule:  "rule4_domain_layer_import",
			wantCount: 2,
		},
		{
			name:  "rejects_jobs_importing_store",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/jobs/bad_store.go": `package jobs
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/store"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "rejects_jobs_importing_transport",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/jobs/bad_transport.go": `package jobs
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/transport"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "rejects_jobs_importing_db_raw",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/jobs/bad_raw.go": `package jobs
import _ "github.com/felinics/memoh/v2/server/kernel/db/raw"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "rejects_consumer_importing_store_or_pgx",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/consumer/bad.go": `package consumer
import _ "github.com/jackc/pgx/v5"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "rejects_arbitrary_internal_subpkg_importing_store",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/helper/bad.go": `package helper
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/store"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "rejects_legacy_seed_importing_store",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/seed/bad_store.go": `package seed
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/store"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "rejects_extension_module_gen_proto_in_public_via_rules_module",
			rules: extRules,
			files: map[string]string{
				"server/domains/demo/public/bad_proto.go": `package public
import _ "github.com/felinics/memoh/v2/extension/api/gen/go/memoh/demo/v1"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "rejects_exported_module_method_taking_db_tx_in_non_module_root_file",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/federation.go": `package iam
import (
	"context"
	"github.com/felinics/memoh/v2/server/kernel/db"
)
type Module struct{}
func (m *Module) LinkTx(ctx context.Context, tx db.Tx) error { return nil }
`,
			},
			wantRule: ruleCrossDomainDBTx,
		},
		{
			name:  "rejects_exported_module_method_taking_db_write_tx",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/module.go": `package iam
import (
	"context"
	"github.com/felinics/memoh/v2/server/kernel/db"
)
type Module struct{}
func (m *Module) Check(ctx context.Context, tx db.WriteTx) error { return nil }
`,
			},
			wantRule: ruleCrossDomainDBTx,
		},
		{
			name:  "rejects_public_contract_referencing_db_scoped_reader",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/public/bad_reader.go": `package public
import (
	"context"
	"github.com/felinics/memoh/v2/server/kernel/db"
)
type Hook func(ctx context.Context, r db.ScopedReader) error
`,
			},
			wantRule: ruleCrossDomainDBTx,
		},
		{
			name:  "rejects_ctx_with_value_smuggling_db_scoped_reader",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_ctx.go": `package auth
import (
	"context"
	"github.com/felinics/memoh/v2/server/kernel/db"
)
type qKey struct{}
func smuggle(ctx context.Context, r db.ScopedReader) context.Context {
	return context.WithValue(ctx, qKey{}, r)
}
`,
			},
			wantRule: "rule2_no_ctx_tx",
		},
		{
			name:  "rejects_exported_module_method_returning_db_pool_in_seed_dev_file",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/seed_dev.go": `package iam
import "github.com/felinics/memoh/v2/server/kernel/db"
type Module struct{}
func (m *Module) PoolHandle() *db.Pool { return nil }
`,
			},
			wantRule: ruleCrossDomainDBTx,
		},
		{
			name:  "allows_constructor_and_test_files_in_domain_root",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/wiring.go": `package iam
import "github.com/felinics/memoh/v2/server/kernel/db"
type Module struct{}
func New(pool *db.Pool) *Module { return &Module{} }
func (m *Module) helper(tx db.Tx) error { return nil }
`,
				"server/domains/iam/helpers_test.go": `package iam
import "github.com/felinics/memoh/v2/server/kernel/db"
func (m *Module) TestOnly(tx db.Tx) error { return nil }
`,
			},
		},
		// --- Route A SPI import rules & Single-Tx Rule ---
		{
			name:  "allows_spi_importing_kernel_db_scoped_reader_and_tx",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/spi/admission.go": `package spi
import (
	"context"
	"github.com/felinics/memoh/v2/server/kernel/db"
)
type Hook func(ctx context.Context, r db.ScopedReader, tx db.Tx) error
`,
			},
		},
		{
			name:  "rejects_spi_importing_internal_or_pgx_or_raw",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/spi/bad_internal.go": `package spi
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "rejects_spi_importing_pgx",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/spi/bad_pgx.go": `package spi
import _ "github.com/jackc/pgx/v5"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "allows_own_domain_and_bootstrap_importing_spi",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/module.go": `package iam
import iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
type Module struct{}
func (m *Module) Ext() iamspi.Extension { return iamspi.Extension{} }
`,
				"server/domains/iam/internal/service/oauth/service.go": `package oauth
import _ "github.com/felinics/memoh/v2/server/domains/iam/spi"
`,
				"server/bootstrap/bootstrap.go": `package bootstrap
import _ "github.com/felinics/memoh/v2/server/domains/iam/spi"
`,
			},
		},
		{
			name:  "allows_host_module_domains_and_bootstrap_importing_oss_spi",
			rules: hostRules,
			files: map[string]string{
				"server/bootstrap/bootstrap.go": `package bootstrap
import (
	_ "github.com/example/host/server/domains/ops/spi"
	_ "github.com/felinics/memoh/v2/server/domains/iam/spi"
)
`,
				"server/domains/orders/module.go": `package orders
import iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
type Module struct{}
func (m *Module) TenantAdmissionMiddlewares() iamspi.TenantAdmissionMiddlewares { return iamspi.TenantAdmissionMiddlewares{} }
`,
			},
		},
		{
			name:  "rejects_peer_oss_domain_importing_spi",
			rules: ossRules,
			files: map[string]string{
				"server/domains/notifications/module.go": `package notifications
import _ "github.com/felinics/memoh/v2/server/domains/iam/spi"
`,
			},
			wantRule: ruleSPIImport,
		},
		{
			name:  "rejects_kernel_importing_spi",
			rules: ossRules,
			files: map[string]string{
				"server/kernel/app/bad.go": `package app
import _ "github.com/felinics/memoh/v2/server/domains/iam/spi"
`,
			},
			wantRule: ruleSPIImport,
		},
		{
			name:  "rejects_peer_host_domain_importing_host_domain_spi",
			rules: hostRules,
			files: map[string]string{
				"server/domains/orders/module.go": `package orders
import _ "github.com/example/host/server/domains/ops/spi"
`,
			},
			wantRule: ruleSPIImport,
		},
		{
			name:  "allows_oss_e2e_harness_importing_oss_spi",
			rules: ossRules,
			files: map[string]string{
				"server/e2e/harness/mailer.go": `package harness
import _ "github.com/felinics/memoh/v2/server/domains/iam/spi"
`,
			},
		},
		{
			name:  "rejects_non_harness_e2e_importing_oss_spi",
			rules: ossRules,
			files: map[string]string{
				"server/e2e/iam_test.go": `package e2e_test
import _ "github.com/felinics/memoh/v2/server/domains/iam/spi"
`,
			},
			wantRule: ruleSPIImport,
		},
		{
			name:  "rejects_host_e2e_harness_importing_host_spi",
			rules: hostRules,
			files: map[string]string{
				"server/e2e/harness/bad.go": `package harness
import _ "github.com/example/host/server/domains/ops/spi"
`,
			},
			wantRule: ruleSPIImport,
		},
		{
			name:  "rejects_public_package_importing_spi",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/public/bad_spi.go": `package public
import _ "github.com/felinics/memoh/v2/server/domains/iam/spi"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		// --- Progressive domain service layout: flat internal/service/ root and config.go are allowed ---
		{
			name:  "allows_flat_service_root_and_config_go_in_oss_and_host",
			rules: ossRules,
			files: map[string]string{
				"server/domains/site/internal/service/service.go": `package service
type Service struct{}
`,
				"server/domains/site/internal/service/config.go": `package service
type Config struct{}
`,
				"server/domains/iam/internal/service/auth/service.go": `package auth
type Service struct{}
`,
				"server/domains/iam/internal/service/auth/config.go": `package auth
type Config struct{}
`,
				"server/domains/iam/internal/service/smoke_test.go": `package service_test
`,
				"server/domains/iam/config.go": `package iam
type Config struct{}
`,
			},
		},
		{
			name:  "allows_flat_service_root_in_host_domain",
			rules: hostRules,
			files: map[string]string{
				"server/domains/orders/internal/service/ledger.go": `package service
type LedgerService struct{}
`,
			},
		},
		// --- Direct service -> exact store & otel/metric; wiring -> exact store; universal sqlcgen ban; store reverse-dep ban ---
		{
			name:  "allows_service_importing_exact_store_and_otel_metric",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/service/service.go": `package service
import (
	_ "go.opentelemetry.io/otel/metric"
	_ "github.com/felinics/memoh/v2/server/domains/iam/internal/store"
)
`,
				"server/domains/iam/internal/service/auth/service.go": `package auth
import (
	_ "go.opentelemetry.io/otel/metric"
	_ "github.com/felinics/memoh/v2/server/domains/iam/internal/store"
)
`,
			},
		},
		{
			name:  "rejects_service_importing_store_sqlcgen_in_prod_and_test",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_sqlcgen.go": `package auth
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
`,
				"server/domains/iam/internal/service/auth/bad_sqlcgen_test.go": `package auth_test
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
`,
			},
			wantRule:  "rule4_domain_layer_import",
			wantCount: 2,
		},
		{
			name:  "allows_wiring_importing_exact_store_and_domain_internals",
			rules: hostRules,
			files: map[string]string{
				"server/domains/orders/internal/wiring/wiring.go": `package wiring
import (
	_ "github.com/example/host/server/domains/orders/internal/domain"
	_ "github.com/example/host/server/domains/orders/internal/gateway/vendor"
	_ "github.com/example/host/server/domains/orders/internal/metrics"
	_ "github.com/example/host/server/domains/orders/internal/service/checkout"
	_ "github.com/example/host/server/domains/orders/internal/store"
)
`,
			},
		},
		{
			name:  "rejects_wiring_importing_sqlcgen_store_subpkg_transport_pgx_or_raw",
			rules: hostRules,
			files: map[string]string{
				"server/domains/orders/internal/wiring/bad_sqlcgen.go": `package wiring
import _ "github.com/example/host/server/domains/orders/internal/store/sqlcgen"
`,
				"server/domains/orders/internal/wiring/bad_store_sub.go": `package wiring
import _ "github.com/example/host/server/domains/orders/internal/store/helper"
`,
				"server/domains/orders/internal/wiring/bad_transport.go": `package wiring
import _ "github.com/example/host/server/domains/orders/internal/transport"
`,
				"server/domains/orders/internal/wiring/bad_pgx.go": `package wiring
import _ "github.com/jackc/pgx/v5"
`,
				"server/domains/orders/internal/wiring/bad_raw.go": `package wiring
import _ "github.com/felinics/memoh/v2/server/kernel/db/raw"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "rejects_sqlcgen_import_from_every_domain_layer_outside_store",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/module.go": `package iam
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
`,
				"server/domains/iam/public/bad.go": `package public
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
`,
				"server/domains/iam/spi/bad.go": `package spi
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
`,
				"server/domains/iam/internal/domain/bad.go": `package domain
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
`,
				"server/domains/iam/internal/wiring/bad.go": `package wiring
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
`,
				"server/domains/iam/internal/service/bad.go": `package service
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
`,
				"server/domains/iam/internal/transport/bad.go": `package transport
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
`,
				"server/domains/iam/internal/jobs/bad.go": `package jobs
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
`,
				"server/domains/iam/internal/integration/bad_test.go": `package integration_test
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
`,
			},
			wantRule:  "rule4_domain_layer_import",
			wantCount: 9,
		},
		{
			name:  "allows_store_importing_own_sqlcgen_and_domain_and_kernel_db",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/store/store.go": `package store
import (
	_ "github.com/jackc/pgx/v5"
	_ "github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	_ "github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
	_ "github.com/felinics/memoh/v2/server/kernel/db"
	_ "github.com/felinics/memoh/v2/server/kernel/db/raw"
)
`,
			},
		},
		{
			name:  "rejects_non_test_store_reverse_imports",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/store/bad_service.go": `package store
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/service/auth"
`,
				"server/domains/iam/internal/store/bad_transport.go": `package store
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/transport"
`,
				"server/domains/iam/internal/store/bad_jobs.go": `package store
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/jobs"
`,
				"server/domains/iam/internal/store/bad_connect.go": `package store
import _ "connectrpc.com/connect"
`,
				"server/domains/iam/internal/store/bad_connect_v2.go": `package store
import _ "connectrpc.com/connect/v2/connecthttp"
`,
				"server/domains/iam/internal/store/bad_protobuf.go": `package store
import _ "google.golang.org/protobuf/proto"
`,
				"server/domains/iam/internal/store/bad_apigen.go": `package store
import _ "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
`,
				"server/domains/iam/internal/store/bad_httpkit.go": `package store
import _ "github.com/felinics/memoh/v2/server/kernel/httpkit"
`,
			},
			wantRule:  "rule4_domain_layer_import",
			wantCount: 8,
		},
		{
			name:  "rejects_non_test_store_importing_river",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/store/bad_river.go": `package store
import _ "github.com/riverqueue/river"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "allows_store_test_importing_domain_root_but_still_rejects_transport",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/store/ok_rls_test.go": `package store_test
import _ "github.com/felinics/memoh/v2/server/domains/iam"
`,
				"server/domains/iam/internal/store/bad_transport_test.go": `package store_test
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/transport"
`,
			},
			wantRule:  "rule4_domain_layer_import",
			wantCount: 1,
		},
		// --- Single-domain internal/integration/: test-only, own internals + pgx allowed, raw, bootstrap & cross-domain forbidden ---
		{
			name:  "integration_allows_test_importing_own_store_and_pgx",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/integration/lifecycle_pg_test.go": `package integration_test
import (
	_ "github.com/jackc/pgx/v5"
	_ "github.com/felinics/memoh/v2/server/domains/iam/internal/store"
)
`,
			},
		},
		{
			name:  "integration_rejects_non_test_go_file",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/integration/helper.go": `package integration
import _ "context"
type Helper struct{}
`,
			},
			wantRule:  ruleIntegrationTestOnly,
			wantCount: 1,
		},
		{
			name:  "integration_rejects_raw_db_import",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/integration/bad_raw_test.go": `package integration_test
import _ "github.com/felinics/memoh/v2/server/kernel/db/raw"
`,
			},
			wantRule: "rule4_db_raw_allowlist",
		},
		{
			name:  "integration_rejects_bootstrap_import_oss",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/integration/bad_bootstrap_test.go": `package integration_test
import _ "github.com/felinics/memoh/v2/server/bootstrap"
`,
			},
			wantRule:  "rule4_domain_layer_import",
			wantCount: 1,
		},
		{
			name:  "integration_rejects_bootstrap_import_host",
			rules: hostRules,
			files: map[string]string{
				"server/domains/orders/internal/integration/bad_bootstrap_test.go": `package integration_test
import (
	_ "github.com/example/host/server/bootstrap"
	_ "github.com/felinics/memoh/v2/server/bootstrap"
)
`,
			},
			wantRule:  "rule4_domain_layer_import",
			wantCount: 2,
		},
		{
			name:  "integration_rejects_cross_domain_internal_import",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/integration/bad_cross_test.go": `package integration_test
import _ "github.com/felinics/memoh/v2/server/domains/notifications/internal/store"
`,
			},
			wantRule: "rule4_cross_domain_import",
		},
		// --- Rule: tests and test-support packages must never invoke docker via os/exec ---
		{
			name:  "rule_no_docker_in_tests_rejects_command_and_command_context_across_scopes",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/integration/bad_docker_pg_test.go": `package integration_test
import (
	"os/exec"
	"testing"
)
func TestBad(t *testing.T) {
	_ = exec.Command("docker", "run", "postgres:18-alpine")
}
`,
				"server/kernel/db/dbtest/bad_docker.go": `package dbtest
import (
	"context"
	osexec "os/exec"
)
func start(ctx context.Context) {
	_ = osexec.CommandContext(ctx, "docker", "info")
}
`,
				"server/e2e/harness/bad_docker.go": `package harness
import . "os/exec"
const dockerBin = "/usr/bin/docker"
func bad() {
	_ = Command(dockerBin, "ps")
}
`,
				"server/tools/bench/benchlib/bad_bench_test.go": `package benchlib
import (
	"context"
	"os/exec"
	"testing"
)
func TestBadBench(t *testing.T) {
	_ = exec.CommandContext(context.Background(), "docker", "rm", "-f", "abc")
	_ = exec.Command("docker-compose", "up", "-d")
	_, _ = exec.LookPath("docker")
}
`,
				"server/bootstrap/bad_bootstrap_docker.go": `package bootstrap
import "os/exec"
func probe() {
	_, _ = exec.LookPath("docker-compose.exe")
}
`,
			},
			wantRule:  ruleNoDockerInTests,
			wantCount: 7,
		},
		{
			name: "rule_no_docker_in_tests_rejects_host_extra_test_dirs",
			rules: Rules{
				Module:             hostRules.Module,
				HostModulePrefixes: hostRules.HostModulePrefixes,
				NoDockerDirs:       []string{"server/internal/hosttest"},
			},
			files: map[string]string{
				"server/internal/hosttest/pgtest/bad_docker.go": `package pgtest
import (
	"context"
	osexec "os/exec"
)
func boot(ctx context.Context) {
	_ = osexec.CommandContext(ctx, "docker", "run", "postgres:18-alpine")
}
`,
			},
			wantRule:  ruleNoDockerInTests,
			wantCount: 1,
		},
		{
			name:  "rule_no_docker_in_tests_allows_non_test_bench_cli_and_non_docker_exec_in_tests",
			rules: ossRules,
			files: map[string]string{
				"server/tools/bench/benchlib/pgcluster.go": `package benchlib
import (
	"context"
	"os/exec"
)
func startBench(ctx context.Context) {
	_ = exec.CommandContext(ctx, "docker", "run", "-d", "postgres:18-alpine")
}
`,
				"server/domains/iam/internal/integration/ok_non_docker_test.go": `package integration_test
import (
	"context"
	"os/exec"
	"testing"
)
func TestNonDockerExec(t *testing.T) {
	_ = exec.Command("go", "env")
	_ = exec.CommandContext(context.Background(), "git", "rev-parse", "HEAD")
}
`,
			},
		},
		// --- Rule D: internal/metrics/** isolation ---
		{
			name:  "rule_d_allows_clean_metrics_imports",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/metrics/metrics.go": `package metrics
import (
	_ "go.opentelemetry.io/otel/metric"
	_ "github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
)
`,
			},
		},
		{
			name:  "rule_d_rejects_metrics_importing_service_or_httpkit_or_connect",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/metrics/bad_service.go": `package metrics
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/service/auth"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "rule_d_rejects_metrics_importing_httpkit",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/metrics/bad_http.go": `package metrics
import _ "github.com/felinics/memoh/v2/server/kernel/httpkit"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		// --- Rule E: extended internal/service/** bans ---
		{
			name:  "rule_e_rejects_service_importing_httpkit",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_http.go": `package auth
import _ "github.com/felinics/memoh/v2/server/kernel/httpkit"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "rule_e_rejects_service_importing_webauthn",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/service/factors/bad_webauthn.go": `package factors
import _ "github.com/go-webauthn/webauthn/webauthn"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "rule_e_rejects_host_service_importing_unlisted_gateway_vendor_adapter",
			rules: hostRules,
			files: map[string]string{
				"server/domains/orders/internal/service/checkout/bad_vendor.go": `package checkout
import _ "github.com/example/host/server/domains/orders/internal/gateway/vendor"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "rule_e_rejects_host_service_importing_unlisted_messaging_adapter",
			rules: hostRules,
			files: map[string]string{
				"server/domains/helpdesk/internal/service/ticket/bad_bridge.go": `package ticket
import _ "github.com/example/host/server/domains/helpdesk/internal/messaging"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "rule_e_rejects_host_service_importing_unlisted_mailer_adapter",
			rules: hostRules,
			files: map[string]string{
				"server/domains/notifications/internal/service/email/bad_mailer.go": `package email
import _ "github.com/example/host/server/domains/notifications/internal/mailer"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "rule_e_rejects_oss_service_importing_provider",
			rules: ossRules,
			files: map[string]string{
				"server/domains/notifications/internal/service/email/bad_provider.go": `package email
import _ "github.com/felinics/memoh/v2/server/domains/notifications/internal/provider"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "rule_e_rejects_oss_service_importing_oauthprov",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/service/federation/bad_oauthprov.go": `package federation
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/oauthprov"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name: "rule_e_allows_exact_whitelisted_internal_pkg_but_rejects_subpackage",
			rules: Rules{
				Module:             exampleHostModule,
				HostModulePrefixes: []string{exampleHostModule},
				ContextDirs:        []string{"server/domains", "server/bootstrap"},
				ErrorDirs:          []string{"server/domains", "server/bootstrap"},
				AllowedServiceInternalPackages: map[string][]string{
					"orders": {"gateway", "tax"},
				},
			},
			files: map[string]string{
				"server/domains/orders/internal/service/checkout/ok_internal.go": `package checkout
import (
	_ "github.com/example/host/server/domains/orders/internal/domain"
	_ "github.com/example/host/server/domains/orders/internal/metrics"
	_ "github.com/example/host/server/domains/orders/internal/store"
	_ "github.com/example/host/server/domains/orders/internal/service/shared"
	_ "github.com/example/host/server/domains/orders/internal/gateway"
	_ "github.com/example/host/server/domains/orders/internal/tax"
)
`,
				"server/domains/orders/internal/service/checkout/bad_vendor_subpkg.go": `package checkout
import _ "github.com/example/host/server/domains/orders/internal/tax/vendor"
`,
			},
			wantRule:  "rule4_domain_layer_import",
			wantCount: 1,
		},
		{
			name: "rule_e_allows_promoted_templates_in_prod_and_test_and_test_helpers_in_tests_only",
			rules: Rules{
				Module:      modulePath,
				ContextDirs: []string{"server/domains", "server/bootstrap"},
				ErrorDirs:   []string{"server/domains", "server/kernel", "server/bootstrap", "cli/clikit"},
				AllowedServiceInternalPackages: map[string][]string{
					"notifications": {"templates"},
				},
			},
			files: map[string]string{
				"server/domains/notifications/internal/service/inbox/ok_templates.go": `package inbox
import _ "github.com/felinics/memoh/v2/server/domains/notifications/internal/templates"
`,
				"server/domains/notifications/internal/service/inbox/inbox_test.go": `package inbox_test
import (
	_ "github.com/felinics/memoh/v2/server/domains/notifications/internal/notiftest"
	_ "github.com/felinics/memoh/v2/server/domains/notifications/internal/templates"
)
`,
			},
		},
		{
			name:  "rule_e_rejects_test_helper_package_in_non_test_service_file",
			rules: ossRules,
			files: map[string]string{
				"server/domains/notifications/internal/service/inbox/bad_helper.go": `package inbox
import _ "github.com/felinics/memoh/v2/server/domains/notifications/internal/notiftest"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		// --- Rule G: domain root exported symbols must not reference internal/* ---
		{
			name:  "rule_g_allows_unexported_internal_fields_and_public_spi_exports",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/module.go": `package iam
import (
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/auth"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
)
type Module struct {
	authSvc *auth.Service
}
func New(ext iamspi.Extension) *Module {
	return &Module{authSvc: auth.New()}
}
func (m *Module) Owner() iampub.Role { return iampub.RoleOwner }
`,
			},
		},
		{
			name:  "rule_g_rejects_exported_func_returning_internal_type",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/module.go": `package iam
import "github.com/felinics/memoh/v2/server/domains/iam/internal/service/auth"
type Module struct{}
func (m *Module) AuthService() *auth.Service { return nil }
`,
			},
			wantRule: ruleDomainRootNoInternalExports,
		},
		{
			name:  "rule_g_rejects_exported_struct_field_referencing_internal_type",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/module.go": `package iam
import "github.com/felinics/memoh/v2/server/domains/iam/internal/store"
type Dependencies struct {
	Store *store.Store
}
`,
			},
			wantRule: ruleDomainRootNoInternalExports,
		},
		{
			name:  "rule_g_rejects_exported_type_alias_in_host_domain_root",
			rules: hostRules,
			files: map[string]string{
				"server/domains/orders/module.go": `package orders
import dom "github.com/example/host/server/domains/orders/internal/domain"
type Ledger = dom.Ledger
`,
			},
			wantRule: ruleDomainRootNoInternalExports,
		},
		{
			name:  "rule_g_rejects_exported_var_referencing_internal_pkg",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/module.go": `package iam
import "github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
var DefaultPolicy = domain.DefaultPolicy
`,
			},
			wantRule: ruleDomainRootNoInternalExports,
		},
		{
			name:  "rule4_rejects_banned_legacy_encoding_json_v1_import",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_json.go": `package auth
import _ "encoding/json"
`,
			},
			wantRule: "rule4_banned_import",
		},
		{
			name:  "rule4_allows_encoding_json_v2_and_jsontext_imports",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/service/auth/ok_json.go": `package auth
import (
	_ "encoding/json/jsontext"
	_ "encoding/json/v2"
)
`,
			},
		},
		// --- Rule: OSS notifications must remain plain-text inbox + preferences without email/HTML drivers ---
		{
			name:  "rule_oss_notifications_allows_plain_text_templates_and_host_email_drivers",
			rules: ossRules,
			files: map[string]string{
				"server/domains/notifications/internal/templates/engine.go": `package templates
import _ "text/template"
`,
				"server/tools/docgen/render.go": `package docgen
import _ "html/template"
`,
			},
		},
		{
			name:  "rule_oss_notifications_allows_host_module_email_and_html_drivers",
			rules: hostRules,
			files: map[string]string{
				"server/domains/notifications/internal/provider/smtp/smtp.go": `package smtp
import (
	_ "github.com/wneessen/go-mail"
	_ "net/smtp"
)
`,
				"server/domains/notifications/internal/templates/markdown.go": `package templates
import (
	_ "html/template"
	_ "github.com/yuin/goldmark/v2/parser"
)
`,
			},
		},
		{
			name:  "rule_oss_notifications_rejects_email_and_html_driver_imports_in_prod_and_test",
			rules: ossRules,
			files: map[string]string{
				"server/domains/notifications/internal/templates/bad_html.go": `package templates
import _ "html/template"
`,
				"server/domains/notifications/internal/templates/bad_markdown.go": `package templates
import _ "github.com/yuin/goldmark/v2/parser"
`,
				"server/domains/notifications/internal/service/inbox/bad_mail.go": `package inbox
import _ "github.com/wneessen/go-mail"
`,
				"server/domains/notifications/internal/service/inbox/bad_smtp_test.go": `package inbox_test
import _ "net/smtp"
`,
			},
			wantRule:  ruleOSSNotifNoEmailDriver,
			wantCount: 4,
		},
		// --- Domain top-level subdirectory allowlist (only public/, spi/, internal/) ---
		{
			name:  "rule4_domain_top_level_subdir_rejects_unlisted_subdirs_even_without_imports",
			rules: ossRules,
			files: map[string]string{
				"server/domains/workspace/linktest/harness.go": `package linktest
type Harness struct{}
`,
				"server/domains/workspace/helpers/util_test.go": `package helpers
`,
			},
			wantRule:  ruleDomainTopLevelSubdir,
			wantCount: 2,
		},
		{
			name:  "rule4_domain_top_level_subdir_rejects_host_unlisted_subdir",
			rules: hostRules,
			files: map[string]string{
				"server/domains/orders/testkit/fake.go": `package testkit
type Fake struct{}
`,
			},
			wantRule:  ruleDomainTopLevelSubdir,
			wantCount: 1,
		},
		// --- Non-transport layers must not import connecthttp / connect / rpckit ---
		{
			name:  "rule4_rejects_default_internal_subpkg_importing_connecthttp_connect_rpckit_or_proto",
			rules: ossRules,
			files: map[string]string{
				"server/domains/workspace/internal/link/bad_connecthttp.go": `package link
import _ "connectrpc.com/connect/v2/connecthttp"
`,
				"server/domains/workspace/internal/link/bad_connect_v2.go": `package link
import _ "connectrpc.com/connect/v2"
`,
				"server/domains/workspace/internal/link/bad_rpckit.go": `package link
import _ "github.com/felinics/memoh/v2/server/kernel/rpckit"
`,
				"server/domains/workspace/internal/link/bad_proto.go": `package link
import _ "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
`,
			},
			wantRule:  "rule4_domain_layer_import",
			wantCount: 4,
		},
		{
			name:  "rule4_rejects_service_domain_public_spi_store_jobs_metrics_wiring_and_root_transport_leaks",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/service/bad_rpckit.go": `package service
import _ "github.com/felinics/memoh/v2/server/kernel/rpckit"
`,
				"server/domains/iam/internal/domain/bad_rpckit.go": `package domain
import _ "github.com/felinics/memoh/v2/server/kernel/rpckit"
`,
				"server/domains/iam/public/bad_rpckit.go": `package public
import _ "github.com/felinics/memoh/v2/server/kernel/rpckit"
`,
				"server/domains/iam/spi/bad_rpckit.go": `package spi
import _ "github.com/felinics/memoh/v2/server/kernel/rpckit"
`,
				"server/domains/iam/internal/store/bad_rpckit.go": `package store
import _ "github.com/felinics/memoh/v2/server/kernel/rpckit"
`,
				"server/domains/iam/internal/jobs/bad_rpckit.go": `package jobs
import _ "github.com/felinics/memoh/v2/server/kernel/rpckit"
`,
				"server/domains/iam/internal/metrics/bad_rpckit.go": `package metrics
import _ "github.com/felinics/memoh/v2/server/kernel/rpckit"
`,
				"server/domains/iam/internal/wiring/bad_connecthttp.go": `package wiring
import _ "connectrpc.com/connect/v2/connecthttp"
`,
				"server/domains/iam/module.go": `package iam
import _ "connectrpc.com/connect/v2/connecthttp"
`,
			},
			wantRule:  "rule4_domain_layer_import",
			wantCount: 9,
		},
		{
			name:  "rule4_allows_transport_module_root_rpckit_and_external_adapter_httpkit",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/module.go": `package iam
import _ "github.com/felinics/memoh/v2/server/kernel/rpckit"
`,
				"server/domains/iam/module_test.go": `package iam_test
import (
	_ "connectrpc.com/connect/v2"
	_ "github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)
`,
				"server/domains/iam/internal/transport/rpc.go": `package transport
import (
	_ "connectrpc.com/connect/v2"
	_ "github.com/felinics/memoh/v2/server/kernel/rpckit"
)
`,
				"server/domains/iam/internal/oauthprov/client.go": `package oauthprov
import _ "github.com/felinics/memoh/v2/server/kernel/httpkit"
`,
				"server/domains/iam/internal/integration/rpc_test.go": `package integration_test
import (
	_ "connectrpc.com/connect/v2/connecthttp"
	_ "github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)
`,
			},
		},
		// --- Rule 5 recursive same-package DB handle leak detection ---
		{
			name:  "rule5_rejects_indirect_named_func_type_leaking_db_tx_on_domain_root_and_module",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/hooks.go": `package iam
import (
	"context"
	kdb "github.com/felinics/memoh/v2/server/kernel/db"
)
type MemberRemoval func(ctx context.Context, tx kdb.Tx, userID string) error
`,
				"server/domains/iam/module.go": `package iam
type Module struct{}
func (m *Module) RegisterMemberRemoval(fn MemberRemoval) {}
`,
			},
			wantRule:  ruleCrossDomainDBTx,
			wantCount: 2,
		},
		{
			name:  "rule5_rejects_unexported_same_package_func_and_interface_leaking_db_tx_via_module_method",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/hooks.go": `package iam
import (
	"context"
	"github.com/felinics/memoh/v2/server/kernel/db"
)
type memberRemoval func(ctx context.Context, tx db.Tx) error
type txRunner interface {
	Run(ctx context.Context, r db.ScopedReader) error
}
type wrapped struct {
	Hook memberRemoval
}
`,
				"server/domains/iam/module.go": `package iam
type Module struct{}
func (m *Module) OnRemoval(w wrapped) {}
func (m *Module) WithRunner(r txRunner) {}
`,
			},
			wantRule:  ruleCrossDomainDBTx,
			wantCount: 2,
		},
		{
			name:  "rule5_rejects_dependencies_field_and_new_constructor_exposing_active_db_tx",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/module.go": `package iam
import (
	"context"
	"github.com/felinics/memoh/v2/server/kernel/db"
)
type removalHook func(ctx context.Context, tx db.Tx) error
type Dependencies struct {
	Pool      *db.Pool
	OnRemoval removalHook
}
type Module struct {
	pool *db.Pool
}
func New(deps Dependencies) *Module { return &Module{pool: deps.Pool} }
`,
			},
			wantRule:  ruleCrossDomainDBTx,
			wantCount: 2,
		},
		{
			name:  "rule5_rejects_exported_domain_root_interface_alias_and_helper_method_leaking_db_handle",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/hooks.go": `package iam
import (
	"context"
	"github.com/felinics/memoh/v2/server/kernel/db"
)
type TxHook interface {
	OnEvent(ctx context.Context, tx db.WriteTx) error
}
type AliasTx = db.Tx
type helper struct{}
func (helper) Exec(ctx context.Context, r db.Reader) error { return nil }
type Module struct{}
func (m *Module) Helper() helper { return helper{} }
`,
			},
			wantRule:  ruleCrossDomainDBTx,
			wantCount: 3,
		},
		{
			name:  "rule_g_rejects_generic_receiver_method_leaking_internal_type",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/module.go": `package iam
import "github.com/felinics/memoh/v2/server/domains/iam/internal/service/auth"
type Box[T any] struct{}
func (b *Box[T]) Service() *auth.Service { return nil }
`,
			},
			wantRule:  ruleDomainRootNoInternalExports,
			wantCount: 1,
		},
		{
			name:  "rule4_rejects_domain_root_importing_pgx_and_wiring_importing_protobuf_or_apigen",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/module.go": `package iam
import _ "github.com/jackc/pgx/v5"
`,
				"server/domains/iam/internal/wiring/bad_protobuf.go": `package wiring
import _ "google.golang.org/protobuf/proto"
`,
				"server/domains/iam/internal/wiring/bad_apigen.go": `package wiring
import _ "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
`,
			},
			wantRule:  "rule4_domain_layer_import",
			wantCount: 3,
		},
		{
			name:  "rule5_rejects_generic_receiver_untyped_var_and_new_constructor_return_leaking_db_handles",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/module.go": `package iam
import (
	"context"
	"github.com/felinics/memoh/v2/server/kernel/db"
)
type Box[T any] struct{}
func (b *Box[T]) Run(ctx context.Context, tx db.Tx) error { return nil }
type pair[K comparable, V any] struct{}
func (p *pair[K, V]) With(r db.Reader) {}
type txHelper struct{}
func (h *txHelper) Exec(tx db.WriteTx) {}
type Dependencies struct {
	Pool *db.Pool
}
type Module struct{}
func NewPool(deps Dependencies) *db.Pool { return deps.Pool }
func (m *Module) Pair() *pair[string, int] { return nil }
var RunInTx = func(ctx context.Context, tx db.Tx) error { return nil }
var ExportedHelper = &txHelper{}
`,
			},
			wantRule:  ruleCrossDomainDBTx,
			wantCount: 5,
		},
		{
			name:  "rule5_allows_non_kernel_db_package_aliased_as_db",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/module.go": `package iam
import db "example.com/custom/db"
type Module struct{}
func (m *Module) Handle(t db.Tx) {}
`,
			},
		},
		{
			name:  "rule5_allows_recursive_types_dependencies_pools_unexported_module_fields_and_spi_hooks",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/spi/hooks.go": `package spi
import (
	"context"
	"github.com/felinics/memoh/v2/server/kernel/db"
)
type MemberRemoval func(ctx context.Context, tx db.Tx) error
type Extension struct {
	OnMemberRemoval MemberRemoval
}
`,
				"server/domains/iam/module.go": `package iam
import (
	"context"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/db"
)
type Node struct {
	Next *Node
}
type Dependencies struct {
	Pool         *db.Pool
	SystemReader db.SystemReadRunner
	GlobalReader db.GlobalReader
	AdminWriter  db.Transactor
	Extension    iamspi.Extension
}
type Module struct {
	pool *db.Pool
}
func New(deps Dependencies) *Module { return &Module{pool: deps.Pool} }
func (m *Module) Tree() *Node { return nil }
func (m *Module) Ext() iamspi.Extension { return iamspi.Extension{} }
func (m *Module) internalHelper(ctx context.Context, tx db.Tx) error { return nil }
`,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := Check(tc.files, tc.rules)
			if err != nil {
				t.Fatalf("Check unexpected error: %v", err)
			}
			if tc.wantRule == "" {
				if len(got) > 0 {
					t.Fatalf("expected 0 violations, got %v", got)
				}
				return
			}
			if !slices.ContainsFunc(got, func(v Violation) bool { return v.Rule == tc.wantRule }) {
				t.Fatalf("expected violation matching %q, got %v", tc.wantRule, got)
			}
			if tc.wantCount > 0 {
				if len(got) != tc.wantCount || slices.ContainsFunc(got, func(v Violation) bool { return v.Rule != tc.wantRule }) {
					t.Fatalf("expected exactly %d %q violation(s), got %v", tc.wantCount, tc.wantRule, got)
				}
			}
		})
	}
}

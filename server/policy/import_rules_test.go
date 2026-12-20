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
		// --- Rule A: no non-test .go files directly in internal/service/ root ---
		{
			name:  "rule_a_rejects_non_test_file_in_service_root",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/service/service.go": `package service
type Service struct{}
`,
			},
			wantRule: ruleServiceRootNoFiles,
		},
		{
			name:  "rule_a_rejects_host_service_root_file",
			rules: hostRules,
			files: map[string]string{
				"server/domains/orders/internal/service/ledger.go": `package service
type LedgerService struct{}
`,
			},
			wantRule: ruleServiceRootNoFiles,
		},
		{
			name:  "rule_a_allows_service_subpackage_and_root_test_file",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/service/auth/service.go": `package auth
type Service struct{}
`,
				"server/domains/iam/internal/service/smoke_test.go": `package service_test
`,
			},
		},
		// --- Rule B: no internal/service/**/config.go ---
		{
			name:  "rule_b_rejects_service_subpkg_config_go",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/service/auth/config.go": `package auth
type Config struct{}
`,
			},
			wantRule: ruleServiceNoConfig,
		},
		{
			name:  "rule_b_allows_domain_root_config_go",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/config.go": `package iam
type Config struct{}
`,
			},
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
		// --- Rule C: internal/ports/** isolation ---
		{
			name:  "rule_c_allows_clean_ports_imports",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/ports/ports.go": `package ports
import (
	_ "github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	_ "github.com/felinics/memoh/v2/server/domains/iam/public"
	_ "github.com/felinics/memoh/v2/server/kernel/db"
)
`,
			},
		},
		{
			name:  "rule_c_rejects_ports_importing_metrics_or_otel_or_httpkit",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/ports/bad_metrics.go": `package ports
import _ "github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "rule_c_rejects_ports_importing_otel_metric",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/ports/bad_otel.go": `package ports
import _ "go.opentelemetry.io/otel/metric"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		{
			name:  "rule_c_rejects_ports_importing_httpkit",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/ports/bad_http.go": `package ports
import _ "github.com/felinics/memoh/v2/server/kernel/httpkit"
`,
			},
			wantRule: "rule4_domain_layer_import",
		},
		// --- Rule D: internal/metrics/** isolation ---
		{
			name:  "rule_d_allows_clean_metrics_imports",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/metrics/metrics.go": `package metrics
import (
	_ "go.opentelemetry.io/otel/metric"
	_ "github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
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
			name:  "rule_e_rejects_service_importing_otel_metric",
			rules: ossRules,
			files: map[string]string{
				"server/domains/iam/internal/service/auth/bad_otel.go": `package auth
import _ "go.opentelemetry.io/otel/metric"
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
				"server/domains/orders/internal/service/checkout/ok_ports.go": `package checkout
import (
	_ "github.com/example/host/server/domains/orders/internal/domain"
	_ "github.com/example/host/server/domains/orders/internal/ports"
	_ "github.com/example/host/server/domains/orders/internal/metrics"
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
			name: "rule_e_allows_test_helper_and_test_whitelist_only_in_test_files",
			rules: Rules{
				Module:      modulePath,
				ContextDirs: []string{"server/domains", "server/bootstrap"},
				ErrorDirs:   []string{"server/domains", "server/kernel", "server/bootstrap", "cli/clikit"},
				AllowedServiceTestInternalPackages: map[string][]string{
					"notifications": {"templates"},
				},
			},
			files: map[string]string{
				"server/domains/notifications/internal/service/inbox/inbox_test.go": `package inbox_test
import (
	_ "github.com/felinics/memoh/v2/server/domains/notifications/internal/notiftest"
	_ "github.com/felinics/memoh/v2/server/domains/notifications/internal/templates"
)
`,
			},
		},
		{
			name: "rule_e_rejects_test_only_internal_package_in_non_test_service_file",
			rules: Rules{
				Module:      modulePath,
				ContextDirs: []string{"server/domains", "server/bootstrap"},
				ErrorDirs:   []string{"server/domains", "server/kernel", "server/bootstrap", "cli/clikit"},
				AllowedServiceTestInternalPackages: map[string][]string{
					"notifications": {"templates"},
				},
			},
			files: map[string]string{
				"server/domains/notifications/internal/service/inbox/bad_templates.go": `package inbox
import _ "github.com/felinics/memoh/v2/server/domains/notifications/internal/templates"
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
import "github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
type Dependencies struct {
	Store ports.Repo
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

// Package testenv implements the shared external integration-target environment contract
// and loopback safety checks used by PostgreSQL, PgBouncer, and Redis test helpers.
package testenv

import (
	"net/netip"
	"os"
	"strings"
	"testing"
)

const (
	// RequireIntegrationEnv forces integration tests to fail instead of skipping when -short is set
	// or external test infrastructure environment variables are unset.
	RequireIntegrationEnv = "MEMOH_REQUIRE_INTEGRATION"
	// PostgresDSNEnv names the superuser DSN pointing to the maintenance postgres database
	// on an external PostgreSQL 18 test instance.
	PostgresDSNEnv = "MEMOH_TEST_POSTGRES_DSN"
	// AgentEventsPostgresDSNEnv names the superuser DSN pointing to the maintenance postgres database
	// on a physically isolated external PostgreSQL 18 test instance for dynamic agent events.
	AgentEventsPostgresDSNEnv = "MEMOH_TEST_AGENT_EVENTS_POSTGRES_DSN"
	// PgBouncerAddrEnv names the host:port endpoint of an optional PgBouncer transaction pooler
	// fronting the external PostgreSQL 18 test instance.
	PgBouncerAddrEnv = "MEMOH_TEST_PGBOUNCER_ADDR"
	// RedisAddrEnv names the host:port (or redis:// URL) endpoint of an external Redis 8 test instance.
	RedisAddrEnv = "MEMOH_TEST_REDIS_ADDR"
	// RedisClusterAddrsEnv names comma-separated host:port (or redis:// URL) seed endpoints
	// of an external Redis 8 Cluster test fixture.
	RedisClusterAddrsEnv = "MEMOH_TEST_REDIS_CLUSTER_ADDRS"
	// AllowRemotePostgresEnv explicitly permits non-loopback PostgreSQL/PgBouncer test hosts when set to "1".
	AllowRemotePostgresEnv = "MEMOH_TEST_ALLOW_REMOTE_POSTGRES"
	// AllowRemoteRedisEnv explicitly permits non-loopback Redis test hosts when set to "1".
	AllowRemoteRedisEnv = "MEMOH_TEST_ALLOW_REMOTE_REDIS"
)

// IsIntegrationRequired reports whether integration tests must fail instead of skipping,
// checking RequireIntegrationEnv first and optionally an additional caller-supplied extraEnvVar.
func IsIntegrationRequired(extraEnvVar string) bool {
	if os.Getenv(RequireIntegrationEnv) == "1" {
		return true
	}
	return extraEnvVar != "" && os.Getenv(extraEnvVar) == "1"
}

// IsLoopbackHost reports whether host resolves syntactically to a loopback host ("localhost" or a loopback IP).
func IsLoopbackHost(host string) bool {
	trimmed := strings.TrimSpace(host)
	trimmed = strings.TrimPrefix(trimmed, "[")
	trimmed = strings.TrimSuffix(trimmed, "]")
	if trimmed == "" {
		return false
	}
	if strings.EqualFold(trimmed, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(trimmed)
	if err != nil {
		return false
	}
	return addr.Unmap().IsLoopback()
}

// Gate enforces the canonical external test infrastructure matrix for serviceName using envVar:
//   - -short && !forced -> skip (even when envVar is exported in the shell)
//   - envVar unset && !forced -> skip with actionable setup hint
//   - envVar unset && forced -> fatal
//   - envVar set && check(raw) fails -> ALWAYS fatal (even when !forced)
func Gate(tb testing.TB, serviceName, envVar, forceEnvVar string, check func(raw string) error) string {
	tb.Helper()
	return requireIntegrationTarget(tb, testing.Short, serviceName, envVar, forceEnvVar, check)
}

func requireIntegrationTarget(
	tb testing.TB,
	isShort func() bool,
	serviceName, envVar, forceEnvVar string,
	check func(raw string) error,
) string {
	tb.Helper()
	forced := IsIntegrationRequired(forceEnvVar)
	if isShort() && !forced {
		tb.Skipf("skipping %s integration test in -short mode", serviceName)
	}
	raw := strings.TrimSpace(os.Getenv(envVar))
	if raw == "" {
		if forced {
			tb.Fatalf("%s is not set while %s integration tests are required (export %s or run via 'mise run test' / 'mise run test:infra:up')",
				envVar, serviceName, envVar)
		}
		tb.Skipf("%s is not set; skipping %s integration test (run 'mise run test' or start persistent test infra via 'mise run test:infra:up')",
			envVar, serviceName)
	}
	if check != nil {
		if err := check(raw); err != nil {
			tb.Fatalf("%s failed %s verification: %v", envVar, serviceName, err)
		}
	}
	return raw
}

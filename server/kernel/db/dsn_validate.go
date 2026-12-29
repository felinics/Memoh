package db

import (
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/kernel/config"
)

// ValidateDistinctPostgresDSNs parses both URI and keyword/value PostgreSQL DSNs offline (including
// all multi-host pgx Fallbacks) and rejects configurations where primary and secondary share any
// host:port endpoint with an empty or identical database name. Distinct non-empty database names
// on the same PostgreSQL instance and disjoint host:port clusters (even with the same database
// name) are both allowed.
func ValidateDistinctPostgresDSNs(primaryLabel string, primaryDSN config.Secret, secondaryLabel string, secondaryDSN config.Secret) error {
	primary, secondary := parsePostgresDSNTargets(primaryDSN, secondaryDSN)
	if primary == nil {
		return nil
	}
	primaryDB := strings.TrimSpace(primary.Database)
	secondaryDB := strings.TrimSpace(secondary.Database)
	secondaryHosts := postgresDSNEndpoints(secondary)
	for _, host := range postgresDSNEndpoints(primary) {
		if !slices.Contains(secondaryHosts, host) {
			continue
		}
		if primaryDB == "" || secondaryDB == "" || primaryDB == secondaryDB {
			return fmt.Errorf(
				"%s and %s must target distinct PostgreSQL databases (both resolve to %s with primary database %q and secondary database %q)",
				primaryLabel, secondaryLabel, host, primaryDB, secondaryDB,
			)
		}
	}
	return nil
}

// ValidateSamePostgresDatabaseName ensures that two PostgreSQL DSNs targeting the same logical
// database (for example, runtime and migrator connections) declare the same database name when both
// specify one.
func ValidateSamePostgresDatabaseName(labelA string, dsnA config.Secret, labelB string, dsnB config.Secret) error {
	first, second := parsePostgresDSNTargets(dsnA, dsnB)
	if first == nil {
		return nil
	}
	a, b := strings.TrimSpace(first.Database), strings.TrimSpace(second.Database)
	if a != "" && b != "" && a != b {
		return fmt.Errorf("%s targets database %q while %s targets %q; both must target the same database",
			labelA, a, labelB, b)
	}
	return nil
}

// DSN validation owns missing or malformed inputs; compare only complete pairs.
func parsePostgresDSNTargets(a, b config.Secret) (*pgx.ConnConfig, *pgx.ConnConfig) {
	if a.IsEmpty() || b.IsEmpty() {
		return nil, nil
	}
	first, err := pgx.ParseConfig(strings.TrimSpace(a.ExposeSecret()))
	if err != nil {
		return nil, nil
	}
	second, err := pgx.ParseConfig(strings.TrimSpace(b.ExposeSecret()))
	if err != nil {
		return nil, nil
	}
	return first, second
}

func postgresDSNEndpoints(cfg *pgx.ConnConfig) []string {
	endpoint := func(host string, port uint16) string {
		return net.JoinHostPort(normalizePostgresHost(host), strconv.Itoa(int(port)))
	}
	endpoints := []string{endpoint(cfg.Host, cfg.Port)}
	for _, fb := range cfg.Fallbacks {
		if fb != nil {
			endpoints = append(endpoints, endpoint(fb.Host, fb.Port))
		}
	}
	return endpoints
}

func normalizePostgresHost(raw string) string {
	host := strings.ToLower(strings.TrimSpace(raw))
	host = strings.TrimPrefix(host, "[")
	host = strings.TrimSuffix(host, "]")
	if host == "localhost" || host == "::1" {
		return "127.0.0.1"
	}
	return host
}

package main

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	schemaPublic                    = "public"
	schemaPGCatalog                 = "pg_catalog"
	privAll                         = "ALL"
	tableSysEventInbox              = "sys_event_inbox"
	checkSQLSyntax                  = "check_sql_syntax"
	checkMigrationFilename          = "check1_migration_filename"
	checkCrossDomainTable           = "check2_cross_domain_table"
	checkSchemaIsolation            = "check5_schema_isolation"
	checkConcurrentIndexIdempotency = "check6_concurrent_index_idempotency"
	checkMigrationTimeouts          = "check1_migration_timeouts"
	checkCodeKernelOwnership        = "check7_kernel_table_ownership"
	checkCrossDomainSQLReference    = "check8_cross_domain_sql_reference"
)

// Config overrides schema and table ownership for an independently linted tree.
type Config struct {
	MigrationSchemas map[string]string `json:"migrationSchemas"`
	// AllowedMigrationTables optionally restricts migrations to only create, alter, grant, or reference
	// the listed unqualified tables in the expected schema (used for dedicated single-purpose databases).
	AllowedMigrationTables []string `json:"allowedMigrationTables"`
	// ForbiddenMigrationTables lists unqualified tables that must not be created, modified, granted,
	// or referenced by migrations in this database stream (for example isolated event-database tables).
	ForbiddenMigrationTables []string                `json:"forbiddenMigrationTables"`
	Domains                  map[string]domainPolicy `json:"domains"`
	// PeerMigrationDirs lists sibling migration directories merged at runtime into one Goose stream;
	// migrationlint rejects any 14-digit timestamp prefix that collides with a peer migration file.
	PeerMigrationDirs []string `json:"-"`
	// ReferenceTime overrides the UTC clock used for migration filename upper-bound validation in tests.
	ReferenceTime time.Time `json:"-"`
}

type rawConfig struct {
	MigrationSchemas         map[string]string       `json:"migrationSchemas"`
	AllowedMigrationTables   []string                `json:"allowedMigrationTables"`
	ForbiddenMigrationTables *[]string               `json:"forbiddenMigrationTables"`
	Domains                  map[string]domainPolicy `json:"domains"`
}

type domainPolicy struct {
	Schema           string   `json:"schema"`
	Prefix           string   `json:"prefix"`
	Tables           []string `json:"tables"`
	MirrorReadTables []string `json:"mirrorReadTables"`
}

func defaultDomainsConfig() Config {
	return Config{
		ForbiddenMigrationTables: []string{"pending_events"},
		Domains: map[string]domainPolicy{
			"_template": {Prefix: "template_"},
			"agentsession": {Tables: []string{
				"agent_sessions", "agent_session_commits", "agent_session_completion_intents", "agent_session_execution_waits",
				"agent_session_dynamic_event_intents", "agent_session_subagent_notifications",
				"agent_session_subagent_starts",
				"agent_sql_owned", "agent_sql_sessions", "agent_sql_commits", "agent_sql_timeline",
				"agent_sql_usage", "agent_sql_schedules", "agent_sql_asks",
				"agent_session_schedules", "agent_session_schedule_receipts", "agent_session_schedule_deliveries",
				"agent_session_control_receipts",
				"llm_providers", "pending_events",
				"agent_mcp_servers",
			}},
			"iam":           {Prefix: "iam_"},
			"notifications": {Prefix: "notif_"},
			"webhook":       {Prefix: "wh_"},
			"workspace":     {Prefix: "ws_"},
		},
	}
}

func loadConfig(filename string) (Config, error) {
	cfg := defaultDomainsConfig()
	if filename == "" {
		return cfg, nil
	}
	root, err := os.OpenRoot(filepath.Dir(filename))
	if err != nil {
		return Config{}, err
	}
	defer func() { _ = root.Close() }()

	file, err := root.Open(filepath.Base(filename))
	if err != nil {
		return Config{}, err
	}
	defer func() { _ = file.Close() }()

	var loaded rawConfig
	if err := json.UnmarshalRead(file, &loaded, json.RejectUnknownMembers(true)); err != nil {
		return Config{}, fmt.Errorf("decode %q: %w", filename, err)
	}
	cfg.MigrationSchemas = loaded.MigrationSchemas
	cfg.AllowedMigrationTables = normalizeTableList(loaded.AllowedMigrationTables)
	if loaded.ForbiddenMigrationTables != nil {
		cfg.ForbiddenMigrationTables = normalizeTableList(*loaded.ForbiddenMigrationTables)
	}
	maps.Copy(cfg.Domains, loaded.Domains)
	if err := validateConfig(cfg); err != nil {
		return Config{}, fmt.Errorf("validate %q: %w", filename, err)
	}
	return cfg, nil
}

func validateConfig(cfg Config) error {
	if err := validateMigrationTableLists(cfg); err != nil {
		return err
	}
	if err := validateDomainTables(cfg); err != nil {
		return err
	}
	return validateDomainMirrorReadTables(cfg)
}

func validateMigrationTableLists(cfg Config) error {
	for _, rawTbl := range cfg.AllowedMigrationTables {
		tbl := strings.ToLower(strings.TrimSpace(rawTbl))
		if tbl == "" || strings.Contains(tbl, ".") {
			return fmt.Errorf("allowedMigrationTables entry %q must be an unqualified table name", rawTbl)
		}
	}
	for _, rawTbl := range cfg.ForbiddenMigrationTables {
		tbl := strings.ToLower(strings.TrimSpace(rawTbl))
		if tbl == "" || strings.Contains(tbl, ".") {
			return fmt.Errorf("forbiddenMigrationTables entry %q must be an unqualified table name", rawTbl)
		}
	}
	return nil
}

func validateDomainTables(cfg Config) error {
	owned := make(map[string]string)
	for _, name := range slices.Sorted(maps.Keys(cfg.Domains)) {
		rawPolicy := cfg.Domains[name]
		if len(rawPolicy.Tables) == 0 {
			continue
		}
		resolved := cfg.domain(name)
		for _, rawTbl := range rawPolicy.Tables {
			tbl := strings.ToLower(strings.TrimSpace(rawTbl))
			if tbl == "" || strings.Contains(tbl, ".") {
				return fmt.Errorf("domain %q tables entry %q must be an unqualified table name", name, rawTbl)
			}
			if tbl == tableSysEventInbox {
				return fmt.Errorf("domain %q tables entry %q cannot claim shared kernel table %q", name, rawTbl, tableSysEventInbox)
			}
			key := resolved.Schema + "." + tbl
			if prevOwner, dup := owned[key]; dup && prevOwner != name {
				return fmt.Errorf("table %q in schema %q is claimed by multiple domains (%q and %q)", tbl, resolved.Schema, prevOwner, name)
			}
			owned[key] = name
		}
	}
	return nil
}

func validateDomainMirrorReadTables(cfg Config) error {
	for _, name := range slices.Sorted(maps.Keys(cfg.Domains)) {
		rawPolicy := cfg.Domains[name]
		if len(rawPolicy.MirrorReadTables) == 0 {
			continue
		}
		resolved := cfg.domain(name)
		if resolved.Schema == schemaPublic {
			return fmt.Errorf("domain %q cannot configure mirrorReadTables with schema %q", name, schemaPublic)
		}
		for _, rawTbl := range rawPolicy.MirrorReadTables {
			tbl := strings.ToLower(strings.TrimSpace(rawTbl))
			if tbl == "" || strings.Contains(tbl, ".") {
				return fmt.Errorf("domain %q mirrorReadTables entry %q must be an unqualified public table name", name, rawTbl)
			}
			if resolved.Prefix == "" || !strings.HasPrefix(tbl, resolved.Prefix) {
				return fmt.Errorf("domain %q mirrorReadTables entry %q must start with prefix %q", name, rawTbl, resolved.Prefix)
			}
			if owner, owned := cfg.explicitTableOwner(schemaPublic, tbl); owned && owner != name {
				return fmt.Errorf("domain %q does not own mirrorReadTables entry %q (owned by %q)", name, rawTbl, owner)
			}
		}
	}
	return nil
}

func (c Config) referenceTime() time.Time {
	if !c.ReferenceTime.IsZero() {
		return c.ReferenceTime.UTC()
	}
	return time.Now().UTC()
}

func (c Config) migrationSchema(group string) string {
	if schema := c.MigrationSchemas[group]; schema != "" {
		return schema
	}
	return schemaPublic
}

func (c Config) domain(name string) domainPolicy {
	policy := c.Domains[name]
	if policy.Schema == "" {
		policy.Schema = schemaPublic
	} else {
		policy.Schema = strings.ToLower(strings.TrimSpace(policy.Schema))
	}
	policy.Tables = normalizeTableList(policy.Tables)
	if policy.Prefix == "" && len(policy.Tables) == 0 {
		if name == "_template" {
			policy.Prefix = "template_"
		} else {
			policy.Prefix = name + "_"
		}
	} else {
		policy.Prefix = strings.ToLower(strings.TrimSpace(policy.Prefix))
	}
	policy.MirrorReadTables = normalizeTableList(policy.MirrorReadTables)
	return policy
}

func (c Config) explicitTableOwner(schema, table string) (string, bool) {
	normSchema := strings.ToLower(strings.TrimSpace(schema))
	if normSchema == "" {
		normSchema = schemaPublic
	}
	normTable := strings.ToLower(strings.TrimSpace(table))
	for _, name := range slices.Sorted(maps.Keys(c.Domains)) {
		policy := c.domain(name)
		if policy.Schema == normSchema && slices.Contains(policy.Tables, normTable) {
			return name, true
		}
	}
	return "", false
}

func (c Config) prefixTableOwner(schema, table string) (string, bool) {
	normSchema := strings.ToLower(strings.TrimSpace(schema))
	if normSchema == "" {
		normSchema = schemaPublic
	}
	normTable := strings.ToLower(strings.TrimSpace(table))
	if normTable == "" || normTable == tableSysEventInbox {
		return "", false
	}
	var (
		bestDomain string
		bestLen    int
	)
	for _, name := range slices.Sorted(maps.Keys(c.Domains)) {
		policy := c.domain(name)
		if policy.Schema == normSchema && policy.Prefix != "" && strings.HasPrefix(normTable, policy.Prefix) && len(policy.Prefix) > bestLen {
			bestDomain = name
			bestLen = len(policy.Prefix)
		}
	}
	return bestDomain, bestDomain != ""
}

func (c Config) isForbiddenMigrationTable(table string) bool {
	norm := strings.ToLower(strings.TrimSpace(table))
	if norm == "" {
		return false
	}
	return slices.Contains(normalizeTableList(c.ForbiddenMigrationTables), norm)
}

func (c Config) isAllowedMigrationTable(table string) bool {
	allowed := normalizeTableList(c.AllowedMigrationTables)
	if len(allowed) == 0 {
		return true
	}
	return slices.Contains(allowed, strings.ToLower(strings.TrimSpace(table)))
}

func (c Config) knownPublicTableOwner(table string) (string, bool) {
	normTable := strings.ToLower(strings.TrimSpace(table))
	if normTable == "" || normTable == tableSysEventInbox {
		return "", false
	}
	if owner, owned := c.explicitTableOwner(schemaPublic, normTable); owned {
		return owner, true
	}
	return c.prefixTableOwner(schemaPublic, normTable)
}

func (c Config) knownPublicIndexOwner(indexName string) (string, bool) {
	norm := strings.ToLower(strings.TrimSpace(indexName))
	if norm == "" {
		return "", false
	}
	candidates := []string{norm}
	switch {
	case strings.HasPrefix(norm, "idx_"):
		candidates = append([]string{strings.TrimPrefix(norm, "idx_")}, candidates...)
	case strings.HasPrefix(norm, "uq_"):
		candidates = append([]string{strings.TrimPrefix(norm, "uq_")}, candidates...)
	}
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		if owner, ok := c.matchPublicExplicitTablePrefix(cand); ok {
			return owner, true
		}
		if owner, ok := c.prefixTableOwner(schemaPublic, cand); ok {
			return owner, true
		}
	}
	return "", false
}

func (c Config) matchPublicExplicitTablePrefix(cand string) (string, bool) {
	for _, name := range slices.Sorted(maps.Keys(c.Domains)) {
		pol := c.domain(name)
		if pol.Schema != schemaPublic {
			continue
		}
		for _, tbl := range pol.Tables {
			if cand == tbl || strings.HasPrefix(cand, tbl+"_") {
				return name, true
			}
		}
	}
	return "", false
}

func (c Config) migrationSlugMatchesDomain(baseName, domain string) bool {
	slug := migrationFilenameSlug(baseName)
	if slug == "" || domain == "" {
		return false
	}
	if slug == domain || strings.HasPrefix(slug, domain+"_") {
		return true
	}
	pol := c.domain(domain)
	if pol.Prefix != "" {
		pfx := strings.TrimSuffix(pol.Prefix, "_")
		if slug == pfx || strings.HasPrefix(slug, pol.Prefix) {
			return true
		}
	}
	for _, tbl := range pol.Tables {
		if slug == tbl || strings.HasPrefix(slug, tbl+"_") {
			return true
		}
	}
	return false
}

func migrationFilenameSlug(baseName string) string {
	lower := strings.ToLower(strings.TrimSpace(baseName))
	if !strings.HasSuffix(lower, ".sql") {
		return ""
	}
	stem := strings.TrimSuffix(lower, ".sql")
	_, slug, ok := strings.Cut(stem, "_")
	if !ok {
		return ""
	}
	return slug
}

func normalizeTableList(tables []string) []string {
	if len(tables) == 0 {
		return nil
	}
	normalized := make([]string, len(tables))
	for i, tbl := range tables {
		normalized[i] = strings.ToLower(strings.TrimSpace(tbl))
	}
	return normalized
}

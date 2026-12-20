package main

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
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
	checkSchemaIsolation            = "check5_schema_isolation"
	checkConcurrentIndexIdempotency = "check6_concurrent_index_idempotency"
	checkMigrationTimeouts          = "check1_migration_timeouts"
	checkCodeKernelOwnership        = "check7_kernel_table_ownership"
)

// Config overrides schema and table ownership for an independently linted tree.
type Config struct {
	MigrationSchemas map[string]string       `json:"migrationSchemas"`
	Domains          map[string]domainPolicy `json:"domains"`
	// PeerMigrationDirs lists sibling migration directories merged at runtime into one Goose stream;
	// migrationlint rejects any 14-digit timestamp prefix that collides with a peer migration file.
	PeerMigrationDirs []string `json:"-"`
	// ReferenceTime overrides the UTC clock used for migration filename upper-bound validation in tests.
	ReferenceTime time.Time `json:"-"`
}

type domainPolicy struct {
	Schema           string   `json:"schema"`
	Prefix           string   `json:"prefix"`
	MirrorReadTables []string `json:"mirrorReadTables"`
}

func loadConfig(filename string) (Config, error) {
	cfg := Config{Domains: map[string]domainPolicy{
		"_template":     {Prefix: "template_"},
		"notifications": {Prefix: "notif_"},
		"webhook":       {Prefix: "wh_"},
	}}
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
	if err := json.UnmarshalRead(file, &cfg, json.RejectUnknownMembers(true)); err != nil {
		return Config{}, fmt.Errorf("decode %q: %w", filename, err)
	}
	if err := validateConfig(cfg); err != nil {
		return Config{}, fmt.Errorf("validate %q: %w", filename, err)
	}
	return cfg, nil
}

func validateConfig(cfg Config) error {
	for name, rawPolicy := range cfg.Domains {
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
			if !strings.HasPrefix(tbl, resolved.Prefix) {
				return fmt.Errorf("domain %q mirrorReadTables entry %q must start with prefix %q", name, rawTbl, resolved.Prefix)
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
	if policy.Prefix == "" {
		if name == "_template" {
			policy.Prefix = "template_"
		} else {
			policy.Prefix = name + "_"
		}
	} else {
		policy.Prefix = strings.ToLower(strings.TrimSpace(policy.Prefix))
	}
	if len(policy.MirrorReadTables) > 0 {
		normalized := make([]string, len(policy.MirrorReadTables))
		for i, tbl := range policy.MirrorReadTables {
			normalized[i] = strings.ToLower(strings.TrimSpace(tbl))
		}
		policy.MirrorReadTables = normalized
	}
	return policy
}

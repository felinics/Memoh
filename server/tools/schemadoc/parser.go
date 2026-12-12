package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

const (
	schemaPublic = sqllex.DefaultSchema
	privAll      = "ALL"
	privTrigger  = "TRIGGER"
	kwCheck      = "check"
)

// SchemaCatalog holds the resolved PostgreSQL schema state accumulated from Goose Up migrations.
type SchemaCatalog struct {
	Tables     map[string]*TableSchema
	tableOrder []string
}

// NewSchemaCatalog creates an empty SchemaCatalog.
func NewSchemaCatalog() *SchemaCatalog {
	return &SchemaCatalog{
		Tables: make(map[string]*TableSchema),
	}
}

// SortedTables returns non-partition-child tables matching pred in deterministic alphabetical order by table name.
func (c *SchemaCatalog) SortedTables(pred func(*TableSchema) bool) []*TableSchema {
	var out []*TableSchema
	for _, key := range c.tableOrder {
		tbl := c.Tables[key]
		if tbl == nil || tbl.IsPartitionChild {
			continue
		}
		if pred == nil || pred(tbl) {
			out = append(out, tbl)
		}
	}
	slices.SortFunc(out, func(a, b *TableSchema) int {
		if cmp := strings.Compare(a.Name, b.Name); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.Schema, b.Schema)
	})
	return out
}

// LoadMigrationsDir walks migrationsDir in sorted lexical order and applies every "-- +goose Up" section to catalog.
func (c *SchemaCatalog) LoadMigrationsDir(migrationsDir string) error {
	root, err := os.OpenRoot(migrationsDir)
	if err != nil {
		return fmt.Errorf("open migrations dir %q: %w", migrationsDir, err)
	}
	defer func() { _ = root.Close() }()

	var relFiles []string
	err = fs.WalkDir(root.FS(), ".", func(relPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if relPath != "." && strings.HasPrefix(filepath.Base(relPath), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(strings.ToLower(relPath), ".sql") {
			relFiles = append(relFiles, filepath.ToSlash(relPath))
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("walk migrations %q: %w", migrationsDir, err)
	}
	slices.Sort(relFiles)

	for _, relPath := range relFiles {
		raw, readErr := root.ReadFile(relPath)
		if readErr != nil {
			return fmt.Errorf("read migration %q: %w", relPath, readErr)
		}
		displayPath := filepath.ToSlash(filepath.Join(migrationsDir, relPath))
		if applyErr := c.ApplyMigrationSQL(string(raw), displayPath); applyErr != nil {
			return applyErr
		}
	}
	return nil
}

// ApplyMigrationSQL extracts the "-- +goose Up" section (or full SQL if no goose directive is present) and applies its DDL.
func (c *SchemaCatalog) ApplyMigrationSQL(content, sourceName string) error {
	upSQL, hasUp := sqllex.ExtractGooseUpSection(content)
	if !hasUp {
		upSQL = content
	}
	return c.applySQLBlock(upSQL, sourceName)
}

func (c *SchemaCatalog) applySQLBlock(sqlText, sourceName string) error {
	tokens := sqllex.Tokenize(sqlText, sqllex.Options{})
	stmts := sqllex.SplitTokensOnSemicolon(tokens)
	for _, stmt := range stmts {
		if len(stmt) == 0 {
			continue
		}
		if err := c.applyStatement(stmt, sourceName); err != nil {
			return err
		}
	}
	return nil
}

func (c *SchemaCatalog) applyStatement(stmt []sqllex.Token, sourceName string) error {
	switch {
	case sqllex.IsWord(stmt, 0, "do"):
		return c.applyDoBlock(stmt, sourceName)
	case sqllex.IsWord(stmt, 0, "create"):
		return c.applyCreate(stmt)
	case sqllex.IsWord(stmt, 0, "alter") && sqllex.IsWord(stmt, 1, "table"):
		c.applyAlterTable(stmt)
	case sqllex.IsWord(stmt, 0, "drop"):
		c.applyDrop(stmt)
	case sqllex.IsWord(stmt, 0, "grant"):
		c.applyGrantOrRevoke(stmt, false)
	case sqllex.IsWord(stmt, 0, "revoke"):
		c.applyGrantOrRevoke(stmt, true)
	}
	return nil
}

func (c *SchemaCatalog) ensureTable(ref sqllex.TableRef) *TableSchema {
	key := ref.QualifiedKey()
	if tbl := c.Tables[key]; tbl != nil {
		return tbl
	}
	tbl := &TableSchema{
		Schema: ref.NormSchema(),
		Name:   ref.Table,
		Grants: make(map[string]*RoleGrant),
	}
	c.Tables[key] = tbl
	c.tableOrder = append(c.tableOrder, key)
	return tbl
}

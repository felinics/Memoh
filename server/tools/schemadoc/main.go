// Package main implements the pure-Go zero-drift SQL schema dictionary and bounded-context Mermaid ERD generator.
package main

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/felinics/memoh/v2/server/kernel/textkit"
)

const (
	driftMissing driftKind = iota + 1
	driftStale
)

// Config configures the input, output, and drift-check mode. With no Target,
// Generate renders the built-in OSS documents into DocsDir.
type Config struct {
	MigrationsDir  string
	DocsDir        string
	Target         *Target
	Check          bool
	VerifyCoverage bool
}

// Target selects tables and the destination for a single document.
type Target struct {
	Schema string
	Prefix string
	Title  string
	Out    string
}

type driftKind uint8

type driftFile struct {
	kind    driftKind
	path    string
	message string
}

type schemaDriftError struct {
	files []driftFile
}

func parseConfig(flags *flag.FlagSet, args []string) (Config, error) {
	cfg := Config{MigrationsDir: "server/db/migrations", DocsDir: "docs"}
	var migrations, docsDir string
	var target Target
	flags.StringVar(&migrations, "migrations", "", "SQL migrations directory (default \"server/db/migrations\")")
	flags.StringVar(&docsDir, "docs-dir", "", "output docs directory for default core documents (default \"docs\")")
	flags.StringVar(&target.Schema, "schema", "", "schema to document")
	flags.StringVar(&target.Prefix, "prefix", "", "table name prefix to document, or '*' for the entire schema")
	flags.StringVar(&target.Title, "title", "", "Markdown document title")
	flags.StringVar(&target.Out, "out", "", "output Markdown file for a single target")
	flags.BoolVar(&cfg.Check, "check", false, "verify generated documents without writing")
	flags.BoolVar(&cfg.VerifyCoverage, "verify-coverage", false, "fail if active public tables are not covered by built-in OSS schema docs")
	if err := flags.Parse(args); err != nil {
		return Config{}, err
	}
	if flags.NArg() != 0 {
		return Config{}, errors.New("unexpected positional arguments")
	}
	return finalizeConfig(flags, cfg, migrations, docsDir, target)
}

func finalizeConfig(flags *flag.FlagSet, cfg Config, migrations, docsDir string, target Target) (Config, error) {
	var singleTargetSet, docsDirSet bool
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "schema", "prefix", "title", "out":
			singleTargetSet = true
		case "docs-dir":
			docsDirSet = true
		}
	})
	if migrations != "" {
		cfg.MigrationsDir = migrations
	}
	if singleTargetSet {
		if docsDirSet {
			return Config{}, errors.New("-docs-dir cannot be combined with single-target flags (-schema, -prefix, -title, -out)")
		}
		if cfg.VerifyCoverage {
			return Config{}, errors.New("-verify-coverage cannot be combined with single-target flags (-schema, -prefix, -title, -out)")
		}
		if migrations == "" || target.Schema == "" || target.Prefix == "" || target.Title == "" || target.Out == "" {
			return Config{}, errors.New("single-target mode requires -migrations, -schema, -prefix, -title, and -out")
		}
		cfg.Target = &target
		return cfg, nil
	}
	if docsDirSet {
		if strings.TrimSpace(docsDir) == "" {
			return Config{}, errors.New("-docs-dir must not be empty")
		}
		cfg.DocsDir = docsDir
	}
	return cfg, nil
}

func main() {
	cfg, err := parseConfig(flag.CommandLine, os.Args[1:])
	if err == nil {
		err = Run(cfg)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "schemadoc: %v\n", err)
		os.Exit(1)
	}
}

// Generate parses the configured migrations and renders the selected documents.
func Generate(cfg Config) ([]GeneratedDoc, error) {
	catalog := NewSchemaCatalog()
	if err := catalog.LoadMigrationsDir(cfg.MigrationsDir); err != nil {
		return nil, fmt.Errorf("load migrations: %w", err)
	}
	if cfg.Target == nil {
		if cfg.VerifyCoverage {
			if uncovered := FindUncoveredPublicTables(catalog); len(uncovered) > 0 {
				return nil, fmt.Errorf("uncovered public tables missing from schemadoc targets: %s", strings.Join(uncovered, ", "))
			}
		}
		return RenderOSSDocs(catalog, cfg.DocsDir), nil
	}

	target := *cfg.Target
	if target.Prefix == "*" {
		target.Prefix = ""
	}
	clusters, err := loadClusters(cfg.MigrationsDir)
	if err != nil {
		return nil, err
	}
	tables := catalog.SortedTables(func(t *TableSchema) bool {
		return t.Schema == target.Schema && strings.HasPrefix(t.Name, target.Prefix)
	})
	intro := fmt.Sprintf("Auto-generated schema reference and entity-relationship diagrams for `%s.%s*`.", target.Schema, target.Prefix)
	return []GeneratedDoc{{
		BaseDir: filepath.Dir(target.Out),
		RelPath: filepath.Base(target.Out),
		Content: renderDomainDoc(target.Title, intro, catalog, tables, clusters),
	}}, nil
}

// Single targets can optionally define curated diagram clusters alongside their migrations.
func loadClusters(migrationsDir string) ([]clusterSpec, error) {
	root, err := os.OpenRoot(migrationsDir)
	if err != nil {
		return nil, fmt.Errorf("open diagram clusters directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	const file = "schemadoc.clusters.json"
	data, err := root.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read diagram clusters: %w", err)
	}
	var clusters []clusterSpec
	if err := json.Unmarshal(data, &clusters); err != nil {
		return nil, fmt.Errorf("parse %s: %w", file, err)
	}
	return clusters, nil
}

// Run executes schemadoc in either write mode or byte-for-byte "-check" verification mode.
func Run(cfg Config) error {
	docs, err := Generate(cfg)
	if err != nil {
		return err
	}

	if cfg.Check {
		return checkGeneratedDocs(docs)
	}
	return writeGeneratedDocs(docs)
}

func writeGeneratedDocs(docs []GeneratedDoc) error {
	for _, doc := range docs {
		if err := os.MkdirAll(doc.BaseDir, 0o750); err != nil {
			return fmt.Errorf("mkdir base %q: %w", doc.BaseDir, err)
		}
		root, err := os.OpenRoot(doc.BaseDir)
		if err != nil {
			return fmt.Errorf("open docs root %q: %w", doc.BaseDir, err)
		}
		parent := filepath.ToSlash(filepath.Dir(doc.RelPath))
		if parent != "." && parent != "" {
			if mkErr := root.MkdirAll(parent, 0o750); mkErr != nil {
				_ = root.Close()
				return fmt.Errorf("mkdir %q under %q: %w", parent, doc.BaseDir, mkErr)
			}
		}
		if writeErr := root.WriteFile(doc.RelPath, doc.Content, 0o600); writeErr != nil {
			_ = root.Close()
			return fmt.Errorf("write %q under %q: %w", doc.RelPath, doc.BaseDir, writeErr)
		}
		if closeErr := root.Close(); closeErr != nil {
			return fmt.Errorf("close docs root %q: %w", doc.BaseDir, closeErr)
		}
	}
	return nil
}

func (e *schemaDriftError) Error() string {
	messages := make([]string, 0, len(e.files))
	for _, file := range e.files {
		messages = append(messages, file.message)
	}
	return fmt.Sprintf("schema documentation drift detected (%d file(s)):\n  - %s", len(e.files), strings.Join(messages, "\n  - "))
}

func checkGeneratedDocs(docs []GeneratedDoc) error {
	var drift []driftFile

	for _, doc := range docs {
		displayPath := filepath.ToSlash(filepath.Join(doc.BaseDir, doc.RelPath))
		root, err := os.OpenRoot(doc.BaseDir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				drift = append(drift, driftFile{
					kind:    driftMissing,
					path:    displayPath,
					message: fmt.Sprintf("missing %s (directory %q does not exist; run 'mise run gen')", displayPath, doc.BaseDir),
				})
				continue
			}
			return fmt.Errorf("open docs root %q: %w", doc.BaseDir, err)
		}

		onDisk, readErr := root.ReadFile(doc.RelPath)
		_ = root.Close()
		if readErr != nil {
			if errors.Is(readErr, fs.ErrNotExist) {
				drift = append(drift, driftFile{
					kind:    driftMissing,
					path:    displayPath,
					message: fmt.Sprintf("missing %s (run 'mise run gen' to generate)", displayPath),
				})
				continue
			}
			return fmt.Errorf("read %s: %w", displayPath, readErr)
		}

		if !bytes.Equal(onDisk, doc.Content) {
			drift = append(drift, driftFile{
				kind:    driftStale,
				path:    displayPath,
				message: fmt.Sprintf("stale %s: %s (run 'mise run gen' to regenerate)", displayPath, firstDiffSummary(doc.Content, onDisk)),
			})
		}
	}

	if len(drift) > 0 {
		return &schemaDriftError{files: drift}
	}
	return nil
}

func firstDiffSummary(want, got []byte) string {
	wantLines := strings.Split(string(want), "\n")
	gotLines := strings.Split(string(got), "\n")
	limit := min(len(wantLines), len(gotLines))
	for i := range limit {
		if wantLines[i] != gotLines[i] {
			return fmt.Sprintf("line %d differs:\n      on-disk:  %q\n      expected: %q", i+1, truncateDiffLine(gotLines[i]), truncateDiffLine(wantLines[i]))
		}
	}
	return fmt.Sprintf("line count differs (on-disk=%d lines, expected=%d lines)", len(gotLines), len(wantLines))
}

func truncateDiffLine(s string) string {
	const maxLen = 120
	if len(s) <= maxLen {
		return s
	}
	return textkit.TruncateUTF8(s, maxLen) + "..."
}

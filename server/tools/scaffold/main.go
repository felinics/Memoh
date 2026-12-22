// Package main implements the Golden Path domain scaffolding CLI (NAME=<domain> mise run domain:new).
package main

import (
	"errors"
	"flag"
	"fmt"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	defaultPrefixMaxLen = 4
	minPrefixLen        = 2

	fallbackProtoTemplate = `syntax = "proto3";

package memoh.template.v1;

import "google/protobuf/timestamp.proto";
import "memoh/common/v1/options.proto";

option go_package = "github.com/felinics/memoh/v2/api/gen/go/memoh/template/v1;templatev1";

// Item represents a tenant-scoped resource in the golden-path template domain.
message Item {
  string id = 1;
  string tenant_id = 2;
  string name = 3;
  string created_by = 4;
  google.protobuf.Timestamp created_at = 5;
}

// GetStatusRequest queries the status of the template domain for the active tenant.
message GetStatusRequest {}

// GetStatusResponse returns the status and optional sample items for the active tenant.
message GetStatusResponse {
  string status = 1;
  string tenant_id = 2;
  repeated Item items = 3;
}

// TemplateService exposes reference ConnectRPC procedures for server/domains/_template.
service TemplateService {
  option (memoh.common.v1.service_auth) = {plane: PLANE_CUSTOMER};

  // GetStatus verifies complete-mediation authorization and RLS tenant scope for the template domain.
  rpc GetStatus(GetStatusRequest) returns (GetStatusResponse) {
    option idempotency_level = NO_SIDE_EFFECTS;
    option (memoh.common.v1.method_auth) = {
      auth: AUTH_REQUIREMENT_REQUIRED
      scope: AUTH_SCOPE_TENANT
      allow_machine: true
      permission: "template:read"
    };
  }
}
`
)

var (
	reValidDomainName   = regexp.MustCompile(`^[a-z][a-z0-9]{1,23}$`)
	reValidPrefix       = regexp.MustCompile(`^[a-z][a-z0-9]{1,7}$`)
	reservedDomainNames = map[string]bool{
		"internal":  true,
		"private":   true,
		"public":    true,
		"protected": true,
		"default":   true,
		"class":     true,
		"interface": true,
		"enum":      true,
		"std":       true,
	}
)

// Options customizes domain scaffolding output.
type Options struct {
	// Prefix optionally overrides the TypeID resource prefix (defaults to DefaultPrefix(domain)).
	Prefix string
}

func main() {
	name := flag.String("name", "", "lowercase domain name matching ^[a-z][a-z0-9]{1,23}$")
	rootDir := flag.String("root", ".", "repository root directory containing server/domains/_template")
	prefix := flag.String("prefix", "", "optional lowercase TypeID prefix matching ^[a-z][a-z0-9]{1,7}$ (default derived from -name)")
	flag.Parse()

	if err := ScaffoldWithOptions(*rootDir, *name, Options{Prefix: *prefix}); err != nil {
		fmt.Fprintf(os.Stderr, "scaffold: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("scaffolded server/domains/%s and api/proto/memoh/%s/v1/%s.proto from server/domains/_template\n", *name, *name, *name)
}

// ValidateDomainName verifies domain matches ^[a-z][a-z0-9]{1,23}$ and is neither a Go keyword
// nor a cross-language reserved Protobuf package segment.
func ValidateDomainName(domain string) error {
	if !reValidDomainName.MatchString(domain) {
		return fmt.Errorf("invalid domain name %q: must match ^[a-z][a-z0-9]{1,23}$", domain)
	}
	if token.IsKeyword(domain) {
		return fmt.Errorf("invalid domain name %q: Go language keyword is not allowed", domain)
	}
	if reservedDomainNames[domain] {
		return fmt.Errorf("invalid domain name %q: cross-language reserved keyword is not allowed as a Protobuf package segment", domain)
	}
	return nil
}

// DefaultPrefix deterministically derives a short lowercase TypeID prefix (2-4 chars) from domain.
func DefaultPrefix(domain string) string {
	var letters strings.Builder
	for i := range len(domain) {
		ch := domain[i]
		if ch >= 'a' && ch <= 'z' {
			letters.WriteByte(ch)
			if letters.Len() == defaultPrefixMaxLen {
				break
			}
		}
	}
	if letters.Len() >= minPrefixLen {
		return letters.String()
	}
	if len(domain) > defaultPrefixMaxLen {
		return domain[:defaultPrefixMaxLen]
	}
	return domain
}

// ValidatePrefix verifies prefix matches ^[a-z][a-z0-9]{1,7}$.
func ValidatePrefix(prefix string) error {
	if !reValidPrefix.MatchString(prefix) {
		return fmt.Errorf("invalid typeid prefix %q: must match ^[a-z][a-z0-9]{1,7}$", prefix)
	}
	return nil
}

// Scaffold copies server/domains/_template under rootDir into server/domains/<domain> and generates api/proto/memoh/<domain>/v1/<domain>.proto.
func Scaffold(rootDir, domain string) error {
	return ScaffoldWithOptions(rootDir, domain, Options{})
}

// ScaffoldWithOptions copies server/domains/_template under rootDir into server/domains/<domain> with explicit options.
func ScaffoldWithOptions(rootDir, domain string, opts Options) error {
	prefix, err := resolveScaffoldPrefix(domain, opts)
	if err != nil {
		return err
	}

	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return fmt.Errorf("open root %q: %w", rootDir, err)
	}
	defer func() { _ = root.Close() }()

	const srcBase = "server/domains/_template"
	if err := ensureTemplateDirExists(root, srcBase); err != nil {
		return err
	}

	dstBase := filepath.ToSlash(filepath.Join("server", "domains", domain))
	protoDstFile := filepath.ToSlash(filepath.Join("api", "proto", "memoh", domain, "v1", domain+".proto"))
	if err := ensureScaffoldTargetsAbsent(root, dstBase, protoDstFile); err != nil {
		return err
	}

	replacer := buildPlaceholderReplacer(domain, prefix)
	if walkErr := copyTemplateTree(root, replacer, srcBase, dstBase); walkErr != nil {
		return walkErr
	}
	return writeScaffoldProtoFile(root, replacer, "api/proto/memoh/template/v1/template.proto", fallbackProtoTemplate, protoDstFile)
}

func resolveScaffoldPrefix(domain string, opts Options) (string, error) {
	if err := ValidateDomainName(domain); err != nil {
		return "", err
	}
	prefix := opts.Prefix
	if prefix == "" {
		prefix = DefaultPrefix(domain)
	}
	if err := ValidatePrefix(prefix); err != nil {
		return "", err
	}
	return prefix, nil
}

func ensureTemplateDirExists(root *os.Root, srcBase string) error {
	srcInfo, err := root.Stat(srcBase)
	if err != nil {
		return fmt.Errorf("stat %s: %w", srcBase, err)
	}
	if !srcInfo.IsDir() {
		return fmt.Errorf("%s is not a directory", srcBase)
	}
	return nil
}

func ensureScaffoldTargetsAbsent(root *os.Root, dstBase, protoDstFile string) error {
	if err := ensureScaffoldTargetAbsent(root, dstBase, "directory"); err != nil {
		return err
	}
	return ensureScaffoldTargetAbsent(root, protoDstFile, "proto")
}

func ensureScaffoldTargetAbsent(root *os.Root, relPath, kind string) error {
	if _, statErr := root.Stat(relPath); statErr == nil {
		return fmt.Errorf("target %s %q already exists", kind, relPath)
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return fmt.Errorf("stat target %s %q: %w", kind, relPath, statErr)
	}
	return nil
}

func copyTemplateTree(root *os.Root, replacer *strings.Replacer, srcBase, dstBase string) error {
	return fs.WalkDir(root.FS(), srcBase, func(relPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relPath = filepath.ToSlash(relPath)
		subRel := strings.TrimPrefix(relPath, srcBase)
		subRel = strings.TrimPrefix(subRel, "/")

		if subRel == "" {
			return root.MkdirAll(dstBase, 0o750)
		}
		if !d.IsDir() && strings.HasPrefix(d.Name(), "seed_dev") {
			return nil
		}

		mappedSub := replacer.Replace(subRel)
		dstRel := filepath.ToSlash(filepath.Join(dstBase, mappedSub))
		if d.IsDir() {
			return root.MkdirAll(dstRel, 0o750)
		}

		raw, readErr := root.ReadFile(relPath)
		if readErr != nil {
			return fmt.Errorf("read %q: %w", relPath, readErr)
		}
		parent := filepath.ToSlash(filepath.Dir(dstRel))
		if mkErr := root.MkdirAll(parent, 0o750); mkErr != nil {
			return fmt.Errorf("mkdir %q: %w", parent, mkErr)
		}
		rendered := replacer.Replace(string(raw))
		if writeErr := root.WriteFile(dstRel, []byte(rendered), 0o600); writeErr != nil {
			return fmt.Errorf("write %q: %w", dstRel, writeErr)
		}
		return nil
	})
}

func writeScaffoldProtoFile(root *os.Root, replacer *strings.Replacer, srcFile, fallback, dstFile string) error {
	dstDir := filepath.ToSlash(filepath.Dir(dstFile))
	if mkErr := root.MkdirAll(dstDir, 0o750); mkErr != nil {
		return fmt.Errorf("mkdir %q: %w", dstDir, mkErr)
	}
	protoRaw := fallback
	if rawBytes, readErr := root.ReadFile(srcFile); readErr == nil {
		protoRaw = string(rawBytes)
	}
	renderedProto := replacer.Replace(protoRaw)
	if writeErr := root.WriteFile(dstFile, []byte(renderedProto), 0o600); writeErr != nil {
		return fmt.Errorf("write %q: %w", dstFile, writeErr)
	}
	return nil
}

func buildPlaceholderReplacer(domain, prefix string) *strings.Replacer {
	titleDomain := strings.ToUpper(domain[:1]) + domain[1:]
	upperDomain := strings.ToUpper(domain)
	return strings.NewReplacer(
		`Prefix() string { return "tpl" }`, `Prefix() string { return "`+prefix+`" }`,
		`"tpl_<base32>"`, `"`+prefix+`_<base32>"`,
		"text/template", "text/template",
		"html/template", "html/template",
		"templates", "templates",
		"Templates", "Templates",
		"TEMPLATES", "TEMPLATES",
		"template_ids", "template_ids",
		"TemplateIDs", "TemplateIDs",
		"TEMPLATE_IDS", "TEMPLATE_IDS",
		"template_id", "template_id",
		"TemplateID", "TemplateID",
		"TEMPLATE_ID", "TEMPLATE_ID",
		"TemplateKey", "TemplateKey",
		"domains/_template", "domains/"+domain,
		"domains/_Template", "domains/"+titleDomain,
		"domains/_TEMPLATE", "domains/"+upperDomain,
		"template", domain,
		"Template", titleDomain,
		"TEMPLATE", upperDomain,
	)
}

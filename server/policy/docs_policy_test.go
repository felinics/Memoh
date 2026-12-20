package policy_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var (
	forbiddenOSSDocTermsRe = regexp.MustCompile(
		`(?i:(?:^|[^a-z0-9])(ragdoll|airwallex|stripe|telegram|billing|svix|emailcompile|memoh\s+1\.0)(?:$|[^a-z0-9]))|(?:^|[^a-zA-Z0-9])(Resend)(?:$|[^a-zA-Z0-9])|(?i:(?:^|[^a-z0-9_-])(cloud/))`,
	)
	forbiddenOSSInternalRefRe = regexp.MustCompile(`\b(?:ADR-\d{4}|DR-\d{4}|INV-\d{3}|DEV-\d{2})\b`)
	markdownInlineCodeRe      = regexp.MustCompile("`[^`]*`")
	markdownLinkRe            = regexp.MustCompile(`!?\[[^\]]*\]\(([^)\r\n]+)\)`)

	expectedOSSDocsGuides = []string{
		"docs/authentication.md",
		"docs/notifications-and-inbox.md",
		"docs/self-hosting.md",
	}
)

type docsViolation struct {
	file    string
	line    int
	message string
}

type markdownLinkRef struct {
	line   int
	target string
}

func TestDocsPolicy(t *testing.T) {
	t.Parallel()

	root, err := os.OpenRoot("../..")
	if err != nil {
		t.Fatalf("open OSS root: %v", err)
	}
	t.Cleanup(func() { _ = root.Close() })

	t.Run("Rule1_OSSSourceNoCJK", func(t *testing.T) {
		t.Parallel()
		for _, v := range checkOSSSourceNoCJK(t, root) {
			t.Errorf("%s:%d: %s", v.file, v.line, v.message)
		}
	})

	t.Run("Rule2_OSSDocsEnglishOnly", func(t *testing.T) {
		t.Parallel()
		for _, v := range checkOSSDocsEnglishOnly(t, root) {
			t.Errorf("%s:%d: %s", v.file, v.line, v.message)
		}
	})

	t.Run("Rule3_OSSDocsNoCommercialLeaks", func(t *testing.T) {
		t.Parallel()
		for _, v := range checkOSSDocsNoCommercialLeaks(t, root) {
			t.Errorf("%s:%d: %s", v.file, v.line, v.message)
		}
	})

	t.Run("Rule4_OSSDocsNoBrokenRelativeLinks", func(t *testing.T) {
		t.Parallel()
		for _, v := range checkMarkdownRelativeLinks(t, root, nil) {
			t.Errorf("%s:%d: %s", v.file, v.line, v.message)
		}
	})

	t.Run("Rule5_OSSDocsStrictThreeGuides", func(t *testing.T) {
		t.Parallel()
		for _, v := range checkOSSDocsStrictThreeGuides(t, root) {
			t.Errorf("%s: %s", v.file, v.message)
		}
	})

	t.Run("Rule6_OSSNoInternalTrackingIDs", func(t *testing.T) {
		t.Parallel()
		for _, v := range checkOSSNoInternalRefs(t, root) {
			t.Errorf("%s:%d: %s", v.file, v.line, v.message)
		}
	})
}

func TestDocsPolicyFixtures(t *testing.T) {
	t.Parallel()

	if !hasCJKRune("hello \u4e2d\u6587 world") {
		t.Error("expected hasCJKRune to detect CJK characters")
	}
	if hasCJKRune("pure English ASCII and punctuation — 100%") {
		t.Error("unexpected CJK match on pure English string")
	}

	if !isLocalizedMarkdownMirror("README_CN.md") || !isLocalizedMarkdownMirror("docs/guide_CN.md") || !isLocalizedMarkdownMirror("docs/guide.zh-CN.md") {
		t.Error("expected explicit Chinese mirror suffixes to be recognized")
	}
	if isLocalizedMarkdownMirror("README.md") || isLocalizedMarkdownMirror("docs/self-hosting.md") {
		t.Error("unexpected localized mirror match on primary English docs")
	}

	for _, sample := range []string{
		"Powered by Ragdoll internal control plane",
		"Configure Airwallex or Stripe webhooks",
		"Telegram Forum Topic bridge",
		"See billing/v1 for details",
		"Edit cloud/domains/ops",
		"Migrating from Memoh 1.0",
		"Deliver via Resend API with Svix webhooks",
		"Compile HTML via emailcompile",
	} {
		if match := findForbiddenOSSDocTerm(sample); match == "" {
			t.Errorf("expected forbidden term detection for %q", sample)
		}
	}

	for _, clean := range []string{
		"Self-hosted Memoh 2.0 platform with PostgreSQL 18",
		"Generic OIDC provider (Keycloak, Okta, Zitadel)",
		"Configure personal inbox templates and locale overrides",
		"Operators can resend a pending tenant invitation",
	} {
		if match := findForbiddenOSSDocTerm(clean); match != "" {
			t.Errorf("unexpected forbidden term %q in clean text %q", match, clean)
		}
	}

	links := extractRelativeLinks("See [Guide](docs/self-hosting.md#ports) and [Web](https://example.com) and `[Fake](missing.md)` and [Anchor](#top)")
	if len(links) != 1 || links[0].target != "docs/self-hosting.md#ports" {
		t.Errorf("unexpected extracted links: %+v", links)
	}

	t.Run("strict_three_guides_invariant", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeFixtureFile(t, dir, "docs/authentication.md", "# Auth\n")
		writeFixtureFile(t, dir, "docs/notifications-and-inbox.md", "# Inbox\n")
		writeFixtureFile(t, dir, "docs/self-hosting.md", "# Self-Hosting\n")

		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("open temp root: %v", err)
		}
		t.Cleanup(func() { _ = root.Close() })

		if got := checkOSSDocsStrictThreeGuides(t, root); len(got) != 0 {
			t.Fatalf("expected 0 violations for exact 3 guides, got %+v", got)
		}

		writeFixtureFile(t, dir, "docs/email-customization.md", "# Extra\n")
		if got := checkOSSDocsStrictThreeGuides(t, root); len(got) == 0 {
			t.Fatal("expected violation when extra guide is added to docs/")
		}
	})

	t.Run("no_internal_tracking_ids", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeFixtureFile(t, dir, "docs/self-hosting.md", "# Self-Hosting\n\nSee ADR-0004 for details.\n")
		writeFixtureFile(t, dir, "server/domains/iam/clean.go", "package iam\n\n// Option A uses Pattern 1: self-contained invariant explanation.\nconst sampleInvoice = \"INV-001\"\n")
		writeFixtureFile(t, dir, "server/domains/iam/bad.go", "package iam\n\n// Guarded by DEV-02.\nfunc f() {}\n")
		writeFixtureFile(t, dir, "deploy/dev/config.yaml", "# See INV-005 for role rules\nenv: dev\n")

		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("open temp root: %v", err)
		}
		t.Cleanup(func() { _ = root.Close() })

		got := checkOSSNoInternalRefs(t, root)
		if len(got) != 3 {
			t.Fatalf("expected 3 internal-ref violations, got %d: %+v", len(got), got)
		}
	})

	t.Run("source_no_cjk_skips_generated_build_artifacts", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeFixtureFile(t, dir, "apps/web/dist/assets/locale-bundle.js", "export const label = \"\u4e2d\u6587\";\n")
		writeFixtureFile(t, dir, "packages/portal/src/paraglide/messages/zh-CN.js", "export const common_save = () => \"\u4fdd\u5b58\";\n")
		writeFixtureFile(t, dir, "apps/web/src/clean.ts", "export const ok = \"English only\";\n")
		writeFixtureFile(t, dir, "apps/web/src/bad.ts", "// \u4e2d\u6587 comment\nexport const bad = true;\n")

		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("open temp root: %v", err)
		}
		t.Cleanup(func() { _ = root.Close() })

		got := checkOSSSourceNoCJK(t, root)
		if len(got) != 1 || got[0].file != "apps/web/src/bad.ts" || got[0].line != 1 {
			t.Fatalf("expected exactly 1 CJK violation on src/bad.ts:1 (skipping dist/ and src/paraglide/), got %+v", got)
		}
	})
}

func checkOSSSourceNoCJK(t *testing.T, root *os.Root) []docsViolation {
	t.Helper()
	var violations []docsViolation
	err := walkOSSFiles(root, func(rel string) error {
		if !isCheckedOSSSourceFile(rel) || isExemptOSSSourceCJK(rel) {
			return nil
		}
		data, rerr := root.ReadFile(rel)
		if rerr != nil {
			return rerr
		}
		lineNo := 0
		for line := range strings.SplitSeq(string(data), "\n") {
			lineNo++
			if hasCJKRune(line) {
				violations = append(violations, docsViolation{
					file:    rel,
					line:    lineNo,
					message: "non-test OSS source file must not contain CJK characters",
				})
				break
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk OSS source files: %v", err)
	}
	return violations
}

func checkOSSDocsEnglishOnly(t *testing.T, root *os.Root) []docsViolation {
	t.Helper()
	var violations []docsViolation
	err := walkOSSFiles(root, func(rel string) error {
		if !strings.HasSuffix(rel, ".md") || isLocalizedMarkdownMirror(rel) {
			return nil
		}
		data, rerr := root.ReadFile(rel)
		if rerr != nil {
			return rerr
		}
		lineNo := 0
		for line := range strings.SplitSeq(string(data), "\n") {
			lineNo++
			if hasCJKRune(line) {
				violations = append(violations, docsViolation{
					file:    rel,
					line:    lineNo,
					message: "OSS primary Markdown documentation must be English-only (only README_CN.md / *_CN.md / *.zh-CN.md may contain CJK)",
				})
				break
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk OSS markdown files: %v", err)
	}
	return violations
}

func checkOSSDocsNoCommercialLeaks(t *testing.T, root *os.Root) []docsViolation {
	t.Helper()
	var violations []docsViolation
	err := walkOSSFiles(root, func(rel string) error {
		if !strings.HasSuffix(rel, ".md") {
			return nil
		}
		data, rerr := root.ReadFile(rel)
		if rerr != nil {
			return rerr
		}
		lineNo := 0
		for line := range strings.SplitSeq(string(data), "\n") {
			lineNo++
			if term := findForbiddenOSSDocTerm(line); term != "" {
				violations = append(violations, docsViolation{
					file:    rel,
					line:    lineNo,
					message: "OSS Markdown file leaks forbidden internal/commercial term " + term,
				})
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk OSS markdown files for leaks: %v", err)
	}
	return violations
}

func checkMarkdownRelativeLinks(t *testing.T, root *os.Root, include func(rel string) bool) []docsViolation {
	t.Helper()
	var violations []docsViolation
	err := walkOSSFiles(root, func(rel string) error {
		if !strings.HasSuffix(rel, ".md") {
			return nil
		}
		if include != nil && !include(rel) {
			return nil
		}
		data, rerr := root.ReadFile(rel)
		if rerr != nil {
			return rerr
		}
		for _, ref := range extractRelativeLinks(string(data)) {
			cleanPath := stripLinkSuffix(ref.target)
			if cleanPath == "" {
				continue
			}
			resolved := path.Clean(path.Join(path.Dir(rel), cleanPath))
			if resolved == ".." || strings.HasPrefix(resolved, "../") || path.IsAbs(resolved) {
				violations = append(violations, docsViolation{
					file:    rel,
					line:    ref.line,
					message: "relative Markdown link escapes repository root: " + ref.target,
				})
				continue
			}
			if _, statErr := root.Stat(resolved); statErr != nil {
				violations = append(violations, docsViolation{
					file:    rel,
					line:    ref.line,
					message: "broken relative Markdown link " + ref.target + " (resolved: " + resolved + ")",
				})
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk markdown files for links: %v", err)
	}
	return violations
}

func walkOSSFiles(root *os.Root, visit func(rel string) error) error {
	return fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || name == "." {
			return walkErr
		}
		if entry.IsDir() {
			base := entry.Name()
			if (strings.HasPrefix(base, ".") && base != ".mise") || base == "node_modules" || base == "vendor" || base == "dist" || isParaglideGeneratedDir(name) {
				return fs.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		return visit(name)
	})
}

func isCheckedOSSSourceFile(rel string) bool {
	switch strings.ToLower(path.Ext(path.Base(rel))) {
	case ".go", ".proto", ".sql", ".ts", ".tsx", ".js", ".mjs", ".yaml", ".yml", ".sh":
		return true
	default:
		return false
	}
}

func isExemptOSSSourceCJK(rel string) bool {
	if strings.HasSuffix(rel, "_test.go") {
		return true
	}
	// Localized i18n JSON catalogs under messages/ (or locales/) intentionally contain non-ASCII translations.
	return (strings.Contains(rel, "messages/") || strings.Contains(rel, "locales/")) && strings.HasSuffix(rel, ".json")
}

func isParaglideGeneratedDir(rel string) bool {
	return rel == "src/paraglide" || strings.HasSuffix(rel, "/src/paraglide")
}

func isLocalizedMarkdownMirror(rel string) bool {
	base := path.Base(rel)
	return base == "README_CN.md" || strings.HasSuffix(base, "_CN.md") || strings.HasSuffix(base, ".zh-CN.md")
}

func hasCJKRune(s string) bool {
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FFF {
			return true
		}
	}
	return false
}

func checkOSSDocsStrictThreeGuides(t *testing.T, root *os.Root) []docsViolation {
	t.Helper()
	var found []string
	err := fs.WalkDir(root.FS(), "docs", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || name == "docs" {
			return walkErr
		}
		if entry.IsDir() {
			if strings.HasPrefix(entry.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if entry.Type().IsRegular() {
			found = append(found, name)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk OSS docs/: %v", err)
	}

	var violations []docsViolation
	for _, rel := range found {
		if !slices.Contains(expectedOSSDocsGuides, rel) {
			violations = append(violations, docsViolation{
				file:    rel,
				message: "unexpected file in OSS docs/ (must strictly contain only the 3 pure-English self-hosting guides)",
			})
		}
	}
	for _, expected := range expectedOSSDocsGuides {
		if !slices.Contains(found, expected) {
			violations = append(violations, docsViolation{
				file:    expected,
				message: "missing required OSS self-hosting guide",
			})
		}
	}
	return violations
}

func checkOSSNoInternalRefs(t *testing.T, root *os.Root) []docsViolation {
	t.Helper()
	var violations []docsViolation
	err := walkOSSFiles(root, func(rel string) error {
		if isGeneratedOSSPath(rel) || rel == "server/policy/docs_policy_test.go" {
			return nil
		}
		ext := strings.ToLower(path.Ext(rel))
		switch ext {
		case ".md":
			data, rerr := root.ReadFile(rel)
			if rerr != nil {
				return rerr
			}
			lineNo := 0
			for line := range strings.SplitSeq(string(data), "\n") {
				lineNo++
				if ref := forbiddenOSSInternalRefRe.FindString(line); ref != "" {
					violations = append(violations, docsViolation{
						file:    rel,
						line:    lineNo,
						message: "OSS Markdown must not reference internal tracking ID " + ref,
					})
				}
			}
		case ".go":
			data, rerr := root.ReadFile(rel)
			if rerr != nil {
				return rerr
			}
			fset := token.NewFileSet()
			file, perr := parser.ParseFile(fset, rel, data, parser.ParseComments)
			if perr != nil {
				return perr
			}
			for _, cg := range file.Comments {
				for _, c := range cg.List {
					if ref := forbiddenOSSInternalRefRe.FindString(c.Text); ref != "" {
						violations = append(violations, docsViolation{
							file:    rel,
							line:    fset.Position(c.Pos()).Line,
							message: "OSS Go comment must be self-contained and not reference internal tracking ID " + ref,
						})
					}
				}
			}
		case ".proto", ".sql", ".ts", ".tsx", ".js", ".mjs", ".yaml", ".yml", ".sh", ".toml":
			data, rerr := root.ReadFile(rel)
			if rerr != nil {
				return rerr
			}
			lineNo := 0
			for line := range strings.SplitSeq(string(data), "\n") {
				lineNo++
				if !isOSSCommentLine(ext, line) {
					continue
				}
				if ref := forbiddenOSSInternalRefRe.FindString(line); ref != "" {
					violations = append(violations, docsViolation{
						file:    rel,
						line:    lineNo,
						message: "OSS source comment must be self-contained and not reference internal tracking ID " + ref,
					})
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk OSS files for internal refs: %v", err)
	}
	return violations
}

func isGeneratedOSSPath(rel string) bool {
	return strings.HasPrefix(rel, "api/gen/") ||
		strings.Contains(rel, "/sqlcgen/") ||
		strings.Contains(rel, "/src/gen/") ||
		strings.HasPrefix(rel, "src/paraglide/") ||
		strings.Contains(rel, "/src/paraglide/") ||
		strings.Contains(rel, "/dist/") ||
		strings.HasSuffix(rel, ".pb.go") ||
		strings.HasSuffix(rel, ".connect.go")
}

func isOSSCommentLine(ext, raw string) bool {
	trimmed := strings.TrimSpace(raw)
	switch ext {
	case ".proto", ".ts", ".tsx", ".js", ".mjs":
		return strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "/*") || strings.HasPrefix(trimmed, "*")
	case ".sql":
		return strings.HasPrefix(trimmed, "--") || strings.HasPrefix(trimmed, "/*") || strings.HasPrefix(trimmed, "*")
	case ".yaml", ".yml", ".sh", ".toml":
		return strings.HasPrefix(trimmed, "#")
	default:
		return false
	}
}

func findForbiddenOSSDocTerm(line string) string {
	match := forbiddenOSSDocTermsRe.FindStringSubmatch(line)
	if match == nil {
		return ""
	}
	for _, group := range match[1:] {
		if group != "" {
			return group
		}
	}
	return ""
}

func extractRelativeLinks(content string) []markdownLinkRef {
	var refs []markdownLinkRef
	inFence := false
	lineNo := 0
	for rawLine := range strings.SplitSeq(content, "\n") {
		lineNo++
		trimmed := strings.TrimSpace(rawLine)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		cleaned := markdownInlineCodeRe.ReplaceAllString(rawLine, "")
		for _, match := range markdownLinkRe.FindAllStringSubmatch(cleaned, -1) {
			target := normalizeLinkTarget(match[1])
			if target == "" || isExternalOrAnchorLink(target) {
				continue
			}
			refs = append(refs, markdownLinkRef{line: lineNo, target: target})
		}
	}
	return refs
}

func normalizeLinkTarget(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "<") && strings.HasSuffix(s, ">") {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func isExternalOrAnchorLink(target string) bool {
	lower := strings.ToLower(target)
	for _, prefix := range []string{"http://", "https://", "mailto:", "tel:", "#"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func stripLinkSuffix(target string) string {
	if i := strings.IndexAny(target, "#?"); i >= 0 {
		return target[:i]
	}
	return target
}

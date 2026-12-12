package policy_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/policy"
)

const ruleOSSNotificationsPurity = "rule_oss_notifications_purity"

var (
	forbiddenOSSRetiredPaths = []string{
		"api/proto/memoh/notifications/admin",
		"api/gen/go/memoh/notifications/admin",
		"packages/api-sdk/src/gen/memoh/notifications/admin",
		"server/tools/emailcompile",
	}

	forbiddenOSSNotifSubdirs = []string{
		"server/domains/notifications/internal/provider",
		"server/domains/notifications/internal/resend",
		"server/domains/notifications/internal/service/email",
		"server/domains/notifications/internal/service/admin",
		"server/domains/notifications/internal/service/announcement",
		"server/domains/notifications/internal/service/announcements",
		"server/domains/notifications/internal/service/webhook",
	}

	forbiddenOSSNotifImports = []string{
		"github.com/wneessen/go-mail",
		"github.com/yuin/goldmark",
		"html/template",
		"net/smtp",
		ossModulePath + "/api/gen/go/memoh/notifications/admin",
	}

	forbiddenOSSNotifFilenameTokens = []string{
		"smtp",
		"resend",
		"svix",
		"announcement",
		"announcements",
		"suppression",
		"suppressions",
		"unsubscribe",
		"cooldown",
		"cooldowns",
		"delivery",
		"deliveries",
		"email",
	}

	forbiddenOSSNotifIdentTokens = []string{
		"smtp",
		"resend",
		"svix",
		"announcement",
		"announcements",
		"suppression",
		"suppressions",
		"unsubscribe",
		"cooldown",
		"cooldowns",
		"mailpit",
	}

	forbiddenOSSNotifStringLiterals = []string{
		"notif_deliveries",
		"notif_delivery_dedup",
		"notif_suppressions",
		"notif_cooldowns",
		"notif_announcements",
		"notif_announcement_dismissals",
		"notifications_critical",
		"notifications_default",
		"list-unsubscribe",
		"hard_bounce",
		"spam_complaint",
		"/webhooks/v1/unsubscribe",
		"/webhooks/v1/email/",
	}
)

func TestOSSNotificationsOrthogonalPurity(t *testing.T) {
	t.Parallel()

	root, err := os.OpenRoot("../..")
	if err != nil {
		t.Fatalf("open OSS root: %v", err)
	}
	t.Cleanup(func() { _ = root.Close() })

	violations, err := checkOSSNotificationsOrthogonalPurity(root)
	if err != nil {
		t.Fatalf("check OSS notifications purity: %v", err)
	}
	for _, v := range violations {
		t.Error(v)
	}
}

func TestOSSNotificationsOrthogonalPurityFixtures(t *testing.T) {
	t.Parallel()

	t.Run("accepts_pure_inbox_and_4nf_preferences", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeFixtureFile(t, dir, "server/domains/notifications/module.go", `package notifications
import _ "text/template"
type InboxService struct{}
`)
		writeFixtureFile(t, dir, "server/domains/notifications/internal/templates/inbox.security_alert.v1.title.tmpl", `Security alert`)
		writeFixtureFile(t, dir, "server/domains/notifications/internal/templates/inbox.security_alert.v1.body.tmpl", `Alert body`)
		writeFixtureFile(t, dir, "server/domains/notifications/public/templates.go", `package public
// SecurityAlertEmailChanged describes an IAM address-change inbox alert.
const SecurityAlertEmailChanged = "email_changed"
`)

		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("open temp root: %v", err)
		}
		t.Cleanup(func() { _ = root.Close() })

		violations, err := checkOSSNotificationsOrthogonalPurity(root)
		if err != nil {
			t.Fatalf("check purity: %v", err)
		}
		if len(violations) != 0 {
			t.Fatalf("expected 0 violations, got %v", violations)
		}
	})

	t.Run("rejects_retired_paths_email_imports_html_templates_and_identifiers", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeFixtureFile(t, dir, "api/proto/memoh/notifications/admin/v1/notification.proto", `syntax = "proto3";`)
		writeFixtureFile(t, dir, "server/tools/emailcompile/main.go", `package main`)
		writeFixtureFile(t, dir, "server/domains/notifications/internal/provider/smtp.go", `package provider
import _ "github.com/wneessen/go-mail"
`)
		writeFixtureFile(t, dir, "server/domains/notifications/internal/templates/auth.otp.v1.html.tmpl", `<html></html>`)
		writeFixtureFile(t, dir, "server/domains/notifications/internal/domain/bad.go", `package domain
import _ "html/template"
const queue = "notifications_critical"
type AnnouncementBanner struct{}
`)

		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("open temp root: %v", err)
		}
		t.Cleanup(func() { _ = root.Close() })

		violations, err := checkOSSNotificationsOrthogonalPurity(root)
		if err != nil {
			t.Fatalf("check purity: %v", err)
		}
		for _, wantSubstr := range []string{
			"api/proto/memoh/notifications/admin",
			"server/tools/emailcompile",
			"server/domains/notifications/internal/provider",
			"github.com/wneessen/go-mail",
			"auth.otp.v1.html.tmpl",
			"html/template",
			"notifications_critical",
			"AnnouncementBanner",
		} {
			if !slices.ContainsFunc(violations, func(v policy.Violation) bool {
				return v.Rule == ruleOSSNotificationsPurity && (strings.Contains(v.File, wantSubstr) || strings.Contains(v.Message, wantSubstr))
			}) {
				t.Errorf("expected violation mentioning %q, got %v", wantSubstr, violations)
			}
		}
	})
}

func checkOSSNotificationsOrthogonalPurity(root *os.Root) ([]policy.Violation, error) {
	var violations []policy.Violation

	for _, retired := range forbiddenOSSRetiredPaths {
		if _, err := root.Stat(retired); err == nil {
			violations = append(violations, policy.Violation{
				Rule:    ruleOSSNotificationsPurity,
				File:    retired,
				Message: fmt.Sprintf("retired Cloud-only notifications path %q must not exist in OSS", retired),
			})
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("stat %s: %w", retired, err)
		}
	}

	for _, subdir := range forbiddenOSSNotifSubdirs {
		if _, err := root.Stat(subdir); err == nil {
			violations = append(violations, policy.Violation{
				Rule:    ruleOSSNotificationsPurity,
				File:    subdir,
				Message: fmt.Sprintf("OSS domains/notifications must remain pure inbox+preferences and must not contain %q", subdir),
			})
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("stat %s: %w", subdir, err)
		}
	}

	if _, err := root.Stat("server/domains/notifications"); os.IsNotExist(err) {
		return violations, nil
	} else if err != nil {
		return nil, fmt.Errorf("stat server/domains/notifications: %w", err)
	}

	walkErr := fs.WalkDir(root.FS(), "server/domains/notifications", func(rel string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if strings.HasPrefix(entry.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		fileViolations, err := checkOSSNotificationsFile(root, rel)
		if err != nil {
			return err
		}
		violations = append(violations, fileViolations...)
		return nil
	})
	if walkErr != nil {
		return nil, fmt.Errorf("walk server/domains/notifications: %w", walkErr)
	}
	return violations, nil
}

func checkOSSNotificationsFile(root *os.Root, rel string) ([]policy.Violation, error) {
	var out []policy.Violation
	base := path.Base(rel)
	isTest := strings.HasSuffix(base, "_test.go")

	if strings.HasSuffix(base, ".html.tmpl") || strings.HasSuffix(base, ".subject.tmpl") || strings.HasSuffix(base, ".css") {
		out = append(out, policy.Violation{
			Rule:    ruleOSSNotificationsPurity,
			File:    rel,
			Message: "OSS notifications must contain only plain-text inbox templates (*.title.tmpl / *.body.tmpl), not email HTML/subject/CSS assets",
		})
	}

	if !isTest && !strings.HasSuffix(base, ".md") {
		stem := strings.TrimSuffix(base, path.Ext(base))
		for _, tok := range policy.SplitIdentifierTokens(stem) {
			if slices.Contains(forbiddenOSSNotifFilenameTokens, tok) {
				out = append(out, policy.Violation{
					Rule:    ruleOSSNotificationsPurity,
					File:    rel,
					Message: fmt.Sprintf("OSS notifications filename %q contains Cloud email/announcement token %q", base, tok),
				})
				break
			}
		}
	}

	if !strings.HasSuffix(base, ".go") {
		return out, nil
	}

	data, err := root.ReadFile(rel)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", rel, err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, rel, data, parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", rel, err)
	}

	for _, imp := range file.Imports {
		if imp.Path == nil {
			continue
		}
		pkgPath, unqErr := strconv.Unquote(imp.Path.Value)
		if unqErr != nil {
			continue
		}
		for _, forbidden := range forbiddenOSSNotifImports {
			if pkgPath == forbidden || strings.HasPrefix(pkgPath, forbidden+"/") {
				out = append(out, policy.Violation{
					Rule:    ruleOSSNotificationsPurity,
					File:    rel,
					Line:    fset.Position(imp.Pos()).Line,
					Message: fmt.Sprintf("OSS notifications must not import email/HTML/admin package %q", pkgPath),
				})
			}
		}
	}

	if isTest {
		return out, nil
	}

	ast.Inspect(file, func(n ast.Node) bool {
		if _, isImp := n.(*ast.ImportSpec); isImp {
			return false
		}
		switch node := n.(type) {
		case *ast.Ident:
			for _, tok := range policy.SplitIdentifierTokens(node.Name) {
				if slices.Contains(forbiddenOSSNotifIdentTokens, tok) {
					out = append(out, policy.Violation{
						Rule:    ruleOSSNotificationsPurity,
						File:    rel,
						Line:    fset.Position(node.Pos()).Line,
						Message: fmt.Sprintf("OSS notifications identifier %q contains Cloud email/announcement token %q", node.Name, tok),
					})
					break
				}
			}
		case *ast.BasicLit:
			if node.Kind != token.STRING {
				return true
			}
			val, unqErr := strconv.Unquote(node.Value)
			if unqErr != nil {
				return true
			}
			lower := strings.ToLower(val)
			for _, bad := range forbiddenOSSNotifStringLiterals {
				if strings.Contains(lower, bad) {
					out = append(out, policy.Violation{
						Rule:    ruleOSSNotificationsPurity,
						File:    rel,
						Line:    fset.Position(node.Pos()).Line,
						Message: fmt.Sprintf("OSS notifications string literal %q references retired Cloud email/announcement artifact %q", val, bad),
					})
					break
				}
			}
		}
		return true
	})

	return out, nil
}

func writeFixtureFile(t *testing.T, rootDir, relPath, content string) {
	t.Helper()
	full := filepath.Join(rootDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

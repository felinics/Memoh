package notifications_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/notifications"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
)

func TestDefaultConfigValidate(t *testing.T) {
	t.Parallel()

	cfg := notifications.DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate() failed: %v", err)
	}
}

func TestConfigValidateRejectsInvalidFields(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		mutate  func(*notifications.Config)
		wantErr string
	}{
		{
			name:    "default page size below 1",
			mutate:  func(c *notifications.Config) { c.DefaultPageSize = 0 },
			wantErr: "default_page_size",
		},
		{
			name:    "max page size below default",
			mutate:  func(c *notifications.Config) { c.DefaultPageSize = 20; c.MaxPageSize = 10 },
			wantErr: "max_page_size",
		},
		{
			name:    "empty app name",
			mutate:  func(c *notifications.Config) { c.AppName = "   " },
			wantErr: "app_name",
		},
		{
			name:    "crlf app name",
			mutate:  func(c *notifications.Config) { c.AppName = "Memoh\r\nInjected" },
			wantErr: "app_name",
		},
		{
			name:    "non-positive inbox retention",
			mutate:  func(c *notifications.Config) { c.InboxRetention = 0 },
			wantErr: "inbox_retention",
		},
		{
			name:    "non-positive cleanup interval",
			mutate:  func(c *notifications.Config) { c.CleanupInterval = 0 },
			wantErr: "cleanup_interval",
		},
		{
			name:    "non-positive cleanup timeout",
			mutate:  func(c *notifications.Config) { c.CleanupTimeout = 0 },
			wantErr: "cleanup_timeout",
		},
		{
			name:    "cleanup batch limit below 1",
			mutate:  func(c *notifications.Config) { c.CleanupBatchLimit = 0 },
			wantErr: "cleanup_batch_limit",
		},
		{
			name:    "cleanup max batches below 1",
			mutate:  func(c *notifications.Config) { c.CleanupMaxBatches = 0 },
			wantErr: "cleanup_max_batches",
		},
		{
			name:    "nonexistent locale override dir",
			mutate:  func(c *notifications.Config) { c.LocaleOverrideDir = filepath.Join(t.TempDir(), "missing") },
			wantErr: "locale_override_dir",
		},
		{
			name:    "nonexistent templates override dir",
			mutate:  func(c *notifications.Config) { c.TemplatesOverrideDir = filepath.Join(t.TempDir(), "missing") },
			wantErr: "templates_override_dir",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := notifications.DefaultConfig()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate() err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestConfigValidateOverrideDirs(t *testing.T) {
	t.Parallel()

	t.Run("valid locale and template overrides", func(t *testing.T) {
		t.Parallel()
		localeDir := t.TempDir()
		tmplDir := t.TempDir()

		if err := os.WriteFile(
			filepath.Join(localeDir, "en-US.json"),
			[]byte(`{"_meta":{"dir":"ltr"},"inbox":{"system_notice":{"prefix":"[Custom]"}}}`),
			0o600,
		); err != nil {
			t.Fatalf("write locale override: %v", err)
		}
		if err := os.WriteFile(
			filepath.Join(tmplDir, public.TemplateInboxSystemNoticeV1+".title.tmpl"),
			[]byte(`{{ .AppName }}: {{ .Title }}`),
			0o600,
		); err != nil {
			t.Fatalf("write template override: %v", err)
		}

		cfg := notifications.DefaultConfig()
		cfg.LocaleOverrideDir = localeDir
		cfg.TemplatesOverrideDir = tmplDir
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate() failed for valid overrides: %v", err)
		}
	})

	t.Run("invalid template syntax fails validation", func(t *testing.T) {
		t.Parallel()
		tmplDir := t.TempDir()
		if err := os.WriteFile(
			filepath.Join(tmplDir, public.TemplateInboxSystemNoticeV1+".title.tmpl"),
			[]byte(`{{ .Unclosed`),
			0o600,
		); err != nil {
			t.Fatalf("write bad template: %v", err)
		}

		cfg := notifications.DefaultConfig()
		cfg.TemplatesOverrideDir = tmplDir
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected syntax error from invalid template override")
		}
	})

	t.Run("file path rejected as override dir", func(t *testing.T) {
		t.Parallel()
		filePath := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
			t.Fatalf("write temp file: %v", err)
		}

		cfg := notifications.DefaultConfig()
		cfg.LocaleOverrideDir = filePath
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "must be a directory") {
			t.Fatalf("expected directory error for locale_override_dir, got %v", err)
		}

		cfg2 := notifications.DefaultConfig()
		cfg2.TemplatesOverrideDir = filePath
		if err := cfg2.Validate(); err == nil || !strings.Contains(err.Error(), "must be a directory") {
			t.Fatalf("expected directory error for templates_override_dir, got %v", err)
		}
	})
}

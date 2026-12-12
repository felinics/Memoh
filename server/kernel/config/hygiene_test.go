package config_test

import (
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/config"
)

func TestIsWeakDevSecret(t *testing.T) {
	t.Parallel()

	weakValues := []string{
		"",
		"   ",
		"\t\r\n",
		"dev",
		"DEV",
		"development",
		"secret",
		"password",
		"dev-otp-pepper-1234567890",
		"DEV-uppercase-secret-key",
		"dev_local_signing_key",
		"DEV_LOCAL_KEY",
		"app_dev_access_key",
		"service-dev-signing-key",
		"worker_dev",
		"service-dev",
		"change-me",
		"prod-secret-change-me-0123456789",
		"please-CHANGEME-now",
		"key_change_me_1234",
		"replace-me-with-real-key",
		"REPLACEME",
		"my-placeholder-secret-123456",
		"PLACEHOLDER_SECRET",
		"example",
		"example-signing-key",
		"AKIAIOSFODNN7EXAMPLE",
		"test-secret",
		"my-test-secret-value",
		"test_secret_1234",
		"insecure",
		"very-insecure-key-1234",
		"dummy",
		"dummy-signing-key-32bytes",
		"default",
		"default-signing-secret",
		"put-your-secret-key-here",
		"SECRET_KEY_HERE",
	}
	for _, raw := range weakValues {
		if !config.IsWeakDevSecret(raw) {
			t.Errorf("IsWeakDevSecret(%q) = false, want true", raw)
		}
	}

	strongValues := []string{
		"nondev-otp-pepper-minimum-16-chars",
		"nondev-totp-key-minimum-32-chars",
		"prod-rotate-secret-value-9f8e7d6c5b4a",
		"prod-real-secret-value-xyz987",
		"prod-suppression-pepper-secret-012345",
		"AKIAPRODKEY123456789",
		"whsec_live_primary_strong_987654321",
		"re_live_production_key_999",
		"4f8b9c2e1a7d6f305b8c9d0e1f2a3b4c5d6e7f8091a2b3c4",
		strings.Repeat("p", 32),
	}
	for _, raw := range strongValues {
		if config.IsWeakDevSecret(raw) {
			t.Errorf("IsWeakDevSecret(%q) = true, want false", raw)
		}
	}
}

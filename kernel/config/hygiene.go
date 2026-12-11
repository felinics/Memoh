package config

import (
	"slices"
	"strings"
)

var (
	weakDevExactValues = []string{
		"dev",
		"development",
		"secret",
		"password",
		"changeme",
		"change-me",
		"change_me",
		"placeholder",
		"example",
		"insecure",
		"dummy",
		"default",
		"test",
		"testing",
	}

	weakDevPrefixes = []string{
		"dev-",
		"dev_",
	}

	weakDevSuffixes = []string{
		"_dev",
		"-dev",
	}

	weakDevSubstrings = []string{
		"_dev_",
		"-dev-",
		"change-me",
		"change_me",
		"changeme",
		"replace-me",
		"replace_me",
		"replaceme",
		"placeholder",
		"example",
		"test-secret",
		"test_secret",
		"insecure",
		"dummy",
		"default",
		"secret-key-here",
		"secret_key_here",
	}
)

// IsWeakDevSecret reports whether raw is empty/whitespace-only or matches common
// development, default, or placeholder credential patterns (case-insensitive).
func IsWeakDevSecret(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" || slices.Contains(weakDevExactValues, lower) {
		return true
	}
	for _, prefix := range weakDevPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	for _, suffix := range weakDevSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	for _, substr := range weakDevSubstrings {
		if strings.Contains(lower, substr) {
			return true
		}
	}
	return false
}

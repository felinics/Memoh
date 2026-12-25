package domain_test

import (
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
)

func TestNormalizeDaemonInstanceID(t *testing.T) {
	got, err := domain.NormalizeDaemonInstanceID(" daemon-a ")
	if err != nil || got != "daemon-a" {
		t.Fatalf("NormalizeDaemonInstanceID = (%q, %v), want daemon-a", got, err)
	}
	for _, instanceID := range []string{"", " \t\n", strings.Repeat("x", 257)} {
		if _, err := domain.NormalizeDaemonInstanceID(instanceID); err == nil {
			t.Fatalf("NormalizeDaemonInstanceID(%q) accepted an invalid instance ID", instanceID)
		}
	}
}

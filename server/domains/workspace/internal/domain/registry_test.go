package domain_test

import (
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
)

func TestWorkspaceRegistrationName(t *testing.T) {
	w, err := domain.NewRegistration(uuid.NewV7(), "  builder  ", time.Now())
	if err != nil || w.Name != "builder" {
		t.Fatalf("NewRegistration = (%+v, %v)", w, err)
	}
	if _, err := domain.NewRegistration(uuid.NewV7(), " ", time.Now()); err == nil {
		t.Fatal("blank Workspace name accepted")
	}
}

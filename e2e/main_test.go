package e2e_test

import (
	"os"
	"testing"

	"github.com/felinics/memoh/v2/bootstrap"
	"github.com/felinics/memoh/v2/e2e/harness"
)

func TestMain(m *testing.M) {
	os.Exit(harness.RunWithSharedInfra(m, bootstrap.RunMigrations))
}

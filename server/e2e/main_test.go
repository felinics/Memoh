package e2e_test

import (
	"os"
	"testing"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/e2e/harness"
)

func TestMain(m *testing.M) {
	os.Exit(harness.RunWithSharedInfra(m, bootstrap.RunMigrations))
}

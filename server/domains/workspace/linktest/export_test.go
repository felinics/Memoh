package linktest

import (
	"os/exec"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/link"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

// StartSharedHolder installs the test key before accepting any daemon connections.
// Only the application role of this test database is shared with the caller.
func (s *Server) StartSharedHolder(t *testing.T, routes link.RedisRoutes, key string) string {
	t.Helper()
	keys, err := crypto.NewKeyringFromSecret("test", key, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.keyring = keys
	s.StartRoutedHolder(t, routes)
	return s.db.App
}

// ConfigureDaemon points a child daemon at this holder with the fixture's machine identity.
func (s *Server) ConfigureDaemon(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	transport, ok := s.client.Transport.(bearerTransport)
	if !ok {
		t.Fatal("missing machine credential transport")
	}
	cmd.Env = append(cmd.Env, "MEMOHD_SERVER="+s.edge.URL(), "MEMOHD_WORKSPACE="+s.WorkspaceID.String(),
		"MEMOHD_TOKEN="+transport.token)
}

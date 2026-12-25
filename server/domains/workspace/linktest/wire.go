package linktest

import (
	"context"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
)

// Attempt allocates a scoped provider request for a daemon wire test.
func (s *Server) Attempt(argv ...string) domain.LaunchInput {
	return domain.LaunchInput{TenantID: s.TenantID, WorkspaceID: s.WorkspaceID, TerminalID: domain.NewTerminalID(), Argv: argv}
}

// Lookup reads a provider record using the same text ID the daemon received.
func (s *Server) Lookup(ctx context.Context, id string) (domain.Terminal, error) {
	key, err := domain.ParseTerminalID(id)
	if err != nil {
		return domain.Terminal{}, err
	}
	return s.API.GetTerminal(ctx, domain.GetTerminalInput{TenantID: s.TenantID, TerminalID: key})
}

// Record requires the provider record to exist.
func (s *Server) Record(t *testing.T, id string) domain.Terminal {
	t.Helper()
	record, err := s.Lookup(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// Revoke closes the configured machine's credential on this holder.
func (s *Server) Revoke(ctx context.Context) error {
	_, err := s.API.RevokeCredential(s.Manager(ctx), domain.RevokeCredentialInput{TenantID: s.TenantID, CredentialID: s.CredentialID})
	return err
}

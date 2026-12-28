package domain_test

import (
	"errors"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestOpenRunCannotFollowAnotherSource(t *testing.T) {
	t.Parallel()
	credential := domain.NewCredentialID()
	var machine domain.Run
	if err := machine.Bind(1, domain.CredentialID{}); !errors.Is(err, public.ErrWorkspaceOffline) {
		t.Fatalf("missing machine credential: %v", err)
	}
	if err := machine.Bind(0, credential); !errors.Is(err, public.ErrWorkspaceOffline) {
		t.Fatalf("missing machine boot: %v", err)
	}

	// A reconnect is valid only on the original run, even after a rejected
	// attempt to switch credentials or boots.
	for range 2 {
		if err := machine.Bind(1, credential); err != nil {
			t.Fatal(err)
		}
		if err := machine.Bind(1, domain.CredentialID{}); !errors.Is(err, public.ErrWorkspaceOffline) {
			t.Fatalf("zero credential: %v", err)
		}
		if err := machine.Bind(2, credential); !errors.Is(err, public.ErrWorkspaceRestarted) {
			t.Fatalf("changed boot: %v", err)
		}
		if err := machine.Bind(1, domain.NewCredentialID()); !errors.Is(err, public.ErrWorkspaceRestarted) {
			t.Fatalf("changed machine credential: %v", err)
		}
	}
}

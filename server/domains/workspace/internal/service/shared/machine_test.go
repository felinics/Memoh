package shared_test

import (
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestMachineRouteRequiresMatchingRegistrationAndCredential(t *testing.T) {
	t.Parallel()
	record := domain.Registration{TenantID: uuid.NewV7(), ID: public.NewWorkspaceID()}
	route := shared.Route{Credential: domain.NewCredentialID(), Start: 1, Epoch: 1}
	for _, holder := range []uuid.UUID{uuid.Nil(), uuid.NewV7()} {
		route.Holder = holder
		machine := route.Snapshot(record.TenantID, record.ID, public.EnvironmentInfo{})
		if !machine.Matches(record) {
			t.Fatalf("valid route rejected for holder %v", holder)
		}
		for name, change := range map[string]func(*shared.Machine){
			"tenant":     func(m *shared.Machine) { m.Tenant = uuid.NewV7() },
			"workspace":  func(m *shared.Machine) { m.Workspace = public.NewWorkspaceID() },
			"credential": func(m *shared.Machine) { m.Credential = domain.CredentialID{} },
			"boot":       func(m *shared.Machine) { m.Start = 0 },
			"epoch":      func(m *shared.Machine) { m.Epoch = 0 },
		} {
			other := machine
			change(&other)
			if other.Matches(record) {
				t.Fatalf("invalid %s accepted for holder %v", name, holder)
			}
		}
	}
}

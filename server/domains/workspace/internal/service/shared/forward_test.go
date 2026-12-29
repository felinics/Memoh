package shared

import (
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestOperationTargetChecksForwardedIdentity(t *testing.T) {
	t.Parallel()
	actor := uuid.NewV7()
	access := ForwardAccess{Tenant: uuid.NewV7(), Principal: actor, Scope: domain.Caller{MemberID: actor, Session: true}}
	target := OperationTarget{
		Workspace: public.NewWorkspaceID(), Execution: domain.NewExecutionID(), ProcessBoot: 1,
		Route: Route{Holder: uuid.NewV7(), Start: 1, Epoch: 1, Credential: domain.NewCredentialID()},
	}
	if !target.valid(access) || !access.ValidClientScope() {
		t.Fatal("bound session was rejected")
	}
	credential := access
	credential.Scope.Session = false
	if credential.ValidClientScope() {
		t.Fatal("matching member ID alone established a session")
	}
	credential.Principal = uuid.NewV7()
	if !target.valid(credential) || credential.ValidClientScope() {
		t.Fatal("credential and member were not kept separate")
	}
	for _, scope := range []domain.Caller{{}, {MemberID: uuid.NewV7(), Session: true}} {
		other := access
		other.Scope = scope
		if target.valid(other) || other.ValidClientScope() {
			t.Fatal("missing or mismatched member accepted")
		}
	}
	target.Execution = domain.ExecutionID{}
	if target.valid(access) {
		t.Fatal("process boot without execution accepted")
	}
	target.Execution = domain.NewExecutionID()
	target.ProcessBoot = 0
	if target.valid(access) {
		t.Fatal("execution without process boot accepted")
	}
	target.ProcessBoot = 1
	target.Route.Credential = domain.CredentialID{}
	if target.valid(access) {
		t.Fatal("zero credential accepted")
	}
}

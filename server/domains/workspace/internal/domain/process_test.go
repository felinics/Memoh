package domain_test

import (
	"crypto/sha256"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestExecutionToolProofIsBoundToOneLaunch(t *testing.T) {
	t.Parallel()
	proof := sha256.Sum256([]byte("original process"))
	other := sha256.Sum256([]byte("another process"))
	origin := domain.ToolOrigin{ProofHash: sha256.Sum256(proof[:])}
	if !origin.Matches(proof[:]) || (domain.ToolOrigin{}).Matches(proof[:]) {
		t.Fatal("only the original process should match its stored proof hash")
	}
	if origin.Matches(other[:]) || origin.Matches(origin.ProofHash[:]) {
		t.Fatal("another process or the stored digest substituted for the proof")
	}
	for _, invalid := range [][]byte{nil, proof[:31], append(proof[:], 1), make([]byte, sha256.Size)} {
		origin.ProofHash = sha256.Sum256(invalid)
		if origin.Matches(invalid) {
			t.Fatal("an invalid proof matched its digest")
		}
	}
}

func TestExecutionBindingSurvivesStorageAndCompletion(t *testing.T) {
	t.Parallel()
	start := domain.Execution{
		ID: domain.NewExecutionID(), TenantID: uuid.NewV7(), WorkspaceID: public.NewWorkspaceID(),
		CreatedAt: time.Unix(123, 456789), CredentialID: domain.NewCredentialID(), BootSequence: 3,
		Initiator: uuid.NewV7(), InitiatorType: "customer",
	}
	stored := start
	stored.CreatedAt = start.CreatedAt.UTC().Truncate(time.Microsecond)
	stored.SpawnMayHaveBeenSent = true
	stored.AccessRevokedAt = new(stored.CreatedAt.Add(time.Second))
	stored.FinalEventID = "exit"
	stored.Result = &domain.ExecutionResult{Result: domain.ResultKill}
	if !start.SameAttempt(stored) || !stored.SameAttempt(start) {
		t.Fatal("new execution evidence invalidated the original binding")
	}
	for name, replace := range map[string]func(*domain.Execution){
		"execution":     func(e *domain.Execution) { e.ID = domain.NewExecutionID() },
		"tenant":        func(e *domain.Execution) { e.TenantID = uuid.NewV7() },
		"workspace":     func(e *domain.Execution) { e.WorkspaceID = public.NewWorkspaceID() },
		"creation time": func(e *domain.Execution) { e.CreatedAt = e.CreatedAt.Add(time.Microsecond) },
		"credential":    func(e *domain.Execution) { e.CredentialID = domain.NewCredentialID() },
		"boot":          func(e *domain.Execution) { e.BootSequence++ },
		"actor":         func(e *domain.Execution) { e.Initiator = uuid.NewV7() },
		"actor type":    func(e *domain.Execution) { e.InitiatorType = "machine" },
		"tool proof":    func(e *domain.Execution) { e.ToolOrigin.ProofHash[0]++ },
		"tool member":   func(e *domain.Execution) { e.ToolOrigin.MemberID = e.Initiator },
		"tool revision": func(e *domain.Execution) { e.ToolOrigin.Revision++ },
		"tool kind":     func(e *domain.Execution) { e.ToolOrigin.Kind = "session" },
		"tool record":   func(e *domain.Execution) { e.ToolOrigin.CredentialID = "another record" },
		"agent session": func(e *domain.Execution) { e.ToolOrigin.AgentSessionID = "another session" },
	} {
		other := stored
		replace(&other)
		if start.SameAttempt(other) {
			t.Errorf("handle followed a replacement with a different %s", name)
		}
	}
	missing := start
	missing.CredentialID = domain.CredentialID{}
	if missing.SameAttempt(missing) {
		t.Fatal("missing credential identified an attempt")
	}
	missing = start
	missing.BootSequence = 0
	if missing.SameAttempt(missing) {
		t.Fatal("missing boot identified an attempt")
	}
	start.ID = domain.ExecutionID{}
	if start.SameAttempt(start) {
		t.Fatal("missing execution ID identified an attempt")
	}
}

func TestAttemptSurvivesRevokedToolProofErasure(t *testing.T) {
	t.Parallel()
	start := domain.Execution{
		ID: domain.NewExecutionID(), TenantID: uuid.NewV7(), WorkspaceID: public.NewWorkspaceID(),
		CreatedAt: time.Unix(123, 0), CredentialID: domain.NewCredentialID(), BootSequence: 1, Initiator: uuid.NewV7(), InitiatorType: "customer",
		ToolOrigin: domain.ToolOrigin{ProofHash: sha256.Sum256([]byte("original")), MemberID: uuid.NewV7()},
	}
	current := start
	clear(current.ToolOrigin.ProofHash[:])
	if start.SameAttempt(current) {
		t.Fatal("an active execution lost its proof without revocation")
	}
	current.ToolRevoked = true
	if !start.SameAttempt(current) || !current.SameAttempt(start) {
		t.Fatal("revoking tool access invalidated the process handle")
	}
	current.ToolOrigin.MemberID = uuid.NewV7()
	if start.SameAttempt(current) {
		t.Fatal("a different member inherited the process handle")
	}
}

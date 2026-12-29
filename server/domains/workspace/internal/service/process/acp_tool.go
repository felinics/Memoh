package process

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"sync"
	"time"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// ACPToolGrantInput describes an active ACP subprocess needing a restricted memoh CLI credential.
type ACPToolGrantInput struct {
	TenantID        uuid.UUID
	ActorID         uuid.UUID
	WorkspaceID     public.WorkspaceID
	SessionID       sessionpub.SessionID
	WorkingDir      string
	CredentialID    domain.CredentialID
	BootSequence    uint64
	ConnectionEpoch uint64
	AccessRevision  int64
}

// ACPToolGrant holds the minted execution ID, plaintext 32-byte credential (to pass once to the daemon
// and zero afterwards), and an idempotent cleanup callback that revokes the grant in Redis.
type ACPToolGrant struct {
	ExecutionID domain.ExecutionID
	Proof       []byte
	Release     func()
}

// OpenACPToolGrant mints a short-lived restricted tool credential and registers an active
// Redis execution record for an ACP subprocess so managed memoh CLI calls authenticate
// through the same ToolService / ToolIndex path as managed PTY terminals.
func (s *Service) OpenACPToolGrant(ctx context.Context, in ACPToolGrantInput) (ACPToolGrant, error) {
	if !s.canMintACPToolGrant(in) {
		return ACPToolGrant{}, nil
	}
	proof, proofHash, ok := mintRandomToolProof()
	if !ok {
		return ACPToolGrant{}, nil
	}
	exec := s.newACPExecution(in, proofHash)
	expiresAt := exec.CreatedAt.Add(max(s.timing.Reply, 10*time.Second))
	if _, err := s.terminals.Register(ctx, exec, in.ConnectionEpoch, in.AccessRevision, expiresAt); err != nil {
		clear(proof)
		return ACPToolGrant{}, terminalStoreError(err)
	}
	if err := s.activateACPGrant(ctx, exec, in); err != nil {
		clear(proof)
		s.finishACPGrant(ctx, exec, proofHash)
		return ACPToolGrant{}, terminalStoreError(err)
	}
	s.storeToolIndex(ctx, exec, proof)
	releaseCtx := context.WithoutCancel(ctx)
	release := sync.OnceFunc(func() {
		s.finishACPGrant(releaseCtx, exec, proofHash)
	})
	return ACPToolGrant{
		ExecutionID: exec.ID,
		Proof:       proof,
		Release:     release,
	}, nil
}

func (s *Service) canMintACPToolGrant(in ACPToolGrantInput) bool {
	return s != nil && s.ToolsEnabled() &&
		in.TenantID != uuid.Nil() && in.ActorID != uuid.Nil() &&
		!in.WorkspaceID.IsZero() && !in.SessionID.IsZero() &&
		!in.CredentialID.IsZero() && in.BootSequence != 0 && in.ConnectionEpoch != 0 && in.AccessRevision >= 0
}

func mintRandomToolProof() ([]byte, [sha256.Size]byte, bool) {
	proof := make([]byte, sha256.Size)
	var zero [sha256.Size]byte
	if _, err := rand.Read(proof); err != nil || subtle.ConstantTimeCompare(proof, zero[:]) == 1 {
		clear(proof)
		return nil, zero, false
	}
	return proof, sha256.Sum256(proof), true
}

func (s *Service) newACPExecution(in ACPToolGrantInput, proofHash [sha256.Size]byte) domain.Execution {
	execID := domain.NewExecutionID()
	now := s.Now().Truncate(time.Microsecond)
	return domain.Execution{
		ID:            execID,
		TenantID:      in.TenantID,
		WorkspaceID:   in.WorkspaceID,
		Initiator:     in.ActorID,
		InitiatorType: string(authctx.PlaneCustomer),
		DisplayName:   "acp",
		CredentialID:  in.CredentialID,
		BootSequence:  in.BootSequence,
		CreatedAt:     now,
		ToolOrigin: domain.ToolOrigin{
			ProofHash:      proofHash,
			MemberID:       in.ActorID,
			Revision:       in.AccessRevision,
			Kind:           agentOrigin,
			AgentSessionID: in.SessionID.String(),
			WorkingDir:     in.WorkingDir,
		},
	}
}

func (s *Service) activateACPGrant(ctx context.Context, exec domain.Execution, in ACPToolGrantInput) error {
	if _, err := s.terminals.Claim(ctx, in.TenantID, in.WorkspaceID, exec.ID, in.CredentialID, in.BootSequence, in.ConnectionEpoch, in.AccessRevision); err != nil {
		return err
	}
	_, _, err := s.terminals.Renew(ctx, in.TenantID, in.WorkspaceID, in.CredentialID, in.BootSequence, in.ConnectionEpoch, []domain.ExecutionID{exec.ID})
	return err
}

func (s *Service) finishACPGrant(ctx context.Context, exec domain.Execution, proofHash [sha256.Size]byte) {
	if s == nil || !s.TerminalsEnabled() {
		return
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalizeNotSentTimeout)
	defer cancel()
	zero := int32(0)
	_, _, notif, finishErr := s.terminals.Finish(finishCtx, startupOutcome(exec, domain.ExecutionResult{
		Result:   domain.ResultExit,
		ExitCode: &zero,
	}), false)
	if finishErr == nil && notif != nil {
		_ = s.PublishAndAck(finishCtx, *notif)
	}
	s.deleteToolIndex(finishCtx, proofHash)
}

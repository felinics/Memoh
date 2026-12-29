package process

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/cli/toolcli"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const agentOrigin = "agent"

// ToolIndexEntry maps a hashed restricted tool credential back to its scope.
// It carries no authority; every request still verifies Redis, PG, IAM, and live connection state.
type ToolIndexEntry struct {
	TenantID    uuid.UUID
	WorkspaceID public.WorkspaceID
	ExecutionID domain.ExecutionID
}

// ToolIndexWrite pairs a proof digest with the lookup hint to write in a batch.
type ToolIndexWrite struct {
	ProofHash [sha256.Size]byte
	Entry     ToolIndexEntry
}

// ToolIndex stores short-lived digest-keyed lookup hints for ToolService authentication.
type ToolIndex interface {
	Put(ctx context.Context, proofHash [sha256.Size]byte, entry ToolIndexEntry, ttl time.Duration) error
	Lookup(ctx context.Context, proofHash [sha256.Size]byte) (ToolIndexEntry, bool, error)
	Delete(ctx context.Context, proofHash [sha256.Size]byte) error
}

type toolBatchWriter interface {
	PutBatch(ctx context.Context, items []ToolIndexWrite, ttl time.Duration) error
}

type toolCredentialChecker interface {
	CheckToolCredential(ctx context.Context, tenant, member, principal uuid.UUID, kind, credentialID string) error
}

// newToolOrigin creates the immutable origin metadata and 32-byte random tool credential.
// Only the SHA-256 digest is persisted in Redis.
func (s *Service) newToolOrigin(ctx context.Context, t domain.Execution, scope domain.Caller, revision int64, start *sessionpub.ExecutionRequest) (domain.ToolOrigin, []byte) {
	o := domain.ToolOrigin{MemberID: scope.MemberID, Revision: revision}
	ac, login := authctx.FromContext(ctx)
	if start != nil {
		if login || !matchesAgentStart(t, start) {
			return domain.ToolOrigin{}, nil
		}
		o.Kind, o.AgentSessionID = agentOrigin, start.SessionID.String()
	} else {
		if _, ok := s.Members.(toolCredentialChecker); !ok || !login || ac.TenantID != t.TenantID {
			return domain.ToolOrigin{}, nil
		}
		if !matchesToolCredential(ac, t, scope) {
			return domain.ToolOrigin{}, nil
		}
		o.Kind, o.CredentialID = string(ac.CredentialKind), ac.CredentialID
	}
	if !validToolActor(t, o, scope) {
		return domain.ToolOrigin{}, nil
	}
	proof := make([]byte, sha256.Size)
	var zero [sha256.Size]byte
	if _, err := rand.Read(proof); err != nil || subtle.ConstantTimeCompare(proof, zero[:]) == 1 {
		return domain.ToolOrigin{}, nil
	}
	o.ProofHash = sha256.Sum256(proof)
	return o, proof
}

func matchesToolCredential(ac authctx.AuthContext, t domain.Execution, scope domain.Caller) bool {
	switch ac.CredentialKind {
	case authctx.CredentialSession:
		return ac.ActorID == t.Initiator && ac.SessionID == ac.CredentialID
	case authctx.CredentialPAT:
		return ac.ActorID == scope.MemberID && ac.ActorID != t.Initiator
	case authctx.CredentialTenantAPIKey:
		return ac.CredentialIssuerID == scope.MemberID && ac.ActorID == t.Initiator
	default:
		return false
	}
}

func validToolActor(t domain.Execution, o domain.ToolOrigin, scope domain.Caller) bool {
	if t.Initiator == uuid.Nil() || o.MemberID == uuid.Nil() || o.MemberID != scope.MemberID || o.Revision < 0 {
		return false
	}
	if scope.Session {
		if t.InitiatorType != string(authctx.PlaneCustomer) || t.Initiator != o.MemberID {
			return false
		}
		return validToolSession(o)
	}
	if t.InitiatorType != string(authctx.PlaneMachine) || o.AgentSessionID != "" {
		return false
	}
	switch o.Kind {
	case string(authctx.CredentialPAT):
		return o.CredentialID == iampub.FormatPersonalAccessTokenID(t.Initiator)
	case string(authctx.CredentialTenantAPIKey):
		return o.CredentialID == iampub.FormatTenantAPIKeyID(t.Initiator)
	default:
		return false
	}
}

func validToolSession(o domain.ToolOrigin) bool {
	switch o.Kind {
	case agentOrigin:
		_, err := sessionpub.ParseSessionID(o.AgentSessionID)
		return err == nil && o.CredentialID == ""
	case string(authctx.CredentialSession):
		_, err := iampub.ParseSessionID(o.CredentialID)
		return err == nil && o.AgentSessionID == ""
	default:
		return false
	}
}

func matchesAgentStart(t domain.Execution, start *sessionpub.ExecutionRequest) bool {
	return start != nil && start.Valid() && start.TenantID == t.TenantID && start.WorkspaceID == t.WorkspaceID && start.ExecutionID == t.ID
}

// MatchesSpawnActor binds the claim and the final send to the same launch.
// A verified agent dispatch cannot be substituted with a direct login.
func MatchesSpawnActor(t domain.Execution, cmd shared.SpawnCommand, start *sessionpub.ExecutionRequest) bool {
	if cmd.Initiator == uuid.Nil() || cmd.Initiator != t.Initiator || cmd.InitiatorType != t.InitiatorType {
		return false
	}
	o := t.ToolOrigin
	if o == (domain.ToolOrigin{}) {
		return len(cmd.ToolProof) == 0
	}
	if !o.Matches(cmd.ToolProof) || o.Revision != cmd.AccessRevision || !validToolActor(t, o, cmd.Scope) {
		return false
	}
	if o.Kind != agentOrigin {
		return start == nil
	}
	return matchesAgentStart(t, start) && start.SessionID.String() == o.AgentSessionID
}

// CheckToolChat checks the original member's current chat permission, never
// the terminal's authority. AuthorizeToolRun independently requires workspace use.
func (s *Service) CheckToolChat(ctx context.Context, caller toolcli.Caller) error {
	if caller.Origin != agentOrigin || caller.MemberID != caller.PrincipalID {
		return shared.Forbidden()
	}
	return s.CheckAgentChat(ctx, caller.TenantID, caller.MemberID)
}

// CheckAgentChat checks just the verified session member, not execution origin.
func (s *Service) CheckAgentChat(ctx context.Context, tenant, member uuid.UUID) error {
	if s == nil || s.Base == nil || s.Members == nil || tenant == uuid.Nil() || member == uuid.Nil() {
		return shared.Forbidden()
	}
	actor := iampub.TenantActor{TenantID: iampub.TenantIDFromUUID(tenant), ActorID: iampub.UserIDFromUUID(member)}
	return s.ReadTx(ctx, tenant, func(c context.Context, r db.Reader) error {
		allowed, err := s.Members.HasMemberPermissionTx(c, r, actor, sessionpub.PermChatUse)
		if err != nil {
			return err
		}
		if !allowed {
			return shared.Forbidden()
		}
		return nil
	})
}

// AgentProviderPermissions reads independent grants for the verified session
// member. Neither the terminal's permission nor the machine's grants apply.
func (s *Service) AgentProviderPermissions(ctx context.Context, tenant, member uuid.UUID) (bool, bool, error) {
	if s == nil || s.Base == nil || s.Members == nil || tenant == uuid.Nil() || member == uuid.Nil() {
		return false, false, shared.Forbidden()
	}
	actor := iampub.TenantActor{TenantID: iampub.TenantIDFromUUID(tenant), ActorID: iampub.UserIDFromUUID(member)}
	var read, write bool
	err := s.ReadTx(ctx, tenant, func(c context.Context, r db.Reader) error {
		var checkErr error
		read, checkErr = s.Members.HasMemberPermissionTx(c, r, actor, sessionpub.PermProvidersRead)
		if checkErr != nil {
			return checkErr
		}
		write, checkErr = s.Members.HasMemberPermissionTx(c, r, actor, sessionpub.PermProvidersWrite)
		return checkErr
	})
	if err != nil {
		return false, false, err
	}
	return read, write, nil
}

// ToolsEnabled reports whether terminal credentials can be resolved on this host.
func (s *Service) ToolsEnabled() bool {
	return s.TerminalsEnabled() && s.toolIndex != nil
}

// ResolveToolCredential resolves an opaque 32-byte terminal tool credential
// via Redis ToolIndex and validates the active execution, connection, origin, member, and IAM source.
func (s *Service) ResolveToolCredential(ctx context.Context, rawCred []byte) (toolcli.Caller, error) {
	if len(rawCred) != sha256.Size || !s.ToolsEnabled() {
		return toolcli.Caller{}, shared.Forbidden()
	}
	digest := sha256.Sum256(rawCred)
	entry, found, err := s.toolIndex.Lookup(ctx, digest)
	if err != nil {
		return toolcli.Caller{}, err
	}
	if !found || entry.TenantID == uuid.Nil() || entry.WorkspaceID.IsZero() || entry.ExecutionID.IsZero() {
		return toolcli.Caller{}, shared.Forbidden()
	}
	return s.authorizeTool(ctx, entry.TenantID, entry.WorkspaceID, entry.ExecutionID, rawCred)
}

// AuthorizeToolRun revalidates an active terminal tool call by scope without requiring
// the plaintext credential again.
func (s *Service) AuthorizeToolRun(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID) (toolcli.Caller, error) {
	return s.authorizeTool(ctx, tenant, ws, id, nil)
}

// ToolFileScope returns the active ForwardAccess and bound working directory for a live execution.
func (s *Service) ToolFileScope(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID) (shared.ForwardAccess, string, error) {
	if tenant == uuid.Nil() || ws.IsZero() || id.IsZero() || !s.TerminalsEnabled() {
		return shared.ForwardAccess{}, "", shared.Forbidden()
	}
	if err := s.Enabled(ctx, tenant); err != nil {
		return shared.ForwardAccess{}, "", err
	}
	rec, access, err := s.loadToolRecord(ctx, tenant, ws, id, nil)
	if err != nil {
		return shared.ForwardAccess{}, "", err
	}
	route, err := s.activeToolRoute(ctx, rec.Execution)
	if err != nil {
		return shared.ForwardAccess{}, "", err
	}
	if err := s.CheckOperation(ctx, access, shared.OperationTarget{Workspace: ws, Route: route}); err != nil {
		return shared.ForwardAccess{}, "", err
	}
	return access, rec.ToolOrigin.WorkingDir, nil
}

func (s *Service) authorizeTool(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID, rawCred []byte) (toolcli.Caller, error) {
	var denied toolcli.Caller
	if tenant == uuid.Nil() || ws.IsZero() || id.IsZero() || !s.TerminalsEnabled() {
		return denied, shared.Forbidden()
	}
	if err := s.Enabled(ctx, tenant); err != nil {
		return denied, err
	}
	initial, access, err := s.loadToolRecord(ctx, tenant, ws, id, rawCred)
	if err != nil {
		return denied, err
	}
	route, err := s.activeToolRoute(ctx, initial.Execution)
	if err != nil {
		return denied, err
	}
	target := shared.OperationTarget{Workspace: ws, Route: route}
	if err = s.CheckOperation(ctx, access, target); err != nil {
		return denied, err
	}
	// Verify the original IAM credential after lock waits, outside PG transactions.
	caller, err := s.toolCaller(ctx, initial.Execution)
	if err != nil {
		return denied, err
	}
	// Login verification runs outside the workspace transaction. A credential
	// or registration can change during that wait even if Redis is unchanged.
	if initial.ToolOrigin.Kind != agentOrigin {
		if err = s.CheckOperation(ctx, access, target); err != nil {
			return denied, err
		}
	}
	if err = s.recheckToolRecord(ctx, initial, tenant, ws, id, rawCred); err != nil {
		return denied, err
	}
	return caller, nil
}

func (s *Service) loadToolRecord(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID, rawCred []byte) (TerminalRecord, shared.ForwardAccess, error) {
	rec, err := s.GetTerminalRecord(ctx, tenant, ws, id)
	if err != nil {
		return TerminalRecord{}, shared.ForwardAccess{}, err
	}
	if !toolRecordActive(rec, tenant, ws, id) || !matchesToolProof(rec.ToolOrigin, rawCred) {
		return TerminalRecord{}, shared.ForwardAccess{}, shared.Forbidden()
	}
	access, ok := toolAccess(rec.Execution)
	if !ok {
		return TerminalRecord{}, shared.ForwardAccess{}, shared.Forbidden()
	}
	return rec, access, nil
}

func (s *Service) recheckToolRecord(ctx context.Context, initial TerminalRecord, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID, rawCred []byte) error {
	current, err := s.GetTerminalRecord(ctx, tenant, ws, id)
	if err != nil {
		return err
	}
	if !initial.SameAttempt(current.Execution) || !toolRecordActive(current, tenant, ws, id) || !matchesToolProof(current.ToolOrigin, rawCred) {
		return shared.Forbidden()
	}
	return ctx.Err()
}

func matchesToolProof(origin domain.ToolOrigin, rawCred []byte) bool {
	if len(rawCred) != 0 {
		return origin.Matches(rawCred)
	}
	return origin.ProofHash != ([sha256.Size]byte{})
}

func (s *Service) activeToolRoute(ctx context.Context, t domain.Execution) (shared.Route, error) {
	if s.routes == nil {
		return shared.Route{}, ErrNotConnected
	}
	route, found, err := s.routes(ctx, t.TenantID, t.WorkspaceID)
	if err != nil {
		return shared.Route{}, err
	}
	if !found || !route.MatchesRun(t.CredentialID, t.BootSequence) {
		return shared.Route{}, shared.Forbidden()
	}
	return route, nil
}

func toolRecordActive(rec TerminalRecord, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID) bool {
	t := rec.Execution
	return t.TenantID == tenant && t.WorkspaceID == ws && t.ID == id &&
		!t.CredentialID.IsZero() && t.BootSequence != 0 && !t.CreatedAt.IsZero() &&
		t.SpawnMayHaveBeenSent && t.Result == nil && t.AccessRevokedAt == nil &&
		!rec.ToolRevoked && (rec.State == TerminalDispatched || rec.State == TerminalRunning)
}

func toolAccess(t domain.Execution) (shared.ForwardAccess, bool) {
	o := t.ToolOrigin
	scope := domain.Caller{MemberID: o.MemberID, Session: t.InitiatorType == string(authctx.PlaneCustomer)}
	return shared.ForwardAccess{Tenant: t.TenantID, Principal: t.Initiator, Revision: o.Revision, Scope: scope}, validToolActor(t, o, scope)
}

// Recheck the original credential outside workspace locks. Agent starts were
// authorized by their dispatch, not by a login or a still-running worker.
func (s *Service) toolCaller(ctx context.Context, t domain.Execution) (toolcli.Caller, error) {
	o := t.ToolOrigin
	if o.Kind != agentOrigin {
		checker, ok := s.Members.(toolCredentialChecker)
		if !ok {
			return toolcli.Caller{}, shared.Forbidden()
		}
		if err := checker.CheckToolCredential(ctx, t.TenantID, o.MemberID, t.Initiator, o.Kind, o.CredentialID); err != nil {
			return toolcli.Caller{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return toolcli.Caller{}, err
	}
	return toolcli.Caller{
		TenantID: t.TenantID, WorkspaceID: t.WorkspaceID.UUID(), ExecutionID: t.ID.UUID(),
		PrincipalID: t.Initiator, MemberID: o.MemberID, Origin: o.Kind, AgentSessionID: o.AgentSessionID,
	}, nil
}

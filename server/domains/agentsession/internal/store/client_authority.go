package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

var turnLease = rueidis.NewLuaScript(leaseBinding + `
if redis.call("HEXISTS", state, "current") == 0 or
   (redis.call("HGET", state, "current_scope") ~= "client" and redis.call("HGET", state, "current_scope") ~= "system") or
   redis.call("HEXISTS", state, "cancel") == 1 or
   redis.call("HEXISTS", state, "closing") == 1 or
   redis.call("PTTL", lease) <= 0 then return "" end
local raw = redis.call("GET", lease)
if not raw then return "" end
local token = string.match(raw, "^([^%z]+)")
if not token or raw ~= leaseValue(token) then return "" end
return token
`)

var executionOriginLease = rueidis.NewLuaScript(leaseBinding + `
if redis.call("HEXISTS", state, "cancel") == 1 or
   redis.call("HEXISTS", state, "closing") == 1 or
   redis.call("PTTL", lease) <= 0 then return "" end
local raw = redis.call("GET", lease)
if not raw then return "" end
local token = string.match(raw, "^([^%z]+)")
if not token or raw ~= leaseValue(token) then return "" end
return token
`)

// TurnOwner binds the persisted conversation to the worker holding the turn.
type TurnOwner struct {
	ActorID        uuid.UUID
	ConversationID uuid.UUID
	key            TurnKey
	leaseHash      string
}

// WorkerFence identifies the issuing lease without exposing its Redis token.
func (l TurnLease) WorkerFence() string {
	return hashLeaseToken(l.Token)
}

// A start needs its source key for lookup by later tools. Keep its lease
// proof on that same immutable commit, never on copies of the pending call.
func (s *Store) replacementInput(params ReplacePendingToolParams, updated []domain.PendingToolCall) (CommitInput, error) {
	snapshot := domain.PendingToolsSnapshotPayload{Calls: updated}
	source := s.dispatchSource(params.ExpectedCall, params.NewCall)
	if origin := executionOriginSource(params.ExpectedCall, params.NewCall); origin != "" {
		if source == "" {
			return CommitInput{}, ErrTurnConflict
		}
		snapshot.DispatchProof, source = source, origin
		// ReplacePendingTool checked this fence under the session row lock.
		snapshot.StartInstanceID = params.NewCall.InstanceID
		snapshot.StartRevertClock = new(params.Fence.RevertClock)
	}
	return CommitInput{ID: params.SnapshotID, SourceEventID: source, Payload: snapshot}, nil
}

// Only the first binding may stamp the lease checked under the session lock.
func (s *Store) dispatchSource(before, after domain.PendingToolCall) string {
	if before.Kind != after.Kind || before.DispatchID != "" || after.DispatchID == "" || s.leaseTokenHash == "" {
		return ""
	}
	return dispatchProof(after, s.leaseTokenHash)
}

func dispatchProof(call domain.PendingToolCall, workerFence string) string {
	switch {
	case call.Kind == domain.PendingCallKindStopExecution:
		return stopDispatchSource(call, workerFence)
	case call.Kind == domain.PendingCallKindStartExecution || call.RequiresDispatchClaim():
		return "dispatch:" + string(call.Kind) + ":" + dispatchDigest(call.InstanceID, call.DispatchID, workerFence)
	default:
		return ""
	}
}

// Source keys are visible to readers that must not see the worker fence.
func dispatchDigest(instanceID, dispatchID, workerFence string) string {
	sum := sha256.Sum256([]byte(instanceID + ":" + dispatchID + ":" + workerFence))
	return hex.EncodeToString(sum[:])
}

func stopDispatchSource(call domain.PendingToolCall, workerFence string) string {
	return "stop:" + dispatchDigest(call.InstanceID, call.DispatchID, workerFence)
}

// Customer message IDs are UUIDs. Only the first binding of a start gets
// this source key, never a wait or a copy carried by a sibling's snapshot.
func executionOriginSource(before, after domain.PendingToolCall) string {
	if before.Kind != domain.PendingCallKindStartExecution || before.DispatchID != "" ||
		after.Kind != domain.PendingCallKindStartExecution || after.DispatchID == "" {
		return ""
	}
	return executionSource(after.ExecutionID)
}

func executionSource(id string) string { return "execution:" + id }

func validOriginRequest(call domain.PendingToolCall) bool {
	return call.RequiresExecutionOrigin() && call.DispatchID != "" && call.Validate() == nil
}

// HasExecutionOrigin verifies an explicit wait, read or stop against the original
// start reservation. Reverting that reservation removes the key with it.
func (s *Store) HasExecutionOrigin(ctx context.Context, r db.Reader, session domain.Session, call domain.PendingToolCall) (bool, error) {
	if !validOriginRequest(call) {
		return false, nil
	}
	origin, found, err := s.FindInput(ctx, r, session.TenantID, session.ID, executionSource(call.ExecutionID))
	if err != nil || !found {
		return false, err
	}
	snapshot, ok := origin.Payload.(domain.PendingToolsSnapshotPayload)
	if !ok || origin.CommitIndex >= session.HeadCommitIndex {
		return false, nil
	}
	for _, start := range snapshot.Calls {
		if start.Kind == domain.PendingCallKindStartExecution &&
			start.ExecutionID == call.ExecutionID && start.WorkspaceID == call.WorkspaceID &&
			start.InstanceID != call.InstanceID && start.DispatchID != call.DispatchID && start.Validate() == nil {
			return true, nil
		}
	}
	return false, nil
}

// ManagedAskOwner reads the conversation identity at the caller's snapshot.
// A process can outlive the worker lease that started it.
func (s *Store) ManagedAskOwner(ctx context.Context, r db.Reader, session domain.Session) (uuid.UUID, uuid.UUID, error) {
	if err := validateTenantAndSession(session.TenantID, session.ID); err != nil {
		return uuid.Nil(), uuid.Nil(), err
	}
	row, err := s.q.GetManagedAskOwner(ctx, raw.UnwrapReader(r), sqlcgen.GetManagedAskOwnerParams{
		TenantID: session.TenantID, ID: session.ID.UUID(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil(), uuid.Nil(), ErrTurnConflict
	}
	if err != nil {
		return uuid.Nil(), uuid.Nil(), wrapStoreErr(ctx, err, "failed to load conversation owner")
	}
	if row.ActorID == nil || row.ConversationID == nil || *row.ActorID == uuid.Nil() || *row.ConversationID == uuid.Nil() {
		return uuid.Nil(), uuid.Nil(), ErrTurnConflict
	}
	return *row.ActorID, *row.ConversationID, nil
}

// CheckManagedAskOrigin reads the original reservation at the caller's locked
// or repeatable-read head. The process can ask before the next commit arrives.
func (s *Store) CheckManagedAskOrigin(ctx context.Context, r db.Reader, session domain.Session, workspaceID, executionID string) (bool, error) {
	origin, found, err := s.FindInput(ctx, r, session.TenantID, session.ID, executionSource(executionID))
	if err != nil || !found {
		return false, err
	}
	return matchesManagedAskOrigin(origin, session, workspaceID, executionID), nil
}

func matchesManagedAskOrigin(origin *domain.CommitRecord, session domain.Session, workspaceID, executionID string) bool {
	snapshot, ok := origin.Payload.(domain.PendingToolsSnapshotPayload)
	if !ok || origin.CommitIndex > session.HeadCommitIndex || snapshot.DispatchProof == "" ||
		snapshot.StartRevertClock == nil || *snapshot.StartRevertClock != session.RevertClock {
		return false
	}
	for _, start := range snapshot.Calls {
		if start.InstanceID == snapshot.StartInstanceID {
			return start.Kind == domain.PendingCallKindStartExecution && start.DispatchID != "" &&
				start.ExecutionID == executionID && start.WorkspaceID == workspaceID && start.Validate() == nil
		}
	}
	return false
}

// HasOriginalDispatch checks the exact call and the lease that first bound it.
// A later snapshot can carry the call but cannot transfer send authority.
func (s *Store) HasOriginalDispatch(ctx context.Context, r db.Reader, turn TurnSnapshotResult, call domain.PendingToolCall, workerFence string) (bool, error) {
	proof := dispatchProof(call, workerFence)
	if proof == "" || call.DispatchID == "" || workerFence == "" {
		return false, nil
	}
	source := proof
	if call.Kind == domain.PendingCallKindStartExecution {
		source = executionSource(call.ExecutionID)
	}
	origin, found, err := s.FindInput(ctx, r, turn.Session.TenantID, turn.Session.ID, source)
	if err != nil || !found {
		return false, err
	}
	return matchesOriginalDispatch(origin, turn, call, proof), nil
}

func matchesOriginalDispatch(origin *domain.CommitRecord, turn TurnSnapshotResult, call domain.PendingToolCall, proof string) bool {
	snapshot, ok := origin.Payload.(domain.PendingToolsSnapshotPayload)
	if !ok || origin.CommitIndex > turn.Session.HeadCommitIndex {
		return false
	}
	if call.Kind == domain.PendingCallKindStartExecution && snapshot.DispatchProof != proof {
		return false
	}
	// A later settings snapshot must not redirect a bound workspace operation.
	if call.Kind != domain.PendingCallKindStopExecution && (!turn.HasSettings || turn.Settings.CommitIndex >= origin.CommitIndex) {
		return false
	}
	for _, reserved := range snapshot.Calls {
		if reserved.InstanceID == call.InstanceID {
			return reserved.Equal(call)
		}
	}
	return false
}

// ClaimDispatch consumes the verified pending call's send without advancing
// the conversation. The immutable binding remains available for delivery checks.
func (s *Store) ClaimDispatch(ctx context.Context, tx db.Tx, session domain.Session, owner TurnOwner, call domain.PendingToolCall) error {
	if owner.leaseHash == "" || owner.key.TenantID != session.TenantID || owner.key.SessionID != session.ID ||
		!call.RequiresDispatchClaim() || call.DispatchID == "" || call.Validate() != nil {
		return ErrTurnConflict
	}
	rows, err := s.q.ClaimDispatch(ctx, raw.UnwrapTx(tx), sqlcgen.ClaimDispatchParams{
		TenantID: session.TenantID, ID: session.ID.UUID(), TurnClock: session.TurnClock,
		RevertClock: session.RevertClock, CommitSeq: session.CommitSeq,
		OwnerID: owner.ActorID, ConversationID: owner.ConversationID, LeaseTokenHash: owner.leaseHash,
		DispatchSource: dispatchProof(call, owner.leaseHash),
	})
	if err != nil {
		return wrapStoreErr(ctx, err, "failed to claim dispatch")
	}
	if rows != 1 {
		return ErrTurnConflict
	}
	return nil
}

// GetTurnOwner rejects a stop, revert, commit or change of worker.
func (s *Store) GetTurnOwner(ctx context.Context, r db.Reader, session domain.Session, workerFence string) (TurnOwner, error) {
	if err := validateTenantAndSession(session.TenantID, session.ID); err != nil {
		return TurnOwner{}, err
	}
	row, err := s.q.GetTurnOwner(ctx, raw.UnwrapReader(r), sqlcgen.GetTurnOwnerParams{
		TenantID: session.TenantID, ID: session.ID.UUID(), TurnClock: session.TurnClock,
		RevertClock: session.RevertClock, CommitSeq: session.CommitSeq,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return TurnOwner{}, ErrTurnConflict
	}
	if err != nil {
		return TurnOwner{}, wrapStoreErr(ctx, err, "failed to load turn owner")
	}
	// A successor can claim the same open turn without changing its pending calls.
	if row.ActorID == nil || row.ConversationID == nil || workerFence == "" || row.LeaseTokenHash != workerFence {
		return TurnOwner{}, ErrTurnConflict
	}
	return TurnOwner{
		ActorID: *row.ActorID, ConversationID: *row.ConversationID,
		key: TurnKey{TenantID: session.TenantID, SessionID: session.ID}, leaseHash: workerFence,
	}, nil
}

// VerifyTurnLease checks for a stop or lease change not yet reflected in PostgreSQL.
func (s *TurnStore) VerifyTurnLease(ctx context.Context, owner TurnOwner) error {
	token, err := s.run(ctx, owner.key, turnLease, "").ToString()
	if err != nil {
		return mapTurnErr(err)
	}
	if token == "" || hashLeaseToken(token) != owner.leaseHash {
		return ErrTurnLeaseLost
	}
	return nil
}

// VerifyExecutionOriginLease checks the live worker lease for inspecting a settled
// background execution before a system turn has acknowledged a current owner.
func (s *TurnStore) VerifyExecutionOriginLease(ctx context.Context, owner TurnOwner) error {
	token, err := s.run(ctx, owner.key, executionOriginLease, "").ToString()
	if err != nil {
		return mapTurnErr(err)
	}
	if token == "" || hashLeaseToken(token) != owner.leaseHash {
		return ErrTurnLeaseLost
	}
	return nil
}

// NewOriginTurnOwner constructs a TurnOwner fence for an origin-backed read when
// the session turn is currently closed.
func NewOriginTurnOwner(tenantID uuid.UUID, sessionID public.SessionID, actorID, conversationID uuid.UUID, workerFence string) TurnOwner {
	return TurnOwner{
		ActorID:        actorID,
		ConversationID: conversationID,
		key:            TurnKey{TenantID: tenantID, SessionID: sessionID},
		leaseHash:      workerFence,
	}
}

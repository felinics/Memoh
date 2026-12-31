// Package store persists tenant-scoped sessions, commits and LLM providers in PostgreSQL.
package store

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

var (
	topLevelCommitTypeStrings     = commitTypesToStrings(domain.TopLevelCommitTypes())
	workCommitTypeStrings         = commitTypesToStrings(domain.WorkCommitTypes())
	stateHistoryCommitTypeStrings = commitTypesToStrings(domain.StateHistoryCommitTypes())
	chatHistoryAnchorTypeStrings  = commitTypesToStrings(domain.ExpandCommitTypes([]domain.CommitType{
		domain.CommitTypeIndexEventSteer,
		domain.CommitTypeIndexEventNoSteer,
		domain.CommitTypeAssistantMessageCommentary,
		domain.CommitTypeAssistantMessageFinal,
		domain.CommitTypeCompletedSuccess,
		domain.CommitTypeCompletedFailure,
	}))
	nonMainTrackCommitTypeStrings = func() []string {
		types := domain.NonMainTrackCommitTypes()
		if len(types) == 0 {
			panic("empty non-main-track commit type set")
		}
		for _, t := range types {
			if !t.IsValid() {
				panic("invalid non-main-track commit type: " + string(t))
			}
		}
		return commitTypesToStrings(types)
	}()
)

// Options configures Store pagination bounds. Zero values fall back to kernel pagination defaults.
type Options struct {
	DefaultPageSize int32
	MaxPageSize     int32
}

// CompletionRelayTrigger enqueues a transactional completion lifecycle relay job inside the
// committing primary PostgreSQL transaction whenever completion intents are recorded.
type CompletionRelayTrigger func(ctx context.Context, tx db.WriteTx, tenantID uuid.UUID, sessionID public.SessionID) error

// Store shares stateless queries across session and provider operations.
type Store struct {
	q                           *sqlcgen.Queries
	defaultPageSize             int32
	maxPageSize                 int32
	leaseTokenHash              string
	controlSource               string
	completionIntentsEnabled    bool
	completionRelayTrigger      CompletionRelayTrigger
	dynamicEventRelayTrigger    DynamicEventRelayTrigger
	subagentNotificationTrigger SubagentNotificationRelayTrigger
}

// New constructs a Store with default kernel pagination bounds.
func New() *Store {
	return NewWithOptions(Options{})
}

// NewWithOptions constructs a Store with explicit session pagination bounds.
func NewWithOptions(opts Options) *Store {
	def := opts.DefaultPageSize
	if def < 1 {
		def = pagination.DefaultPageSize
	}
	maxSize := opts.MaxPageSize
	if maxSize < def {
		maxSize = max(pagination.MaxPageSize, def)
	}
	return &Store{
		q:               sqlcgen.New(),
		defaultPageSize: def,
		maxPageSize:     maxSize,
	}
}

// WithLease binds a copy to one execution lease token's irreversible SHA-256 digest without
// changing the shared store or persisting plaintext Redis lease credentials in PostgreSQL.
// BeginTurn claims the digest in PostgreSQL; subsequent fenced mutations reject stale leases under FOR UPDATE.
func (s *Store) WithLease(token string) *Store {
	clone := *s
	clone.leaseTokenHash = hashLeaseToken(token)
	return &clone
}

// WithControl returns a copy scoped to one configuration, compaction or
// resume operation. Its receipt is the first keyed part of the decision.
func (s *Store) WithControl(source string) *Store {
	clone := *s
	clone.controlSource = strings.TrimSpace(source)
	return &clone
}

// WithCompletionIntentsEnabled returns a copy that controls whether primary session lifecycle
// mutations increment completion_seq and persist public.agent_session_completion_intents rows.
// Keep this disabled when the dedicated events database is off so intents never accumulate unread.
func (s *Store) WithCompletionIntentsEnabled(enabled bool) *Store {
	clone := *s
	clone.completionIntentsEnabled = enabled
	return &clone
}

// WithCompletionRelayTrigger returns a copy that invokes fn inside the same primary PostgreSQL
// transaction whenever one or more completion lifecycle intents are appended.
func (s *Store) WithCompletionRelayTrigger(fn CompletionRelayTrigger) *Store {
	clone := *s
	clone.completionRelayTrigger = fn
	if fn != nil {
		clone.completionIntentsEnabled = true
	}
	return &clone
}

// WithDynamicEventRelayTrigger returns a copy that invokes fn inside the same primary PostgreSQL
// transaction whenever a durable dynamic event intent is recorded.
func (s *Store) WithDynamicEventRelayTrigger(fn DynamicEventRelayTrigger) *Store {
	clone := *s
	clone.dynamicEventRelayTrigger = fn
	return &clone
}

// WithSubagentNotificationTrigger returns a copy that invokes fn inside the same primary PostgreSQL
// transaction whenever a durable subagent parent notification is recorded.
func (s *Store) WithSubagentNotificationTrigger(fn SubagentNotificationRelayTrigger) *Store {
	clone := *s
	clone.subagentNotificationTrigger = fn
	return &clone
}

// LockSessionCreation serializes creation and reconciliation before a session
// row is visible to FOR UPDATE. Read the row in a new statement after the lock.
func (s *Store) LockSessionCreation(ctx context.Context, tx db.Tx, id public.SessionID) error {
	if err := s.q.LockSessionCreation(ctx, raw.UnwrapTx(tx), id.UUID().String()); err != nil {
		return wrapStoreErr(ctx, err, "failed to lock session creation")
	}
	return nil
}

// ConfirmSessionAbsent waits for an in-flight creator before retiring the last
// recovery entry. A newly visible row invalidates the caller's missing baseline.
func (s *Store) ConfirmSessionAbsent(ctx context.Context, tx db.Tx, tenantID uuid.UUID, id public.SessionID) error {
	if err := s.LockSessionCreation(ctx, tx, id); err != nil {
		return err
	}
	current, err := s.GetSessionBaseline(ctx, tx, tenantID, id)
	if err == nil && current.Exists {
		return ErrTurnLeaseLost
	}
	return err
}

// CreateSession inserts a new agent session row initialized with zero logical clocks and turn_open = false.
func (s *Store) CreateSession(ctx context.Context, tx db.Tx, params CreateSessionParams) (domain.Session, error) {
	if err := validateCreateSessionParams(params); err != nil {
		return domain.Session{}, err
	}
	now := resolveTimestamp(params.Now)
	row, err := s.q.CreateSession(ctx, raw.UnwrapTx(tx), sqlcgen.CreateSessionParams{
		ID:             params.ID.UUID(),
		TenantID:       params.TenantID,
		TurnClock:      0,
		TurnOpen:       false,
		LeaseTokenHash: "",
		ActorID:        params.ActorID,
		ConversationID: params.ConversationID,
		Now:            now,
	})
	if err != nil {
		if isPGCode(err, pgerrcode.UniqueViolation) {
			return domain.Session{}, apperr.Wrap(err, apperr.KindConflict, public.CodeSessionAlreadyExists, "agent session already exists")
		}
		return domain.Session{}, wrapStoreErr(ctx, err, "failed to create agent session")
	}
	return sessionFromModel(row, 0, 0), nil
}

// CreateSessionAndOpenTurn creates a brand-new session already opened at turn_clock=1 with
// the current lease digest and owner pair, and atomically inserts its initial commit group at
// commit_index=1 in one PostgreSQL statement without follow-up locks or UPDATEs on agent_sessions.
func (s *Store) CreateSessionAndOpenTurn(
	ctx context.Context,
	tx db.Tx,
	params CreateSessionParams,
	commits []CommitInput,
) (domain.Session, []domain.CommitRecord, error) {
	if err := validateCreateSessionParams(params); err != nil {
		return domain.Session{}, nil, err
	}
	encoded, hasMainTrack, err := s.prepareNewSessionBatch(commits)
	if err != nil {
		return domain.Session{}, nil, err
	}
	now := resolveTimestamp(params.Now)
	conn := raw.UnwrapTx(tx)
	row, err := s.q.CreateSessionWithInitialCommits(ctx, conn, sqlcgen.CreateSessionWithInitialCommitsParams{
		ID:             params.ID.UUID(),
		TenantID:       params.TenantID,
		TurnClock:      1,
		TurnOpen:       true,
		LeaseTokenHash: s.leaseTokenHash,
		ActorID:        params.ActorID,
		ConversationID: params.ConversationID,
		Title:          strings.TrimSpace(params.Title),
		Now:            now,
		Ids:            encoded.ids,
		PartIndices:    encoded.partIndices,
		CommitTypes:    encoded.commitTypes,
		Payloads:       encoded.payloads,
		SourceEventIds: encoded.sourceEventIDs,
	})
	if err != nil {
		if isPGCode(err, pgerrcode.UniqueViolation) {
			return domain.Session{}, nil, apperr.Wrap(err, apperr.KindConflict, public.CodeSessionAlreadyExists, "agent session already exists")
		}
		return domain.Session{}, nil, wrapStoreErr(ctx, err, "failed to create agent session")
	}
	records, err := buildCommittedRecords(params.TenantID, params.ID, 1, encoded, now)
	if err != nil {
		return domain.Session{}, nil, err
	}
	mainTrack := int64(0)
	if hasMainTrack {
		mainTrack = 1
	}
	sess := sessionFromModel(sqlcgen.AgentSession(row), 1, mainTrack)
	return sess, records, nil
}

// GetSessionBaseline loads the session fence baseline without commit subqueries.
// A missing row returns SessionBaseline{Exists: false}, nil.
func (s *Store) GetSessionBaseline(ctx context.Context, r db.Reader, tenantID uuid.UUID, sessionID public.SessionID) (SessionBaseline, error) {
	if err := validateTenantAndSession(tenantID, sessionID); err != nil {
		return SessionBaseline{}, err
	}
	row, err := s.q.GetSessionBaseline(ctx, raw.UnwrapReader(r), sqlcgen.GetSessionBaselineParams{
		TenantID: tenantID,
		ID:       sessionID.UUID(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return SessionBaseline{}, nil
	}
	if err != nil {
		return SessionBaseline{}, wrapStoreErr(ctx, err, "failed to load agent session baseline")
	}
	return SessionBaseline{
		Exists:                 true,
		RevertClock:            row.RevertClock,
		TurnClock:              row.TurnClock,
		TurnOpen:               row.TurnOpen,
		LeaseTokenHash:         row.LeaseTokenHash,
		CommitSeq:              row.CommitSeq,
		SystemOriginTurnClock:  cloneInt64Ptr(row.SystemOriginTurnClock),
		CompletionSeq:          row.CompletionSeq,
		CompletionResetPending: row.CompletionResetPending,
	}, nil
}

// LockSessionMatchingBaseline locks the session FOR UPDATE and verifies that revert_clock,
// turn_clock, turn_open, lease_token_hash and system_origin_turn_clock still match the pre-verification
// baseline snapshot. Any drift returns ErrTurnLeaseLost so a stale worker aborts without writing.
func (s *Store) LockSessionMatchingBaseline(
	ctx context.Context,
	tx db.Tx,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	baseline SessionBaseline,
) (domain.Session, error) {
	locked, err := s.LockSessionStateMatchingBaseline(ctx, tx, tenantID, sessionID, baseline)
	return locked.Session, err
}

// LockSessionStateMatchingBaseline locks the session FOR UPDATE, verifies the pre-verification
// baseline snapshot, and returns the post-lock session head and lease digest.
func (s *Store) LockSessionStateMatchingBaseline(
	ctx context.Context,
	tx db.Tx,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	baseline SessionBaseline,
) (LockedSession, error) {
	if err := validateTenantAndSession(tenantID, sessionID); err != nil {
		return LockedSession{}, err
	}
	locked, err := s.lockSessionForWrite(ctx, raw.UnwrapTx(tx), tenantID, sessionID)
	if err != nil {
		return LockedSession{}, err
	}
	if locked.Session.RevertClock != baseline.RevertClock ||
		locked.Session.TurnClock != baseline.TurnClock ||
		locked.Session.TurnOpen != baseline.TurnOpen ||
		locked.LeaseTokenHash != baseline.LeaseTokenHash ||
		!equalInt64Ptr(locked.Session.SystemOriginTurnClock, baseline.SystemOriginTurnClock) {
		return LockedSession{}, ErrTurnLeaseLost
	}
	return locked, nil
}

// ClaimSessionLeaseLocked fences stale workers without opening a turn. The caller
// must hold the row lock and pass the head read under that lock in this transaction.
func (s *Store) ClaimSessionLeaseLocked(ctx context.Context, tx db.Tx, locked domain.Session) (domain.Session, error) {
	if err := validateTenantAndSession(locked.TenantID, locked.ID); err != nil {
		return domain.Session{}, err
	}
	if s.leaseTokenHash == "" {
		return domain.Session{}, apperr.New(apperr.KindConflict, public.CodeClockConflict, "agent session lease missing")
	}
	row, err := s.q.ClaimSessionLease(ctx, raw.UnwrapTx(tx), sqlcgen.ClaimSessionLeaseParams{
		LeaseTokenHash: s.leaseTokenHash,
		TenantID:       locked.TenantID,
		ID:             locked.ID.UUID(),
	})
	if err != nil {
		return domain.Session{}, wrapStoreErr(ctx, err, "failed to claim agent session lease")
	}
	return sessionFromModel(row, locked.HeadCommitIndex, locked.MainTrackCommitIndex), nil
}

// GetSession loads an agent session header and its current head and main-track commit indices.
func (s *Store) GetSession(ctx context.Context, r db.Reader, tenantID uuid.UUID, sessionID public.SessionID) (domain.Session, error) {
	if err := validateTenantAndSession(tenantID, sessionID); err != nil {
		return domain.Session{}, err
	}
	row, err := s.q.GetSession(ctx, raw.UnwrapReader(r), sqlcgen.GetSessionParams{
		TenantID:                tenantID,
		ID:                      sessionID.UUID(),
		NonMainTrackCommitTypes: nonMainTrackCommitTypeStrings,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.Session{}, apperr.Wrap(err, apperr.KindNotFound, public.CodeSessionNotFound, "agent session not found")
		}
		return domain.Session{}, wrapStoreErr(ctx, err, "failed to load agent session")
	}
	return sessionFromGetRow(row), nil
}

// VerifyRevertClock verifies that the session still exists and matches expected revert_clock.
func (s *Store) VerifyRevertClock(ctx context.Context, r db.Reader, tenantID uuid.UUID, sessionID public.SessionID, expected int64) error {
	if err := validateTenantAndSession(tenantID, sessionID); err != nil {
		return err
	}
	if expected < 0 {
		return invalidField("expected_revert_clock", apperr.ViolationMinValue, "expected_revert_clock must be non-negative")
	}
	return s.verifyExpectedRevertClock(ctx, raw.UnwrapReader(r), tenantID, sessionID, &expected)
}

// GetSessionCreationAdmission checks whether a session already exists and loads the requested
// tenant provider view in a single read statement for brand-new turn admission.
func (s *Store) GetSessionCreationAdmission(
	ctx context.Context,
	r db.Reader,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	providerID llm.ProviderID,
) (SessionCreationAdmission, error) {
	if err := validateTenantAndSession(tenantID, sessionID); err != nil {
		return SessionCreationAdmission{}, err
	}
	row, err := s.q.GetSessionCreationAdmission(ctx, raw.UnwrapReader(r), sqlcgen.GetSessionCreationAdmissionParams{
		TenantID:   tenantID,
		SessionID:  sessionID.UUID(),
		ProviderID: providerID.UUID(),
	})
	if err != nil {
		return SessionCreationAdmission{}, wrapStoreErr(ctx, err, "failed to load session creation admission")
	}
	out := SessionCreationAdmission{SessionExists: row.SessionExists}
	out.Provider, out.HasProvider = decodeOptionalProviderView(optionalProviderViewRow{
		ProviderID:         row.ProviderID,
		ProviderTenantID:   row.ProviderTenantID,
		OwnerScope:         row.ProviderOwnerScope,
		OwnerUserID:        row.ProviderOwnerUserID,
		DisplayName:        row.DisplayName,
		Protocol:           row.Protocol,
		ConfigJSON:         row.ConfigJson,
		ModelsJSON:         row.ModelsJson,
		ModelReferenceJSON: row.ModelReferenceJson,
		ExtraModelIDsJSON:  row.ExtraModelIdsJson,
		ModelOverridesJSON: row.ModelOverridesJson,
		AuthMode:           row.AuthMode,
		SecretHint:         row.SecretHint,
		Enabled:            row.Enabled,
		CreatedAt:          row.CreatedAt,
		UpdatedAt:          row.UpdatedAt,
	})
	return out, nil
}

// GetExistingSessionAdmission loads session header, source receipt existence,
// effective settings, and target provider view in a single MVCC statement.
func (s *Store) GetExistingSessionAdmission(
	ctx context.Context,
	r db.Reader,
	params ExistingSessionAdmissionParams,
) (ExistingSessionAdmission, error) {
	if err := validateTenantAndSession(params.TenantID, params.SessionID); err != nil {
		return ExistingSessionAdmission{}, err
	}
	sourceIDs := params.SourceEventIDs
	if sourceIDs == nil {
		sourceIDs = []string{}
	}
	row, err := s.q.GetExistingSessionAdmission(ctx, raw.UnwrapReader(r), sqlcgen.GetExistingSessionAdmissionParams{
		SourceEventIds:     sourceIDs,
		TenantID:           params.TenantID,
		SessionID:          params.SessionID.UUID(),
		OverrideProviderID: params.OverrideProviderID.UUID(),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ExistingSessionAdmission{}, apperr.Wrap(err, apperr.KindNotFound, public.CodeSessionNotFound, "agent session not found")
		}
		return ExistingSessionAdmission{}, wrapStoreErr(ctx, err, "failed to load existing session admission")
	}
	return decodeExistingSessionAdmissionRow(row)
}

// GetTurnSnapshot loads session header, head/main-track indices, projected AgentState, and optional
// settings/compaction/continuation/usage anchors in a single PostgreSQL MVCC statement.
func (s *Store) GetTurnSnapshot(ctx context.Context, r db.Reader, params TurnSnapshotParams) (TurnSnapshotResult, error) {
	if err := validateTenantAndSession(params.TenantID, params.SessionID); err != nil {
		return TurnSnapshotResult{}, err
	}
	rows, err := s.q.GetTurnSnapshot(ctx, raw.UnwrapReader(r), sqlcgen.GetTurnSnapshotParams{
		TenantID:                params.TenantID,
		AgentSessionID:          params.SessionID.UUID(),
		NonMainTrackCommitTypes: nonMainTrackCommitTypeStrings,
		StateCommitTypes:        stateHistoryCommitTypeStrings,
		IncludeSettings:         params.IncludeSettings,
		IncludeCompaction:       params.IncludeCompaction,
	})
	if err != nil {
		return TurnSnapshotResult{}, wrapStoreErr(ctx, err, "failed to load turn snapshot")
	}
	return decodeTurnSnapshotRows(rows)
}

// FindInput returns the input or control receipt for a source key and whether it was found.
func (s *Store) FindInput(ctx context.Context, r db.Reader, tenant uuid.UUID, id public.SessionID, messageID string) (*domain.CommitRecord, bool, error) {
	if err := validateTenantAndSession(tenant, id); err != nil {
		return nil, false, err
	}
	row, err := s.q.FindInput(ctx, raw.UnwrapReader(r), sqlcgen.FindInputParams{
		TenantID: tenant, AgentSessionID: id.UUID(), MessageID: strings.TrimSpace(messageID),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, wrapStoreErr(ctx, err, "failed to find session input")
	}
	record, err := decodeCommitRow(row)
	if err != nil {
		return nil, false, err
	}
	return &record, true, nil
}

// RecordedSourceIDs returns only persisted user or execution inputs, not answers or controls.
func (s *Store) RecordedSourceIDs(ctx context.Context, r db.Reader, tenant uuid.UUID, id public.SessionID, ids []string) ([]string, error) {
	if err := validateTenantAndSession(tenant, id); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	found, err := s.q.GetRecordedInputIDs(ctx, raw.UnwrapReader(r), sqlcgen.GetRecordedInputIDsParams{
		TenantID: tenant, AgentSessionID: id.UUID(), SourceEventIds: ids,
	})
	if err != nil {
		return nil, wrapStoreErr(ctx, err, "failed to check session receipts")
	}
	return found, nil
}

// BeginTurn locks the session FOR UPDATE, checks optional ExpectedTurnClock and VerifyOwnership
// under the lock, increments turn_clock with turn_open = true, and reads post-lock commit indices.
func (s *Store) BeginTurn(ctx context.Context, tx db.Tx, params BeginTurnParams) (domain.Session, error) {
	if err := validateTenantAndSession(params.TenantID, params.SessionID); err != nil {
		return domain.Session{}, err
	}
	if params.ExpectedTurnClock != nil && *params.ExpectedTurnClock < 0 {
		return domain.Session{}, invalidField("expected_turn_clock", apperr.ViolationMinValue, "expected_turn_clock must be non-negative")
	}
	if err := validateTurnOpenMode(params.TurnOpenMode); err != nil {
		return domain.Session{}, err
	}
	conn := raw.UnwrapTx(tx)
	locked, err := s.lockSessionForWrite(ctx, conn, params.TenantID, params.SessionID)
	if err != nil {
		return domain.Session{}, err
	}
	if params.ExpectedTurnClock != nil && locked.Session.TurnClock != *params.ExpectedTurnClock {
		return domain.Session{}, apperr.New(apperr.KindConflict, public.CodeClockConflict, "agent session turn clock conflict")
	}
	if params.ExpectedLeaseTokenHash != nil && locked.LeaseTokenHash != *params.ExpectedLeaseTokenHash {
		return domain.Session{}, apperr.New(apperr.KindConflict, public.CodeClockConflict, "agent session lease conflict")
	}
	if params.VerifyOwnership != nil {
		if verifyErr := params.VerifyOwnership(ctx, locked.Session); verifyErr != nil {
			return domain.Session{}, verifyErr
		}
	}
	state, _, err := s.loadLockedProjection(ctx, conn, params.TenantID, params.SessionID, locked.Session.HeadCommitIndex, "failed to load pending waits on turn open")
	if err != nil {
		return domain.Session{}, err
	}
	return s.advanceTurnLocked(ctx, conn, locked.Session, params.TurnOpenMode, state.PendingCalls, nil, params.Now)
}

// BeginTurnAndAppendLocked advances turn_clock on a session already locked FOR UPDATE in tx
// and optionally inserts initial commits in the same transaction without re-locking or issuing
// a second UPDATE on agent_sessions. Use the locked head's calls even if a
// previous owner left a missing check time or a distant parked deadline.
func (s *Store) BeginTurnAndAppendLocked(
	ctx context.Context,
	tx db.Tx,
	locked LockedSession,
	expectedClock int64,
	expectedLeaseHash string,
	mode TurnOpenMode,
	pending []domain.PendingToolCall,
	commits []CommitInput,
	now time.Time,
) (domain.Session, error) {
	if err := validateTenantAndSession(locked.Session.TenantID, locked.Session.ID); err != nil {
		return domain.Session{}, err
	}
	if err := validateTurnOpenMode(mode); err != nil {
		return domain.Session{}, err
	}
	if locked.Session.TurnClock != expectedClock {
		return domain.Session{}, apperr.New(apperr.KindConflict, public.CodeClockConflict, "agent session turn clock conflict")
	}
	if locked.LeaseTokenHash != expectedLeaseHash {
		return domain.Session{}, apperr.New(apperr.KindConflict, public.CodeClockConflict, "agent session lease conflict")
	}
	session, err := s.advanceTurnLocked(ctx, raw.UnwrapTx(tx), locked.Session, mode, pending, commits, now)
	if err != nil {
		return domain.Session{}, err
	}
	if len(commits) > 0 {
		if err := s.recordAskAnsweredIntentsTx(ctx, tx, session.TenantID, session.ID, session.RevertClock, commits, now); err != nil {
			return domain.Session{}, err
		}
	}
	return session, nil
}

// LockTurn returns the fenced head under FOR UPDATE, including an already
// closed turn so the owner can reconcile an uncertain commit.
func (s *Store) LockTurn(ctx context.Context, tx db.Tx, params StopTurnParams) (domain.Session, error) {
	locked, err := s.LockTurnState(ctx, tx, params)
	return locked.Session, err
}

// LockTurnState returns the fenced head and lease digest under FOR UPDATE.
func (s *Store) LockTurnState(ctx context.Context, tx db.Tx, params StopTurnParams) (LockedSession, error) {
	if err := validateFencedMutation(params.TenantID, params.SessionID, params.Fence); err != nil {
		return LockedSession{}, err
	}
	return s.lockAndCheckFence(ctx, raw.UnwrapTx(tx), params.TenantID, params.SessionID, params.Fence, true)
}

// StopTurn closes the turn, releases the lease, clears the system origin and
// restores the earliest pending deadline under the same fence.
func (s *Store) StopTurn(ctx context.Context, tx db.Tx, params StopTurnParams) (domain.Session, error) {
	locked, err := s.LockTurn(ctx, tx, params)
	if err != nil {
		return domain.Session{}, err
	}
	return s.StopTurnLocked(ctx, tx, locked, params.Now)
}

// StopTurnLocked closes a turn whose session row is already locked and fenced in tx.
func (s *Store) StopTurnLocked(ctx context.Context, tx db.Tx, locked domain.Session, now time.Time) (domain.Session, error) {
	conn := raw.UnwrapTx(tx)
	state, _, err := s.loadLockedProjection(ctx, conn, locked.TenantID, locked.ID, locked.HeadCommitIndex, "failed to recompute next_await_timeout_at")
	if err != nil {
		return domain.Session{}, err
	}
	return s.StopTurnWithPendingLocked(ctx, tx, locked, state.PendingCalls, now)
}

// StopTurnWithPendingLocked reuses the pending calls projected at the locked
// head in this transaction. No commits may intervene before the closing update.
func (s *Store) StopTurnWithPendingLocked(ctx context.Context, tx db.Tx, locked domain.Session, pending []domain.PendingToolCall, now time.Time) (domain.Session, error) {
	conn := raw.UnwrapTx(tx)
	resolvedNow := resolveTimestamp(now)
	row, err := s.q.StopTurn(ctx, conn, sqlcgen.StopTurnParams{
		NextAwaitTimeoutAt: domain.EarliestAwaitTimeout(pending),
		TenantID:           locked.TenantID,
		ID:                 locked.ID.UUID(),
		Now:                resolvedNow,
	})
	if err != nil {
		return domain.Session{}, wrapStoreErr(ctx, err, "failed to stop agent turn")
	}
	stopped := sessionFromModel(row, locked.HeadCommitIndex, locked.MainTrackCommitIndex)
	if !locked.TurnOpen {
		return stopped, nil
	}
	// Read CompletionResetPending from RETURNING so terminals appended after locking
	// inside the same transaction are never missed.
	if s.ResetsCompletion(stopped) {
		if err := s.settleClosedCompletionLocked(ctx, tx, &stopped, resolvedNow); err != nil {
			return domain.Session{}, err
		}
	}
	if err := s.recordTurnStop(ctx, tx, locked.TenantID, locked.ID); err != nil {
		return domain.Session{}, err
	}
	return stopped, nil
}

// AppendCommitGroup atomically appends one or more commit parts under a single commit_index after
// enforcing Fence, turn_open, SourceEventID idempotency, ExpectedMainTrackIndex, retention checks,
// and batch invariants.
func (s *Store) AppendCommitGroup(ctx context.Context, tx db.Tx, params AppendCommitGroupParams) (AppendCommitGroupResult, error) {
	if err := validateAppendParams(params); err != nil {
		return AppendCommitGroupResult{}, err
	}
	params.Commits = s.controlInputs(params.Commits)
	if params.CloseTurn && params.AllowClosedTurn {
		return AppendCommitGroupResult{}, invalidField("close_turn", apperr.ViolationConflict, "close_turn requires an open turn")
	}
	conn := raw.UnwrapTx(tx)
	var (
		eff             *effectiveCompletion
		needCloseSettle bool
		sessionForNotif domain.Session
		loadedHierarchy bool
	)
	res, eff, applied, err := s.tryAppendCommitGroupFenced(ctx, conn, params)
	if !applied && err == nil {
		res, eff, needCloseSettle, sessionForNotif, err = s.appendCommitGroupWithLock(ctx, conn, params)
		loadedHierarchy = true
	}
	if err != nil {
		return AppendCommitGroupResult{}, err
	}
	if err := s.finalizeAppendedGroupTx(ctx, tx, params, res, eff, needCloseSettle, sessionForNotif, loadedHierarchy); err != nil {
		return AppendCommitGroupResult{}, err
	}
	if params.CloseTurn && !res.AlreadyCommitted {
		if err := s.recordTurnStop(ctx, tx, params.TenantID, params.SessionID); err != nil {
			return AppendCommitGroupResult{}, err
		}
	}
	return res, nil
}

// SettlePendingTools atomically settles one or more exact-matched PendingToolCall records under
// FOR UPDATE, writes authoritative Work.CompletedTool commits plus the updated Snapshot.PendingTools
// (preserving unknown Extra fields on untouched calls), and appends optional TrailingCommits
// (which must not include Work.CompletedTool or Snapshot.PendingTools).
// A fully keyed tail identifies retries even after the pending snapshot has changed.
func (s *Store) SettlePendingTools(ctx context.Context, tx db.Tx, params SettlePendingToolsParams) (AppendCommitGroupResult, error) {
	if err := validateSettlePendingParams(params); err != nil {
		return AppendCommitGroupResult{}, err
	}
	params.TrailingCommits = s.controlInputs(params.TrailingCommits)
	conn := raw.UnwrapTx(tx)
	if res, applied, fastErr := s.trySettlePendingToolsFenced(ctx, conn, params); fastErr != nil || applied {
		return res, fastErr
	}
	locked, err := s.lockAndCheckFence(ctx, conn, params.TenantID, params.SessionID, params.Fence, params.AllowClosedTurn)
	if err != nil {
		return AppendCommitGroupResult{}, err
	}
	if res, handled, idempErr := s.checkSourceEventIdempotency(ctx, conn, params.TenantID, params.SessionID, params.TrailingCommits); idempErr != nil || handled {
		return res, idempErr
	}
	if params.ExpectedMainTrackIndex != nil && locked.Session.MainTrackCommitIndex != *params.ExpectedMainTrackIndex {
		return AppendCommitGroupResult{}, apperr.New(apperr.KindConflict, public.CodeClockConflict, "pending tool batch changed")
	}
	pending, err := s.loadLatestPendingTools(ctx, conn, params.TenantID, params.SessionID)
	if err != nil {
		return AppendCommitGroupResult{}, err
	}
	commits, err := buildSettlementCommits(pending.Calls, params)
	if err != nil {
		return AppendCommitGroupResult{}, err
	}
	res, eff, err := s.insertTrustedGroupWithCompletionLocked(ctx, conn, locked.Session, locked.Session.HeadCommitIndex+1, commits, params.Now, true)
	if err != nil {
		return AppendCommitGroupResult{}, err
	}
	if err := s.clearClaimedSettlementsLocked(ctx, conn, locked, params.Settlements); err != nil {
		return AppendCommitGroupResult{}, err
	}
	return res, s.finalizeSettledBatchTx(ctx, tx, params, locked.Session, res, eff)
}

// CompleteToolCall atomically settles one exact-matched PendingToolCall record via SettlePendingTools.
func (s *Store) CompleteToolCall(ctx context.Context, tx db.Tx, params CompleteToolCallParams) (AppendCommitGroupResult, error) {
	return s.SettlePendingTools(ctx, tx, SettlePendingToolsParams{
		TenantID:  params.TenantID,
		SessionID: params.SessionID,
		Fence:     params.Fence,
		Settlements: []PendingToolSettlement{{
			ExpectedCall:    params.ExpectedCall,
			Result:          params.Result,
			SettlementKind:  params.SettlementKind,
			CompletedToolID: params.CompletedToolID,
		}},
		SnapshotID:      params.SnapshotID,
		TrailingCommits: params.TrailingCommits,
		AllowClosedTurn: params.AllowClosedTurn,
		Now:             params.Now,
	})
}

// ReplacePendingTool atomically replaces an exact-matched ExpectedCall with NewCall inside
// the latest Snapshot.PendingTools under FOR UPDATE, preserving unknown fields on sibling calls.
func (s *Store) ReplacePendingTool(ctx context.Context, tx db.Tx, params ReplacePendingToolParams) (AppendCommitGroupResult, error) {
	if err := validateReplacePendingParams(params); err != nil {
		return AppendCommitGroupResult{}, err
	}
	conn := raw.UnwrapTx(tx)
	locked, err := s.lockAndCheckFence(ctx, conn, params.TenantID, params.SessionID, params.Fence, params.AllowClosedTurn)
	if err != nil {
		return AppendCommitGroupResult{}, err
	}
	pending, err := s.loadLatestPendingTools(ctx, conn, params.TenantID, params.SessionID)
	if err != nil {
		return AppendCommitGroupResult{}, err
	}
	updated, ok := replacePendingToolExact(pending.Calls, params.ExpectedCall, params.NewCall)
	if !ok {
		return AppendCommitGroupResult{}, apperr.New(apperr.KindConflict, public.CodeClockConflict, "pending tool replacement record mismatch")
	}
	input, err := s.replacementInput(params, updated)
	if err != nil {
		return AppendCommitGroupResult{}, err
	}
	bindDispatch, clearSlot, dispatchSrc := s.replaceDispatchAction(params.ExpectedCall, params.NewCall)
	if bindDispatch && dispatchSrc == "" {
		return AppendCommitGroupResult{}, ErrTurnConflict
	}
	result, err := s.insertTrustedGroupLocked(ctx, conn, locked.Session, locked.Session.HeadCommitIndex+1, []CommitInput{input}, params.Now, false)
	if err != nil {
		return result, err
	}
	if err := s.applyReplaceDispatchLocked(ctx, conn, locked, params.ExpectedCall, bindDispatch, clearSlot, dispatchSrc); err != nil {
		return AppendCommitGroupResult{}, err
	}
	return result, nil
}

// RevertTo validates TrailingCommits, locks and fences the session, ensures a valid
// Snapshot.LlmSettings commit remains at or before TargetCommitIndex (>= 1), truncates commits
// strictly after TargetCommitIndex, increments revert_clock, and atomically appends post-revert
// normalization commits (Continuation.Invalid, synchronous-CLI AskUser cleanup, interrupted
// pending-tool settlement, and optional non-reserved TrailingCommits).
func (s *Store) RevertTo(ctx context.Context, tx db.Tx, params RevertToParams) (domain.Session, error) {
	if err := validateRevertParams(params); err != nil {
		return domain.Session{}, err
	}
	if err := validateRevertTrailingCommits(params.TrailingCommits); err != nil {
		return domain.Session{}, err
	}
	conn := raw.UnwrapTx(tx)
	locked, err := s.lockAndCheckFence(ctx, conn, params.TenantID, params.SessionID, params.Fence, params.AllowClosedTurn)
	if err != nil {
		return domain.Session{}, err
	}
	if err = s.ensureSubagentStartSettled(ctx, tx, locked.Session, "revert"); err != nil {
		return domain.Session{}, err
	}
	if params.TargetCommitIndex > locked.Session.HeadCommitIndex {
		return domain.Session{}, apperr.FieldError(
			public.CodeInvalidCommitIndex,
			"target commit index exceeds session head",
			"target_commit_index",
			apperr.ViolationMaxValue,
			"target_commit_index must not exceed current head_commit_index",
		)
	}
	if params.VerifyOwnership != nil {
		if verifyErr := params.VerifyOwnership(ctx); verifyErr != nil {
			return domain.Session{}, verifyErr
		}
	}
	if err := s.validateRevertRetainedSettings(ctx, conn, params.TenantID, params.SessionID, params.TargetCommitIndex); err != nil {
		return domain.Session{}, err
	}
	return s.executeRevertLocked(ctx, tx, conn, params, locked.Session)
}

// GetCommitExact returns all part_index rows belonging to CommitIndex in ascending part_index order.
func (s *Store) GetCommitExact(ctx context.Context, r db.Reader, params GetCommitExactParams) ([]domain.CommitRecord, error) {
	if err := validateTenantAndSession(params.TenantID, params.SessionID); err != nil {
		return nil, err
	}
	if err := validateOptionalRevertClock(params.ExpectedRevertClock); err != nil {
		return nil, err
	}
	if params.CommitIndex <= 0 {
		return nil, invalidField("commit_index", apperr.ViolationMinValue, "commit_index must be positive")
	}
	conn := raw.UnwrapReader(r)
	rows, err := withRevertClockFence(ctx, s, conn, params.TenantID, params.SessionID, params.ExpectedRevertClock, func() ([]sqlcgen.AgentSessionCommit, error) {
		got, qErr := s.q.GetCommitExact(ctx, conn, sqlcgen.GetCommitExactParams{
			TenantID:       params.TenantID,
			AgentSessionID: params.SessionID.UUID(),
			CommitIndex:    params.CommitIndex,
		})
		if qErr != nil {
			return nil, wrapStoreErr(ctx, qErr, "failed to load commit group")
		}
		return got, nil
	})
	if err != nil {
		return nil, err
	}
	return decodeCommitRows(rows)
}

// ListCommitsRange lists commit records within Range in canonical chronological order
// (commit_index ASC, part_index ASC), selecting either from the start or the end.
func (s *Store) ListCommitsRange(ctx context.Context, r db.Reader, params ListCommitsRangeParams) ([]domain.CommitRecord, error) {
	if err := validateTenantAndSession(params.TenantID, params.SessionID); err != nil {
		return nil, err
	}
	if err := validateOptionalRevertClock(params.ExpectedRevertClock); err != nil {
		return nil, err
	}
	if err := validateCommitRange(params.Range); err != nil {
		return nil, err
	}
	if params.GroupLimit < 0 {
		return nil, invalidField("group_limit", apperr.ViolationMinValue, "group_limit must be non-negative")
	}
	conn := raw.UnwrapReader(r)
	rows, err := withRevertClockFence(ctx, s, conn, params.TenantID, params.SessionID, params.ExpectedRevertClock, func() ([]sqlcgen.AgentSessionCommit, error) {
		got, qErr := s.queryCommitsRange(ctx, conn, params)
		if qErr != nil {
			return nil, wrapStoreErr(ctx, qErr, "failed to list commits")
		}
		return got, nil
	})
	if err != nil {
		return nil, err
	}
	return decodeCommitRows(rows)
}

// ListCommitPage returns whole matching groups and a continuation without
// fetching any payload from the next page. Both directions return ascending rows.
func (s *Store) ListCommitPage(ctx context.Context, r db.Reader, params ListCommitsRangeParams) ([]domain.CommitRecord, *CommitRange, error) {
	records, err := s.ListCommitsRange(ctx, r, params)
	if err != nil || params.GroupLimit == 0 || len(records) < int(params.GroupLimit) {
		return records, nil, err
	}
	next := params.Range
	end := int64(math.MaxInt64)
	if params.FromEnd {
		end = records[0].CommitIndex - 1
	} else {
		next.AfterCommitIndex = records[len(records)-1].CommitIndex
		if next.UpToCommitIndex != nil {
			end = *next.UpToCommitIndex
		}
	}
	if end == next.AfterCommitIndex {
		return records, nil, nil
	}
	conn := raw.UnwrapReader(r)
	last, err := s.q.LastCommitIndexInRange(ctx, conn, sqlcgen.LastCommitIndexInRangeParams{
		TenantID: params.TenantID, AgentSessionID: params.SessionID.UUID(), CommitTypes: expandedCommitTypesToStrings(next.CommitTypes),
		AfterCommitIndex: next.AfterCommitIndex, UpToCommitIndex: end,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, wrapStoreErr(ctx, err, "failed to find last matching commit group")
	}
	if err := s.verifyExpectedRevertClock(ctx, conn, params.TenantID, params.SessionID, params.ExpectedRevertClock); err != nil {
		return nil, nil, err
	}
	if last == 0 {
		return records, nil, nil
	}
	if params.FromEnd {
		next.UpToCommitIndex = &last
	}
	return records, &next, nil
}

// ListCommitsInPosSpan returns commit records within the inclusive 2D span [FromPos, ToPos]
// in canonical (commit_index ASC, part_index ASC) order.
func (s *Store) ListCommitsInPosSpan(ctx context.Context, r db.Reader, params ListCommitsInPosSpanParams) ([]domain.CommitRecord, error) {
	if err := validatePosSpanParams(params); err != nil {
		return nil, err
	}
	conn := raw.UnwrapReader(r)
	rows, err := withRevertClockFence(ctx, s, conn, params.TenantID, params.SessionID, params.ExpectedRevertClock, func() ([]sqlcgen.AgentSessionCommit, error) {
		got, qErr := s.queryCommitsInPosSpan(ctx, conn, params)
		if qErr != nil {
			return nil, wrapStoreErr(ctx, qErr, "failed to list commits in position span")
		}
		return got, nil
	})
	if err != nil {
		return nil, err
	}
	return decodeCommitRows(rows)
}

// ListChatWorkInPosSpan returns settled tools, non-system progress notes, and explicitly
// customer-visible reasoning within the inclusive 2D span [FromPos, ToPos] in canonical order.
func (s *Store) ListChatWorkInPosSpan(ctx context.Context, r db.Reader, params ListCommitsInPosSpanParams) ([]domain.CommitRecord, error) {
	if err := validateChatSpan(params); err != nil {
		return nil, err
	}
	fromCI, fromPI, toCI, toPI, _ := posSpanBounds(params)
	conn := raw.UnwrapReader(r)
	rows, err := withRevertClockFence(ctx, s, conn, params.TenantID, params.SessionID, params.ExpectedRevertClock, func() ([]sqlcgen.AgentSessionCommit, error) {
		got, qErr := s.q.ListChatWorkInPosSpan(ctx, conn, sqlcgen.ListChatWorkInPosSpanParams{
			TenantID:        params.TenantID,
			AgentSessionID:  params.SessionID.UUID(),
			FromCommitIndex: fromCI,
			FromPartIndex:   fromPI,
			ToCommitIndex:   toCI,
			ToPartIndex:     toPI,
			RowLimit:        params.Limit,
		})
		if qErr != nil {
			return nil, wrapStoreErr(ctx, qErr, "failed to list chat work in position span")
		}
		return got, nil
	})
	if err != nil {
		return nil, err
	}
	return decodeCommitRows(rows)
}

func validateChatSpan(params ListCommitsInPosSpanParams) error {
	if err := validatePosSpanParams(params); err != nil {
		return err
	}
	if params.FromPos == nil {
		return invalidField("from_pos", apperr.ViolationRequired, "from_pos is required")
	}
	if params.ToPos == nil {
		return invalidField("to_pos", apperr.ViolationRequired, "to_pos is required")
	}
	if params.Limit <= 0 {
		return invalidField("limit", apperr.ViolationMinValue, "limit must be positive")
	}
	if len(params.CommitTypes) > 0 {
		return invalidField("commit_types", apperr.ViolationNotAllowed, "commit_types is fixed for chat work reads")
	}
	return nil
}

// ListChatWorkSegments returns the newest direct work and progress headers first.
// The cursor bounds the headers, never the work summarized by a header.
func (s *Store) ListChatWorkSegments(ctx context.Context, r db.Reader, params ListCommitsInPosSpanParams, before *public.CommitPos) ([]TopLevelIndexEntry, error) {
	if err := validateChatSpan(params); err != nil {
		return nil, err
	}
	arg := sqlcgen.ListChatWorkSegmentsParams{
		TenantID: params.TenantID, AgentSessionID: params.SessionID.UUID(), RowLimit: params.Limit,
		FromCommitIndex: params.FromPos.CommitIndex, FromPartIndex: params.FromPos.PartIndex,
		ToCommitIndex: params.ToPos.CommitIndex, ToPartIndex: params.ToPos.PartIndex,
	}
	if before != nil {
		if err := validateCommitPos("before", *before); err != nil {
			return nil, err
		}
		if before.After(*params.ToPos) || params.FromPos.After(*before) {
			return nil, invalidField("before", apperr.ViolationOutOfRange, "position outside work group")
		}
		arg.BeforeCommitIndex, arg.BeforePartIndex = before.CommitIndex, before.PartIndex
	}
	conn := raw.UnwrapReader(r)
	rows, err := withRevertClockFence(ctx, s, conn, params.TenantID, params.SessionID, params.ExpectedRevertClock, func() ([]sqlcgen.ListChatWorkSegmentsRow, error) {
		got, qErr := s.q.ListChatWorkSegments(ctx, conn, arg)
		if qErr != nil {
			return nil, wrapStoreErr(ctx, qErr, "failed to read chat work segments")
		}
		return got, nil
	})
	if err != nil {
		return nil, err
	}
	entries := make([]TopLevelIndexEntry, len(rows))
	for i, row := range rows {
		record, decodeErr := decodeCommitRow(row.AgentSessionCommit)
		if decodeErr != nil {
			return nil, decodeErr
		}
		entries[i].Record = record
		if row.WorkFirstCommit > 0 {
			entries[i].PrecedingWork = WorkIntervalSummary{
				FirstPos:  &public.CommitPos{CommitIndex: row.WorkFirstCommit, PartIndex: row.WorkFirstPart},
				LastPos:   &public.CommitPos{CommitIndex: row.WorkLastCommit, PartIndex: row.WorkLastPart},
				WorkCount: row.ToolCount, ReasoningCount: row.ReasoningCount, EventCount: row.EventCount,
			}
		}
	}
	return entries, nil
}

// CountCommitsInRange returns the number of commit rows matching Range.
func (s *Store) CountCommitsInRange(ctx context.Context, r db.Reader, params CountCommitsParams) (int64, error) {
	if err := validateTenantAndSession(params.TenantID, params.SessionID); err != nil {
		return 0, err
	}
	if err := validateOptionalRevertClock(params.ExpectedRevertClock); err != nil {
		return 0, err
	}
	if err := validateCommitRange(params.Range); err != nil {
		return 0, err
	}
	conn := raw.UnwrapReader(r)
	return withRevertClockFence(ctx, s, conn, params.TenantID, params.SessionID, params.ExpectedRevertClock, func() (int64, error) {
		count, qErr := s.queryCountCommits(ctx, conn, params)
		if qErr != nil {
			return 0, wrapStoreErr(ctx, qErr, "failed to count commits")
		}
		return count, nil
	})
}

// GetLatestCommitByType returns the most recent commit matching CommitType at or before UpToCommitIndex.
func (s *Store) GetLatestCommitByType(ctx context.Context, r db.Reader, params GetLatestCommitByTypeParams) (domain.CommitRecord, bool, error) {
	if err := validateTenantAndSession(params.TenantID, params.SessionID); err != nil {
		return domain.CommitRecord{}, false, err
	}
	if err := validateOptionalRevertClock(params.ExpectedRevertClock); err != nil {
		return domain.CommitRecord{}, false, err
	}
	if !params.CommitType.IsValid() {
		return domain.CommitRecord{}, false, invalidField("commit_type", apperr.ViolationInvalidEnum, "commit_type is unrecognized")
	}
	if params.UpToCommitIndex != nil && *params.UpToCommitIndex < 0 {
		return domain.CommitRecord{}, false, invalidField("up_to_commit_index", apperr.ViolationMinValue, "up_to_commit_index must be non-negative")
	}
	conn := raw.UnwrapReader(r)
	res, err := withRevertClockFence(ctx, s, conn, params.TenantID, params.SessionID, params.ExpectedRevertClock, func() (optionalCommitResult, error) {
		return s.loadLatestCommitByType(ctx, conn, params.TenantID, params.SessionID, params.CommitType, params.UpToCommitIndex)
	})
	if err != nil {
		return domain.CommitRecord{}, false, err
	}
	return res.record, res.found, nil
}

// GetStateAt projects AgentState at UpToCommitIndex from a single PostgreSQL MVCC snapshot
// anchored on agent_sessions, excluding transparent switch CompactionPoint variants.
func (s *Store) GetStateAt(ctx context.Context, r db.Reader, params GetStateAtParams) (domain.AgentState, error) {
	if err := validateTenantAndSession(params.TenantID, params.SessionID); err != nil {
		return domain.AgentState{}, err
	}
	if err := validateOptionalRevertClock(params.ExpectedRevertClock); err != nil {
		return domain.AgentState{}, err
	}
	if params.UpToCommitIndex != nil && *params.UpToCommitIndex < 0 {
		return domain.AgentState{}, invalidField("up_to_commit_index", apperr.ViolationMinValue, "up_to_commit_index must be non-negative")
	}
	upTo := int64(math.MaxInt64)
	if params.UpToCommitIndex != nil {
		upTo = *params.UpToCommitIndex
	}
	conn := raw.UnwrapReader(r)
	rows, err := withRevertClockFence(ctx, s, conn, params.TenantID, params.SessionID, params.ExpectedRevertClock, func() ([]sqlcgen.GetStateSnapshotRow, error) {
		got, qErr := s.q.GetStateSnapshot(ctx, conn, sqlcgen.GetStateSnapshotParams{
			TenantID:         params.TenantID,
			AgentSessionID:   params.SessionID.UUID(),
			UpToCommitIndex:  upTo,
			StateCommitTypes: stateHistoryCommitTypeStrings,
		})
		if qErr != nil {
			return nil, wrapStoreErr(ctx, qErr, "failed to load agent state snapshot")
		}
		return got, nil
	})
	if err != nil {
		return domain.AgentState{}, err
	}
	return projectStateSnapshotRows(rows)
}

// ListTopLevelIndex returns a chronological page of outer-anchor (A = I - P) commits annotated
// with 3-layer folded work interval summaries and (on page 1) trailing work and open pending count.
func (s *Store) ListTopLevelIndex(ctx context.Context, r db.Reader, params ListTopLevelIndexParams) (TopLevelIndexPage, error) {
	if err := validateTenantAndSession(params.TenantID, params.SessionID); err != nil {
		return TopLevelIndexPage{}, err
	}
	if err := validateOptionalRevertClock(params.ExpectedRevertClock); err != nil {
		return TopLevelIndexPage{}, err
	}
	limit, err := s.normalizePageLimit(params.Limit)
	if err != nil {
		return TopLevelIndexPage{}, err
	}
	if params.Before != nil {
		if err := validateCommitPos("before", *params.Before); err != nil {
			return TopLevelIndexPage{}, err
		}
	}
	conn := raw.UnwrapReader(r)
	return withRevertClockFence(ctx, s, conn, params.TenantID, params.SessionID, params.ExpectedRevertClock, func() (TopLevelIndexPage, error) {
		return s.fetchTopLevelPage(ctx, conn, params, limit)
	})
}

func (s *Store) finalizeAppendedGroupTx(
	ctx context.Context,
	tx db.Tx,
	params AppendCommitGroupParams,
	res AppendCommitGroupResult,
	eff *effectiveCompletion,
	needCloseSettle bool,
	sessionForNotif domain.Session,
	loadedHierarchy bool,
) error {
	if len(res.CompletionIntents) > 0 {
		if err := s.triggerCompletionRelayTx(ctx, tx, params.TenantID, params.SessionID); err != nil {
			return err
		}
	}
	if res.AlreadyCommitted {
		return nil
	}
	if len(params.Commits) > 0 {
		if err := s.recordAskAnsweredIntentsTx(ctx, tx, params.TenantID, params.SessionID, params.Fence.RevertClock, params.Commits, params.Now); err != nil {
			return err
		}
	}
	resolvedNow := resolveTimestamp(params.Now)
	if eff != nil {
		if !loadedHierarchy {
			sessionForNotif = domain.Session{TenantID: params.TenantID, ID: params.SessionID, RevertClock: params.Fence.RevertClock}
		}
		return s.finalizeClosedCompletionTx(ctx, tx, sessionForNotif, eff.Terminal, res.Records, loadedHierarchy, resolvedNow)
	}
	if !needCloseSettle {
		return nil
	}
	sessionForNotif.HeadCommitIndex = res.CommitIndex
	if hasMainTrackCommitRecords(res.Records) {
		sessionForNotif.MainTrackCommitIndex = res.CommitIndex
	}
	return s.settleClosedCompletionLocked(ctx, tx, &sessionForNotif, resolvedNow)
}

func (s *Store) finalizeSettledBatchTx(ctx context.Context, tx db.Tx, params SettlePendingToolsParams, session domain.Session, res AppendCommitGroupResult, eff *effectiveCompletion) error {
	if err := s.finalizeBatchIntentsTx(ctx, tx, params.TenantID, params.SessionID, session.RevertClock, res, params.TrailingCommits, params.Now); err != nil {
		return err
	}
	if res.AlreadyCommitted || eff == nil {
		return nil
	}
	return s.finalizeClosedCompletionTx(ctx, tx, session, eff.Terminal, res.Records, true, resolveTimestamp(params.Now))
}

func hasMainTrackCommitRecords(records []domain.CommitRecord) bool {
	for _, rec := range records {
		if !rec.CommitType.IsNonMainTrack() {
			return true
		}
	}
	return false
}

func (s *Store) appendCommitGroupWithLock(ctx context.Context, conn raw.DBTX, params AppendCommitGroupParams) (AppendCommitGroupResult, *effectiveCompletion, bool, domain.Session, error) {
	locked, err := s.lockAndCheckFence(ctx, conn, params.TenantID, params.SessionID, params.Fence, params.AllowClosedTurn)
	if err != nil {
		return AppendCommitGroupResult{}, nil, false, domain.Session{}, err
	}
	if res, handled, idempErr := s.checkSourceEventIdempotency(ctx, conn, params.TenantID, params.SessionID, params.Commits); idempErr != nil || handled {
		return res, nil, false, locked.Session, idempErr
	}
	if params.ExpectedMainTrackIndex != nil && locked.Session.MainTrackCommitIndex != *params.ExpectedMainTrackIndex {
		return AppendCommitGroupResult{}, nil, false, domain.Session{}, apperr.New(apperr.KindConflict, public.CodeClockConflict, "agent session main-track head index conflict")
	}
	if err = s.checkRetentionLocked(ctx, conn, params, locked.Session.HeadCommitIndex); err != nil {
		return AppendCommitGroupResult{}, nil, false, domain.Session{}, err
	}
	if err = s.anchorAwaitDeadlines(ctx, conn, &params); err != nil {
		return AppendCommitGroupResult{}, nil, false, domain.Session{}, err
	}
	res, eff, needCloseSettle, err := s.appendOrdinaryGroupLocked(ctx, conn, params, locked.Session)
	return res, eff, needCloseSettle, locked.Session, err
}

func (s *Store) advanceTurnLocked(
	ctx context.Context, conn raw.DBTX, session domain.Session, mode TurnOpenMode,
	pending []domain.PendingToolCall, commits []CommitInput, now time.Time,
) (domain.Session, error) {
	ts := resolveTimestamp(now)
	commitSeqDelta := int64(0)
	if len(commits) > 0 {
		commitSeqDelta = 1
	}
	row, err := s.q.AdvanceTurn(ctx, conn, sqlcgen.AdvanceTurnParams{
		NextAwaitTimeoutAt: domain.EarliestAwaitTimeout(pending),
		LeaseTokenHash:     s.leaseTokenHash,
		TurnOpenMode:       string(mode),
		CommitSeqDelta:     commitSeqDelta,
		Now:                ts,
		TenantID:           session.TenantID,
		ID:                 session.ID.UUID(),
	})
	if err != nil {
		return domain.Session{}, wrapStoreErr(ctx, err, "failed to advance agent turn")
	}
	head, mainTrack := session.HeadCommitIndex, session.MainTrackCommitIndex
	if len(commits) > 0 {
		head, mainTrack, err = s.appendCommitGroupNoTouch(ctx, conn, session.TenantID, session.ID, head, mainTrack, commits, ts)
		if err != nil {
			return domain.Session{}, err
		}
	}
	return sessionFromModel(row, head, mainTrack), nil
}

func (s *Store) validateRevertRetainedSettings(
	ctx context.Context,
	conn raw.DBTX,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	targetCommitIndex int64,
) error {
	res, err := s.loadLatestCommitByType(ctx, conn, tenantID, sessionID, domain.CommitTypeSnapshotLlmSettings, &targetCommitIndex)
	if err != nil {
		return err
	}
	if !res.found {
		return apperr.FieldError(
			public.CodeInvalidCommitIndex,
			"target commit index does not retain llm settings",
			"target_commit_index",
			apperr.ViolationInvalidReference,
			"target_commit_index must retain a valid Snapshot.LlmSettings commit",
		)
	}
	if _, ok := res.record.Payload.(domain.LlmSettingsSnapshotPayload); !ok {
		return apperr.New(apperr.KindInternal, public.CodeInvalidPayload, "unexpected llm settings snapshot payload type")
	}
	return nil
}

// Read the primary clock after locking and checking idempotency. A retried
// transaction must not inherit deadlines from a rolled-back attempt.
func (s *Store) anchorAwaitDeadlines(ctx context.Context, conn raw.DBTX, params *AppendCommitGroupParams) error {
	for i, in := range params.Commits {
		payload, err := domain.CanonicalizeCommitPayload(in.Payload)
		if err != nil {
			return invalidField("commits", apperr.ViolationRequired, "commit payload must not be nil")
		}
		snap, ok := payload.(domain.PendingToolsSnapshotPayload)
		if !ok || !slices.ContainsFunc(snap.Calls, func(c domain.PendingToolCall) bool { return c.TimeoutDuration != 0 }) {
			continue
		}
		if err = snap.Validate(); err != nil {
			return mapBatchValidationError(err)
		}
		now, err := s.q.GetAwaitClock(ctx, conn)
		if err != nil {
			return wrapStoreErr(ctx, err, "failed to read await clock")
		}
		params.Now = now.UTC()
		snap.Calls = slices.Clone(snap.Calls)
		for j, call := range snap.Calls {
			if call.TimeoutDuration > 0 {
				snap.Calls[j].TimeoutAt = new(params.Now.Add(call.TimeoutDuration))
				snap.Calls[j].TimeoutDuration = 0
			}
		}
		params.Commits = slices.Clone(params.Commits)
		params.Commits[i].Payload = snap
		break // A valid commit group has at most one pending snapshot.
	}
	return nil
}

func validateRevertTrailingCommits(inputs []CommitInput) error {
	return validateForbiddenTrailingTypes(
		inputs,
		"trailing commits must not override revert normalization",
		"trailing_commits must not include Continuation, Snapshot.PendingTools, Snapshot.AskUser, or Work.CompletedTool",
		domain.CommitTypeContinuation,
		domain.CommitTypeSnapshotPendingTools,
		domain.CommitTypeSnapshotAskUser,
		domain.CommitTypeWorkCompletedTool,
	)
}

func (s *Store) executeRevertLocked(ctx context.Context, tx db.Tx, conn raw.DBTX, params RevertToParams, locked domain.Session) (domain.Session, error) {
	prior, survivingPending, completedEvidence, err := s.loadPreRevertStateLocked(ctx, conn, params, locked)
	if err != nil {
		return domain.Session{}, err
	}
	if _, clockErr := s.q.AdvanceAskClock(ctx, conn, sqlcgen.AdvanceAskClockParams{
		TenantID: params.TenantID, ID: params.SessionID.UUID(),
	}); clockErr != nil {
		return domain.Session{}, wrapStoreErr(ctx, clockErr, "failed to preserve form IDs")
	}
	if delErr := s.q.DeleteCommitsAfter(ctx, conn, sqlcgen.DeleteCommitsAfterParams{
		TenantID:          params.TenantID,
		AgentSessionID:    params.SessionID.UUID(),
		TargetCommitIndex: params.TargetCommitIndex,
	}); delErr != nil {
		return domain.Session{}, wrapStoreErr(ctx, delErr, "failed to truncate commits")
	}
	now := resolveTimestamp(params.Now)
	updated, err := s.q.BumpRevertClock(ctx, conn, sqlcgen.BumpRevertClockParams{
		TenantID: params.TenantID,
		ID:       params.SessionID.UUID(),
		Now:      now,
	})
	if err != nil {
		return domain.Session{}, wrapStoreErr(ctx, err, "failed to increment revert clock")
	}
	normCommits, err := s.buildRevertNormalizationCommits(ctx, conn, params, survivingPending, completedEvidence)
	if err != nil {
		return domain.Session{}, err
	}
	if len(normCommits) > 0 {
		if _, insErr := s.insertTrustedGroupLocked(ctx, conn, locked, params.TargetCommitIndex+1, normCommits, now, false); insErr != nil {
			return domain.Session{}, insErr
		}
	}
	session, err := s.sessionWithLockedHeads(ctx, conn, updated)
	if err != nil {
		return domain.Session{}, wrapStoreErr(ctx, err, "failed to read post-revert head indices")
	}
	if err = s.syncCompletionLocked(ctx, tx, &session, prior, now); err != nil {
		return domain.Session{}, err
	}
	if err = s.requeuePendingSubagentAsksTx(ctx, tx, session, now); err != nil {
		return domain.Session{}, err
	}
	return session, nil
}

func (s *Store) loadPreRevertStateLocked(
	ctx context.Context,
	conn raw.DBTX,
	params RevertToParams,
	locked domain.Session,
) (*sqlcgen.GetStateSnapshotRow, []domain.PendingToolCall, map[string]domain.CompletedToolPayload, error) {
	headCommitIndex := locked.HeadCommitIndex
	var prior *sqlcgen.GetStateSnapshotRow
	if locked.CompletionSeq > 0 && headCommitIndex > 0 {
		var stateErr error
		_, prior, stateErr = s.loadLockedProjection(ctx, conn, params.TenantID, params.SessionID, headCommitIndex, completionSnapshotError)
		if stateErr != nil {
			return nil, nil, nil, stateErr
		}
	}
	survivingPending, err := s.loadSurvivingPendingTools(ctx, conn, params.TenantID, params.SessionID, params.TargetCommitIndex)
	if err != nil {
		return nil, nil, nil, err
	}
	var completedEvidence map[string]domain.CompletedToolPayload
	if len(survivingPending) > 0 && params.TargetCommitIndex < headCommitIndex {
		completedEvidence, err = s.collectRevertCompletedEvidence(
			ctx, conn, params.TenantID, params.SessionID, params.TargetCommitIndex, headCommitIndex, survivingPending,
		)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	return prior, survivingPending, completedEvidence, nil
}

func (s *Store) buildRevertNormalizationCommits(
	ctx context.Context,
	conn raw.DBTX,
	params RevertToParams,
	survivingPending []domain.PendingToolCall,
	completedEvidence map[string]domain.CompletedToolPayload,
) ([]CommitInput, error) {
	var commits []CommitInput
	if inv, ok, err := s.buildRevertContinuationInvalidation(ctx, conn, params.TenantID, params.SessionID, params.TargetCommitIndex); err != nil {
		return nil, err
	} else if ok {
		commits = append(commits, CommitInput{Payload: inv})
	}
	if askSnap, ok, err := s.buildRevertAskCleanup(ctx, conn, params.TenantID, params.SessionID); err != nil {
		return nil, err
	} else if ok {
		commits = append(commits, CommitInput{Payload: askSnap})
	}
	commits = append(commits, buildRevertPendingSettlement(survivingPending, completedEvidence)...)
	commits = append(commits, params.TrailingCommits...)
	return commits, nil
}

func (s *Store) buildRevertContinuationInvalidation(
	ctx context.Context,
	conn raw.DBTX,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	targetCommitIndex int64,
) (domain.ContinuationInvalidPayload, bool, error) {
	row, err := s.q.GetLatestContinuationOrCompaction(ctx, conn, sqlcgen.GetLatestContinuationOrCompactionParams{
		TenantID:       tenantID,
		AgentSessionID: sessionID.UUID(),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ContinuationInvalidPayload{}, false, nil
		}
		return domain.ContinuationInvalidPayload{}, false, wrapStoreErr(ctx, err, "failed to inspect retained continuation")
	}
	if domain.CommitType(row.CommitType) != domain.CommitTypeContinuation {
		return domain.ContinuationInvalidPayload{}, false, nil
	}
	rec, err := decodeCommitRow(row)
	if err != nil {
		return domain.ContinuationInvalidPayload{}, false, err
	}
	if _, alreadyInvalid := rec.Payload.(domain.ContinuationInvalidPayload); alreadyInvalid {
		return domain.ContinuationInvalidPayload{}, false, nil
	}
	var upperBound *int64
	if acp, ok := rec.Payload.(domain.ContinuationACPPayload); ok && acp.LastDispatchedCommitIndex != nil {
		clamped := min(*acp.LastDispatchedCommitIndex, targetCommitIndex)
		upperBound = &clamped
	}
	return domain.ContinuationInvalidPayload{
		Reason:            "revert",
		HistoryUpperBound: upperBound,
	}, true, nil
}

func (s *Store) buildRevertAskCleanup(
	ctx context.Context,
	conn raw.DBTX,
	tenantID uuid.UUID,
	sessionID public.SessionID,
) (domain.AskUserSnapshotPayload, bool, error) {
	res, err := s.loadLatestCommitByType(ctx, conn, tenantID, sessionID, domain.CommitTypeSnapshotAskUser, nil)
	if err != nil || !res.found {
		return domain.AskUserSnapshotPayload{}, false, err
	}
	snap, ok := res.record.Payload.(domain.AskUserSnapshotPayload)
	if !ok {
		return domain.AskUserSnapshotPayload{}, false, apperr.New(apperr.KindInternal, public.CodeInvalidPayload, "unexpected ask_user snapshot payload type")
	}
	kept := make([]domain.AskUserEntry, 0, len(snap.Entries))
	for _, entry := range snap.Entries {
		if entry.Status == domain.AskUserStatusPending && entry.DeliveryMode == domain.AskUserDeliverySynchronousCLI {
			continue
		}
		kept = append(kept, entry)
	}
	if len(kept) == len(snap.Entries) {
		return domain.AskUserSnapshotPayload{}, false, nil
	}
	return domain.AskUserSnapshotPayload{Entries: kept}, true, nil
}

func (s *Store) loadSurvivingPendingTools(
	ctx context.Context,
	conn raw.DBTX,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	targetCommitIndex int64,
) ([]domain.PendingToolCall, error) {
	rows, err := s.q.GetStateSnapshot(ctx, conn, sqlcgen.GetStateSnapshotParams{
		TenantID:         tenantID,
		AgentSessionID:   sessionID.UUID(),
		UpToCommitIndex:  targetCommitIndex,
		StateCommitTypes: stateHistoryCommitTypeStrings,
	})
	if err != nil {
		return nil, wrapStoreErr(ctx, err, "failed to inspect retained pending state")
	}
	st, err := projectStateSnapshotRows(rows)
	if err != nil {
		return nil, err
	}
	return st.PendingCalls, nil
}

// scanCommitGroupsByTypes scans commit rows in (afterCommitIndex, upToCommitIndex] matching
// commitTypes in ascending group-bounded pages of s.defaultPageSize, stopping immediately when
// visit returns done=true or an error.
func (s *Store) scanCommitGroupsByTypes(
	ctx context.Context,
	conn raw.DBTX,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	afterCommitIndex int64,
	upToCommitIndex int64,
	commitTypes []domain.CommitType,
	scanErrMsg string,
	visit func(domain.CommitRecord) (done bool, err error),
) error {
	after := afterCommitIndex
	for after < upToCommitIndex {
		rows, err := s.queryCommitsRange(ctx, conn, ListCommitsRangeParams{
			TenantID:  tenantID,
			SessionID: sessionID,
			Range: CommitRange{
				AfterCommitIndex: after,
				UpToCommitIndex:  &upToCommitIndex,
				CommitTypes:      commitTypes,
			},
			GroupLimit: s.defaultPageSize,
		})
		if err != nil {
			return wrapStoreErr(ctx, err, scanErrMsg)
		}
		if len(rows) == 0 {
			return nil
		}
		for _, row := range rows {
			rec, decErr := decodeCommitRow(row)
			if decErr != nil {
				return decErr
			}
			done, visitErr := visit(rec)
			if visitErr != nil {
				return visitErr
			}
			if done {
				return nil
			}
		}
		if countDistinctCommitGroups(rows) < int(s.defaultPageSize) {
			return nil
		}
		nextAfter := rows[len(rows)-1].CommitIndex
		if nextAfter <= after {
			return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "commit scan did not advance")
		}
		after = nextAfter
	}
	return nil
}

// rejectExistingToolInstanceIDs rejects any ordinary new Snapshot.PendingTools or standalone
// Work.CompletedTool whose InstanceID already exists in this session's prior Work.CompletedTool
// or Snapshot.PendingTools commits (including settled or terminal-cleared calls). Matching uses
// InstanceID only, never CallID.
func (s *Store) rejectExistingToolInstanceIDs(
	ctx context.Context,
	conn raw.DBTX,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	instanceIDs []string,
) error {
	if len(instanceIDs) == 0 {
		return nil
	}
	exists, err := s.q.HasToolInstanceIDs(ctx, conn, sqlcgen.HasToolInstanceIDsParams{
		TenantID:       tenantID,
		AgentSessionID: sessionID.UUID(),
		InstanceIds:    instanceIDs,
	})
	if err != nil {
		return wrapStoreErr(ctx, err, "failed to check tool instance history")
	}
	if exists {
		return apperr.Wrap(
			domain.ErrPendingStateConflict,
			apperr.KindConflict,
			public.CodeClockConflict,
			"tool instance_id already exists in session history",
		)
	}
	return nil
}

// collectRevertCompletedEvidence scans truncated commit groups in (targetCommitIndex, headCommitIndex]
// for exact-instance Work.CompletedTool records matching survivingPending, stopping once all pending
// instances are matched or the range is exhausted.
func (s *Store) collectRevertCompletedEvidence(
	ctx context.Context,
	conn raw.DBTX,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	targetCommitIndex int64,
	headCommitIndex int64,
	survivingPending []domain.PendingToolCall,
) (map[string]domain.CompletedToolPayload, error) {
	pendingByID := make(map[string]domain.PendingToolCall, len(survivingPending))
	for _, call := range survivingPending {
		pendingByID[call.InstanceID] = call
	}
	matched := make(map[string]domain.CompletedToolPayload, len(pendingByID))
	err := s.scanCommitGroupsByTypes(
		ctx,
		conn,
		tenantID,
		sessionID,
		targetCommitIndex,
		headCommitIndex,
		[]domain.CommitType{domain.CommitTypeWorkCompletedTool},
		"failed to inspect completed tools before revert",
		func(rec domain.CommitRecord) (bool, error) {
			completed, ok := rec.Payload.(domain.CompletedToolPayload)
			if !ok {
				return false, nil
			}
			id := completed.Call.InstanceID
			if _, already := matched[id]; already {
				return false, nil
			}
			pendingCall, exists := pendingByID[id]
			if !exists || !domain.ToolCallMatchesPending(completed.Call, pendingCall) {
				return false, nil
			}
			matched[id] = completed
			return len(matched) == len(pendingByID), nil
		},
	)
	if err != nil {
		return nil, err
	}
	return matched, nil
}

func buildRevertPendingSettlement(
	survivingPending []domain.PendingToolCall,
	completedEvidence map[string]domain.CompletedToolPayload,
) []CommitInput {
	if len(survivingPending) == 0 {
		return nil
	}
	out := make([]CommitInput, 0, len(survivingPending)+1)
	for _, call := range survivingPending {
		if completed, ok := completedEvidence[call.InstanceID]; ok {
			out = append(out, CommitInput{Payload: completed})
			continue
		}
		out = append(out, CommitInput{
			Payload: domain.CompletedToolPayload{
				Call: call.ToolCall(),
				Result: domain.ToolResult{
					Output:  jsontext.Value(`"Interrupted: session history reverted"`),
					IsError: true,
				},
				SettlementKind: domain.SettlementCancelled,
			},
		})
	}
	out = append(out, CommitInput{
		Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{}},
	})
	return out
}

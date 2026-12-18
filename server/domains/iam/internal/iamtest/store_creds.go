package iamtest

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var (
	_ ports.SessionRepository    = (*SessionRepo)(nil)
	_ ports.TeamAPIKeyRepository = (*TeamAPIKeyRepo)(nil)
	_ ports.PATRepository        = (*PATRepo)(nil)
)

// SessionRepo is a thread-safe in-memory SessionRepository.
type SessionRepo struct {
	mu          sync.Mutex
	byID        map[uuid.UUID]public.Session
	digests     map[uuid.UUID][]byte
	resolved    map[[32]byte]ports.ResolvedUserCredential
	resolveHits int
	revokeCalls int
}

// TeamAPIKeyRepo is a thread-safe in-memory TeamAPIKeyRepository.
type TeamAPIKeyRepo struct {
	mu       sync.Mutex
	keys     []public.TeamAPIKey
	digests  map[uuid.UUID][]byte
	resolved map[[32]byte]ports.ResolvedTeamAPIKey
}

// PATRepo is a thread-safe in-memory PATRepository.
type PATRepo struct {
	mu          sync.Mutex
	list        []public.PersonalAccessToken
	digests     map[uuid.UUID][]byte
	resolved    map[[32]byte]ports.ResolvedUserCredential
	resolveHits int
}

// NewSessionRepo constructs an initialized SessionRepo.
func NewSessionRepo() *SessionRepo {
	return &SessionRepo{
		byID:     make(map[uuid.UUID]public.Session),
		digests:  make(map[uuid.UUID][]byte),
		resolved: make(map[[32]byte]ports.ResolvedUserCredential),
	}
}

// NewTeamAPIKeyRepo constructs an initialized TeamAPIKeyRepo.
func NewTeamAPIKeyRepo() *TeamAPIKeyRepo {
	return &TeamAPIKeyRepo{
		digests:  make(map[uuid.UUID][]byte),
		resolved: make(map[[32]byte]ports.ResolvedTeamAPIKey),
	}
}

// NewPATRepo constructs an initialized PATRepo.
func NewPATRepo() *PATRepo {
	return &PATRepo{
		digests:  make(map[uuid.UUID][]byte),
		resolved: make(map[[32]byte]ports.ResolvedUserCredential),
	}
}

func (r *SessionRepo) Seed(sessions ...public.Session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range sessions {
		r.byID[s.ID] = s
	}
}

func (r *SessionRepo) SeedResolved(digest [32]byte, cred ports.ResolvedUserCredential) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resolved[digest] = cred
}

func (r *SessionRepo) ResolveHits() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.resolveHits
}

func (r *SessionRepo) RevokeCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.revokeCalls
}

func (r *SessionRepo) CreateSession(_ context.Context, _ db.GlobalExec, session public.Session, digest []byte) (public.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byID[session.ID] = session
	r.digests[session.ID] = append([]byte(nil), digest...)
	return session, nil
}

func (r *SessionRepo) ResolveSession(_ context.Context, _ db.GlobalReader, digest []byte) (ports.ResolvedUserCredential, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resolveHits++
	if v, ok := r.resolved[[32]byte(digest)]; ok {
		return v, nil
	}
	return ports.ResolvedUserCredential{}, apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, errMsgNotFound)
}

func (r *SessionRepo) ResolveSessionWithTeam(ctx context.Context, _ db.Reader, _ public.TeamID, digest []byte) (ports.ResolvedUserCredential, error) {
	return r.ResolveSession(ctx, nil, digest)
}

func (r *SessionRepo) GetSessionByID(_ context.Context, _ db.GlobalReader, userID public.UserID, id uuid.UUID) (public.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.byID[id]
	if !ok || s.UserID != userID {
		return public.Session{}, apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, errMsgNotFound)
	}
	return s, nil
}

func (r *SessionRepo) ListSessions(_ context.Context, _ db.GlobalReader, f ports.ListSessionsFilter) ([]public.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []public.Session
	for _, s := range r.byID {
		if s.UserID == f.UserID && s.RevokedAt == nil && s.ExpiresAt.After(f.At) {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b public.Session) int {
		c := compareTimeUUID(a.CreatedAt, a.ID, b.CreatedAt, b.ID)
		if f.Backward {
			return c
		}
		return -c
	})
	if f.CursorTs != nil && f.CursorID != nil {
		curTs, curID := *f.CursorTs, *f.CursorID
		filtered := out[:0]
		for _, s := range out {
			c := compareTimeUUID(s.CreatedAt, s.ID, curTs, curID)
			if (f.Backward && c > 0) || (!f.Backward && c < 0) {
				filtered = append(filtered, s)
			}
		}
		out = filtered
	}
	if f.Limit > 0 && len(out) > int(f.Limit) {
		out = out[:f.Limit]
	}
	return out, nil
}

func (r *SessionRepo) RevokeSession(_ context.Context, _ db.GlobalExec, userID public.UserID, id uuid.UUID, at time.Time) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.revokeCalls++
	if s, ok := r.byID[id]; ok && s.UserID == userID {
		s.RevokedAt = &at
		r.byID[id] = s
		return append([]byte(nil), r.digests[id]...), nil
	}
	return nil, nil
}

func (r *SessionRepo) RevokeOtherSessions(_ context.Context, _ db.GlobalExec, userID public.UserID, keepID uuid.UUID, at time.Time) ([][]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.revokeCalls++
	var revoked [][]byte
	for id, s := range r.byID {
		if s.UserID == userID && id != keepID && s.RevokedAt == nil {
			s.RevokedAt = &at
			r.byID[id] = s
			if d := r.digests[id]; len(d) > 0 {
				revoked = append(revoked, append([]byte(nil), d...))
			}
		}
	}
	return revoked, nil
}

func (r *SessionRepo) TouchSession(context.Context, db.GlobalExec, public.UserID, uuid.UUID, time.Time, time.Time) (bool, error) {
	return false, nil
}

func (r *SessionRepo) LockCustomerSession(_ context.Context, _ db.GlobalTx, id uuid.UUID) (public.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.byID[id]
	if !ok {
		return public.Session{}, apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, errMsgNotFound)
	}
	return s, nil
}

func (r *SessionRepo) VerifySessionStepUp(_ context.Context, _ db.GlobalTx, id uuid.UUID, aal string, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.byID[id]; ok {
		s.AAL = aal
		s.StepUpVerifiedAt = &at
		r.byID[id] = s
	}
	return nil
}

func (r *SessionRepo) ClearOtherSessionsStepUp(_ context.Context, _ db.GlobalTx, userID public.UserID, keepID uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, s := range r.byID {
		if s.UserID == userID && id != keepID && s.RevokedAt == nil && s.StepUpVerifiedAt != nil {
			s.StepUpVerifiedAt = nil
			r.byID[id] = s
		}
	}
	return nil
}

func (r *SessionRepo) RotateSessionDigest(_ context.Context, _ db.GlobalTx, id uuid.UUID, digest []byte) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	prev := append([]byte(nil), r.digests[id]...)
	r.digests[id] = append([]byte(nil), digest...)
	return prev, nil
}

func (r *TeamAPIKeyRepo) GetTeamAPIKeyByHash(_ context.Context, _ db.GlobalReader, digest []byte) (public.TeamAPIKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, k := range r.keys {
		if [32]byte(r.digests[k.ID]) == [32]byte(digest) {
			return k, nil
		}
	}
	return public.TeamAPIKey{}, apperr.New(apperr.KindNotFound, public.CodeKeyNotFound, errMsgNotFound)
}

func (r *TeamAPIKeyRepo) ResolveTeamAPIKey(_ context.Context, _ db.Reader, _ public.TeamID, digest []byte) (ports.ResolvedTeamAPIKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if v, ok := r.resolved[[32]byte(digest)]; ok {
		return v, nil
	}
	return ports.ResolvedTeamAPIKey{}, apperr.New(apperr.KindNotFound, public.CodeKeyNotFound, errMsgNotFound)
}

func (r *TeamAPIKeyRepo) ListTeamAPIKeys(_ context.Context, _ db.Reader, filter ports.ListTeamAPIKeysFilter) ([]public.TeamAPIKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []public.TeamAPIKey
	for _, k := range r.keys {
		if k.TeamID != filter.TeamID {
			continue
		}
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b public.TeamAPIKey) int {
		c := compareTimeUUID(a.CreatedAt, a.ID, b.CreatedAt, b.ID)
		if filter.Backward {
			return c
		}
		return -c
	})
	if filter.CursorTs != nil && filter.CursorID != nil {
		curTs, curID := *filter.CursorTs, *filter.CursorID
		filtered := out[:0]
		for _, k := range out {
			c := compareTimeUUID(k.CreatedAt, k.ID, curTs, curID)
			if (filter.Backward && c > 0) || (!filter.Backward && c < 0) {
				filtered = append(filtered, k)
			}
		}
		out = filtered
	}
	if filter.Limit > 0 && int32Len(len(out)) > filter.Limit {
		out = out[:filter.Limit]
	}
	return out, nil
}

func (r *TeamAPIKeyRepo) CreateTeamAPIKey(_ context.Context, _ db.Tx, key public.TeamAPIKey, digest []byte) (public.TeamAPIKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.keys = append(r.keys, key)
	r.digests[key.ID] = append([]byte(nil), digest...)
	return key, nil
}

func (r *TeamAPIKeyRepo) GetTeamAPIKeyForUpdate(_ context.Context, _ db.Tx, teamID public.TeamID, id uuid.UUID) (public.TeamAPIKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, k := range r.keys {
		if k.TeamID == teamID && k.ID == id {
			return k, nil
		}
	}
	return public.TeamAPIKey{}, apperr.New(apperr.KindNotFound, public.CodeKeyNotFound, errMsgNotFound)
}

func (r *TeamAPIKeyRepo) RotateTeamAPIKey(_ context.Context, _ db.Tx, teamID public.TeamID, id uuid.UUID, _ public.UserID, rot ports.CredentialRotation) (public.TeamAPIKey, []byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, k := range r.keys {
		if k.TeamID == teamID && k.ID == id {
			prev := append([]byte(nil), r.digests[id]...)
			k.ID = rot.NewID
			k.KeyPrefix = rot.Prefix
			k.CreatedAt = rot.At
			r.keys[i] = k
			r.digests[rot.NewID] = append([]byte(nil), rot.TokenSHA256...)
			return k, prev, nil
		}
	}
	return public.TeamAPIKey{}, nil, apperr.New(apperr.KindNotFound, public.CodeKeyNotFound, errMsgNotFound)
}

func (r *TeamAPIKeyRepo) RevokeTeamAPIKey(_ context.Context, _ db.Tx, teamID public.TeamID, id uuid.UUID, at time.Time) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, k := range r.keys {
		if k.TeamID == teamID && k.ID == id {
			k.RevokedAt = &at
			r.keys[i] = k
			return append([]byte(nil), r.digests[id]...), nil
		}
	}
	return nil, apperr.New(apperr.KindNotFound, public.CodeKeyNotFound, errMsgNotFound)
}

func (r *TeamAPIKeyRepo) RevokeAllTeamAPIKeys(_ context.Context, _ db.Tx, teamID public.TeamID, at time.Time) ([][]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var revoked [][]byte
	for i, k := range r.keys {
		if k.TeamID == teamID && k.RevokedAt == nil {
			k.RevokedAt = &at
			r.keys[i] = k
			if digest := r.digests[k.ID]; len(digest) > 0 {
				revoked = append(revoked, append([]byte(nil), digest...))
			}
		}
	}
	return revoked, nil
}

func (r *TeamAPIKeyRepo) TouchTeamAPIKey(context.Context, db.Tx, public.TeamID, uuid.UUID, time.Time, time.Time) (bool, error) {
	return false, nil
}

func (r *PATRepo) Seed(pats ...public.PersonalAccessToken) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.list = append(r.list, pats...)
}

func (r *PATRepo) SeedResolved(digest [32]byte, cred ports.ResolvedUserCredential) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resolved[digest] = cred
}

func (r *PATRepo) ResolveHits() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.resolveHits
}

func (r *PATRepo) ResolvePAT(_ context.Context, _ db.GlobalReader, digest []byte) (ports.ResolvedUserCredential, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resolveHits++
	if v, ok := r.resolved[[32]byte(digest)]; ok {
		return v, nil
	}
	return ports.ResolvedUserCredential{}, apperr.New(apperr.KindNotFound, public.CodeKeyNotFound, errMsgNotFound)
}

func (r *PATRepo) ResolvePATWithTeam(ctx context.Context, _ db.Reader, _ public.TeamID, digest []byte) (ports.ResolvedUserCredential, error) {
	return r.ResolvePAT(ctx, nil, digest)
}

func (r *PATRepo) ListPATs(_ context.Context, _ db.GlobalReader, filter ports.ListPATsFilter) ([]public.PersonalAccessToken, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := slices.Clone(r.list)
	slices.SortFunc(out, func(a, b public.PersonalAccessToken) int {
		c := compareTimeUUID(a.CreatedAt, a.ID, b.CreatedAt, b.ID)
		if filter.Backward {
			return c
		}
		return -c
	})
	if filter.CursorTs != nil && filter.CursorID != nil {
		curTs, curID := *filter.CursorTs, *filter.CursorID
		filtered := out[:0]
		for _, p := range out {
			c := compareTimeUUID(p.CreatedAt, p.ID, curTs, curID)
			if (filter.Backward && c > 0) || (!filter.Backward && c < 0) {
				filtered = append(filtered, p)
			}
		}
		out = filtered
	}
	if filter.Limit > 0 && int32Len(len(out)) > filter.Limit {
		out = out[:filter.Limit]
	}
	return out, nil
}

func compareTimeUUID(tsA time.Time, idA uuid.UUID, tsB time.Time, idB uuid.UUID) int {
	if c := tsA.UTC().Truncate(time.Microsecond).Compare(tsB.UTC().Truncate(time.Microsecond)); c != 0 {
		return c
	}
	return bytes.Compare(idA[:], idB[:])
}

func (r *PATRepo) CreatePAT(_ context.Context, _ db.GlobalExec, pat public.PersonalAccessToken, digest []byte) (public.PersonalAccessToken, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.list = append(r.list, pat)
	r.digests[pat.ID] = append([]byte(nil), digest...)
	return pat, nil
}

func (r *PATRepo) GetPATForUpdate(_ context.Context, _ db.GlobalTx, userID public.UserID, id uuid.UUID) (public.PersonalAccessToken, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.list {
		if p.UserID == userID && p.ID == id {
			return p, nil
		}
	}
	return public.PersonalAccessToken{}, apperr.New(apperr.KindNotFound, public.CodeKeyNotFound, errMsgNotFound)
}

func (r *PATRepo) RotatePAT(_ context.Context, _ db.GlobalTx, userID public.UserID, id uuid.UUID, rot ports.CredentialRotation) (public.PersonalAccessToken, []byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, p := range r.list {
		if p.UserID == userID && p.ID == id {
			prev := append([]byte(nil), r.digests[id]...)
			p.ID = rot.NewID
			p.TokenPrefix = rot.Prefix
			p.CreatedAt = rot.At
			r.list[i] = p
			r.digests[rot.NewID] = append([]byte(nil), rot.TokenSHA256...)
			return p, prev, nil
		}
	}
	return public.PersonalAccessToken{}, nil, apperr.New(apperr.KindNotFound, public.CodeKeyNotFound, errMsgNotFound)
}

func (r *PATRepo) RevokePAT(_ context.Context, _ db.GlobalExec, userID public.UserID, id uuid.UUID, at time.Time) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, p := range r.list {
		if p.UserID == userID && p.ID == id {
			p.RevokedAt = &at
			r.list[i] = p
			return append([]byte(nil), r.digests[id]...), nil
		}
	}
	return nil, apperr.New(apperr.KindNotFound, public.CodeKeyNotFound, errMsgNotFound)
}

func (r *PATRepo) RevokeAllPATs(_ context.Context, _ db.GlobalExec, userID public.UserID, at time.Time) ([][]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var revoked [][]byte
	for i, p := range r.list {
		if p.UserID == userID && p.RevokedAt == nil {
			p.RevokedAt = &at
			r.list[i] = p
			if digest := r.digests[p.ID]; len(digest) > 0 {
				revoked = append(revoked, append([]byte(nil), digest...))
			}
		}
	}
	return revoked, nil
}

func (r *PATRepo) TouchPAT(context.Context, db.GlobalExec, public.UserID, uuid.UUID, time.Time, time.Time) (bool, error) {
	return false, nil
}

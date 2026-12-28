package terminals

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"slices"
	"strconv"
	"strings"
	"uuid"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// Register records one fresh execution attempt, binding its launch epoch, access revision,
// claim expiry, public metadata, and immutable origin without secrets or payloads.
func (s *Store) Register(ctx context.Context, req RegisterRequest) (Record, error) {
	displayName, createdUs, err := validateRegister(req)
	if err != nil {
		return Record{}, err
	}
	rc, err := s.ready(ctx)
	if err != nil {
		return Record{}, err
	}
	k := s.keysForScope(req.Execution.TenantID, req.Execution.WorkspaceID)
	keys := []string{k.recKey(req.Execution.ID), k.recent, k.due, k.dedupKey(req.Execution.ID)}
	args := encodeRegisterArgs(req, displayName, createdUs)
	return execRecordResult(ctx, rc, registerScript, keys, args)
}

// Claim consumes a registered attempt's single spawn permission while matching its full
// launch binding and expiry against Redis TIME. Missing keys are never created.
func (s *Store) Claim(ctx context.Context, req ClaimRequest) (Record, error) {
	if !validScope(req.TenantID, req.WorkspaceID, req.ExecutionID) ||
		req.CredentialID.IsZero() || req.BootSequence == 0 || req.BootSequence > domain.MaxBootSequence ||
		req.ConnectionEpoch == 0 || req.AccessRevision < 0 {
		return Record{}, ErrInvalidInput
	}
	rc, err := s.ready(ctx)
	if err != nil {
		return Record{}, err
	}
	k := s.keysForScope(req.TenantID, req.WorkspaceID)
	keys := []string{k.recKey(req.ExecutionID)}
	args := []string{
		req.ExecutionID.String(),
		req.TenantID.String(),
		req.WorkspaceID.String(),
		req.CredentialID.String(),
		formatUint64(req.BootSequence),
		formatUint64(req.ConnectionEpoch),
		formatInt64(req.AccessRevision),
	}
	return execRecordResult(ctx, rc, claimScript, keys, args)
}

// Get reads one execution strictly within tenant and workspace scope.
func (s *Store) Get(ctx context.Context, tenantID uuid.UUID, workspaceID public.WorkspaceID, id domain.ExecutionID) (Record, bool, error) {
	if !validScope(tenantID, workspaceID, id) {
		return Record{}, false, ErrInvalidInput
	}
	rc, err := s.ready(ctx)
	if err != nil {
		return Record{}, false, err
	}
	k := s.keysForScope(tenantID, workspaceID)
	fields, err := rc.Do(ctx, rc.B().Hgetall().Key(k.recKey(id)).Build()).AsStrMap()
	if err != nil {
		return Record{}, false, mapRedisErr(err)
	}
	if len(fields) == 0 {
		return Record{}, false, nil
	}
	rec, err := decodeRecord(fields)
	if err != nil {
		return Record{}, false, err
	}
	if rec.TenantID != tenantID || rec.WorkspaceID != workspaceID || rec.ID != id {
		return Record{}, false, ErrCorrupt
	}
	return rec, true, nil
}

// List returns recent executions for one tenant and workspace ordered by (CreatedAt DESC, ID DESC).
// Members are fetched in batches and hydrated via a single pipelined DoMulti per batch without N+1 reads.
func (s *Store) List(ctx context.Context, q ListQuery) (ListPage, error) {
	if q.TenantID == uuid.Nil() || q.WorkspaceID.IsZero() || q.Limit < 0 || q.Limit > MaxListLimit {
		return ListPage{}, ErrInvalidInput
	}
	limit := q.Limit
	if limit == 0 {
		limit = DefaultListLimit
	}
	cursor, err := decodeCursor(q.Cursor)
	if err != nil {
		return ListPage{}, err
	}
	rc, err := s.ready(ctx)
	if err != nil {
		return ListPage{}, err
	}
	k := s.keysForScope(q.TenantID, q.WorkspaceID)
	return s.listPages(ctx, rc, k, q.TenantID, q.WorkspaceID, limit, cursor)
}

func (s *Store) listPages(
	ctx context.Context,
	rc rueidis.Client,
	k scopeKeys,
	tenantID uuid.UUID,
	workspaceID public.WorkspaceID,
	limit int,
	cursor string,
) (ListPage, error) {
	items := make([]Record, 0, limit)
	bound := "+"
	if cursor != "" {
		bound = "(" + cursor
	}
	var lastScanned string
	more := false
	for range maxListScans {
		fetch := limit + 1 - len(items)
		members, err := rc.Do(ctx, rc.B().Zrange().Key(k.recent).Min(bound).Max("-").Bylex().Rev().Limit(0, int64(fetch)).Build()).AsStrSlice()
		if err != nil {
			return ListPage{}, mapRedisErr(err)
		}
		if len(members) == 0 {
			more = false
			break
		}
		recs, err := fetchBatch(ctx, rc, k, tenantID, workspaceID, members)
		if err != nil {
			return ListPage{}, err
		}
		next, full := appendListBatch(&items, &lastScanned, members, recs, limit)
		if full {
			return ListPage{Items: items, NextCursor: next}, nil
		}
		more = len(members) == fetch
		if !more {
			break
		}
		bound = "(" + lastScanned
	}
	if more && lastScanned != "" {
		return ListPage{Items: items, NextCursor: lastScanned}, nil
	}
	return ListPage{Items: items}, nil
}

func appendListBatch(items *[]Record, lastScanned *string, members []string, recs []*Record, limit int) (string, bool) {
	for i, rec := range recs {
		*lastScanned = members[i]
		if rec == nil {
			continue
		}
		if len(*items) == limit {
			last := (*items)[limit-1].Execution
			return encodeCursor(last.CreatedAt.UTC().UnixMicro(), last.ID), true
		}
		*items = append(*items, *rec)
	}
	return "", false
}

func fetchBatch(
	ctx context.Context,
	rc rueidis.Client,
	k scopeKeys,
	tenantID uuid.UUID,
	workspaceID public.WorkspaceID,
	members []string,
) ([]*Record, error) {
	cmds := make(rueidis.Commands, 0, len(members))
	for _, member := range members {
		_, idStr, ok := strings.Cut(member, ":")
		id, err := domain.ParseExecutionID(idStr)
		if !ok || err != nil {
			return nil, ErrCorrupt
		}
		cmds = append(cmds, rc.B().Hgetall().Key(k.recKey(id)).Build())
	}
	replies := rc.DoMulti(ctx, cmds...)
	if len(replies) != len(cmds) {
		return nil, ErrUnavailable
	}
	out := make([]*Record, len(replies))
	for i, reply := range replies {
		fields, err := reply.AsStrMap()
		if err != nil {
			return nil, mapRedisErr(err)
		}
		if len(fields) == 0 {
			continue
		}
		rec, err := decodeRecord(fields)
		if err != nil {
			return nil, err
		}
		if rec.TenantID != tenantID || rec.WorkspaceID != workspaceID {
			return nil, ErrCorrupt
		}
		out[i] = &rec
	}
	return out, nil
}

// Renew confirms startup and extends liveness deadlines for live IDs belonging to the original
// credential and boot at a non-decreasing authenticated epoch. Missing IDs are never created.
func (s *Store) Renew(ctx context.Context, req RenewRequest) (RenewResult, error) {
	if req.TenantID == uuid.Nil() || req.WorkspaceID.IsZero() || req.CredentialID.IsZero() ||
		req.BootSequence == 0 || req.BootSequence > domain.MaxBootSequence || req.ConnectionEpoch == 0 ||
		len(req.LiveIDs) > MaxLiveBatch {
		return RenewResult{}, ErrInvalidInput
	}
	unique, err := uniqueExecutionIDs(req.LiveIDs)
	if err != nil {
		return RenewResult{}, err
	}
	rc, err := s.ready(ctx)
	if err != nil {
		return RenewResult{}, err
	}
	if len(unique) == 0 {
		return RenewResult{}, nil
	}
	k := s.keysForScope(req.TenantID, req.WorkspaceID)
	var out RenewResult
	for chunk := range slices.Chunk(unique, renewBatchSize) {
		part, execErr := renewChunk(ctx, rc, k, req, chunk)
		if execErr != nil {
			return RenewResult{}, execErr
		}
		out.Renewed = append(out.Renewed, part.Renewed...)
		out.Missed = append(out.Missed, part.Missed...)
		out.RenewedTools = append(out.RenewedTools, part.RenewedTools...)
	}
	return out, nil
}

func uniqueExecutionIDs(ids []domain.ExecutionID) ([]domain.ExecutionID, error) {
	seen := make(map[domain.ExecutionID]struct{}, len(ids))
	out := make([]domain.ExecutionID, 0, len(ids))
	for _, id := range ids {
		if id.IsZero() {
			return nil, ErrInvalidInput
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

func renewChunk(ctx context.Context, rc rueidis.Client, k scopeKeys, req RenewRequest, ids []domain.ExecutionID) (RenewResult, error) {
	keys := make([]string, 1, 1+len(ids)*3)
	keys[0] = k.due
	args := make([]string, 7, 7+len(ids))
	args[0] = req.TenantID.String()
	args[1] = req.WorkspaceID.String()
	args[2] = req.CredentialID.String()
	args[3] = formatUint64(req.BootSequence)
	args[4] = formatUint64(req.ConnectionEpoch)
	args[5] = strconv.FormatInt(livenessMs, 10)
	args[6] = strconv.FormatInt(dedupMs, 10)
	for _, id := range ids {
		keys = append(keys, k.recKey(id), k.stopKey(id), k.dedupKey(id))
		args = append(args, id.String())
	}
	msg, err := renewScript.Exec(ctx, rc, keys, args).ToMessage()
	if err != nil {
		return RenewResult{}, mapRedisErr(err)
	}
	pair, err := msg.ToArray()
	if err != nil || len(pair) != 3 {
		return RenewResult{}, ErrCorrupt
	}
	renewed, err := decodeIDSlice(pair[0])
	if err != nil {
		return RenewResult{}, err
	}
	missed, err := decodeIDSlice(pair[1])
	if err != nil {
		return RenewResult{}, err
	}
	tools, err := decodeRenewedTools(pair[2])
	if err != nil {
		return RenewResult{}, err
	}
	return RenewResult{Renewed: renewed, Missed: missed, RenewedTools: tools}, nil
}

func decodeRenewedTools(msg rueidis.RedisMessage) ([]RenewedTool, error) {
	raw, err := msg.AsStrSlice()
	if err != nil || len(raw)%2 != 0 {
		return nil, ErrCorrupt
	}
	var zero [sha256.Size]byte
	out := make([]RenewedTool, 0, len(raw)/2)
	for i := 0; i < len(raw); i += 2 {
		id, parseErr := domain.ParseExecutionID(raw[i])
		if parseErr != nil {
			return nil, ErrCorrupt
		}
		hash, hashErr := decodeToolProofHash(raw[i+1])
		if hashErr != nil || hash == zero {
			return nil, ErrCorrupt
		}
		out = append(out, RenewedTool{ExecutionID: id, ProofHash: hash})
	}
	return out, nil
}

func decodeIDSlice(msg rueidis.RedisMessage) ([]domain.ExecutionID, error) {
	raw, err := msg.AsStrSlice()
	if err != nil {
		return nil, ErrCorrupt
	}
	out := make([]domain.ExecutionID, len(raw))
	for i, s := range raw {
		id, parseErr := domain.ParseExecutionID(s)
		if parseErr != nil {
			return nil, ErrCorrupt
		}
		out[i] = id
	}
	return out, nil
}

// Finish writes the first confirmed outcome (including out-of-order exits arriving after Claim)
// and queues one stable notification. On a retained loss, a late matching outcome corrects the
// stored result without extending retention or publishing a second notification.
func (s *Store) Finish(ctx context.Context, req FinishRequest) (FinishResult, error) {
	if !validScope(req.TenantID, req.WorkspaceID, req.ExecutionID) ||
		req.CredentialID.IsZero() || req.BootSequence == 0 || req.BootSequence > domain.MaxBootSequence ||
		req.Result.Result == domain.ResultLost || domain.ValidateResult(req.Result) != nil {
		return FinishResult{}, ErrInvalidInput
	}
	if !req.Result.FinishedAt.IsZero() && req.Result.FinishedAt.UTC().UnixMicro() < 0 {
		return FinishResult{}, ErrInvalidInput
	}
	if !req.Result.LostAt.IsZero() {
		return FinishResult{}, ErrInvalidInput
	}
	resultJSON, err := encodeResultTemplate(req.Result, "finished_at_us", req.Result.FinishedAt.IsZero())
	if err != nil {
		return FinishResult{}, err
	}
	rc, err := s.ready(ctx)
	if err != nil {
		return FinishResult{}, err
	}
	k := s.keysForScope(req.TenantID, req.WorkspaceID)
	canUnclaimed := "0"
	if req.Result.Result == domain.ResultStartFailed || req.Result.Result == domain.ResultCanceled {
		canUnclaimed = "1"
	}
	keys := []string{
		k.recKey(req.ExecutionID),
		k.stopKey(req.ExecutionID),
		k.due,
		k.reap,
		k.notifyKey(req.ExecutionID),
		k.pending,
		k.dedupKey(req.ExecutionID),
	}
	args := []string{
		req.ExecutionID.String(),
		req.TenantID.String(),
		req.WorkspaceID.String(),
		req.CredentialID.String(),
		formatUint64(req.BootSequence),
		req.EventID,
		resultJSON,
		uuid.NewV7().String(),
		canUnclaimed,
		strconv.FormatInt(retentionMs, 10),
		strconv.FormatInt(dedupMs, 10),
		strconv.FormatBool(req.OnlyUnclaimed),
	}
	return decodeFinishResult(ctx, rc, keys, args, req)
}

func execRecordEvent(ctx context.Context, rc rueidis.Client, script *rueidis.Lua, keys, args []string) (int64, Record, *PendingNotification, error) {
	msg, err := script.Exec(ctx, rc, keys, args).ToMessage()
	if err != nil {
		return 0, Record{}, nil, mapRedisErr(err)
	}
	if msg.IsInt64() {
		code, codeReadErr := msg.ToInt64()
		if codeReadErr != nil {
			return 0, Record{}, nil, ErrCorrupt
		}
		return 0, Record{}, nil, codeErr(code)
	}
	parts, err := msg.ToArray()
	if err != nil || (len(parts) != 2 && len(parts) != 3) {
		return 0, Record{}, nil, ErrCorrupt
	}
	code, err := parts[0].ToInt64()
	if err != nil {
		return 0, Record{}, nil, ErrCorrupt
	}
	rec, err := decodeHashMessage(parts[1])
	if err != nil {
		return 0, Record{}, nil, err
	}
	var notif *PendingNotification
	if len(parts) == 3 {
		parsed, notifErr := decodeNotifMessage(parts[2])
		if notifErr != nil {
			return 0, Record{}, nil, notifErr
		}
		notif = &parsed
	}
	return code, rec, notif, nil
}

func decodeFinishResult(ctx context.Context, rc rueidis.Client, keys, args []string, req FinishRequest) (FinishResult, error) {
	code, rec, notif, err := execRecordEvent(ctx, rc, finishScript, keys, args)
	if err != nil {
		return FinishResult{}, err
	}
	out := FinishResult{Record: rec}
	switch code {
	case 1:
		if notif == nil {
			return FinishResult{}, ErrCorrupt
		}
		out.Outcome, out.Notification = FinishRecorded, notif
	case 2:
		if !sameConfirmedOutcome(rec.Execution, req.EventID, req.Result) {
			out.Outcome = FinishAlreadyFinished
		} else {
			out.Outcome = FinishDuplicate
		}
	case 3:
		out.Outcome = FinishAlreadyFinished
	case 4:
		out.Outcome = FinishCorrectedLoss
	default:
		return FinishResult{}, ErrCorrupt
	}
	return out, nil
}

// Stop consumes StopID at most once. An unclaimed attempt is canceled and blocked from Claim;
// a dispatched or running attempt loses tool permission immediately while remaining non-terminal.
func (s *Store) Stop(ctx context.Context, req StopRequest) (StopResult, error) {
	if !validScope(req.TenantID, req.WorkspaceID, req.ExecutionID) || !validStopID(req.StopID) {
		return StopResult{}, ErrInvalidInput
	}
	cancelJSON, err := encodeResultTemplate(domain.ExecutionResult{Result: domain.ResultCanceled}, "finished_at_us", true)
	if err != nil {
		return StopResult{}, err
	}
	rc, err := s.ready(ctx)
	if err != nil {
		return StopResult{}, err
	}
	k := s.keysForScope(req.TenantID, req.WorkspaceID)
	keys := []string{
		k.recKey(req.ExecutionID),
		k.stopKey(req.ExecutionID),
		k.due,
		k.reap,
		k.notifyKey(req.ExecutionID),
		k.pending,
		k.dedupKey(req.ExecutionID),
	}
	args := []string{
		req.ExecutionID.String(),
		req.TenantID.String(),
		req.WorkspaceID.String(),
		req.StopID,
		cancelJSON,
		uuid.NewV7().String(),
		strconv.FormatInt(retentionMs, 10),
		strconv.FormatInt(dedupMs, 10),
		strconv.Itoa(maxStopIDs),
	}
	return decodeStopResult(ctx, rc, keys, args)
}

func decodeStopResult(ctx context.Context, rc rueidis.Client, keys, args []string) (StopResult, error) {
	code, rec, notif, err := execRecordEvent(ctx, rc, stopScript, keys, args)
	if err != nil {
		return StopResult{}, err
	}
	out := StopResult{Record: rec}
	switch code {
	case 1:
		if notif == nil {
			return StopResult{}, ErrCorrupt
		}
		out.Outcome, out.Notification = StopCanceled, notif
	case 2:
		out.Outcome = StopDuplicate
	case 3:
		out.Outcome = StopAlreadyTerminal
	case 4:
		out.Outcome, out.ShouldSend = StopDispatched, true
	default:
		return StopResult{}, ErrCorrupt
	}
	return out, nil
}

// Due claims up to limit ready unacknowledged notifications from bucket for PG publication.
func (s *Store) Due(ctx context.Context, bucket, limit int) ([]PendingNotification, error) {
	limit, err := validBucketLimit(bucket, limit, DefaultSweepLimit, MaxSweepLimit)
	if err != nil {
		return nil, err
	}
	rc, err := s.ready(ctx)
	if err != nil {
		return nil, err
	}
	k := s.keysForBucket(bucket)
	args := []string{k.bucketPrefix, strconv.Itoa(limit), strconv.FormatInt(notifyLeaseMs, 10)}
	msg, err := dueScript.Exec(ctx, rc, []string{k.pending}, args).ToMessage()
	if err != nil {
		return nil, mapRedisErr(err)
	}
	return decodeNotifList(msg)
}

// Sweep executes one bounded watchdog pass on bucket using Redis TIME: reap expired recent entries,
// mark overdue active attempts lost with stable event IDs, and claim ready pending notifications.
func (s *Store) Sweep(ctx context.Context, bucket, limit int) (SweepResult, error) {
	limit, err := validBucketLimit(bucket, limit, DefaultSweepLimit, MaxSweepLimit)
	if err != nil {
		return SweepResult{}, err
	}
	lostPayload, err := json.Marshal(struct {
		Result   domain.Result `json:"result"`
		LostAtUs string        `json:"lost_at_us"`
	}{Result: domain.ResultLost, LostAtUs: "__LOST_AT_US__"})
	if err != nil {
		return SweepResult{}, ErrUnavailable
	}
	// Substitute numeric placeholder so lost_at_us encodes as a JSON integer.
	lostTemplate := strings.Replace(string(lostPayload), `"__LOST_AT_US__"`, "__LOST_AT_US__", 1)
	rc, err := s.ready(ctx)
	if err != nil {
		return SweepResult{}, err
	}
	k := s.keysForBucket(bucket)
	args := make([]string, 6, 6+limit)
	args[0] = k.bucketPrefix
	args[1] = strconv.Itoa(limit)
	args[2] = strconv.FormatInt(retentionMs, 10)
	args[3] = strconv.FormatInt(dedupMs, 10)
	args[4] = strconv.FormatInt(notifyLeaseMs, 10)
	args[5] = lostTemplate
	for range limit {
		args = append(args, uuid.NewV7().String())
	}
	msg, err := sweepScript.Exec(ctx, rc, []string{k.due, k.pending, k.reap}, args).ToMessage()
	if err != nil {
		return SweepResult{}, mapRedisErr(err)
	}
	return decodeSweepResult(msg)
}

func decodeSweepResult(msg rueidis.RedisMessage) (SweepResult, error) {
	parts, err := msg.ToArray()
	if err != nil || len(parts) != 4 {
		return SweepResult{}, ErrCorrupt
	}
	lost, err := decodeNotifList(parts[0])
	if err != nil {
		return SweepResult{}, err
	}
	notifs, err := decodeNotifList(parts[1])
	if err != nil {
		return SweepResult{}, err
	}
	reaped, err := parts[2].ToInt64()
	if err != nil {
		return SweepResult{}, ErrCorrupt
	}
	orphans, err := parts[3].ToInt64()
	if err != nil {
		return SweepResult{}, ErrCorrupt
	}
	return SweepResult{Lost: lost, Notifications: notifs, Reaped: int(reaped), Orphans: int(orphans)}, nil
}

// Ack removes the pending notification only when its stable event ID matches.
// Calling Ack again after confirmation or metadata expiry is a safe no-op.
func (s *Store) Ack(ctx context.Context, tenantID uuid.UUID, workspaceID public.WorkspaceID, id domain.ExecutionID, eventID uuid.UUID) (bool, error) {
	if !validScope(tenantID, workspaceID, id) || eventID == uuid.Nil() {
		return false, ErrInvalidInput
	}
	rc, err := s.ready(ctx)
	if err != nil {
		return false, err
	}
	k := s.keysForScope(tenantID, workspaceID)
	keys := []string{k.notifyKey(id), k.pending, k.recKey(id)}
	n, err := ackScript.Exec(ctx, rc, keys, []string{eventID.String()}).AsInt64()
	if err != nil {
		return false, mapRedisErr(err)
	}
	if n < 0 {
		return false, codeErr(n)
	}
	return n == 1, nil
}

func execRecordResult(ctx context.Context, rc rueidis.Client, script *rueidis.Lua, keys, args []string) (Record, error) {
	msg, err := script.Exec(ctx, rc, keys, args).ToMessage()
	if err != nil {
		return Record{}, mapRedisErr(err)
	}
	if msg.IsInt64() {
		code, codeReadErr := msg.ToInt64()
		if codeReadErr != nil {
			return Record{}, ErrCorrupt
		}
		return Record{}, codeErr(code)
	}
	parts, err := msg.ToArray()
	if err != nil || len(parts) != 2 {
		return Record{}, ErrCorrupt
	}
	return decodeHashMessage(parts[1])
}

func decodeHashMessage(msg rueidis.RedisMessage) (Record, error) {
	fields, err := msg.AsStrMap()
	if err != nil {
		return Record{}, ErrCorrupt
	}
	return decodeRecord(fields)
}

func decodeNotifMessage(msg rueidis.RedisMessage) (PendingNotification, error) {
	fields, err := msg.AsStrSlice()
	if err != nil {
		return PendingNotification{}, ErrCorrupt
	}
	return decodeNotification(fields)
}

func decodeNotifList(msg rueidis.RedisMessage) ([]PendingNotification, error) {
	items, err := msg.ToArray()
	if err != nil {
		return nil, ErrCorrupt
	}
	out := make([]PendingNotification, len(items))
	for i, item := range items {
		notif, parseErr := decodeNotifMessage(item)
		if parseErr != nil {
			return nil, parseErr
		}
		out[i] = notif
	}
	return out, nil
}

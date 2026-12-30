package store

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strconv"
	"strings"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// Do not follow a joined stream to an unrelated turn's eventual failure.
var controlDelivery = rueidis.NewLuaScript(priorAdmission + `
if conflict or not previous then return {} end
if consumed then return {"consumed", redis.call("HGET", receipt, "code") or ""} end
return {"queued", ""}
`)

// ControlRecord keeps private retry identity out of the public projection.
type ControlRecord struct {
	Result    op.ControlReceipt
	TurnClock int64
	Digest    string
}

// ControlIntent uses exactly the same digest as Redis admission.
func (c TurnControl) ControlIntent() string {
	_, digest := c.identity()
	return digest
}

func (s *Store) ControlRecord(ctx context.Context, r db.Reader, key TurnKey, id uuid.UUID) (*ControlRecord, bool, error) {
	row, err := s.q.GetControlReceipt(ctx, raw.UnwrapReader(r), sqlcgen.GetControlReceiptParams{
		TenantID: key.TenantID, AgentSessionID: key.SessionID.UUID(), CommandID: id,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	record := &ControlRecord{TurnClock: row.TurnClock, Digest: string(row.IntentDigest)}
	if err = json.Unmarshal(row.Result, &record.Result); err != nil {
		return nil, false, err
	}
	record.Result.CommandID, record.Result.Kind, record.Result.RevertClock = id.String(), row.Kind, &row.RevertClock
	return record, true, nil
}

// ReserveControl grants dispatch to the inserter only. Losing a response,
// expiring a queue entry or deleting history never grants dispatch again.
func (s *Store) ReserveControl(ctx context.Context, tx db.Tx, key TurnKey, record ControlRecord) (bool, error) {
	result := record.Result
	id, err := uuid.Parse(result.CommandID)
	if err != nil {
		return false, err
	}
	data, err := json.Marshal(result)
	if err != nil {
		return false, err
	}
	n, err := s.q.InsertControlReceipt(ctx, raw.UnwrapTx(tx), sqlcgen.InsertControlReceiptParams{
		TenantID: key.TenantID, AgentSessionID: key.SessionID.UUID(), CommandID: id,
		IntentDigest: []byte(record.Digest), RevertClock: *result.RevertClock, TurnClock: record.TurnClock,
		Kind: result.Kind, Result: data,
	})
	return n == 1, err
}

// DecideControl only replaces the expected intermediate result.
func (s *Store) DecideControl(ctx context.Context, tx db.Tx, key TurnKey, result op.ControlReceipt, prior string) error {
	id, err := uuid.Parse(result.CommandID)
	if err != nil {
		return err
	}
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	_, err = s.q.DecideControl(ctx, raw.UnwrapTx(tx), sqlcgen.DecideControlParams{
		TenantID: key.TenantID, AgentSessionID: key.SessionID.UUID(), CommandID: id,
		RevertClock: *result.RevertClock, Kind: result.Kind, Result: data, PriorStatus: prior,
	})
	return err
}

// RecordControlGroup runs inside the fenced history append. Only the scoped
// writer can identify the control; automatic checkpoints are not commands.
func (s *Store) RecordControlGroup(ctx context.Context, tx db.Tx, session domain.Session, group AppendCommitGroupResult, unchanged bool) error {
	id, ok := strings.CutPrefix(s.controlSource, domain.ControlSourceID(""))
	if !ok || group.AlreadyCommitted || len(group.Records) == 0 {
		return nil
	}
	// Internal control sources need not be customer command UUIDs.
	if !customerControlID(id) {
		return nil
	}
	result := op.ControlReceipt{CommandID: id, RevertClock: &session.RevertClock, CommitIndex: &group.CommitIndex, Status: "applied"}
	switch p := group.Records[0].Payload.(type) {
	case domain.LlmSettingsSnapshotPayload:
		result.Kind = "config"
		result.ProviderID, result.Protocol, result.Model = p.ProviderID.String(), string(p.Protocol), p.Model
		result.ReasoningEffort, result.ServiceTier = string(p.ReasoningEffort), string(p.ServiceTier)
		if unchanged {
			result.Status = "unchanged"
		}
	default:
		result.Kind = "compact"
	}
	for _, part := range group.Records {
		if part.Payload.CommitType() == domain.CommitTypeCompactionPoint {
			result.Compacted = true
		}
		if _, stop := part.Payload.(domain.CompletedFailurePayload); stop {
			result.Blocked = true
		}
	}
	if result.Kind == "compact" && !result.Compacted {
		return nil
	}
	return s.DecideControl(ctx, tx, TurnKey{TenantID: session.TenantID, SessionID: session.ID}, result, "unknown")
}

func customerControlID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed != uuid.Nil() && parsed.String() == id
}

func (s *TurnStore) ControlDelivery(ctx context.Context, key TurnKey, record ControlRecord) (string, string, error) {
	c := TurnControl{MessageID: record.Result.CommandID}
	fields, err := s.runSuffixes(ctx, key, controlDelivery, c.suffixes(), strconv.FormatInt(record.TurnClock, 10),
		record.Digest, c.MessageID, string(ScopeClient)).AsStrSlice()
	if err != nil {
		return "", "", mapTurnErr(err)
	}
	if len(fields) != 2 {
		return "unknown", "", nil
	}
	return fields[0], fields[1], nil
}

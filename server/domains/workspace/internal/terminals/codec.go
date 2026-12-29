package terminals

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"strconv"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const cursorPrefixLen = 20

type storedResult struct {
	Result                domain.Result `json:"result"`
	ExitCode              *int32        `json:"exit_code,omitzero"`
	Signal                string        `json:"signal,omitzero"`
	FailureReason         string        `json:"failure_reason,omitzero"`
	StdoutOffset          *int64        `json:"stdout_offset,omitzero"`
	OutputMayBeIncomplete bool          `json:"output_may_be_incomplete,omitzero"`
	FinishedAtUs          int64         `json:"finished_at_us,omitzero"`
	LostAtUs              int64         `json:"lost_at_us,omitzero"`
}

func encodeResultTemplate(r domain.ExecutionResult, nowField string, fillNow bool) (string, error) {
	if !fillNow {
		return encodeResult(r)
	}
	dto := struct {
		Result                domain.Result `json:"result"`
		ExitCode              *int32        `json:"exit_code,omitzero"`
		Signal                string        `json:"signal,omitzero"`
		FailureReason         string        `json:"failure_reason,omitzero"`
		StdoutOffset          *int64        `json:"stdout_offset,omitzero"`
		OutputMayBeIncomplete bool          `json:"output_may_be_incomplete,omitzero"`
		FinishedAtUs          string        `json:"finished_at_us,omitzero"`
	}{
		Result:                r.Result,
		ExitCode:              r.ExitCode,
		Signal:                r.Signal,
		FailureReason:         r.FailureReason,
		StdoutOffset:          r.StdoutOffset,
		OutputMayBeIncomplete: r.OutputMayBeIncomplete,
	}
	if nowField == "finished_at_us" {
		dto.FinishedAtUs = "__NOW_US__"
	}
	raw, err := json.Marshal(dto)
	if err != nil {
		return "", ErrInvalidInput
	}
	out := string(raw)
	const quoted = `"__NOW_US__"`
	if idx := indexOf(out, quoted); idx >= 0 {
		return out[:idx] + "__NOW_US__" + out[idx+len(quoted):], nil
	}
	return out, nil
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func encodeResult(r domain.ExecutionResult) (string, error) {
	dto := storedResult{
		Result:                r.Result,
		ExitCode:              r.ExitCode,
		Signal:                r.Signal,
		FailureReason:         r.FailureReason,
		StdoutOffset:          r.StdoutOffset,
		OutputMayBeIncomplete: r.OutputMayBeIncomplete,
	}
	if !r.FinishedAt.IsZero() {
		dto.FinishedAtUs = r.FinishedAt.UTC().UnixMicro()
	}
	if !r.LostAt.IsZero() {
		dto.LostAtUs = r.LostAt.UTC().UnixMicro()
	}
	raw, err := json.Marshal(dto)
	if err != nil {
		return "", ErrInvalidInput
	}
	return string(raw), nil
}

func decodeResult(raw string) (*domain.ExecutionResult, error) {
	var dto storedResult
	if err := json.Unmarshal([]byte(raw), &dto, json.RejectUnknownMembers(true)); err != nil {
		return nil, ErrCorrupt
	}
	res := &domain.ExecutionResult{
		Result:                dto.Result,
		ExitCode:              dto.ExitCode,
		Signal:                dto.Signal,
		FailureReason:         dto.FailureReason,
		StdoutOffset:          dto.StdoutOffset,
		OutputMayBeIncomplete: dto.OutputMayBeIncomplete,
	}
	if dto.FinishedAtUs > 0 {
		res.FinishedAt = time.UnixMicro(dto.FinishedAtUs).UTC()
	}
	if dto.LostAtUs > 0 {
		res.LostAt = time.UnixMicro(dto.LostAtUs).UTC()
	}
	if err := domain.ValidateResult(*res); err != nil {
		return nil, ErrCorrupt
	}
	return res, nil
}

func encodeToolProofHash(hash [sha256.Size]byte) string {
	var zero [sha256.Size]byte
	if hash == zero {
		return ""
	}
	return hex.EncodeToString(hash[:])
}

func decodeToolProofHash(raw string) ([sha256.Size]byte, error) {
	var hash [sha256.Size]byte
	if raw == "" {
		return hash, nil
	}
	buf, err := hex.DecodeString(raw)
	if err != nil || len(buf) != sha256.Size {
		return hash, ErrCorrupt
	}
	copy(hash[:], buf)
	return hash, nil
}

func encodeCursor(createdUs int64, id domain.ExecutionID) string {
	return formatInt64(createdUs) + ":" + id.String()
}

func decodeCursor(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if len(raw) <= cursorPrefixLen+1 || raw[cursorPrefixLen] != ':' {
		return "", ErrInvalidInput
	}
	ts, err := strconv.ParseInt(raw[:cursorPrefixLen], 10, 64)
	if err != nil || ts < 0 {
		return "", ErrInvalidInput
	}
	id, err := domain.ParseExecutionID(raw[cursorPrefixLen+1:])
	if err != nil || encodeCursor(ts, id) != raw {
		return "", ErrInvalidInput
	}
	return raw, nil
}

func decodeRecord(fields map[string]string) (Record, error) {
	if len(fields) == 0 {
		return Record{}, ErrNotFound
	}
	var rec Record
	if err := decodeIdentityFields(fields, &rec); err != nil {
		return Record{}, err
	}
	if err := decodeToolOriginFields(fields, &rec.ToolOrigin); err != nil {
		return Record{}, err
	}
	if err := decodeStateFields(fields, &rec); err != nil {
		return Record{}, err
	}
	return rec, nil
}

func decodeIdentityFields(fields map[string]string, rec *Record) error {
	id, err := domain.ParseExecutionID(fields["id"])
	if err != nil {
		return ErrCorrupt
	}
	tenant, err := uuid.Parse(fields["tenant_id"])
	if err != nil || tenant == uuid.Nil() {
		return ErrCorrupt
	}
	ws, err := public.ParseWorkspaceID(fields["workspace_id"])
	if err != nil || ws.IsZero() {
		return ErrCorrupt
	}
	initiator, err := uuid.Parse(fields["initiator"])
	if err != nil || initiator == uuid.Nil() {
		return ErrCorrupt
	}
	initiatorType := fields["initiator_type"]
	if initiatorType == "" {
		return ErrCorrupt
	}
	cred, err := domain.ParseCredentialID(fields["credential_id"])
	if err != nil || cred.IsZero() {
		return ErrCorrupt
	}
	boot, err := parseUint64Field(fields["boot_seq"])
	if err != nil || boot == 0 || boot > domain.MaxBootSequence {
		return ErrCorrupt
	}
	createdUs, err := parseInt64Field(fields["created_us"])
	if err != nil {
		return ErrCorrupt
	}
	rec.Execution = domain.Execution{
		ID:            id,
		TenantID:      tenant,
		WorkspaceID:   ws,
		Initiator:     initiator,
		InitiatorType: initiatorType,
		DisplayName:   fields["display_name"],
		CredentialID:  cred,
		BootSequence:  boot,
		CreatedAt:     time.UnixMicro(createdUs).UTC(),
		FinalEventID:  fields["final_event_id"],
	}
	return nil
}

func decodeToolOriginFields(fields map[string]string, origin *domain.ToolOrigin) error {
	hash, err := decodeToolProofHash(fields["tool_proof_hash"])
	if err != nil {
		return err
	}
	origin.ProofHash = hash
	if raw := fields["tool_member_id"]; raw != "" {
		member, parseErr := uuid.Parse(raw)
		if parseErr != nil {
			return ErrCorrupt
		}
		origin.MemberID = member
	}
	if raw := fields["tool_revision"]; raw != "" {
		rev, parseErr := parseInt64Field(raw)
		if parseErr != nil {
			return ErrCorrupt
		}
		origin.Revision = rev
	}
	origin.Kind = fields["tool_kind"]
	origin.CredentialID = fields["tool_credential_id"]
	origin.AgentSessionID = fields["tool_agent_session_id"]
	return nil
}

func decodeStateFields(fields map[string]string, rec *Record) error {
	state, err := parseState(fields["state"])
	if err != nil {
		return err
	}
	rec.State = state
	rec.ConnectionEpoch, err = parseUint64Field(fields["conn_epoch"])
	if err != nil || rec.ConnectionEpoch == 0 {
		return ErrCorrupt
	}
	rec.LastEpoch, err = parseUint64Field(fields["last_epoch"])
	if err != nil || rec.LastEpoch < rec.ConnectionEpoch {
		return ErrCorrupt
	}
	rec.AccessRevision, err = parseInt64Field(fields["access_rev"])
	if err != nil {
		return ErrCorrupt
	}
	if err = decodeTimingAndFlags(fields, rec); err != nil {
		return err
	}
	if raw := fields["result_json"]; raw != "" {
		rec.Result, err = decodeResult(raw)
		if err != nil {
			return err
		}
	}
	return nil
}

func decodeTimingAndFlags(fields map[string]string, rec *Record) error {
	var err error
	if rec.ClaimExpiresAt, err = parseMsField(fields["claim_exp_ms"], true); err != nil {
		return err
	}
	if rec.DueAt, err = parseMsField(fields["due_ms"], false); err != nil {
		return err
	}
	if rec.StartedAt, err = parseMsField(fields["started_at_ms"], false); err != nil {
		return err
	}
	if rec.RetainUntil, err = parseMsField(fields["retain_until_ms"], false); err != nil {
		return err
	}
	rec.SpawnMayHaveBeenSent = fields["spawn_sent"] == "1"
	rec.StartConfirmed = fields["start_confirmed"] == "1"
	rec.ToolRevoked = fields["tool_revoked"] == "1"
	rec.NotifyAcked = fields["notify_acked"] == "1"
	if raw := fields["notify_event_id"]; raw != "" {
		eventID, parseErr := uuid.Parse(raw)
		if parseErr != nil || eventID == uuid.Nil() {
			return ErrCorrupt
		}
		rec.NotifyEventID = eventID
	}
	return nil
}

func parseState(raw string) (State, error) {
	switch s := State(raw); s {
	case StateRegistered, StateDispatched, StateRunning, StateFinished, StateLost, StateCanceled:
		return s, nil
	default:
		return "", ErrCorrupt
	}
}

func parseMsField(raw string, required bool) (time.Time, error) {
	if raw == "" {
		if required {
			return time.Time{}, ErrCorrupt
		}
		return time.Time{}, nil
	}
	ms, err := parseInt64Field(raw)
	if err != nil {
		return time.Time{}, err
	}
	return time.UnixMilli(ms).UTC(), nil
}

func decodeNotification(fields []string) (PendingNotification, error) {
	if len(fields) != 6 {
		return PendingNotification{}, ErrCorrupt
	}
	tenant, err := uuid.Parse(fields[0])
	if err != nil || tenant == uuid.Nil() {
		return PendingNotification{}, ErrCorrupt
	}
	ws, err := public.ParseWorkspaceID(fields[1])
	if err != nil || ws.IsZero() {
		return PendingNotification{}, ErrCorrupt
	}
	id, err := domain.ParseExecutionID(fields[2])
	if err != nil || id.IsZero() {
		return PendingNotification{}, ErrCorrupt
	}
	eventID, err := uuid.Parse(fields[3])
	if err != nil || eventID == uuid.Nil() {
		return PendingNotification{}, ErrCorrupt
	}
	recordedMs, err := parseInt64Field(fields[4])
	if err != nil {
		return PendingNotification{}, ErrCorrupt
	}
	attempts, err := parseInt64Field(fields[5])
	if err != nil {
		return PendingNotification{}, ErrCorrupt
	}
	return PendingNotification{
		TenantID:    tenant,
		WorkspaceID: ws,
		ExecutionID: id,
		EventID:     eventID,
		RecordedAt:  time.UnixMilli(recordedMs).UTC(),
		Attempts:    attempts,
	}, nil
}

func sameConfirmedOutcome(stored domain.Execution, eventID string, candidate domain.ExecutionResult) bool {
	cur := stored.Result
	if cur == nil || eventID == "" || stored.FinalEventID != eventID {
		return false
	}
	if cur.Result != candidate.Result || cur.Signal != candidate.Signal || cur.FailureReason != candidate.FailureReason ||
		cur.OutputMayBeIncomplete != candidate.OutputMayBeIncomplete {
		return false
	}
	return equalPtr(cur.ExitCode, candidate.ExitCode) && equalPtr(cur.StdoutOffset, candidate.StdoutOffset)
}

func equalPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func validRegisterIdentity(req RegisterRequest) bool {
	e := req.Execution
	if !validScope(e.TenantID, e.WorkspaceID, e.ID) || e.Initiator == uuid.Nil() || e.InitiatorType == "" ||
		e.CredentialID.IsZero() || e.BootSequence == 0 || e.BootSequence > domain.MaxBootSequence {
		return false
	}
	return req.ConnectionEpoch != 0 && req.AccessRevision >= 0 && !req.ExpiresAt.IsZero()
}

func validateRegister(req RegisterRequest) (string, string, error) {
	e := req.Execution
	if !validRegisterIdentity(req) || e.Result != nil || e.AccessRevokedAt != nil ||
		e.SpawnMayHaveBeenSent || e.FinalEventID != "" || e.ToolOrigin.Revision < 0 {
		return "", "", ErrInvalidInput
	}
	if !e.CreatedAt.IsZero() && e.CreatedAt.UTC().UnixMicro() < 0 {
		return "", "", ErrInvalidInput
	}
	displayName, err := domain.ExecutionDisplayName(e.DisplayName)
	if err != nil {
		return "", "", fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	createdUs := ""
	if !e.CreatedAt.IsZero() {
		createdUs = formatInt64(e.CreatedAt.UTC().UnixMicro())
	}
	return displayName, createdUs, nil
}

func encodeRegisterArgs(req RegisterRequest, displayName, createdUs string) []string {
	e := req.Execution
	o := e.ToolOrigin
	memberID := ""
	if o.MemberID != uuid.Nil() {
		memberID = o.MemberID.String()
	}
	toolRev := ""
	if o.Revision > 0 {
		toolRev = formatInt64(o.Revision)
	}
	expMs := max(req.ExpiresAt.UTC().UnixMilli(), 0)
	return []string{
		e.ID.String(),
		e.TenantID.String(),
		e.WorkspaceID.String(),
		e.Initiator.String(),
		e.InitiatorType,
		displayName,
		e.CredentialID.String(),
		formatUint64(e.BootSequence),
		formatUint64(req.ConnectionEpoch),
		formatInt64(req.AccessRevision),
		createdUs,
		formatInt64(expMs),
		encodeToolProofHash(o.ProofHash),
		memberID,
		toolRev,
		o.Kind,
		o.CredentialID,
		o.AgentSessionID,
		strconv.FormatInt(livenessMs, 10),
		strconv.FormatInt(dedupMs, 10),
	}
}

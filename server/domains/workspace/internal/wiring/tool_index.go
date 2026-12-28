package wiring

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"time"
	"uuid"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const toolIndexKeyDomain = "memoh.workspace.tool-index.v1\x00"

// RedisToolIndex stores digest-keyed lookup hints for active terminal tool credentials in Redis.
type RedisToolIndex struct {
	client *redis.Client
}

type toolIndexPayload struct {
	TenantID    string `json:"tenant_id"`
	WorkspaceID string `json:"workspace_id"`
	ExecutionID string `json:"execution_id"`
}

// NewRedisToolIndex returns a Redis-backed ToolIndex, or nil when client is nil.
func NewRedisToolIndex(client *redis.Client) *RedisToolIndex {
	if client == nil {
		return nil
	}
	return &RedisToolIndex{client: client}
}

func encodeToolIndexPayload(proofHash [sha256.Size]byte, entry process.ToolIndexEntry) (string, error) {
	var zero [sha256.Size]byte
	if proofHash == zero || entry.TenantID == uuid.Nil() || entry.WorkspaceID.IsZero() || entry.ExecutionID.IsZero() {
		return "", errors.New("workspace: invalid tool index entry")
	}
	raw, err := json.Marshal(toolIndexPayload{
		TenantID:    entry.TenantID.String(),
		WorkspaceID: entry.WorkspaceID.String(),
		ExecutionID: entry.ExecutionID.String(),
	})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (idx *RedisToolIndex) Put(ctx context.Context, proofHash [sha256.Size]byte, entry process.ToolIndexEntry, ttl time.Duration) error {
	if ttl <= 0 {
		return errors.New("workspace: invalid tool index entry")
	}
	raw, err := encodeToolIndexPayload(proofHash, entry)
	if err != nil {
		return err
	}
	rc, err := idx.ready(ctx)
	if err != nil {
		return err
	}
	ms := max(ttl.Milliseconds(), 1)
	if err = rc.Do(ctx, rc.B().Set().Key(idx.key(proofHash)).Value(raw).PxMilliseconds(ms).Build()).Error(); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return process.ErrTerminalUnavailable
	}
	return nil
}

func (idx *RedisToolIndex) PutBatch(ctx context.Context, items []process.ToolIndexWrite, ttl time.Duration) error {
	if len(items) == 0 {
		return nil
	}
	if ttl <= 0 {
		return errors.New("workspace: invalid tool index entry")
	}
	rc, err := idx.ready(ctx)
	if err != nil {
		return err
	}
	ms := max(ttl.Milliseconds(), 1)
	cmds := make([]rueidis.Completed, 0, len(items))
	for _, item := range items {
		raw, encErr := encodeToolIndexPayload(item.ProofHash, item.Entry)
		if encErr != nil {
			return encErr
		}
		cmds = append(cmds, rc.B().Set().Key(idx.key(item.ProofHash)).Value(raw).PxMilliseconds(ms).Build())
	}
	replies := rc.DoMulti(ctx, cmds...)
	if len(replies) != len(cmds) {
		return process.ErrTerminalUnavailable
	}
	for _, reply := range replies {
		if replyErr := reply.Error(); replyErr != nil {
			if errors.Is(replyErr, context.Canceled) || errors.Is(replyErr, context.DeadlineExceeded) {
				return replyErr
			}
			return process.ErrTerminalUnavailable
		}
	}
	return nil
}

func (idx *RedisToolIndex) Lookup(ctx context.Context, proofHash [sha256.Size]byte) (process.ToolIndexEntry, bool, error) {
	var zero [sha256.Size]byte
	if proofHash == zero {
		return process.ToolIndexEntry{}, false, nil
	}
	rc, err := idx.ready(ctx)
	if err != nil {
		return process.ToolIndexEntry{}, false, err
	}
	raw, err := rc.Do(ctx, rc.B().Get().Key(idx.key(proofHash)).Build()).ToString()
	if err != nil {
		if rueidis.IsRedisNil(err) {
			return process.ToolIndexEntry{}, false, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return process.ToolIndexEntry{}, false, err
		}
		return process.ToolIndexEntry{}, false, process.ErrTerminalUnavailable
	}
	var payload toolIndexPayload
	if unmarshalErr := json.Unmarshal([]byte(raw), &payload, json.RejectUnknownMembers(true)); unmarshalErr != nil {
		return process.ToolIndexEntry{}, false, process.ErrTerminalUnavailable
	}
	tenantID, err := uuid.Parse(payload.TenantID)
	if err != nil || tenantID == uuid.Nil() {
		return process.ToolIndexEntry{}, false, process.ErrTerminalUnavailable
	}
	wsID, err := public.ParseWorkspaceID(payload.WorkspaceID)
	if err != nil || wsID.IsZero() {
		return process.ToolIndexEntry{}, false, process.ErrTerminalUnavailable
	}
	execID, err := domain.ParseExecutionID(payload.ExecutionID)
	if err != nil || execID.IsZero() {
		return process.ToolIndexEntry{}, false, process.ErrTerminalUnavailable
	}
	return process.ToolIndexEntry{
		TenantID:    tenantID,
		WorkspaceID: wsID,
		ExecutionID: execID,
	}, true, nil
}

func (idx *RedisToolIndex) Delete(ctx context.Context, proofHash [sha256.Size]byte) error {
	var zero [sha256.Size]byte
	if proofHash == zero {
		return nil
	}
	rc, err := idx.ready(ctx)
	if err != nil {
		return err
	}
	if err = rc.Do(ctx, rc.B().Del().Key(idx.key(proofHash)).Build()).Error(); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return process.ErrTerminalUnavailable
	}
	return nil
}

func (idx *RedisToolIndex) key(proofHash [sha256.Size]byte) string {
	h := sha256.New()
	_, _ = h.Write([]byte(toolIndexKeyDomain))
	_, _ = h.Write(proofHash[:])
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return idx.client.Key("ws:tool:{" + hex.EncodeToString(sum[:]) + "}")
}

func (idx *RedisToolIndex) ready(ctx context.Context) (rueidis.Client, error) {
	if idx == nil || idx.client == nil || !idx.client.Enabled() {
		return nil, process.ErrTerminalNotConfigured
	}
	rc, err := idx.client.Raw(ctx)
	if err != nil {
		return nil, process.ErrTerminalUnavailable
	}
	return rc, nil
}

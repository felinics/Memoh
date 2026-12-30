package script

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
)

type outputLine struct {
	ExecutionID string `json:"execution_id"`
	Status      string `json:"status"`
	Offset      int64  `json:"offset"`
	NextOffset  int64  `json:"next_offset"`
	Gap         int64  `json:"gap_bytes,omitzero"`
	Text        string `json:"text"`
	ExitCode    *int32 `json:"exit_code,omitzero"`
	Incomplete  bool   `json:"output_may_be_incomplete,omitzero"`
}

func readChunk(ctx context.Context, client workspacev1connect.ProcessControlServiceClient, req *workspacev1.ReadOutputRequest) (*workspacev1.ReadOutputResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, err := client.ReadOutput(ctx, req)
	if err != nil {
		return nil, err
	}
	start, n := out.GetByteOffset(), int64(len(out.GetData()))
	if out == nil || start < req.GetByteOffset() || n > int64(req.GetMaxBytes()) ||
		start > math.MaxInt64-n || out.GetNextByteOffset() != start+n {
		return nil, errors.New("invalid terminal byte range")
	}
	return out, nil
}

// A cursor acknowledges source bytes, not the UTF-8 encoding of replacement
// characters. Leave a partial rune at the cursor for the next absolute read.
func render(data []byte, start int64, eof bool) (string, int64) {
	if !eof && len(data) != 0 {
		i := len(data) - 1
		for i > 0 && len(data)-i < utf8.UTFMax && !utf8.RuneStart(data[i]) {
			i--
		}
		if !utf8.FullRune(data[i:]) {
			data = data[:i]
		}
	}
	return strings.ToValidUTF8(string(data), "\uFFFD"), start + int64(len(data))
}

func pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(250 * time.Millisecond):
		return nil
	}
}

func follow(ctx context.Context, client workspacev1connect.ProcessControlServiceClient, req *workspacev1.ReadOutputRequest, dst io.Writer) error {
	if req.GetByteOffset() < 0 {
		return clikit.Usagef("--offset must be non-negative")
	}
	for {
		chunk, err := readChunk(ctx, client, req)
		if err != nil {
			return fmt.Errorf("read %s at byte %d: %w", req.GetExecutionId(), req.GetByteOffset(), err)
		}
		start := chunk.GetByteOffset()
		text, next := render(chunk.GetData(), start, chunk.GetEof())
		line := outputLine{ExecutionID: req.GetExecutionId(), Status: "streaming", Offset: start, NextOffset: next, Gap: start - req.GetByteOffset(), Text: text}
		advanced := next > req.GetByteOffset()
		if advanced {
			if err = clikit.WriteCompactJSON(dst, line); err != nil {
				return err
			}
			req.ByteOffset = next
		}
		if advanced && !chunk.GetEof() {
			continue
		}
		done, err := finishFollow(ctx, client, req, chunk.GetEof(), dst)
		if err != nil || done {
			return err
		}
		if err = pause(ctx); err != nil {
			return err
		}
	}
}

// EOF can precede the final event. Conversely, the outcome can arrive between
// an empty read and this lookup, with more bytes still waiting at the cursor.
func finishFollow(ctx context.Context, client workspacev1connect.ProcessControlServiceClient, req *workspacev1.ReadOutputRequest, eof bool, dst io.Writer) (bool, error) {
	res, err := client.GetProcess(ctx, &workspacev1.GetProcessRequest{WorkspaceId: req.GetWorkspaceId(), ExecutionId: req.GetExecutionId()})
	if err != nil {
		return false, err
	}
	p := res.GetProcess()
	if p.GetExecutionId() != req.GetExecutionId() || p.GetWorkspaceId() != req.GetWorkspaceId() || p.GetAccessRevokedAt() != nil {
		return false, errors.New("terminal observation unavailable")
	}
	result := p.GetOutcome()
	if result == nil {
		return false, nil
	}
	offset := req.GetByteOffset()
	if result.StdoutOffset != nil && offset < result.GetStdoutOffset() {
		return false, nil
	}
	lost := result.GetKind() == workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_LOST
	if !eof && result.StdoutOffset == nil && !lost &&
		result.GetKind() != workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_CANCELED &&
		result.GetKind() != workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_START_FAILED {
		return false, nil
	}
	line := outputLine{
		ExecutionID: p.GetExecutionId(), ExitCode: result.ExitCode,
		Status: strings.ToLower(strings.TrimPrefix(result.GetKind().String(), "PROCESS_OUTCOME_KIND_")),
		Offset: offset, NextOffset: offset, Incomplete: result.GetOutputMayBeIncomplete() || lost,
	}
	return true, clikit.WriteCompactJSON(dst, line)
}

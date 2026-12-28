//go:build linux || darwin

package e2e_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/e2e/harness"
)

const defaultReadMaxBytes int32 = 64 << 10

type outputReadResult struct {
	data       []byte
	nextOffset int64
	sawGap     bool
	eof        bool
}

func readOutputSlice(
	ctx context.Context,
	t *testing.T,
	client workspacev1connect.ProcessControlServiceClient,
	workspaceID, executionID string,
	byteOffset int64,
	maxBytes int32,
) *pb.ReadOutputResponse {
	t.Helper()
	if maxBytes <= 0 {
		maxBytes = defaultReadMaxBytes
	}
	resp, err := client.ReadOutput(ctx, &pb.ReadOutputRequest{
		WorkspaceId: workspaceID,
		ExecutionId: executionID,
		ByteOffset:  byteOffset,
		MaxBytes:    maxBytes,
	})
	got := harness.Must(t, resp, err)
	actual := got.GetByteOffset()
	next := got.GetNextByteOffset()
	n := int64(len(got.GetData()))
	if actual < byteOffset || next < actual || next-actual != n {
		t.Fatalf("invalid output slice: req=%d actual=%d next=%d len=%d eof=%t", byteOffset, actual, next, n, got.GetEof())
	}
	return got
}

func drainOutput(
	ctx context.Context,
	t *testing.T,
	client workspacev1connect.ProcessControlServiceClient,
	workspaceID, executionID string,
	fromOffset int64,
) outputReadResult {
	t.Helper()
	var buf bytes.Buffer
	offset := fromOffset
	sawGap := false
	eof := false
	waitFor(t, "terminal output EOF", func() bool {
		slice := readOutputSlice(ctx, t, client, workspaceID, executionID, offset, defaultReadMaxBytes)
		if slice.GetByteOffset() > offset {
			sawGap = true
		}
		buf.Write(slice.GetData())
		offset = slice.GetNextByteOffset()
		if slice.GetEof() {
			eof = true
			return true
		}
		return false
	})
	return outputReadResult{data: buf.Bytes(), nextOffset: offset, sawGap: sawGap, eof: eof}
}

func awaitOutputContains(
	ctx context.Context,
	t *testing.T,
	client workspacev1connect.ProcessControlServiceClient,
	workspaceID, executionID string,
	fromOffset int64,
	marker string,
) outputReadResult {
	t.Helper()
	var buf bytes.Buffer
	offset := fromOffset
	sawGap := false
	eof := false
	waitFor(t, "terminal output "+marker, func() bool {
		slice := readOutputSlice(ctx, t, client, workspaceID, executionID, offset, defaultReadMaxBytes)
		if slice.GetByteOffset() > offset {
			sawGap = true
		}
		buf.Write(slice.GetData())
		offset = slice.GetNextByteOffset()
		if slice.GetEof() {
			eof = true
		}
		if strings.Contains(normalizePTY(buf.Bytes()), marker) {
			return true
		}
		if eof {
			t.Fatalf("terminal exited at EOF before emitting %q: got %q", marker, buf.String())
		}
		return false
	})
	return outputReadResult{data: buf.Bytes(), nextOffset: offset, sawGap: sawGap, eof: eof}
}

func sendPTYInput(
	ctx context.Context,
	t *testing.T,
	client workspacev1connect.ProcessControlServiceClient,
	workspaceID, executionID string,
	data string,
) pb.OperationOutcome {
	t.Helper()
	resp, err := client.SendInput(ctx, &pb.SendInputRequest{
		WorkspaceId: workspaceID,
		ExecutionId: executionID,
		Data:        []byte(data),
	})
	return harness.Must(t, resp, err).GetOutcome()
}

package script

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"math"
	"strconv"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
)

const (
	flagTimeout = "timeout"
	flagTokens  = "max-output-tokens"
	flagFollow  = "follow"
	flagEOF     = "eof"
	maxInitial  = 1 << 20
)

type launch struct {
	request *workspacev1.SpawnProcessRequest
	wait    time.Duration
	budget  int
}

type receipt struct {
	Process       jsontext.Value `json:"process"`
	Outcome       string         `json:"outcome"`
	WorkspaceID   string         `json:"workspace_id"`
	ExecutionID   string         `json:"execution_id"`
	ExitedEventID string         `json:"exited_event_id"`
	Output        string         `json:"output"`
	Offset        int64          `json:"offset"`
	NextOffset    int64          `json:"next_offset"`
	Truncated     bool           `json:"truncated"`
	TimedOut      bool           `json:"timed_out"`
	OutputIssue   string         `json:"output_issue,omitempty"`
}

func spawnOptions(inv *clikit.Invocation) (launch, error) {
	seconds, tokens := inv.Int64(flagTimeout), inv.Int64(flagTokens)
	if seconds < 0 || seconds > math.MaxInt64/int64(time.Second) {
		return launch{}, clikit.Usagef("--timeout must be a non-negative duration in seconds")
	}
	if tokens < 0 || tokens > math.MaxUint32 {
		return launch{}, clikit.Usagef("--max-output-tokens must be an unsigned 32-bit integer")
	}
	req, err := buildSpawnRequest(inv)
	if err != nil {
		return launch{}, err
	}
	if inv.FlagSet(flagTimeout) && seconds > 0 {
		inv.Infof("Warning: --timeout now limits only the initial output wait. The script can run indefinitely; use memoh script kill to stop it.")
	}
	// TimeoutNanos is a daemon-enforced lifetime, never a read deadline.
	return launch{request: req, wait: time.Duration(seconds) * time.Second, budget: int(min(tokens, maxInitial/4)) * 4}, nil
}

func spawn(ctx context.Context, client workspacev1connect.ProcessControlServiceClient, opts launch) (*receipt, error) {
	res, err := client.SpawnProcess(ctx, opts.request)
	if err != nil {
		return nil, err
	}
	p := res.GetProcess()
	event, err := eventbus.TerminalExited(p.GetExecutionId())
	if err != nil {
		return nil, err
	}
	// Preserve the original protobuf JSON shape, including enum names and
	// string-valued int64 fields, for existing consumers of process and outcome.
	raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(p)
	if err != nil {
		return nil, err
	}
	r := &receipt{
		Process: raw, Outcome: res.GetOutcome().String(), WorkspaceID: p.GetWorkspaceId(),
		ExecutionID: p.GetExecutionId(), ExitedEventID: event.String(),
	}
	if opts.wait == 0 || res.GetOutcome() != workspacev1.OperationOutcome_OPERATION_OUTCOME_OK {
		r.OutputIssue = "unsampled"
		return r, nil
	}
	wait, cancel := context.WithTimeout(ctx, opts.wait)
	defer cancel()
	req := &workspacev1.ReadOutputRequest{WorkspaceId: p.GetWorkspaceId(), ExecutionId: r.ExecutionID}
	if err = r.sample(wait, client, req, opts.budget); err != nil {
		if errors.Is(wait.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			r.TimedOut = true
		} else {
			// An observation failure must not turn a successful start into a retry.
			r.OutputIssue = "unavailable"
		}
	}
	return r, nil
}

func (r *receipt) sample(ctx context.Context, client workspacev1connect.ProcessControlServiceClient, req *workspacev1.ReadOutputRequest, budget int) error {
	var data []byte
	for {
		// One extra byte distinguishes an exact fit from a clipped snapshot.
		remaining := budget - len(data) + 1
		if remaining < 1 || remaining > maxInitial+1 {
			return errors.New("invalid initial output budget")
		}
		req.MaxBytes = min(defaultReadLimit, int32(remaining))
		chunk, err := readChunk(ctx, client, req)
		if err != nil {
			return err
		}
		if len(data) > 0 && chunk.GetByteOffset() != req.GetByteOffset() {
			r.Truncated = true
			return nil
		}
		if len(data) == 0 {
			r.Offset = chunk.GetByteOffset()
		}
		data = append(data, chunk.GetData()...)
		end := min(len(data), budget)
		r.Output, r.NextOffset = render(data[:end], r.Offset, chunk.GetEof() && end == len(data))
		r.Truncated = r.Offset > 0 || len(data) > budget
		switch {
		case chunk.GetEof(), len(data) > budget:
			return nil
		case len(data) == 0:
			if err = pause(ctx); err != nil {
				return err
			}
		case len(chunk.GetData()) < int(req.GetMaxBytes()):
			return nil
		}
		req.ByteOffset = chunk.GetNextByteOffset()
	}
}

func (r *receipt) print(inv *clikit.Invocation) error {
	return inv.Print(clikit.Result{Data: r, View: clikit.Fields{
		{Key: "execution_id", Value: r.ExecutionID},
		{Key: "workspace_id", Value: r.WorkspaceID},
		{Key: "outcome", Value: r.Outcome},
		{Key: "exited_event_id", Value: r.ExitedEventID},
		{Key: "timed_out", Value: strconv.FormatBool(r.TimedOut)},
		{Key: "offset", Value: strconv.FormatInt(r.Offset, 10)},
		{Key: "next_offset", Value: strconv.FormatInt(r.NextOffset, 10)},
		{Key: "truncated", Value: strconv.FormatBool(r.Truncated)},
		{Key: "output_issue", Value: r.OutputIssue},
		{Key: "output", Value: r.Output},
	}})
}

package script

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

type processStub struct {
	workspacev1connect.ProcessControlServiceClient
	starts int
	reads  []int64
	read   func(context.Context, *workspacev1.ReadOutputRequest) (*workspacev1.ReadOutputResponse, error)
	result *workspacev1.ProcessOutcome
}

func (s *processStub) SpawnProcess(_ context.Context, req *workspacev1.SpawnProcessRequest) (*workspacev1.SpawnProcessResponse, error) {
	s.starts++
	if req.GetTimeoutNanos() != 0 {
		return nil, errors.New("unexpected runtime deadline")
	}
	return &workspacev1.SpawnProcessResponse{
		Process: &workspacev1.Process{WorkspaceId: req.GetWorkspaceId(), ExecutionId: "exec_run"},
		Outcome: workspacev1.OperationOutcome_OPERATION_OUTCOME_OK,
	}, nil
}

func (s *processStub) ReadOutput(ctx context.Context, req *workspacev1.ReadOutputRequest) (*workspacev1.ReadOutputResponse, error) {
	s.reads = append(s.reads, req.GetByteOffset())
	return s.read(ctx, req)
}

func (s *processStub) GetProcess(_ context.Context, req *workspacev1.GetProcessRequest) (*workspacev1.GetProcessResponse, error) {
	return &workspacev1.GetProcessResponse{Process: &workspacev1.Process{
		WorkspaceId: req.GetWorkspaceId(), ExecutionId: req.GetExecutionId(), Outcome: s.result,
	}}, nil
}

func parseCommand(t *testing.T, run func(context.Context, *clikit.Invocation) error, args ...string) error {
	t.Helper()
	app := clikit.NewApp("memoh", "")
	app.Stderr = io.Discard
	cmd := NewCommand(&runtime.Runtime{})
	cmd.Find(args[1]).Run = run
	app.Root.Add(cmd)
	return app.Execute(t.Context(), args)
}

func TestSpawnWaitDoesNotLimitProcess(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args []string
		wait time.Duration
	}{
		{"default", []string{"script", "spawn"}, 10 * time.Second},
		{"explicit", []string{"script", "spawn", "--timeout", "2"}, 2 * time.Second},
		{"alias", []string{"terminal", "spawn", "--timeout", "1"}, time.Second},
		{"immediate", []string{"terminal", "spawn", "--timeout", "0"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := &processStub{read: func(ctx context.Context, _ *workspacev1.ReadOutputRequest) (*workspacev1.ReadOutputResponse, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				}}
				var r *receipt
				before := time.Now()
				err := parseCommand(t, func(ctx context.Context, inv *clikit.Invocation) error {
					opts, err := spawnOptions(inv)
					if err != nil {
						return err
					}
					r, err = spawn(ctx, client, opts)
					return err
				}, append(tc.args, "--workspace", "wks_here", "echo x")...)
				if err != nil || r == nil || client.starts != 1 || time.Since(before) != tc.wait {
					t.Fatalf("starts=%d elapsed=%s receipt=%+v error=%v", client.starts, time.Since(before), r, err)
				}
				if r.ExecutionID != "exec_run" || r.ExitedEventID != "terminal:exec_run:exited" ||
					r.TimedOut != (tc.wait > 0) || (len(client.reads) == 0) != (tc.wait == 0) {
					t.Fatalf("receipt=%+v reads=%v", r, client.reads)
				}
			})
		})
	}
}

func TestInitialOutputCapAndDisconnect(t *testing.T) {
	t.Parallel()
	client := &processStub{read: func(_ context.Context, req *workspacev1.ReadOutputRequest) (*workspacev1.ReadOutputResponse, error) {
		if req.GetByteOffset() != 0 || req.GetMaxBytes() != 5 {
			t.Fatalf("unexpected read: %v", req)
		}
		return &workspacev1.ReadOutputResponse{Data: []byte("abc\u00e9"), NextByteOffset: 5}, nil
	}}
	opts := launch{request: &workspacev1.SpawnProcessRequest{WorkspaceId: "wks_here"}, wait: time.Second, budget: 4}
	r, err := spawn(t.Context(), client, opts)
	if err != nil || r.Output != "abc" || r.NextOffset != 3 || !r.Truncated || r.TimedOut {
		t.Fatalf("unexpected sample: %+v %v", r, err)
	}
	client.read = func(context.Context, *workspacev1.ReadOutputRequest) (*workspacev1.ReadOutputResponse, error) {
		return nil, io.ErrUnexpectedEOF
	}
	err = follow(t.Context(), client, &workspacev1.ReadOutputRequest{
		WorkspaceId: r.WorkspaceID, ExecutionId: r.ExecutionID, ByteOffset: r.NextOffset, MaxBytes: defaultReadLimit,
	}, io.Discard)
	if !errors.Is(err, io.ErrUnexpectedEOF) || client.starts != 1 || len(client.reads) != 2 || client.reads[1] != 3 {
		t.Fatalf("unexpected recovery: starts=%d reads=%v error=%v", client.starts, client.reads, err)
	}
}

func TestFollowDrainsAfterExitAndPreservesByteCursor(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		end, code := int64(10), int32(7)
		client := &processStub{result: &workspacev1.ProcessOutcome{
			Kind: workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_EXITED, StdoutOffset: &end, ExitCode: &code,
		}}
		chunks := []*workspacev1.ReadOutputResponse{
			{ByteOffset: 2, NextByteOffset: 2},
			{ByteOffset: 5, NextByteOffset: 7, Data: []byte("a\xe2")},
			{ByteOffset: 6, NextByteOffset: 10, Data: []byte("\u20acb"), Eof: true},
		}
		client.read = func(_ context.Context, req *workspacev1.ReadOutputRequest) (*workspacev1.ReadOutputResponse, error) {
			i := len(client.reads) - 1
			if i >= len(chunks) || req.GetByteOffset() != []int64{2, 2, 6}[i] {
				t.Fatalf("unexpected offsets: %v", client.reads)
			}
			return chunks[i], nil
		}
		var dst bytes.Buffer
		err := follow(t.Context(), client, &workspacev1.ReadOutputRequest{
			WorkspaceId: "wks_here", ExecutionId: "exec_run", ByteOffset: 2, MaxBytes: defaultReadLimit,
		}, &dst)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(dst.String()), "\n")
		if len(lines) != 3 {
			t.Fatalf("unexpected frames: %q", lines)
		}
		var frames [3]outputLine
		for i, line := range lines {
			if err = json.Unmarshal([]byte(line), &frames[i]); err != nil {
				t.Fatal(err)
			}
		}
		if frames[0].Gap != 3 || frames[0].Offset != 5 || frames[0].NextOffset != 6 ||
			frames[0].Text+frames[1].Text != "a\u20acb" || frames[1].NextOffset != end ||
			frames[2].Status != "exited" || frames[2].ExitCode == nil || *frames[2].ExitCode != code || frames[2].Offset != end {
			t.Fatalf("unexpected frames: %+v", frames)
		}
	})
}

func TestTerminalEOF(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		input []string
		want  string
	}{
		{[]string{"--eof"}, "\x04"},
		{[]string{"--eof", "line\n"}, "line\n\x04"},
		{[]string{"--eof", "partial"}, "partial\x04\x04"},
		{[]string{"--close-stdin"}, ""},
		{[]string{"--close-stdin", "partial"}, "partial"},
		{[]string{"verbatim"}, "verbatim"},
	} {
		var data []byte
		err := parseCommand(t, func(_ context.Context, inv *clikit.Invocation) error {
			var err error
			data, err = readWriteData(inv)
			return err
		}, append([]string{"script", "write", "--env", "wks_here", "--run", "exec_run"}, tc.input...)...)
		if err != nil || string(data) != tc.want {
			t.Fatalf("data=%q want=%q error=%v", data, tc.want, err)
		}
	}
}

func TestTerminalEOFExcludesClosingInput(t *testing.T) {
	t.Parallel()
	err := parseCommand(t, func(_ context.Context, inv *clikit.Invocation) error {
		_, err := readWriteData(inv)
		return err
	}, "script", "write", "--env", "wks_here", "--run", "exec_run", "--eof", "--close-stdin")
	if err == nil {
		t.Fatal("a write sent a terminal character and closed the input")
	}
}

func TestFollowWaitsForOutcomeAfterEOF(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		client := &processStub{}
		client.read = func(_ context.Context, req *workspacev1.ReadOutputRequest) (*workspacev1.ReadOutputResponse, error) {
			switch len(client.reads) {
			case 1:
				return &workspacev1.ReadOutputResponse{Data: []byte("tail"), NextByteOffset: 4, Eof: true}, nil
			case 2:
				if req.GetByteOffset() != 4 {
					t.Fatalf("replayed bytes at %d", req.GetByteOffset())
				}
				client.result = &workspacev1.ProcessOutcome{Kind: workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_KILLED}
				return &workspacev1.ReadOutputResponse{ByteOffset: 4, NextByteOffset: 4, Eof: true}, nil
			default:
				return nil, io.ErrUnexpectedEOF
			}
		}
		var dst bytes.Buffer
		err := follow(t.Context(), client, &workspacev1.ReadOutputRequest{
			WorkspaceId: "wks_here", ExecutionId: "exec_run", MaxBytes: defaultReadLimit,
		}, &dst)
		if err != nil || len(client.reads) != 2 || bytes.Count(dst.Bytes(), []byte{'\n'}) != 2 {
			t.Fatalf("reads=%v output=%q error=%v", client.reads, dst.String(), err)
		}
	})
}

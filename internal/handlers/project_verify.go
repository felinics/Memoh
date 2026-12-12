package handlers

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/felinics/memoh/internal/projects"
	"github.com/felinics/memoh/internal/workspace/bridge"
	pb "github.com/felinics/memoh/internal/workspace/bridgepb"
)

const (
	nodeProjectCommand = "node --permission --allow-fs-read=. --experimental-test-isolation=none --test index.test.mjs"
	projectOutputLimit = 48 << 10
	projectTestTimeout = 15
)

type projectTestResult struct {
	Command    string `json:"command" validate:"required"`
	ExitCode   *int32 `json:"exit_code,omitempty"`
	Output     string `json:"output" validate:"required"`
	Truncated  bool   `json:"truncated" validate:"required"`
	DurationMS int64  `json:"duration_ms" validate:"required"`
	ErrorCode  string `json:"error_code,omitempty"`
}

// Only a reviewed module set with the fixed entry points has an executable
// check. Filenames are already bound to the project and validated at creation.
// No file name becomes shell text and there is no package install step.
func supportsProjectTests(files map[string][]byte) bool {
	if len(files["index.mjs"]) == 0 || len(files["index.test.mjs"]) == 0 {
		return false
	}
	for name := range files {
		switch path.Ext(name) {
		case ".mjs", ".md", ".txt":
		default:
			return false
		}
	}
	return true
}

func projectTestDirectory(dir string) bool {
	raw, ok := strings.CutPrefix(dir, "/data/delivery-")
	if !ok {
		return false
	}
	id, err := uuid.Parse(raw)
	return err == nil && raw == id.String() && id != uuid.Nil
}

// This is a developer-initiated command on their own computer. Node permissions
// reduce accidental side effects. Code still needs review before execution.
func (h *ProjectsHandler) testProject(ctx context.Context, client *bridge.Client, task projects.Task, dir string) *projectTestResult {
	started := time.Now()
	result := &projectTestResult{Command: nodeProjectCommand}
	check, cancel := context.WithTimeout(ctx, (projectTestTimeout+3)*time.Second)
	defer cancel()
	if err := runProjectTests(check, client, dir, result); err != nil {
		result.ErrorCode = h.partialError(check, "project.verify", task, fsHTTPError(err))
	}
	result.DurationMS = time.Since(started).Milliseconds()
	return result
}

func runProjectTests(ctx context.Context, client *bridge.Client, dir string, result *projectTestResult) error {
	if !projectTestDirectory(dir) {
		return errors.New("unexpected project delivery directory")
	}
	const command = "exec /usr/bin/env -i PATH=/opt/memoh/toolkit/bin:/usr/local/bin:/usr/bin:/bin " + nodeProjectCommand
	stream, err := client.ExecStreamWithOptions(ctx, command, dir, projectTestTimeout, bridge.ExecOptions{CleanEnv: true})
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()
	if err := stream.CloseSend(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return collectTestOutput(stream.Recv, result)
}

// A lost stream has no exit status. Never report a default zero for it.
// Bound the response in memory and never send terminal output to the logger.
func collectTestOutput(recv func() (*pb.ExecOutput, error), result *projectTestResult) error {
	var output bytes.Buffer
	defer func() {
		result.Output = strings.ToValidUTF8(output.String(), "�")
	}()
	for {
		msg, err := recv()
		if errors.Is(err, io.EOF) {
			return io.ErrUnexpectedEOF
		}
		if err != nil {
			return err
		}
		switch msg.Stream {
		case pb.ExecOutput_STDOUT, pb.ExecOutput_STDERR:
			n := min(len(msg.Data), projectOutputLimit-output.Len())
			output.Write(msg.Data[:n])
			if n < len(msg.Data) {
				result.Truncated = true
			}
		case pb.ExecOutput_EXIT:
			code := msg.ExitCode
			result.ExitCode = &code
			return nil
		}
	}
}

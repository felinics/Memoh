package transport_test

import (
	"bytes"
	"context"
	"io/fs"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/cli/toolcli"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type stubToolFileReader struct {
	data map[string][]byte
	err  error
	seen string
}

func (s *stubToolFileReader) ReadToolFile(_ context.Context, _ uuid.UUID, _ public.WorkspaceID, _ domain.ExecutionID, filePath string) ([]byte, error) {
	s.seen = filePath
	if s.err != nil {
		return nil, s.err
	}
	data, ok := s.data[filePath]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return data, nil
}

func TestManagedSessionSubmitReadsWorkspaceFileOnServer(t *testing.T) {
	t.Parallel()
	m := newCommandTool()
	reader := &stubToolFileReader{data: map[string][]byte{
		"shots/ui.png": {0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'},
	}}
	m.handler.SetToolFileReader(reader)

	resp, err := m.call(t.Context(), []string{"1"}, "session", "submit", "--file", "shots/ui.png", "--detail", "original")
	requireToolResult(t, resp, err, toolcli.Result{Stdout: []byte("{\"count\":1}\n")})
	if reader.seen != "shots/ui.png" || m.requested.Path != "session submit" || m.requested.File != "shots/ui.png" ||
		m.requested.FileName != "ui.png" || m.requested.Detail != "original" || !bytes.Equal(m.requested.FileData, reader.data["shots/ui.png"]) {
		t.Fatalf("unexpected managed submit request: seen=%q req=%+v", reader.seen, m.requested)
	}

	missingResp, missingErr := m.call(t.Context(), []string{"1"}, "session", "submit", "--media", "shots/missing.png")
	if missingErr != nil || missingResp.GetExitCode() != 65 {
		t.Fatalf("missing file should exit 65: resp=%v err=%v", missingResp, missingErr)
	}
}

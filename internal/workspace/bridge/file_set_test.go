package bridge

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/felinics/memoh/internal/workspace/bridgepb"
	"github.com/felinics/memoh/internal/workspace/bridgesvc"
)

func TestCreateFileSet(t *testing.T) {
	root := t.TempDir()
	client := newTestClient(t, bridgesvc.New(bridgesvc.Options{WorkspaceRoot: root}))
	data, err := os.OpenRoot(root)
	require.NoError(t, err)
	t.Cleanup(func() { _ = data.Close() })
	for _, name := range []string{"", "../escape", "/abs", "dir/nested", "a\\b", "a:b", "a\x00b", "."} {
		_, err := client.CreateFileSet(t.Context(), map[string][]byte{name: []byte("bad"), "ok": []byte("keep")})
		require.ErrorIs(t, err, ErrBadRequest)
	}
	files, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Empty(t, files)
	input := map[string][]byte{"one.js": []byte("ok"), "two.txt": []byte("hello")}
	var previous string
	for range 2 {
		dir, err := client.CreateFileSet(t.Context(), input)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(dir, "/data/delivery-"))
		require.NotEqual(t, previous, dir)
		previous = dir
		for name, want := range input {
			content, err := data.ReadFile(filepath.Join(filepath.Base(dir), name))
			require.NoError(t, err)
			require.Equal(t, want, content)
		}
	}
}

func TestCreateFileSetRejectsIncompleteOrOversizedSets(t *testing.T) {
	root := t.TempDir()
	client := newTestClient(t, bridgesvc.New(bridgesvc.Options{WorkspaceRoot: root}))
	for _, tc := range []struct {
		count int
		size  int
	}{{0, 0}, {65, 1}, {9, 1 << 20}} {
		files := make(map[string][]byte, tc.count)
		content := make([]byte, tc.size)
		for i := range tc.count {
			files[fmt.Sprintf("%d.txt", i)] = content
		}
		_, err := client.CreateFileSet(t.Context(), files)
		require.ErrorIs(t, err, ErrBadRequest)
	}
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Empty(t, entries)
}

// A pre-project bridge only knows ReadRawRequest.path. It must never
// receive an ordinary path as a fallback for a strict read.
type legacyProjectBridge struct {
	pb.UnimplementedContainerServiceServer
}

func (legacyProjectBridge) ReadRaw(req *pb.ReadRawRequest, _ pb.ContainerService_ReadRawServer) error {
	if req.GetPath() == "" {
		return status.Error(codes.InvalidArgument, "path is required")
	}
	return status.Error(codes.Internal, "unexpected unrestricted read")
}

func TestLegacyProjectBridgeRejectsStrictOperations(t *testing.T) {
	client := newTestClient(t, legacyProjectBridge{})
	_, err := client.ReadRegularData(t.Context(), "projects/one/source.js")
	require.ErrorIs(t, err, ErrBadRequest)
	_, err = client.CreateFileSet(t.Context(), map[string][]byte{"source.js": []byte("ok")})
	require.True(t, IsUnsupported(err))
}

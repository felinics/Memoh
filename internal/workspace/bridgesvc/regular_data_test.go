//go:build linux || darwin

package bridgesvc

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/felinics/memoh/internal/workspace/bridgepb"
)

func TestReadRegularData(t *testing.T) {
	root := t.TempDir()
	err := os.MkdirAll(filepath.Join(root, "project", "run"), 0o700)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "project", "run", "actual"), []byte("content"), 0o600))
	require.NoError(t, os.Symlink("actual", filepath.Join(root, "project", "run", "link")))
	require.NoError(t, os.Symlink("run", filepath.Join(root, "project", "linked-dir")))
	require.NoError(t, unix.Mkfifo(filepath.Join(root, "pipe"), 0o600))
	server := New(Options{WorkspaceRoot: root, AllowHostAbsolute: true})
	file, err := server.openRaw(&pb.ReadRawRequest{RegularDataPath: "project/run/actual"})
	require.NoError(t, err)
	contents, err := io.ReadAll(file)
	require.NoError(t, file.Close())
	require.NoError(t, err)
	require.Equal(t, "content", string(contents))
	for name, want := range map[string]codes.Code{
		"/absolute":                 codes.InvalidArgument,
		"../sibling":                codes.InvalidArgument,
		"project/run/link":          codes.PermissionDenied,
		"project/linked-dir/actual": codes.PermissionDenied,
		"project/run":               codes.PermissionDenied,
		"pipe":                      codes.PermissionDenied,
		"missing":                   codes.NotFound,
	} {
		_, err := server.openRaw(&pb.ReadRawRequest{RegularDataPath: name})
		require.Equal(t, want, status.Code(err), name)
	}
	_, err = server.openRaw(&pb.ReadRawRequest{Path: "ordinary", RegularDataPath: "strict"})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

package handlers

import (
	"errors"
	"io"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	pb "github.com/felinics/memoh/internal/workspace/bridgepb"
)

func TestProjectCheckRequiresModuleAndTest(t *testing.T) {
	canTest := func(names ...string) bool {
		files := map[string][]byte{}
		for _, name := range names {
			files[name] = []byte("content")
		}
		return supportsProjectTests(files)
	}
	require.True(t, canTest("index.mjs", "index.test.mjs"))
	require.True(t, canTest("index.mjs", "index.test.mjs", "README.md", "parse.mjs", "cli.mjs", "sample.txt"))
	require.False(t, canTest())
	require.False(t, canTest("index.mjs"))
	require.False(t, canTest("index.test.mjs", "README.md"))
	for _, name := range []string{"package.json", "app.js", "index.html", "example.patch", "extension.node"} {
		require.False(t, canTest("index.mjs", "index.test.mjs", name))
	}
}

func TestProjectCheckRequiresFreshDeliveryPath(t *testing.T) {
	id := "ff63a663-2d0d-4543-86df-cd352428ff1d"
	dir := "/data/delivery-" + id
	require.True(t, projectTestDirectory(dir))
	for _, other := range []string{"", id, "/data", "/data/" + id, dir + "/..", dir + "/sub", dir + " ", dir + "x"} {
		require.False(t, projectTestDirectory(other))
	}
}

func TestProjectTestOutputNeedsExplicitExit(t *testing.T) {
	result := &projectTestResult{}
	frames := []*pb.ExecOutput{
		{Stream: pb.ExecOutput_STDOUT, Data: []byte("start\n")},
		{Stream: pb.ExecOutput_HEARTBEAT},
		{Stream: pb.ExecOutput_STDERR, Data: []byte("assertion failed\n")},
		{Stream: pb.ExecOutput_EXIT, ExitCode: 1},
	}
	recv := func() (*pb.ExecOutput, error) {
		if len(frames) == 0 {
			return nil, io.EOF
		}
		frame := frames[0]
		frames = frames[1:]
		return frame, nil
	}
	require.NoError(t, collectTestOutput(recv, result))
	require.Equal(t, "start\nassertion failed\n", result.Output)
	require.NotNil(t, result.ExitCode)
	require.Equal(t, int32(1), *result.ExitCode)
	require.False(t, result.Truncated)
	result = &projectTestResult{}
	require.ErrorIs(t, collectTestOutput(recv, result), io.ErrUnexpectedEOF)
	require.Nil(t, result.ExitCode)
	result = &projectTestResult{}
	frames = []*pb.ExecOutput{
		{Stream: pb.ExecOutput_STDOUT, Data: []byte(strings.Repeat("a", projectOutputLimit-1) + "β")},
		{Stream: pb.ExecOutput_STDERR, Data: []byte("truncated")},
		{Stream: pb.ExecOutput_EXIT},
	}
	require.NoError(t, collectTestOutput(recv, result))
	require.True(t, result.Truncated)
	require.True(t, utf8.ValidString(result.Output))
	require.NotContains(t, result.Output, "truncated")
	require.NotNil(t, result.ExitCode)
	require.Zero(t, *result.ExitCode)
	lost := errors.New("disconnected")
	result = &projectTestResult{}
	require.ErrorIs(t, collectTestOutput(func() (*pb.ExecOutput, error) { return nil, lost }, result), lost)
	require.Nil(t, result.ExitCode)
}

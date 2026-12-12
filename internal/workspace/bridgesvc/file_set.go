package bridgesvc

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/felinics/memoh/internal/workspace/bridgepb"
)

// CreateFileSet stages a bounded set of reviewed files in a new directory.
// The caller cannot select an existing destination or provide an archive to
// extract. Receive the entire set before touching the data mount.
func (s *Server) CreateFileSet(stream pb.ContainerService_CreateFileSetServer) error {
	const maxBytes = 8 << 20
	files := make(map[string][]byte)
	total := 0
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := req.GetPath()
		if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "/\\:") || strings.IndexByte(name, 0) >= 0 {
			return status.Error(codes.InvalidArgument, "expected a filename")
		}
		if _, ok := files[name]; ok {
			return status.Error(codes.InvalidArgument, "duplicate filename")
		}
		total += len(req.GetContent())
		if total > maxBytes || len(files) >= 64 {
			return status.Error(codes.InvalidArgument, "file set is too large")
		}
		files[name] = req.GetContent()
	}
	if len(files) == 0 {
		return status.Error(codes.InvalidArgument, "expected files")
	}
	if err := contextStatusError(stream.Context()); err != nil {
		return err
	}
	dir, err := writeFileSet(s.resolvePath(s.dataMount), files)
	if err != nil {
		return status.Errorf(codes.Internal, "create file set: %v", err)
	}
	return stream.SendAndClose(&pb.CreateFileSetResponse{Path: filepath.Join(s.dataMount, dir)})
}

func writeFileSet(mount string, files map[string][]byte) (string, error) {
	root, err := os.OpenRoot(mount)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	name := "delivery-" + uuid.NewString()
	if err := root.Mkdir(name, 0o750); err != nil {
		return "", err
	}
	dir, err := root.OpenRoot(name)
	if err != nil {
		_ = root.Remove(name)
		return "", err
	}
	defer func() { _ = dir.Close() }()
	created := make([]string, 0, len(files))
	complete := false
	defer func() {
		if !complete {
			for _, file := range created {
				_ = dir.Remove(file)
			}
			_ = root.Remove(name)
		}
	}()
	for filename, data := range files {
		f, err := dir.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return "", err
		}
		created = append(created, filename)
		_, writeErr := f.Write(data)
		if err := errors.Join(writeErr, f.Close()); err != nil {
			return "", err
		}
	}
	complete = true
	return name, nil
}

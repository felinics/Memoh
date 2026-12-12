package bridge

import (
	"context"
	"errors"
	"io"

	pb "github.com/felinics/memoh/internal/workspace/bridgepb"
)

// CreateFileSet writes files side by side under a new data directory and
// returns its workspace path. The stream carries one message per file.
func (c *Client) CreateFileSet(ctx context.Context, files map[string][]byte) (string, error) {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.svc.CreateFileSet(streamCtx)
	if err != nil {
		return "", mapError(ctx, err)
	}
	for name, data := range files {
		if err := stream.Send(&pb.WriteFileRequest{Path: name, Content: data}); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return "", mapStreamError(stream, err)
		}
	}
	response, err := stream.CloseAndRecv()
	if err != nil {
		return "", mapError(ctx, err)
	}
	return response.GetPath(), nil
}

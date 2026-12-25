package link

import (
	"context"
	"errors"
	"math"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

var errViewerReply = errors.New("workspace link: invalid viewer reply")

// UpdateViewer scopes viewer state to the authenticated principal.
func (d *Daemon) UpdateViewer(ctx context.Context, t domain.Terminal, in domain.UpdateViewerInput) error {
	v := &linkv1.ViewerUpdate{ViewerId: in.PrincipalID.String() + ":" + in.ViewerID.String(), Session: in.Session, Seq: in.Seq, Detach: in.Detach, Size: linkSize(in.Size)}
	reply, err := d.viewerCall(ctx, t, &linkv1.Command{Kind: linkv1.CommandKind_COMMAND_KIND_UPDATE_VIEWER, Viewer: v})
	if err != nil {
		return err
	}
	if reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK || reply.GetViewerDelta() != nil {
		return errViewerReply
	}
	return nil
}

// ReadViewer returns one contiguous record, a gap, or an empty read.
func (d *Daemon) ReadViewer(ctx context.Context, t domain.Terminal, after uint64) (domain.ViewerFrame, error) {
	reply, err := d.viewerCall(ctx, t, &linkv1.Command{Kind: linkv1.CommandKind_COMMAND_KIND_READ_VIEWER, AfterSeq: after})
	if err != nil {
		return domain.ViewerFrame{}, err
	}
	delta := reply.GetViewerDelta()
	if delta != nil && reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
		return domain.ViewerFrame{}, errViewerReply
	}
	switch reply.GetStatus() {
	case linkv1.ReplyStatus_REPLY_STATUS_OK:
		if delta == nil {
			return domain.ViewerFrame{}, nil
		}
		frame, decodeErr := viewerRecord(delta, after)
		if after == 0 && frame.Size != t.PTY {
			return domain.ViewerFrame{}, errViewerReply
		}
		return frame, decodeErr
	case linkv1.ReplyStatus_REPLY_STATUS_FINAL:
		return domain.ViewerFrame{EOF: true}, nil
	case linkv1.ReplyStatus_REPLY_STATUS_SNAPSHOT_REQUIRED:
		return domain.ViewerFrame{SnapshotRequired: true}, nil
	case linkv1.ReplyStatus_REPLY_STATUS_INVALID_CURSOR:
		return domain.ViewerFrame{}, process.ErrInvalidCursor
	default:
		return domain.ViewerFrame{}, errViewerReply
	}
}

func (d *Daemon) viewerCall(ctx context.Context, t domain.Terminal, cmd *linkv1.Command) (*linkv1.CommandReply, error) {
	c, err := d.route(t.TenantID, t.WorkspaceID)
	if err != nil {
		return nil, err
	}
	if c.assignment.StartSequence != t.BootSequence || c.credentialID != t.CredentialID || !c.supportsPTY {
		return nil, process.ErrBootChanged
	}
	cmd.TerminalId, cmd.StartSequence = t.ID.String(), t.BootSequence
	reply, err := c.call(ctx, cmd)
	if err != nil {
		return nil, err
	}
	if reply.GetStatus() == linkv1.ReplyStatus_REPLY_STATUS_NOT_FOUND {
		return nil, public.ErrNotFound()
	}
	return reply, nil
}

func viewerRecord(delta *linkv1.ViewerDelta, after uint64) (domain.ViewerFrame, error) {
	if after == math.MaxUint64 || delta.GetSeq() != after+1 {
		return domain.ViewerFrame{}, errViewerReply
	}
	out, size := delta.GetOutput(), delta.GetSize()
	if size == nil {
		if after == 0 || len(out) == 0 || len(out) > 4096 {
			return domain.ViewerFrame{}, errViewerReply
		}
		return domain.ViewerFrame{Seq: delta.GetSeq(), Output: out}, nil
	}
	rows, cols := size.GetRows(), size.GetCols()
	if len(out) > 0 || rows < 1 || cols < 1 || rows > domain.MaxPTYDimension || cols > domain.MaxPTYDimension {
		return domain.ViewerFrame{}, errViewerReply
	}
	return domain.ViewerFrame{Seq: delta.GetSeq(), Size: domain.PTYSize{Rows: int32(rows), Cols: int32(cols)}}, nil
}

func linkSize(size domain.PTYSize) *linkv1.PtySize {
	if size.Rows < 1 || size.Cols < 1 || size.Rows > domain.MaxPTYDimension || size.Cols > domain.MaxPTYDimension {
		return nil
	}
	return &linkv1.PtySize{Rows: uint32(size.Rows), Cols: uint32(size.Cols)}
}

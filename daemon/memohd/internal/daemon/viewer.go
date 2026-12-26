package daemon

import (
	"context"
	"errors"
	"io"
	"math"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/terminal"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

func (d *Daemon) viewer(ctx context.Context, cmd upstream.Command) upstream.Reply {
	if cmd.StartSeq != d.seq() {
		return upstream.Reply{Status: upstream.ReplyStaleBoot}
	}
	if cmd.Kind == upstream.CommandUpdateViewer {
		v := cmd.Viewer
		update := terminal.ViewerUpdate{ViewerID: v.ViewerID, Session: v.Session, Seq: v.Seq, Detach: v.Detach}
		if !v.Detach {
			size, err := ptySize(v.Size)
			if err != nil {
				return errorReply(err)
			}
			update.Size = size
		}
		if err := d.mgr.UpdateViewer(ctx, cmd.TerminalID, update); err != nil {
			return viewerError(err)
		}
		return upstream.Reply{Status: upstream.ReplyOK}
	}
	delta, err := d.mgr.ReadViewer(cmd.TerminalID, cmd.AfterSeq)
	if err != nil {
		return viewerError(err)
	}
	reply := upstream.Reply{Status: upstream.ReplyOK}
	if delta.Seq != 0 {
		reply.ViewerDelta = &upstream.ViewerDelta{
			Seq: delta.Seq, Output: []byte(delta.Output),
			Size: upstream.PTYSize{Rows: uint32(delta.Size.Rows), Cols: uint32(delta.Size.Cols)},
		}
	}
	return reply
}

func viewerError(err error) upstream.Reply {
	switch {
	case errors.Is(err, terminal.ErrSnapshotRequired):
		return upstream.Reply{Status: upstream.ReplySnapshotRequired}
	case errors.Is(err, terminal.ErrInvalidCursor):
		return upstream.Reply{Status: upstream.ReplyInvalidCursor}
	case errors.Is(err, terminal.ErrNotInteractive):
		return upstream.Reply{Status: upstream.ReplyNotFound}
	case errors.Is(err, io.EOF):
		return upstream.Reply{Status: upstream.ReplyFinal}
	default:
		return errorReply(err)
	}
}

// Check both dimensions before narrowing them to the native PTY size.
func ptySize(s upstream.PTYSize) (proc.Size, error) {
	if s.Rows < 1 || s.Cols < 1 || s.Rows > math.MaxInt16 || s.Cols > math.MaxInt16 {
		return proc.Size{}, terminal.ErrInvalidViewer
	}
	return proc.Size{Rows: uint16(s.Rows), Cols: uint16(s.Cols)}, nil
}

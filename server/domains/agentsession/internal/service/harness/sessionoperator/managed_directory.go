package sessionoperator

import (
	"context"
	"encoding/json/v2"
	"errors"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	managedRename    = "session rename"
	managedArchive   = "session archive"
	managedUnarchive = "session unarchive"
)

func managedDirectoryReceipt(conversation uuid.UUID, path, title string) ([]byte, error) {
	if path == managedRename {
		return json.Marshal(struct {
			ConversationID string `json:"conversation_id"`
			Name           string `json:"name"`
		}{conversation.String(), title})
	}
	return json.Marshal(struct {
		ConversationID string `json:"conversation_id"`
		Archived       bool   `json:"archived"`
	}{conversation.String(), path == managedArchive})
}

// managedDirectoryWrite leaves an open turn, its lease and its queue alone.
func (s *Operator) managedDirectoryWrite(ctx context.Context, caller op.ManagedAskCaller, origin, view managedAskView, req op.ManagedRequest) ([]byte, error) {
	var title string
	err := s.pool.WithinTenantTx(ctx, caller.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		if err := s.store.LockManagedDirectory(ctx, tx, origin.session, view.session); err != nil {
			return err
		}
		if needsAncestorCheck(origin, view) {
			if err := s.rejectAncestor(ctx, tx, origin, view); err != nil {
				return err
			}
		}
		now := time.Now().UTC()
		switch req.Path {
		case managedRename:
			var err error
			title, err = s.store.RenameOwnedConversation(ctx, tx, caller.TenantID, caller.ActorID, view.conversation, view.session.ID, req.Name, now)
			return err
		case managedArchive, managedUnarchive:
			return s.store.SetConversationArchived(ctx, tx, caller.TenantID, caller.ActorID, view.conversation, view.session.ID, req.Path == managedArchive, now)
		default:
			return managedAskDenied()
		}
	})
	if errors.Is(err, store.ErrTurnConflict) {
		return nil, managedAskDenied()
	}
	if err != nil {
		return nil, managedWriteError(err)
	}
	return managedDirectoryReceipt(view.conversation, req.Path, title)
}

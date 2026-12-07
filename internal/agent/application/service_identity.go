package application

import (
	"context"
	"strings"
)

// resolveKnownDisplayName returns the best available display name for the
// request identity without falling back to the generic "User" label.
func (s *Service) resolveKnownDisplayName(ctx context.Context, req ChatRequest) string {
	if name := strings.TrimSpace(req.DisplayName); name != "" {
		return name
	}
	if s.queries == nil {
		return ""
	}
	channelIdentityID := strings.TrimSpace(req.SourceChannelIdentityID)
	if channelIdentityID != "" {
		if pgID, err := parseServiceUUID(channelIdentityID); err == nil {
			if ci, err := s.queries.GetChannelIdentityByID(ctx, pgID); err == nil && ci.DisplayName.Valid {
				if name := strings.TrimSpace(ci.DisplayName.String); name != "" {
					return name
				}
			}
		}
	}
	// Web chat (and account-scoped continuations such as retry, edit, and queue
	// turns) authenticate against `users` rather than `channel_identities`.
	// Fall back to the account's display_name (or username) when no channel
	// identity display name is available.
	userID := strings.TrimSpace(req.UserID)
	if userID != "" {
		if name := s.resolveUserDisplayName(ctx, userID); name != "" {
			return name
		}
	}
	if channelIdentityID != "" && channelIdentityID != userID {
		if name := s.resolveUserDisplayName(ctx, channelIdentityID); name != "" {
			return name
		}
	}
	return ""
}

func (s *Service) resolveUserDisplayName(ctx context.Context, userID string) string {
	pgID, err := parseServiceUUID(userID)
	if err != nil {
		return ""
	}
	user, err := s.queries.GetUserByID(ctx, pgID)
	if err != nil {
		return ""
	}
	if user.DisplayName.Valid {
		if name := strings.TrimSpace(user.DisplayName.String); name != "" {
			return name
		}
	}
	if user.Username.Valid {
		if name := strings.TrimSpace(user.Username.String); name != "" {
			return name
		}
	}
	return ""
}

// resolveDisplayName returns the best available display name for the request identity.
func (s *Service) resolveDisplayName(ctx context.Context, req ChatRequest) string {
	if name := s.resolveKnownDisplayName(ctx, req); name != "" {
		return name
	}
	return "User"
}

func (s *Service) isExistingChannelIdentityID(ctx context.Context, id string) bool {
	if s.queries == nil {
		return false
	}
	pgID, err := parseServiceUUID(id)
	if err != nil {
		return false
	}
	_, err = s.queries.GetChannelIdentityByID(ctx, pgID)
	return err == nil
}

func (s *Service) isExistingUserID(ctx context.Context, id string) bool {
	if s.queries == nil {
		return false
	}
	pgID, err := parseServiceUUID(id)
	if err != nil {
		return false
	}
	_, err = s.queries.GetUserByID(ctx, pgID)
	return err == nil
}

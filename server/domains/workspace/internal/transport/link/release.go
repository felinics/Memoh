package link

import (
	"context"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// SetMinimumClientRelease changes the user machine release floor without
// interrupting active streams.
func (s *Service) SetMinimumClientRelease(minimum uint64) {
	s.minimumClientRelease.Store(minimum)
}

func (s *Service) requiredRelease(credential domain.CredentialID, installed uint64) uint64 {
	minimum := s.minimumClientRelease.Load()
	if credential.IsZero() || installed >= minimum {
		return 0
	}
	return minimum
}

func (c *serverConn) rejectOutdated(ctx context.Context, workspace public.WorkspaceID, instance string, minimum uint64) error {
	err := c.service.connections.CheckMachineUpgrade(ctx, connection.AllocateInput{
		TenantID: c.entry.TenantID, CredentialID: c.entry.CredentialID, WorkspaceID: workspace, InstanceID: instance,
	})
	return c.requireUpgrade(minimum, err)
}

func (c *serverConn) heartbeat(ctx context.Context, hb *linkv1.Heartbeat) error {
	liveIDs, err := parseLiveBatch(hb.GetLiveExecutionIds())
	if err != nil {
		return err
	}
	minimum := c.service.requiredRelease(c.entry.CredentialID, c.clientRelease)
	if minimum != 0 {
		checkCtx, cancel := context.WithTimeout(ctx, credentialCheckTimeout)
		defer cancel()
		if err := c.service.connections.CheckMachineInput(checkCtx, c.entry.Assignment, c.entry.CredentialID); err != nil {
			return err
		}
		return c.requireUpgrade(minimum, nil)
	}
	c.renewLive(ctx, liveIDs)
	return c.send(ctx, &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
}

func (c *serverConn) requireUpgrade(minimum uint64, checkErr error) error {
	if checkErr != nil {
		return checkErr
	}
	c.once.Do(func() {
		c.upgradeMinimum = minimum
		close(c.done)
	})
	return nil
}

func (c *serverConn) terminalResponse(reason linkv1.CloseReason) *linkv1.ConnectResponse {
	if reason == linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED && c.upgradeMinimum != 0 {
		return &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_UpgradeRequired{
			UpgradeRequired: &linkv1.UpgradeRequired{MinimumRelease: c.upgradeMinimum},
		}}
	}
	return &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Close{Close: &linkv1.Close{Reason: reason}}}
}

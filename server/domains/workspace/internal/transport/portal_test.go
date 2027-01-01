package transport

import (
	"testing"
	"uuid"

	v1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/pairing"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestPortalDeviceProjectionVisibility(t *testing.T) {
	t.Parallel()
	var view pairing.PortalView
	view.EnrollmentID, view.TenantID = uuid.NewV7(), uuid.NewV7()
	view.Hostname, view.DeviceName, view.Workdir = "host", "device", "/private"
	for _, state := range []string{"ISSUED", "AWAITING_APPROVAL", "APPROVED", "CLAIMED_BOUND", "COMPLETE", "DENIED", "CANCELED", "EXPIRED", "CONFIRM_EXPIRED"} {
		view.State = state
		got := portalProjection(view)
		if got.GetState().String() != "PORTAL_ENROLLMENT_STATE_"+state {
			t.Fatalf("incorrect state %s", state)
		}
		switch state {
		case "AWAITING_APPROVAL", "APPROVED", "CLAIMED_BOUND":
			if got.GetHostname() != view.Hostname || got.GetDeviceName() != view.DeviceName || got.GetWorkdir() != view.Workdir {
				t.Fatalf("missing device details in %s", state)
			}
		default:
			if got.GetHostname() != "" || got.GetDeviceName() != "" || got.GetWorkdir() != "" {
				t.Fatalf("device details exposed in %s", state)
			}
		}
	}
}

func TestExpectedTenantRejectsMalformedBeforeLookup(t *testing.T) {
	t.Parallel()
	h := NewPairingHandler(pairing.New(pairing.Dependencies{}))
	for _, id := range []string{uuid.NewV7().String(), public.NewWorkspaceID().String(), " ", "tnt_00000000000000000000000000"} {
		_, err := h.RedeemWorkspaceEnrollment(t.Context(), &v1.RedeemWorkspaceEnrollmentRequest{
			ExpectedTenantId: id, AttemptId: uuid.NewV4().String(), OwnerScope: v1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
		})
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	}
}

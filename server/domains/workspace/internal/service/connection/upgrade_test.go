package connection

import (
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

func TestOutdatedHandshakeChecksBoundInstance(t *testing.T) {
	t.Parallel()
	in := AllocateInput{TenantID: uuid.NewV7(), WorkspaceID: public.NewWorkspaceID(), CredentialID: domain.NewCredentialID(), InstanceID: "new"}
	other := public.NewWorkspaceID()
	_ = apperrtest.RequireCode(t, in.checkBinding(other, other), public.CodeWorkspaceMismatch)
	_ = apperrtest.RequireCode(t, in.checkBinding(in.WorkspaceID, other), public.CodeWorkspaceMismatch)
	_ = apperrtest.RequireCode(t, in.checkBinding(other, in.WorkspaceID), public.CodeWorkspaceMismatch)
	if err := in.checkBinding(in.WorkspaceID, in.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	missing := in
	missing.CredentialID = domain.CredentialID{}
	_, err := missing.machineInstance()
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	in.InstanceID = ""
	_, err = in.machineInstance()
	_ = apperrtest.RequireCode(t, err, public.CodeInvalidInput)

	// Whitespace must not let a superseded instance pass as a new one.
	in.InstanceID = " old \t"
	got, err := in.machineInstance()
	if err != nil || got.TenantID != in.TenantID || got.WorkspaceID != in.WorkspaceID || got.InstanceID != "old" {
		t.Fatalf("wrong instance lookup: %+v, %v", got, err)
	}
}

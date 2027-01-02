package sessionoperator

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/media"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/storage"
)

type fakeManagedACPService struct {
	probeErr  error
	lastProbe llm.ProbeACPProviderInput
	createdID llm.ProviderID
}

func (*fakeManagedACPService) ListProviders(context.Context, llm.ListProvidersParams) (llm.ProviderPage, error) {
	return llm.ProviderPage{}, nil
}

func (*fakeManagedACPService) GetProvider(context.Context, uuid.UUID, llm.ProviderID) (llm.Provider, error) {
	return llm.Provider{}, nil
}

func (*fakeManagedACPService) ListModels(context.Context, uuid.UUID, llm.ProviderID) (llm.ModelCatalog, error) {
	return llm.HTTPModelCatalog{}, nil
}

func (*fakeManagedACPService) ProbeProvider(context.Context, llm.ProbeProviderInput) (llm.ProbeResult, error) {
	return llm.ProbeResult{}, nil
}

func (f *fakeManagedACPService) CreateProvider(_ context.Context, in llm.CreateProviderInput) (llm.Provider, error) {
	return llm.Provider{
		ID:          f.createdID,
		TenantID:    in.TenantID,
		DisplayName: in.DisplayName,
		OwnerScope:  in.OwnerScope,
		OwnerUserID: in.OwnerUserID,
		Config:      in.Config,
		Enabled:     true,
	}, nil
}

func (*fakeManagedACPService) DeleteProvider(context.Context, uuid.UUID, llm.ProviderID) error {
	return nil
}

func (f *fakeManagedACPService) ProbeACPProvider(_ context.Context, in llm.ProbeACPProviderInput) (llm.Provider, error) {
	f.lastProbe = in
	if f.probeErr != nil {
		return llm.Provider{}, f.probeErr
	}
	return llm.Provider{ID: in.ProviderID, TenantID: in.TenantID, Enabled: true}, nil
}

func TestRunManagedACPAddDoesNotSwallowProbeErrorAndForwardsCwd(t *testing.T) {
	t.Parallel()
	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()
	provID := llm.NewProviderID()
	svc := &fakeManagedACPService{
		createdID: provID,
		probeErr:  apperr.New(apperr.KindDependency, llm.CodeUpstreamFailed, "acp command exited 127"),
	}
	operator := New(nil, nil, nil, nil, nil).WithManagedProviders(svc)
	caller := op.ManagedAskCaller{TenantID: tenantID, ActorID: actorID}
	req := op.ManagedRequest{
		Path:    managedACPClientAdd,
		Label:   "broken-acp",
		Env:     "ws_1",
		Command: "/nonexistent-acp",
		Cwd:     "subdir",
		Probe:   true,
	}
	_, err := operator.runManagedACPAdd(t.Context(), caller, req)
	if err == nil {
		t.Fatal("runManagedACPAdd with Probe=true silently swallowed probeErr")
	}
	if !errors.Is(err, svc.probeErr) {
		t.Fatalf("runManagedACPAdd err = %v, want %v", err, svc.probeErr)
	}
	if svc.lastProbe.WorkingDirectory != "subdir" || svc.lastProbe.ProviderID != provID || svc.lastProbe.ActorID != actorID {
		t.Fatalf("unexpected probe input: %+v", svc.lastProbe)
	}
}

func TestManagedSubmitFileAcceptsOversizeAttachmentWhenMediaStoreConfigured(t *testing.T) {
	t.Parallel()
	st, closeStore, err := storage.NewStore(storage.StoreConfig{
		Driver: storage.DriverLocal,
		Local:  storage.LocalConfig{Dir: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("storage.NewStore: %v", err)
	}
	t.Cleanup(func() { _ = closeStore() })

	oversize := make([]byte, media.MaxInlineDataURLBytes+1024)
	for i := range oversize {
		oversize[i] = 'a'
	}
	caller := op.ManagedAskCaller{
		TenantID:  uuid.NewV7(),
		ActorID:   uuid.NewV7(),
		SessionID: public.NewSessionID().String(),
	}
	req := op.ManagedRequest{
		Path:     "session submit",
		Target:   public.NewSessionID().String(),
		Message:  "check file",
		File:     "big.txt",
		FileName: "big.txt",
		FileData: oversize,
	}

	withoutStore := New(nil, nil, nil, nil, nil)
	if _, submitErr := withoutStore.prepareManagedSubmit(caller, req, 1, 0); submitErr == nil {
		t.Fatal("expected inline limit failure when mediaStore is nil")
	}

	withStore := New(nil, nil, nil, nil, nil).WithMediaStore(media.NewStore(st))
	sub, err := withStore.prepareManagedSubmit(caller, req, 1, 0)
	if err != nil {
		t.Fatalf("prepareManagedSubmit with MediaStore failed: %v", err)
	}
	if len(sub.managedUpload) != len(oversize) {
		t.Fatalf("managedUpload len = %d, want %d", len(sub.managedUpload), len(oversize))
	}
	if err := withStore.persistManagedAttachment(t.Context(), caller.TenantID, &sub); err != nil {
		t.Fatalf("persistManagedAttachment: %v", err)
	}
	if sub.input.Attachments[0].StorageKey == "" {
		t.Fatal("expected non-empty StorageKey after MediaStore upload")
	}
}

package bootstrap

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/storage"
)

func TestSplitAgentMediaStorage(t *testing.T) {
	t.Parallel()
	cfg, ext := connectorConfig()
	cfg.AgentMediaStorage.Driver = storage.DriverLocal
	cfg.AgentMediaStorage.Local.Dir = t.TempDir()
	api := assembleTestHost(t, cfg, Extension{Role: app.RoleBusinessAPI})
	connector := assembleTestHost(t, cfg, ext)
	worker := DefaultAgentWorkerConfig()
	worker.Env, worker.AgentMediaStorage = cfg.Env, cfg.AgentMediaStorage
	store, closeStore, err := resolveAgentMediaStorage(worker.AgentMediaStorage, worker.Env, worker.Security, nil, nil, nil)
	if err != nil || store == nil || closeStore == nil {
		t.Fatalf("open worker store: %v", err)
	}
	t.Cleanup(func() { _ = closeStore() })
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	ctx := authctxtest.WithCustomer(t.Context(), actor, tenant, sessionpub.PermChatUse)
	data := []byte("%PDF-1.7\nsample")
	var key string
	for _, host := range []*Assembly{api, connector} {
		att, uploadErr := host.AgentSession.Operator().UploadAttachment(ctx, op.UploadAttachmentInput{
			TenantID: tenant, ActorID: actor, Filename: "note.pdf", ContentType: "application/pdf", Data: data,
		})
		if uploadErr != nil || att.StorageKey == "" || att.URL != "" {
			t.Fatalf("expected stored attachment: %v", uploadErr)
		}
		key = att.StorageKey
		body, _, getErr := store.GetObject(ctx, att.StorageKey)
		if getErr != nil {
			t.Fatal(getErr)
		}
		got, readErr := io.ReadAll(body)
		_ = body.Close()
		if readErr != nil || !bytes.Equal(got, data) {
			t.Fatalf("worker attachment read: %v", readErr)
		}
	}
	asm, err := AssembleAgentWorker(worker, AgentWorkerDeps{AgentMediaStorage: store})
	if err != nil {
		t.Fatal(err)
	}
	if err = asm.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = store.HeadObject(ctx, key); err != nil {
		t.Fatalf("worker closed caller-owned store: %v", err)
	}
}

func TestWorkerMediaConfigFailsClosed(t *testing.T) {
	t.Parallel()
	cfg := DefaultAgentWorkerConfig()
	cfg.Env = "test"
	for _, invalid := range []storage.StoreConfig{
		{Driver: storage.DriverLocal},
		{S3: storage.S3StoreConfig{Bucket: "partial"}},
		{Driver: storage.DriverLocal, Local: storage.LocalConfig{Dir: t.TempDir()}, PublicBaseURL: "https://public.example.com"},
	} {
		cfg.AgentMediaStorage = invalid
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "agent_media_storage") {
			t.Fatalf("missing config error: %v", err)
		}
		if worker, err := AssembleAgentWorker(cfg, AgentWorkerDeps{}); worker != nil || err == nil || !strings.Contains(err.Error(), "agent_media_storage") {
			t.Fatalf("missing assembly error: %v", err)
		}
	}
}

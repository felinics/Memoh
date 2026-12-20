package notifications_test

import (
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/notifications"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

type customInboxPayload struct {
	Code string
}

func (customInboxPayload) InboxTemplateID() string { return "inbox.custom_notice.v1" }

func TestModuleOfflineWiringAndOrthogonalContracts(t *testing.T) {
	t.Parallel()

	mod := notifications.New(notifications.Config{}, notifications.Dependencies{})
	if mod.InAppWriter() == nil {
		t.Fatal("InAppWriter() is nil")
	}
	if mod.PreferenceReader() == nil {
		t.Fatal("PreferenceReader() is nil")
	}
	if mod.ChannelPreferenceWriter() == nil {
		t.Fatal("ChannelPreferenceWriter() is nil")
	}
	if mod.CategoryRegistry() == nil || mod.ChannelRegistry() == nil {
		t.Fatal("CategoryRegistry or ChannelRegistry is nil")
	}
	if mod.InboxTemplateRegistry() == nil || mod.Catalog() == nil {
		t.Fatal("InboxTemplateRegistry or Catalog is nil")
	}

	// Verify orthogonal app lifecycle interfaces: OSS notifications owns customer inbox, events, and retention cleanup.
	var anyMod any = mod
	if _, ok := anyMod.(app.PublicMounter); !ok {
		t.Fatal("Module must implement app.PublicMounter")
	}
	if _, ok := anyMod.(app.EventRegistrar); !ok {
		t.Fatal("Module must implement app.EventRegistrar")
	}
	if _, ok := anyMod.(app.WorkerRegistrar); !ok {
		t.Fatal("Module must implement app.WorkerRegistrar")
	}
	if _, ok := anyMod.(app.FeatureProvider); !ok {
		t.Fatal("Module must implement app.FeatureProvider")
	}
	if !slices.Equal(mod.SiteFeatures(), []string{"notifications.in_app"}) {
		t.Fatalf("SiteFeatures() = %v, want [notifications.in_app]", mod.SiteFeatures())
	}
	if _, ok := anyMod.(app.AdminMounter); ok {
		t.Fatal("OSS notifications Module must NOT implement app.AdminMounter")
	}
	rpcContributor, ok := anyMod.(app.RolePermissionContributor)
	if !ok {
		t.Fatal("OSS notifications Module must implement app.RolePermissionContributor for account inbox PAT scopes")
	}
	perms := rpcContributor.RolePermissions()
	wantAccountPerms := []authctx.Permission{public.PermInboxRead, public.PermInboxWrite}
	if !slices.Equal(perms.AccountPerms, wantAccountPerms) {
		t.Fatalf("RolePermissions().AccountPerms = %v, want %v", perms.AccountPerms, wantAccountPerms)
	}
	if len(perms.StaffRoles) != 0 || len(perms.TenantRoles) != 0 {
		t.Fatalf("OSS notifications must contribute zero StaffRoles/TenantRoles, got staff=%v tenant=%v", perms.StaffRoles, perms.TenantRoles)
	}
	if _, ok := anyMod.(app.Closer); ok {
		t.Fatal("OSS notifications Module must NOT implement app.Closer")
	}

	// Verify built-in inbox templates and preview rendering.
	ids := mod.RegisteredInboxTemplateIDs()
	wantIDs := []string{public.TemplateInboxSecurityAlertV1, public.TemplateInboxSystemNoticeV1}
	if !slices.Equal(ids, wantIDs) {
		t.Fatalf("RegisteredInboxTemplateIDs() = %v, want %v", ids, wantIDs)
	}
	loc, rendered, err := mod.RenderInboxPreview(public.LocaleZhCN, public.SystemNoticeInboxPayload{
		Title: "Scheduled Check",
		Body:  "Everything is healthy.",
	})
	if err != nil {
		t.Fatalf("RenderInboxPreview failed: %v", err)
	}
	if loc != public.LocaleZhCN || rendered.Title != "Scheduled Check" || rendered.Body != "Everything is healthy." {
		t.Fatalf("unexpected preview result: loc=%q rendered=%+v", loc, rendered)
	}

	// Verify public RPC mounting (8 customer RPCs with PAT account scopes, zero webhooks).
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	router := httpkit.NewRouter()
	mod.RegisterPublic(reg, router)
	if err := reg.ValidateAllAnnotated(); err != nil {
		t.Fatalf("ValidateAllAnnotated failed: %v", err)
	}
	wantProcs := map[string]authctx.Permission{
		notificationsv1connect.NotificationServiceGetUnreadCountProcedure:    public.PermInboxRead,
		notificationsv1connect.NotificationServiceListInboxItemsProcedure:    public.PermInboxRead,
		notificationsv1connect.NotificationServiceMarkInboxItemReadProcedure: public.PermInboxWrite,
		notificationsv1connect.NotificationServiceMarkAllInboxReadProcedure:  public.PermInboxWrite,
		notificationsv1connect.NotificationServiceDeleteInboxItemProcedure:   public.PermInboxWrite,
		notificationsv1connect.NotificationServiceGetPreferencesProcedure:    public.PermInboxRead,
		notificationsv1connect.NotificationServiceUpdatePreferencesProcedure: public.PermInboxWrite,
		notificationsv1connect.NotificationServiceResetPreferencesProcedure:  public.PermInboxWrite,
	}
	procs := reg.Procedures()
	if len(procs) != len(wantProcs) {
		t.Fatalf("public procedure count = %d, want %d (%+v)", len(procs), len(wantProcs), procs)
	}
	for _, p := range procs {
		wantPerm, ok := wantProcs[p.Procedure]
		if !ok || p.Plane != commonv1.Plane_PLANE_CUSTOMER || p.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED ||
			p.Scope != commonv1.AuthScope_AUTH_SCOPE_ACCOUNT || !p.AllowMachine || p.Permission != wantPerm {
			t.Fatalf("unexpected notification procedure metadata: %+v (want perm=%q, allow_machine=true)", p, wantPerm)
		}
	}

	// Verify event subscribers (user erasure, security alert inbox, tenant orphan cleanup).
	subReg := events.NewSubscriberRegistry()
	mod.RegisterEventSubscribers(subReg)
	if subReg.Count() != 3 {
		t.Fatalf("registered subscriber count = %d, want 3", subReg.Count())
	}
	if _, ok := subReg.Lookup("notifications.inbox.user_erasure", iampub.EventUserDeletedV1); !ok {
		t.Fatal("missing notifications.inbox.user_erasure subscriber")
	}
	if _, ok := subReg.Lookup("notifications.inbox.security_alert", iampub.EventSecurityAlertV1); !ok {
		t.Fatal("missing notifications.inbox.security_alert subscriber")
	}
	if _, ok := subReg.Lookup("notifications.inbox.tenant_cleanup", iampub.EventTenantDeletedV1); !ok {
		t.Fatal("missing notifications.inbox.tenant_cleanup subscriber")
	}

	// Verify periodic retention cleanup registration on the maintenance queue.
	workerReg := kerneljobs.NewRegistry()
	mod.RegisterWorkers(workerReg)
	if err := workerReg.Validate(10 * time.Minute); err != nil {
		t.Fatalf("workerReg.Validate failed: %v", err)
	}
	if !slices.Contains(workerReg.PeriodicIDs(), notifications.PeriodicInboxPurgeID) {
		t.Fatalf("PeriodicIDs() = %v, want %q", workerReg.PeriodicIDs(), notifications.PeriodicInboxPurgeID)
	}
}

func TestModuleSPIExtensions(t *testing.T) {
	t.Parallel()

	const (
		customCategory public.Category = "BILLING_ALERTS"
		customChannel  public.Channel  = "webhook"
	)

	packFS := fstest.MapFS{
		"inbox.custom_notice.v1.title.tmpl": {Data: []byte(`{{ .AppName }} Notice {{ .Code }}`)},
		"inbox.custom_notice.v1.body.tmpl":  {Data: []byte(`Code={{ .Code }}`)},
	}

	mod := notifications.New(notifications.DefaultConfig(), notifications.Dependencies{
		Extension: notifspi.Extension{
			ExtraCategories: []notifspi.CategorySpec{{
				Category:        customCategory,
				OptOutPolicy:    public.OptOutConfigurable,
				DefaultChannels: map[public.Channel]bool{public.ChannelInApp: true, customChannel: false},
			}},
			ExtraChannels: []notifspi.PreferenceChannel{{
				Channel:        customChannel,
				DefaultEnabled: false,
			}},
			InboxTemplatePacks: []notifspi.InboxTemplatePack{{
				Name:           "custom-pack",
				TemplatesFS:    packFS,
				TemplateIDs:    []string{"inbox.custom_notice.v1"},
				SamplePayloads: map[string]any{"inbox.custom_notice.v1": map[string]any{"Code": "X42"}},
			}},
			InboxTemplates: []notifspi.InboxTemplateSpec{{
				ID:            "inbox.custom_notice.v1",
				DecodeJSON:    notifspi.JSONDecoder[customInboxPayload](),
				SamplePayload: customInboxPayload{Code: "X42"},
				Render: func(_ string, payload any) (notifspi.RenderedInboxItem, error) {
					p, ok := payload.(customInboxPayload)
					if !ok {
						t.Fatalf("unexpected payload type %T", payload)
					}
					return notifspi.RenderedInboxItem{
						Title: "Custom " + p.Code,
						Body:  "Details for " + p.Code,
					}, nil
				},
			}},
		},
	})

	if _, ok := mod.CategoryRegistry().Lookup(customCategory); !ok {
		t.Fatalf("expected custom category %q registered", customCategory)
	}
	if _, ok := mod.ChannelRegistry().Lookup(customChannel); !ok {
		t.Fatalf("expected custom channel %q registered", customChannel)
	}
	if !slices.Contains(mod.RegisteredInboxTemplateIDs(), "inbox.custom_notice.v1") {
		t.Fatalf("expected custom inbox template registered, got %v", mod.RegisteredInboxTemplateIDs())
	}

	_, rendered, err := mod.RenderInboxPreview(public.LocaleEnUS, customInboxPayload{Code: "X42"})
	if err != nil {
		t.Fatalf("RenderInboxPreview(custom) failed: %v", err)
	}
	if !strings.Contains(rendered.Title, "X42") || !strings.Contains(rendered.Body, "X42") {
		t.Fatalf("unexpected custom rendered output: %+v", rendered)
	}
}

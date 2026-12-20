package main

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/kernel/config"
)

func TestOSSConfigSchemaExportPropertiesAndDeterministic(t *testing.T) {
	t.Parallel()

	doc, err := config.BuildJSONSchemaDocument("Test AllInOneConfig", reflect.TypeFor[bootstrap.AllInOneConfig]())
	if err != nil {
		t.Fatalf("BuildJSONSchemaDocument failed: %v", err)
	}

	if doc.Schema != "https://json-schema.org/draft/2020-12/schema" {
		t.Fatalf("unexpected $schema: %q", doc.Schema)
	}
	wantTopLevelKeys := []string{
		"cell_id",
		"db",
		"diagnostics",
		"edge",
		"env",
		"events",
		"i18n",
		"iam",
		"internal_rpc",
		"migrator",
		"notifications",
		"public_http",
		"redis",
		"security",
		"storage",
		"telemetry",
		"worker",
		"worker_db",
	}
	gotTopLevelKeys := slices.Sorted(maps.Keys(doc.Properties))
	if !slices.Equal(gotTopLevelKeys, wantTopLevelKeys) {
		t.Fatalf("AllInOneConfig top-level properties = %v, want %v", gotTopLevelKeys, wantTopLevelKeys)
	}

	secProps := doc.Defs["SecurityConfig"].Properties
	if secKey := secProps["secret_key"]; secKey == nil || secKey.Type != "string" || !secKey.WriteOnly {
		t.Fatalf("expected write-only security.secret_key, got %+v", secKey)
	}
	if transport := secProps["transport_mode"]; transport == nil || !slices.Equal(transport.Enum, []string{"strict_tls", "private_network"}) {
		t.Fatalf("expected security.transport_mode enum, got %+v", transport)
	}
	if cursorCfg := secProps["pagination_cursor"]; cursorCfg == nil || cursorCfg.Ref != "#/$defs/PaginationCursorKeyConfig" {
		t.Fatalf("expected security.pagination_cursor ref to PaginationCursorKeyConfig, got %+v", cursorCfg)
	}
	if cursorProps := doc.Defs["PaginationCursorKeyConfig"].Properties; cursorProps["encryption_key"] == nil || !cursorProps["encryption_key"].WriteOnly {
		t.Fatalf("expected write-only pagination_cursor.encryption_key, got %+v", cursorProps)
	}
	if _, hasAdmin := doc.Defs["AdminServerConfig"]; hasAdmin {
		t.Fatal("pure OSS config schema must not define AdminServerConfig")
	}
	if rpcProps := doc.Defs["RpckitServerConfig"].Properties; rpcProps["enabled"] == nil || rpcProps["enabled"].Type != "boolean" {
		t.Fatalf("expected RpckitServerConfig enabled property, got %+v", rpcProps)
	}
	if eventsProps := doc.Defs["EventsConfig"].Properties; eventsProps["deliver_timeout"] == nil || eventsProps["deliver_timeout"].Type != "string" {
		t.Fatalf("expected EventsConfig deliver_timeout duration string property, got %+v", eventsProps)
	}
	if workerProps := doc.Defs["JobsWorkerConfig"].Properties; workerProps["event_deliver_timeout"] != nil {
		t.Fatalf("removed worker.event_deliver_timeout must not appear in OSS config schema, got %+v", workerProps["event_deliver_timeout"])
	}

	iam := doc.Defs["IamConfig"].Properties
	if pepper := iam["otp_pepper"]; pepper == nil || pepper.Type != "string" || !pepper.WriteOnly {
		t.Fatalf("expected a write-only secret for IAM OTP pepper, got %+v", pepper)
	}
	if iam["admission_mode"] != nil || iam["staff_auth"] != nil || iam["admin_base_url"] != nil {
		t.Fatalf("removed staff/admin keys must not appear in OSS IAM config schema, got %+v", iam)
	}
	if admissionProps := doc.Defs["IamAdmissionConfig"].Properties; admissionProps["open_signup"] == nil || admissionProps["open_signup"].Type != "boolean" ||
		admissionProps["waitlist_enabled"] != nil ||
		admissionProps["allow_tenant_invite_signup"] == nil || admissionProps["allow_tenant_invite_signup"].Type != "boolean" {
		t.Fatalf("expected IAM admission 2 boolean switches (open_signup, allow_tenant_invite_signup) in OSS schema, got %+v", admissionProps)
	}
	if tenancy := doc.Defs["IamTenancyConfig"].Properties["mode"]; tenancy == nil || !slices.Equal(tenancy.Enum, []string{"single_tenant", "multi_tenant"}) {
		t.Fatalf("expected IAM tenancy.mode enum, got %+v", tenancy)
	}
	if localPW := doc.Defs["IamLocalPasswordConfig"].Properties["enabled"]; localPW == nil || localPW.Type != "boolean" {
		t.Fatalf("expected IAM local_password.enabled boolean, got %+v", localPW)
	}
	if oidcDisplayName := doc.Defs["IamCustomerOIDCConfig"].Properties["display_name"]; oidcDisplayName == nil || oidcDisplayName.Type != "string" || oidcDisplayName.WriteOnly {
		t.Fatalf("expected non-secret iam.oauth.oidc.display_name string in OSS config schema, got %+v", oidcDisplayName)
	}
	notifProps := doc.Defs["NotificationsConfig"].Properties
	wantNotifKeys := []string{
		"app_name",
		"cleanup_batch_limit",
		"cleanup_interval",
		"cleanup_max_batches",
		"cleanup_timeout",
		"default_page_size",
		"inbox_retention",
		"locale_override_dir",
		"max_page_size",
		"templates_override_dir",
	}
	if gotNotifKeys := slices.Sorted(maps.Keys(notifProps)); !slices.Equal(gotNotifKeys, wantNotifKeys) {
		t.Fatalf("NotificationsConfig properties = %v, want %v", gotNotifKeys, wantNotifKeys)
	}
	if appName := notifProps["app_name"]; appName == nil || appName.WriteOnly || appName.Type != "string" {
		t.Fatalf("expected non-secret notifications app_name string, got %+v", appName)
	}
	if _, hasSMTP := doc.Defs["NotificationsSMTPConfig"]; hasSMTP {
		t.Fatal("pure OSS config schema must not define NotificationsSMTPConfig")
	}

	dirA := t.TempDir()
	dirB := t.TempDir()
	if err := exportConfigSchemas(dirA); err != nil {
		t.Fatalf("exportConfigSchemas(dirA): %v", err)
	}
	if err := exportConfigSchemas(dirB); err != nil {
		t.Fatalf("exportConfigSchemas(dirB): %v", err)
	}

	relFiles := []string{
		filepath.Join("schemas", "api.schema.json"),
		filepath.Join("schemas", "worker.schema.json"),
		filepath.Join("schemas", "allinone.schema.json"),
	}
	for _, rel := range relFiles {
		bytesA, err := os.ReadFile(filepath.Join(dirA, rel))
		if err != nil {
			t.Fatalf("read A %s: %v", rel, err)
		}
		bytesB, err := os.ReadFile(filepath.Join(dirB, rel))
		if err != nil {
			t.Fatalf("read B %s: %v", rel, err)
		}
		if !bytes.Equal(bytesA, bytesB) {
			t.Fatalf("non-deterministic output in %s", rel)
		}
		if !bytes.Contains(bytesA, []byte(`"writeOnly": true`)) {
			t.Fatalf("exported schema %s is missing the writeOnly annotation", rel)
		}
	}
}

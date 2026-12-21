package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/kernel/config"
)

const wantDurationPattern = `^(?:[+-]?0|[+-]?(?:(?:\d+(?:\.\d*)?|\.\d+)(?:ns|us|µs|μs|ms|s|m|h))+)$`

type offlineSchemaLoader struct{}

func (offlineSchemaLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("unexpected external schema fetch %q", url)
}

func TestOSSConfigSchemaExportPropertiesAndDeterministic(t *testing.T) {
	t.Parallel()

	doc, err := config.BuildJSONSchemaDocument(ossSchemaIDBase+"allinone.schema.json", "Test AllInOneConfig", bootstrap.DefaultAllInOneConfig())
	if err != nil {
		t.Fatalf("BuildJSONSchemaDocument failed: %v", err)
	}

	if doc.Schema != "https://json-schema.org/draft/2020-12/schema" {
		t.Fatalf("unexpected $schema: %q", doc.Schema)
	}
	if doc.ID != ossSchemaIDBase+"allinone.schema.json" {
		t.Fatalf("unexpected $id: %q", doc.ID)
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
	if secKey := secProps["secret_key"]; secKey == nil || secKey.Type != "string" || !secKey.WriteOnly || secKey.Default != nil {
		t.Fatalf("expected write-only security.secret_key without default, got %+v", secKey)
	}
	if transport := secProps["transport_mode"]; transport == nil || !slices.Equal(transport.Enum, []string{"strict_tls", "private_network"}) || transport.Default != "strict_tls" {
		t.Fatalf("expected security.transport_mode enum with strict_tls default, got %+v", transport)
	}
	if cursorCfg := secProps["pagination_cursor"]; cursorCfg == nil || cursorCfg.Ref != "#/$defs/PaginationCursorKeyConfig" {
		t.Fatalf("expected security.pagination_cursor ref to PaginationCursorKeyConfig, got %+v", cursorCfg)
	}
	if cursorProps := doc.Defs["PaginationCursorKeyConfig"].Properties; cursorProps["encryption_key"] == nil || !cursorProps["encryption_key"].WriteOnly || cursorProps["encryption_key"].Default != nil {
		t.Fatalf("expected write-only pagination_cursor.encryption_key without default, got %+v", cursorProps)
	}
	if _, hasAdmin := doc.Defs["AdminServerConfig"]; hasAdmin {
		t.Fatal("pure OSS config schema must not define AdminServerConfig")
	}
	if rpcProps := doc.Defs["RpckitServerConfig"].Properties; rpcProps["enabled"] == nil || rpcProps["enabled"].Type != "boolean" || rpcProps["enabled"].Default != false {
		t.Fatalf("expected RpckitServerConfig enabled property with false default, got %+v", rpcProps)
	}
	if httpProps := doc.Defs["HttpkitServerConfig"].Properties; httpProps["addr"] == nil || httpProps["addr"].Default != nil || httpProps["read_header_timeout"].Default != "5s" {
		t.Fatalf("expected shared HttpkitServerConfig to omit conflicting addr default and keep read_header_timeout=5s, got addr=%+v read_header_timeout=%+v", httpProps["addr"], httpProps["read_header_timeout"])
	}
	if eventsProps := doc.Defs["EventsConfig"].Properties; eventsProps["deliver_timeout"] == nil || eventsProps["deliver_timeout"].Type != "string" || eventsProps["deliver_timeout"].Pattern != wantDurationPattern {
		t.Fatalf("expected EventsConfig deliver_timeout duration string property with pattern, got %+v", eventsProps)
	}
	if workerProps := doc.Defs["JobsWorkerConfig"].Properties; workerProps["event_deliver_timeout"] != nil {
		t.Fatalf("removed worker.event_deliver_timeout must not appear in OSS config schema, got %+v", workerProps["event_deliver_timeout"])
	}

	iam := doc.Defs["IamConfig"].Properties
	if pepper := iam["otp_pepper"]; pepper == nil || pepper.Type != "string" || !pepper.WriteOnly || pepper.Default != nil {
		t.Fatalf("expected a write-only secret without default for IAM OTP pepper, got %+v", pepper)
	}
	if iam["admission_mode"] != nil || iam["staff_auth"] != nil || iam["admin_base_url"] != nil {
		t.Fatalf("removed staff/admin keys must not appear in OSS IAM config schema, got %+v", iam)
	}
	if admissionProps := doc.Defs["IamAdmissionConfig"].Properties; admissionProps["open_signup"] == nil || admissionProps["open_signup"].Type != "boolean" ||
		admissionProps["waitlist_enabled"] != nil ||
		admissionProps["allow_tenant_invite_signup"] == nil || admissionProps["allow_tenant_invite_signup"].Type != "boolean" {
		t.Fatalf("expected IAM admission 2 boolean switches (open_signup, allow_tenant_invite_signup) in OSS schema, got %+v", admissionProps)
	}
	if tenancy := doc.Defs["IamTenancyConfig"].Properties["mode"]; tenancy == nil || !slices.Equal(tenancy.Enum, []string{"single_tenant", "multi_tenant"}) || tenancy.Default != "single_tenant" {
		t.Fatalf("expected IAM tenancy.mode enum with single_tenant default, got %+v", tenancy)
	}
	if localPW := doc.Defs["IamLocalPasswordConfig"].Properties["enabled"]; localPW == nil || localPW.Type != "boolean" || localPW.Default != true {
		t.Fatalf("expected IAM local_password.enabled boolean with true default, got %+v", localPW)
	}
	if oidcDisplayName := doc.Defs["IamCustomerOIDCConfig"].Properties["display_name"]; oidcDisplayName == nil || oidcDisplayName.Type != "string" || oidcDisplayName.WriteOnly {
		t.Fatalf("expected non-secret iam.oauth.oidc.display_name string in OSS config schema, got %+v", oidcDisplayName)
	}
	i18nLocales := doc.Defs["I18nConfig"].Properties["supported_locales"]
	if i18nLocales == nil || !reflect.DeepEqual(i18nLocales.Default, []any{"en-US", "zh-CN", "zh-HK", "ja-JP"}) {
		t.Fatalf("expected i18n.supported_locales default slice, got %+v", i18nLocales)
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

	for _, filename := range []string{"api.schema.json", "worker.schema.json", "allinone.schema.json"} {
		rel := filepath.Join("schemas", filename)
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
		assertOSSSchemaHygiene(t, filename, bytesA)
	}
}

func TestOSSShippedYAMLConfigsValidateAgainstGeneratedSchemas(t *testing.T) {
	t.Parallel()

	outDir := t.TempDir()
	if err := exportConfigSchemas(outDir); err != nil {
		t.Fatalf("exportConfigSchemas: %v", err)
	}

	compiled := make(map[string]*jsonschema.Schema, 3)
	for _, filename := range []string{"api.schema.json", "worker.schema.json", "allinone.schema.json"} {
		raw, err := os.ReadFile(filepath.Join(outDir, "schemas", filename))
		if err != nil {
			t.Fatalf("read exported %s: %v", filename, err)
		}
		sch := compileOSSSchema(t, ossSchemaIDBase+filename, raw)
		if sch.DraftVersion != 2020 {
			t.Fatalf("%s draft = %d, want 2020", filename, sch.DraftVersion)
		}
		assertCompiledSchemaDefaultsValid(t, filename, sch, make(map[*jsonschema.Schema]bool))
		compiled[filename] = sch
	}

	for _, relYAML := range []string{
		filepath.Join("..", "..", "..", "deploy", "configs", "oss.yaml"),
		filepath.Join("..", "..", "..", "deploy", "configs", "oss.selfhost.example.yaml"),
	} {
		t.Run("valid_"+filepath.Base(relYAML), func(t *testing.T) {
			t.Parallel()
			rawYAML, err := os.ReadFile(relYAML)
			if err != nil {
				t.Fatalf("read %s: %v", relYAML, err)
			}
			val := decodeYAMLToJSONValue(t, rawYAML)
			if err := compiled["allinone.schema.json"].Validate(val); err != nil {
				t.Fatalf("shipped config %s failed allinone.schema.json validation: %v", relYAML, err)
			}
		})
	}

	counterexamples := []struct {
		name       string
		schemaFile string
		yamlBody   string
	}{
		{
			name:       "unknown_top_level_key",
			schemaFile: "allinone.schema.json",
			yamlBody:   "env: local\nunknown_typo_key: true\n",
		},
		{
			name:       "unknown_nested_key",
			schemaFile: "api.schema.json",
			yamlBody:   "env: local\ndb:\n  bogus_pool_option: 1\n",
		},
		{
			name:       "cross_process_migrator_in_api",
			schemaFile: "api.schema.json",
			yamlBody:   "env: local\nmigrator:\n  connect_timeout: 5s\n",
		},
		{
			name:       "invalid_duration_chinese_unit",
			schemaFile: "allinone.schema.json",
			yamlBody:   "env: local\ndb:\n  connect_timeout: \"5秒\"\n",
		},
		{
			name:       "invalid_duration_days_unit",
			schemaFile: "worker.schema.json",
			yamlBody:   "env: local\nworker:\n  rescue_stuck_jobs_after: \"30d\"\n",
		},
		{
			name:       "invalid_enum_transport_mode",
			schemaFile: "allinone.schema.json",
			yamlBody:   "env: local\nsecurity:\n  transport_mode: plaintext\n",
		},
	}

	for _, tc := range counterexamples {
		t.Run("rejects_"+tc.name, func(t *testing.T) {
			t.Parallel()
			val := decodeYAMLToJSONValue(t, []byte(tc.yamlBody))
			if err := compiled[tc.schemaFile].Validate(val); err == nil {
				t.Fatalf("expected %s to reject %s:\n%s", tc.schemaFile, tc.name, tc.yamlBody)
			}
		})
	}
}

func assertOSSSchemaHygiene(t *testing.T, filename string, raw []byte) {
	t.Helper()

	for _, forbidden := range []string{
		bootstrap.DevInternalRPCSharedSecret,
		"[REDACTED]",
		"dev-only-",
		"dev-internal-",
	} {
		if bytes.Contains(raw, []byte(forbidden)) {
			t.Fatalf("exported schema %s leaked forbidden literal %q", filename, forbidden)
		}
	}

	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal %s: %v", filename, err)
	}
	if doc["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
		t.Fatalf("%s $schema = %v, want Draft 2020-12", filename, doc["$schema"])
	}
	wantID := ossSchemaIDBase + filename
	if doc["$id"] != wantID {
		t.Fatalf("%s $id = %v, want %q", filename, doc["$id"], wantID)
	}
	assertNoSecretDefaultsOrRequired(t, filename, "$", doc)
}

func assertNoSecretDefaultsOrRequired(t *testing.T, filename, path string, node map[string]any) {
	t.Helper()
	if writeOnly, _ := node["writeOnly"].(bool); writeOnly {
		if _, hasDefault := node["default"]; hasDefault {
			t.Fatalf("%s at %s: writeOnly secret field must never emit default", filename, path)
		}
		if _, hasExamples := node["examples"]; hasExamples {
			t.Fatalf("%s at %s: writeOnly secret field must never emit examples", filename, path)
		}
	}
	if _, hasRequired := node["required"]; hasRequired {
		t.Fatalf("%s at %s: schema must not emit required array", filename, path)
	}
	for _, containerKey := range []string{"properties", "$defs"} {
		children, _ := node[containerKey].(map[string]any)
		for k, v := range children {
			if child, ok := v.(map[string]any); ok {
				assertNoSecretDefaultsOrRequired(t, filename, path+"."+containerKey+"."+k, child)
			}
		}
	}
	if items, ok := node["items"].(map[string]any); ok {
		assertNoSecretDefaultsOrRequired(t, filename, path+".items", items)
	}
	if addProps, ok := node["additionalProperties"].(map[string]any); ok {
		assertNoSecretDefaultsOrRequired(t, filename, path+".additionalProperties", addProps)
	}
}

func compileOSSSchema(t *testing.T, schemaID string, raw []byte) *jsonschema.Schema {
	t.Helper()
	schemaDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("jsonschema.UnmarshalJSON(%s): %v", schemaID, err)
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.AssertFormat()
	c.UseLoader(offlineSchemaLoader{})
	if addErr := c.AddResource(schemaID, schemaDoc); addErr != nil {
		t.Fatalf("AddResource(%s): %v", schemaID, addErr)
	}
	sch, err := c.Compile(schemaID)
	if err != nil {
		t.Fatalf("Compile(%s): %v", schemaID, err)
	}
	return sch
}

func assertCompiledSchemaDefaultsValid(t *testing.T, label string, sch *jsonschema.Schema, seen map[*jsonschema.Schema]bool) {
	t.Helper()
	if sch == nil || seen[sch] {
		return
	}
	seen[sch] = true
	if sch.Default != nil {
		if err := sch.Validate(*sch.Default); err != nil {
			t.Fatalf("%s (%s): default %#v failed validation against its own schema: %v", label, sch.Location, *sch.Default, err)
		}
	}
	if sch.Ref != nil {
		assertCompiledSchemaDefaultsValid(t, label, sch.Ref, seen)
	}
	for _, prop := range sch.Properties {
		assertCompiledSchemaDefaultsValid(t, label, prop, seen)
	}
	if sch.Items2020 != nil {
		assertCompiledSchemaDefaultsValid(t, label, sch.Items2020, seen)
	}
	if addSch, ok := sch.AdditionalProperties.(*jsonschema.Schema); ok {
		assertCompiledSchemaDefaultsValid(t, label, addSch, seen)
	}
}

func decodeYAMLToJSONValue(t *testing.T, rawYAML []byte) any {
	t.Helper()
	var parsed any
	if err := yaml.Unmarshal(rawYAML, &parsed); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if parsed == nil {
		return map[string]any{}
	}
	encoded, err := json.Marshal(parsed)
	if err != nil {
		t.Fatalf("json.Marshal YAML value: %v", err)
	}
	val, err := jsonschema.UnmarshalJSON(strings.NewReader(string(encoded)))
	if err != nil {
		t.Fatalf("jsonschema.UnmarshalJSON YAML value: %v", err)
	}
	return val
}

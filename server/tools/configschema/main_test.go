package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io/fs"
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

type offlineSchemaLoader struct{}

func (offlineSchemaLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("unexpected external schema fetch %q", url)
}

func TestOSSConfigSchemaExportPropertiesAndDeterministic(t *testing.T) {
	t.Parallel()

	doc, err := config.BuildJSONSchemaDocument(ossSchemaIDBase+"allinone.schema.json", "Test StandaloneConfig", bootstrap.DefaultStandaloneConfig())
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
		"agent_events",
		"agent_events_migrator",
		"agent_media_storage",
		"agent_worker",
		"agent_worker_db",
		"cell_id",
		"db",
		"diagnostics",
		"edge",
		"env",
		"events",
		"i18n",
		"iam",
		"internal_rpc",
		"llm_requests",
		"migrator",
		"notifications",
		"public_http",
		"redis",
		"security",
		"telemetry",
		"worker",
		"worker_db",
		"workspace",
	}
	gotTopLevelKeys := slices.Sorted(maps.Keys(doc.Properties))
	if !slices.Equal(gotTopLevelKeys, wantTopLevelKeys) {
		t.Fatalf("AllInOneConfig top-level properties = %v, want %v", gotTopLevelKeys, wantTopLevelKeys)
	}
	if _, hasStorage := doc.Properties["storage"]; hasStorage {
		t.Fatal("pure OSS config schema must not define a shared top-level storage block")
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
	if wsKeyCfg := secProps["workspace_forwarding"]; wsKeyCfg == nil || wsKeyCfg.Ref != "#/$defs/WorkspaceKeyConfig" {
		t.Fatalf("expected security.workspace_forwarding ref to WorkspaceKeyConfig, got %+v", wsKeyCfg)
	}
	if wsKeyProps := doc.Defs["WorkspaceKeyConfig"].Properties; wsKeyProps["encryption_key"] == nil || !wsKeyProps["encryption_key"].WriteOnly || wsKeyProps["encryption_key"].Default != nil {
		t.Fatalf("expected write-only workspace_forwarding.encryption_key without default, got %+v", wsKeyProps)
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
	if eventsProps := doc.Defs["EventsConfig"].Properties; eventsProps["deliver_timeout"] == nil || eventsProps["deliver_timeout"].Type != "string" || eventsProps["deliver_timeout"].Pattern == "" || len(eventsProps["deliver_timeout"].Examples) == 0 {
		t.Fatalf("expected EventsConfig deliver_timeout duration string property with pattern and examples, got %+v", eventsProps)
	}
	if telemetryProps := doc.Defs["TelemetryConfig"].Properties; telemetryProps["log_level"] == nil || !slices.Equal(telemetryProps["log_level"].Enum, []string{"debug", "info", "warn", "error"}) || telemetryProps["log_level"].Default != "info" ||
		telemetryProps["log_format"] == nil || !slices.Equal(telemetryProps["log_format"].Enum, []string{"json", "text"}) || telemetryProps["log_format"].Default != "json" {
		t.Fatalf("expected TelemetryConfig log_level/log_format enums and defaults, got log_level=%+v log_format=%+v", telemetryProps["log_level"], telemetryProps["log_format"])
	}
	workerProps := doc.Defs["JobsWorkerConfig"].Properties
	if workerProps["event_deliver_timeout"] != nil {
		t.Fatalf("removed worker.event_deliver_timeout must not appear in OSS config schema, got %+v", workerProps["event_deliver_timeout"])
	}
	for _, internalField := range []string{"leader_election_disabled", "periodic_scheduler_disabled", "fetch_only_known_kinds"} {
		if workerProps[internalField] != nil {
			t.Fatalf("internal River field worker.%s must not appear in OSS config schema, got %+v", internalField, workerProps[internalField])
		}
	}
	for _, retentionField := range []string{"completed_job_retention_period", "cancelled_job_retention_period", "discarded_job_retention_period"} {
		if prop := workerProps[retentionField]; prop == nil || !strings.Contains(prop.Description, "-1ns") {
			t.Fatalf("expected JobsWorkerConfig.%s description to document -1ns disable sentinel, got %+v", retentionField, prop)
		}
	}

	iam := doc.Defs["IamConfig"].Properties
	if grace := iam["pat_rotation_grace_minutes"]; grace == nil || grace.Type != "integer" || !strings.Contains(grace.Description, "omit to default to 5") || strings.Contains(grace.Description, "nil defaults to") {
		t.Fatalf("expected IAM pat_rotation_grace_minutes integer schema with omit-to-default doc, got %+v", grace)
	}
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
	if avatarStor := iam["avatar_storage"]; avatarStor == nil || avatarStor.Ref != "#/$defs/StorageStoreConfig" {
		t.Fatalf("expected iam.avatar_storage $ref to #/$defs/StorageStoreConfig, got %+v", avatarStor)
	}
	if storeDef := doc.Defs["StorageStoreConfig"]; storeDef == nil || storeDef.Properties["driver"] == nil ||
		!slices.Equal(storeDef.Properties["driver"].Enum, []string{"none", "local", "s3"}) || storeDef.Properties["driver"].Default != "none" {
		t.Fatalf("expected StorageStoreConfig.driver enum [none local s3] with default none, got %+v", storeDef)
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
	llmProps := doc.Defs["AgentsessionConfig"].Properties
	if llmProps["secret_encryption_key"] == nil || !llmProps["secret_encryption_key"].WriteOnly || llmProps["secret_encryption_key"].Default != nil {
		t.Fatalf("expected write-only llm_requests.secret_encryption_key without default, got %+v", llmProps["secret_encryption_key"])
	}
	if llmProps["request_timeout"] == nil || llmProps["request_timeout"].Type != "string" || llmProps["request_timeout"].Pattern == "" || len(llmProps["request_timeout"].Examples) == 0 || llmProps["request_timeout"].Default != "1m0s" {
		t.Fatalf("expected llm_requests.request_timeout duration default 1m0s with pattern and examples, got %+v", llmProps["request_timeout"])
	}
	if llmProps["default_page_size"] == nil || llmProps["default_page_size"].Default != int64(50) {
		t.Fatalf("expected llm_requests.default_page_size default 50, got %+v", llmProps["default_page_size"])
	}
	agentWorkerProps := doc.Defs["AllInOneAgentWorkerConfig"].Properties
	if agentWorkerProps["enabled"] == nil || agentWorkerProps["enabled"].Type != "boolean" || agentWorkerProps["enabled"].Default != false {
		t.Fatalf("expected agent_worker.enabled boolean with false default, got %+v", agentWorkerProps["enabled"])
	}
	if agentWorkerProps["wakeup_river_schema"] != nil {
		t.Fatalf("fixed agent_worker.wakeup_river_schema must not be exposed in JSON Schema, got %+v", agentWorkerProps["wakeup_river_schema"])
	}
	if agentWorkerProps["wakeup_workers"] == nil || agentWorkerProps["wakeup_workers"].Default != int64(16) {
		t.Fatalf("expected agent_worker.wakeup_workers default 16, got %+v", agentWorkerProps["wakeup_workers"])
	}
	if agentWorkerProps["max_active_turns"] == nil || agentWorkerProps["max_active_turns"].Default != int64(1024) {
		t.Fatalf("expected agent_worker.max_active_turns default 1024, got %+v", agentWorkerProps["max_active_turns"])
	}
	if agentWorkerProps["wakeup_timeout"] == nil || agentWorkerProps["wakeup_timeout"].Default != "10s" {
		t.Fatalf("expected agent_worker.wakeup_timeout default 10s, got %+v", agentWorkerProps["wakeup_timeout"])
	}
	attempts := agentWorkerProps["wakeup_max_attempts"]
	if attempts == nil || attempts.Type != "integer" || attempts.Default != nil ||
		attempts.Minimum == nil || *attempts.Minimum != 1 || attempts.Maximum == nil || *attempts.Maximum != 8 {
		t.Fatalf("expected optional agent_worker.wakeup_max_attempts in 1..8 with inherited default, got %+v", attempts)
	}
	if got := bootstrap.DefaultStandaloneConfig().AgentWorker.WakeupConfig().Normalized().WakeupMaxAttempts; got != 5 {
		t.Fatalf("expected agent_worker.wakeup_max_attempts default 5, got %+v", got)
	}
	producer := llmProps["wakeup_max_attempts"]
	if producer == nil || producer.Minimum == nil || *producer.Minimum != 0 || producer.Maximum == nil || *producer.Maximum != 8 {
		t.Fatalf("expected llm_requests.wakeup_max_attempts in 0..8, got %+v", producer)
	}
	agentEventsProps := doc.Defs["AgentEventsConfig"].Properties
	if agentEventsProps["enabled"] == nil || agentEventsProps["enabled"].Type != "boolean" || agentEventsProps["enabled"].Default != false {
		t.Fatalf("expected agent_events.enabled boolean with false default, got %+v", agentEventsProps["enabled"])
	}
	if agentEventsProps["accept_new_dynamic_waits"] == nil || agentEventsProps["accept_new_dynamic_waits"].Type != "boolean" || agentEventsProps["accept_new_dynamic_waits"].Default != nil {
		t.Fatalf("expected agent_events.accept_new_dynamic_waits optional boolean without default, got %+v", agentEventsProps["accept_new_dynamic_waits"])
	}
	if agentEventsProps["db"] == nil || agentEventsProps["db"].Ref != "#/$defs/DbPoolConfig" {
		t.Fatalf("expected agent_events.db ref to #/$defs/DbPoolConfig, got %+v", agentEventsProps["db"])
	}
	if doc.Properties["agent_events_migrator"] == nil || doc.Properties["agent_events_migrator"].Ref != "#/$defs/DbMigrateConfig" {
		t.Fatalf("expected agent_events_migrator ref to #/$defs/DbMigrateConfig, got %+v", doc.Properties["agent_events_migrator"])
	}

	dirA := t.TempDir()
	dirB := t.TempDir()
	if err := exportConfigSchemas(dirA); err != nil {
		t.Fatalf("exportConfigSchemas(dirA): %v", err)
	}
	if err := exportConfigSchemas(dirB); err != nil {
		t.Fatalf("exportConfigSchemas(dirB): %v", err)
	}

	for _, filename := range []string{"api.schema.json", "worker.schema.json", "agent-worker.schema.json", "agent-watchdog.schema.json", "allinone.schema.json"} {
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

	compiled := make(map[string]*jsonschema.Schema, 5)
	for _, filename := range []string{"api.schema.json", "worker.schema.json", "agent-worker.schema.json", "agent-watchdog.schema.json", "allinone.schema.json"} {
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

	configsDir := filepath.Join("..", "..", "..", "deploy", "configs")
	shippedYAMLs := discoverShippedYAMLPaths(t, configsDir)
	for _, requiredBase := range []string{"oss.yaml", "oss.selfhost.example.yaml"} {
		if !slices.ContainsFunc(shippedYAMLs, func(p string) bool { return filepath.Base(p) == requiredBase }) {
			t.Fatalf("required OSS config %q not discovered under %s (found: %v)", requiredBase, configsDir, shippedYAMLs)
		}
	}

	for _, relYAML := range shippedYAMLs {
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

	t.Run("accepts_worker_retention_disable_sentinel", func(t *testing.T) {
		t.Parallel()
		val := decodeYAMLToJSONValue(t, []byte("env: local\nworker:\n  completed_job_retention_period: \"-1ns\"\n"))
		if err := compiled["worker.schema.json"].Validate(val); err != nil {
			t.Fatalf("expected worker.schema.json to accept -1ns retention sentinel, got %v", err)
		}
	})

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
			name:       "invalid_duration_bare_minus_one",
			schemaFile: "worker.schema.json",
			yamlBody:   "env: local\nworker:\n  completed_job_retention_period: -1\n",
		},
		{
			name:       "invalid_enum_transport_mode",
			schemaFile: "allinone.schema.json",
			yamlBody:   "env: local\nsecurity:\n  transport_mode: plaintext\n",
		},
		{
			name:       "invalid_enum_log_level",
			schemaFile: "allinone.schema.json",
			yamlBody:   "env: local\ntelemetry:\n  log_level: verbose\n",
		},
		{
			name:       "invalid_enum_log_format",
			schemaFile: "api.schema.json",
			yamlBody:   "env: local\ntelemetry:\n  log_format: xml\n",
		},
		{
			name:       "null_pointer_int_field",
			schemaFile: "api.schema.json",
			yamlBody:   "env: local\niam:\n  pat_rotation_grace_minutes: null\n",
		},
		{
			name:       "cross_process_public_http_in_agent_worker",
			schemaFile: "agent-worker.schema.json",
			yamlBody:   "env: local\npublic_http:\n  addr: \":18080\"\n",
		},
		{
			name:       "cross_process_worker_in_agent_worker",
			schemaFile: "agent-worker.schema.json",
			yamlBody:   "env: local\nworker:\n  default_queue_workers: 8\n",
		},
		{
			name:       "fixed_wakeup_river_schema_in_agent_worker",
			schemaFile: "agent-worker.schema.json",
			yamlBody:   "env: local\nagent_worker:\n  wakeup_river_schema: custom_jobs\n",
		},
		{
			name:       "cross_process_llm_requests_in_worker",
			schemaFile: "worker.schema.json",
			yamlBody:   "env: local\nllm_requests:\n  request_timeout: 1m\n",
		},
		{
			name:       "cross_process_agent_events_migrator_in_api",
			schemaFile: "api.schema.json",
			yamlBody:   "env: local\nagent_events_migrator:\n  connect_timeout: 5s\n",
		},
		{
			name:       "cross_process_agent_events_in_worker",
			schemaFile: "worker.schema.json",
			yamlBody:   "env: local\nagent_events:\n  enabled: false\n",
		},
		{
			name:       "cross_process_agent_events_migrator_in_agent_worker",
			schemaFile: "agent-worker.schema.json",
			yamlBody:   "env: local\nagent_events_migrator:\n  connect_timeout: 5s\n",
		},
		{
			name:       "cross_process_llm_requests_in_agent_watchdog",
			schemaFile: "agent-watchdog.schema.json",
			yamlBody:   "env: local\nllm_requests:\n  request_timeout: 1m\n",
		},
		{
			name:       "cross_process_agent_worker_in_agent_watchdog",
			schemaFile: "agent-watchdog.schema.json",
			yamlBody:   "env: local\nagent_worker:\n  wakeup_workers: 8\n",
		},
		{
			name:       "cross_process_worker_in_agent_watchdog",
			schemaFile: "agent-watchdog.schema.json",
			yamlBody:   "env: local\nworker:\n  default_queue_workers: 8\n",
		},
		{
			name:       "cross_process_public_http_in_agent_watchdog",
			schemaFile: "agent-watchdog.schema.json",
			yamlBody:   "env: local\npublic_http:\n  addr: \":18080\"\n",
		},
		{
			name:       "excessive_watchdog_wakeup_attempts",
			schemaFile: "agent-watchdog.schema.json",
			yamlBody:   "env: local\nagent_watchdog:\n  wakeup_max_attempts: 9\n",
		},
		{
			name:       "fixed_wakeup_river_schema_in_agent_watchdog",
			schemaFile: "agent-watchdog.schema.json",
			yamlBody:   "env: local\nagent_watchdog:\n  wakeup_river_schema: custom_jobs\n",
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
	defs, _ := doc["$defs"].(map[string]any)
	assertNoSecretDefaultsOrRequired(t, filename, "$", doc, defs)
}

func assertNoSecretDefaultsOrRequired(t *testing.T, filename, nodePath string, node, defs map[string]any) {
	t.Helper()
	if nodeContainsWriteOnly(node, defs, make(map[string]bool)) {
		if _, hasDefault := node["default"]; hasDefault {
			t.Fatalf("%s at %s: secret-bearing schema node must never emit default", filename, nodePath)
		}
		if _, hasExamples := node["examples"]; hasExamples {
			t.Fatalf("%s at %s: secret-bearing schema node must never emit examples", filename, nodePath)
		}
	}
	if _, hasRequired := node["required"]; hasRequired {
		t.Fatalf("%s at %s: schema must not emit required array", filename, nodePath)
	}
	for _, containerKey := range []string{"properties", "$defs"} {
		children, _ := node[containerKey].(map[string]any)
		for k, v := range children {
			if child, ok := v.(map[string]any); ok {
				assertNoSecretDefaultsOrRequired(t, filename, nodePath+"."+containerKey+"."+k, child, defs)
			}
		}
	}
	if items, ok := node["items"].(map[string]any); ok {
		assertNoSecretDefaultsOrRequired(t, filename, nodePath+".items", items, defs)
	}
	if addProps, ok := node["additionalProperties"].(map[string]any); ok {
		assertNoSecretDefaultsOrRequired(t, filename, nodePath+".additionalProperties", addProps, defs)
	}
}

func nodeContainsWriteOnly(node, defs map[string]any, visiting map[string]bool) bool {
	if node == nil {
		return false
	}
	if writeOnly, _ := node["writeOnly"].(bool); writeOnly {
		return true
	}
	if ref, _ := node["$ref"].(string); strings.HasPrefix(ref, "#/$defs/") {
		defName := strings.TrimPrefix(ref, "#/$defs/")
		if !visiting[defName] {
			visiting[defName] = true
			defer delete(visiting, defName)
			if defNode, ok := defs[defName].(map[string]any); ok && nodeContainsWriteOnly(defNode, defs, visiting) {
				return true
			}
		}
	}
	if props, ok := node["properties"].(map[string]any); ok {
		for _, v := range props {
			if child, ok := v.(map[string]any); ok && nodeContainsWriteOnly(child, defs, visiting) {
				return true
			}
		}
	}
	if items, ok := node["items"].(map[string]any); ok && nodeContainsWriteOnly(items, defs, visiting) {
		return true
	}
	if addProps, ok := node["additionalProperties"].(map[string]any); ok && nodeContainsWriteOnly(addProps, defs, visiting) {
		return true
	}
	return false
}

func discoverShippedYAMLPaths(t *testing.T, dir string) []string {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(dir, func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if strings.HasPrefix(entry.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		lower := strings.ToLower(entry.Name())
		if (!strings.HasSuffix(lower, ".yaml") && !strings.HasSuffix(lower, ".yml")) ||
			strings.HasSuffix(lower, ".local.yaml") || strings.HasSuffix(lower, ".local.yml") {
			return nil
		}
		paths = append(paths, p)
		return nil
	})
	if err != nil {
		t.Fatalf("discover YAML configs under %s: %v", dir, err)
	}
	slices.Sort(paths)
	return paths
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
	for i, example := range sch.Examples {
		if err := sch.Validate(example); err != nil {
			t.Fatalf("%s (%s): example[%d] %#v failed validation against its own schema: %v", label, sch.Location, i, example, err)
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

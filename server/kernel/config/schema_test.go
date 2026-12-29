package config_test

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/felinics/memoh/v2/server/kernel/config"
)

type opaqueMapConfig struct {
	Driver       string         `json:"driver" doc:"Active driver name"`
	DriverConfig map[string]any `json:"driver_config,omitzero" doc:"Opaque driver-specific configuration"`
}

type opaqueAnyConfig struct {
	Extra any `json:"extra,omitzero" doc:"Untyped configuration field"`
}

type configTestOverlap struct {
	First string `json:"first" doc:"First colliding struct property"`
}

type overlap struct {
	Second int `json:"second" doc:"Second colliding struct property"`
}

type collidingRootConfig struct {
	Primary   configTestOverlap `json:"primary"`
	Secondary overlap           `json:"secondary"`
}

type secretItem struct {
	Name  string        `json:"name"`
	Token config.Secret `json:"token"`
}

type publicItem struct {
	Name    string            `json:"name"`
	Timeout time.Duration     `json:"timeout,omitzero"`
	Labels  map[string]string `json:"labels,omitzero"`
}

type hardenedLeafConfig struct {
	BoolFalse       bool                     `json:"bool_false"`
	BoolTrue        bool                     `json:"bool_true"`
	PtrBoolNil      *bool                    `json:"ptr_bool_nil,omitzero"`
	PtrBoolFalse    *bool                    `json:"ptr_bool_false,omitzero"`
	CountZero       int                      `json:"count_zero"`
	CountPos        int32                    `json:"count_pos"`
	UnsignedZero    uint                     `json:"unsigned_zero"`
	UnsignedPos     uint64                   `json:"unsigned_pos"`
	Ratio           float64                  `json:"ratio"`
	EmptyStr        string                   `json:"empty_str,omitzero"`
	NonEmptyStr     string                   `json:"non_empty_str"`
	EmptySlice      []string                 `json:"empty_slice,omitzero"`
	NonEmptySlice   []string                 `json:"non_empty_slice"`
	EmptyMap        map[string]string        `json:"empty_map,omitzero"`
	NonEmptyMap     map[string]string        `json:"non_empty_map"`
	SecretMap       map[string]config.Secret `json:"secret_map,omitzero"`
	ZeroDuration    time.Duration            `json:"zero_duration,omitzero"`
	NonZeroDuration time.Duration            `json:"non_zero_duration" doc:"Explicit duration field"`
	ZeroTime        time.Time                `json:"zero_time,omitzero"`
	NonZeroTime     time.Time                `json:"non_zero_time,omitzero"`
	Secret          config.Secret            `json:"secret,omitzero"`
	SecretItems     []secretItem             `json:"secret_items,omitzero"`
	PublicItems     []publicItem             `json:"public_items,omitzero"`
}

type sharedPoolDefaults struct {
	MaxConns    int32         `json:"max_conns"`
	MinConns    int32         `json:"min_conns"`
	Timeout     time.Duration `json:"timeout"`
	Name        string        `json:"name,omitzero"`
	Flag        bool          `json:"flag"`
	CommonFalse bool          `json:"common_false"`
}

type sharedServerDefaults struct {
	Addr    string        `json:"addr"`
	Timeout time.Duration `json:"timeout"`
}

type embeddedAdminServerDefaults struct {
	Enabled bool `json:"enabled"`
	sharedServerDefaults
}

type uninstantiatedItemDefaults struct {
	Enabled bool `json:"enabled"`
	Retries int  `json:"retries"`
}

type sharedDefsRootConfig struct {
	DB       sharedPoolDefaults           `json:"db"`
	AdminDB  sharedPoolDefaults           `json:"admin_db"`
	Public   sharedServerDefaults         `json:"public"`
	Internal sharedServerDefaults         `json:"internal"`
	Admin    embeddedAdminServerDefaults  `json:"admin"`
	Items    []uninstantiatedItemDefaults `json:"items,omitzero"`
}

type nestedSubDefaults struct {
	Timeout time.Duration `json:"timeout"`
}

type optionalMountDefaults struct {
	Host string            `json:"host"`
	Sub  nestedSubDefaults `json:"sub"`
}

type nilPtrConflictRoot struct {
	Primary   optionalMountDefaults  `json:"primary"`
	Secondary *optionalMountDefaults `json:"secondary,omitzero"`
}

type shadowedEmbeddedDefaults struct {
	Target string `json:"target"`
}

type nilPtrShadowRoot struct {
	Target *optionalMountDefaults `json:"target,omitzero"`
	shadowedEmbeddedDefaults
}

type cyclicSliceElement struct {
	Name string              `json:"name"`
	Next *cyclicSliceElement `json:"next,omitzero"`
}

type cyclicSliceRoot struct {
	Nodes []*cyclicSliceElement `json:"nodes,omitzero"`
}

type cyclicMap map[string]cyclicMap

type cyclicMapRoot struct {
	Graph cyclicMap `json:"graph,omitzero"`
}

type cyclicMapElement struct {
	Name     string                       `json:"name"`
	Children map[string]*cyclicMapElement `json:"children,omitzero"`
}

type cyclicMapElementRoot struct {
	Nodes map[string]*cyclicMapElement `json:"nodes,omitzero"`
}

type mixedMountPeer struct {
	Timeout time.Duration `json:"timeout"`
	Enabled bool          `json:"enabled"`
}

type mixedSliceMountRoot struct {
	Primary mixedMountPeer   `json:"primary"`
	Peers   []mixedMountPeer `json:"peers,omitzero"`
}

type mixedMapMountRoot struct {
	Primary mixedMountPeer            `json:"primary"`
	Peers   map[string]mixedMountPeer `json:"peers,omitzero"`
}

type offsetZeroInner struct {
	Label string `json:"label"`
}

type offsetZeroBox struct {
	first offsetZeroInner
	Alias *offsetZeroInner `json:"alias,omitzero"`
}

type offsetZeroRoot struct {
	Box   *offsetZeroBox   `json:"box,omitzero"`
	Boxes []*offsetZeroBox `json:"boxes,omitzero"`
}

type depthDeepInner struct {
	Shared   string `json:"shared"`
	DeepOnly string `json:"deep_only"`
}

type depthDeepWrapper struct {
	depthDeepInner
}

type depthShallowWrapper struct {
	Shared int `json:"shared"`
}

type depthPriorityRoot struct {
	depthDeepWrapper
	depthShallowWrapper
}

type collisionLeft struct {
	Shared   string `json:"shared"`
	LeftOnly string `json:"left_only"`
}

type collisionRight struct {
	Shared    int    `json:"shared"`
	RightOnly string `json:"right_only"`
}

type collisionDeepInner struct {
	Shared string `json:"shared"`
}

type collisionDeepWrapper struct {
	collisionDeepInner
}

type diamondBase struct {
	Ambiguous string `json:"ambiguous"`
}

type diamondBranchA struct {
	diamondBase
	BranchA string `json:"branch_a"`
}

type diamondBranchB struct {
	diamondBase
	BranchB string `json:"branch_b"`
}

type diamondCollisionRoot struct {
	diamondBranchA
	diamondBranchB
}

type untaggedSameDepth struct {
	Title string
}

type taggedSameDepth struct {
	Label int `json:"Title"`
}

type tagPrecedenceUntaggedFirstRoot struct {
	untaggedSameDepth
	taggedSameDepth
}

type tagPrecedenceTaggedFirstRoot struct {
	taggedSameDepth
	untaggedSameDepth
}

type diamondUntaggedBase struct {
	Value string
}

type diamondUntaggedBranchA struct {
	diamondUntaggedBase
}

type diamondUntaggedBranchB struct {
	diamondUntaggedBase
}

type diamondTaggedWinner struct {
	Num int `json:"Value"`
}

type diamondTaggedWrapper struct {
	diamondTaggedWinner
}

type diamondWithUniqueTaggedRoot struct {
	diamondUntaggedBranchA
	diamondUntaggedBranchB
	diamondTaggedWrapper
}

type offlineRejectLoader struct{}

func (offlineRejectLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("unexpected external schema load %q", url)
}

func TestBuildJSONSchemaDocumentRejectsMapStringAny(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		defaults any
	}{
		{name: "map_string_any", defaults: opaqueMapConfig{}},
		{name: "bare_any", defaults: opaqueAnyConfig{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := config.BuildJSONSchemaDocument("", "Opaque Config", tc.defaults); err == nil || !strings.Contains(err.Error(), "unsupported reflect kind interface") {
				t.Fatalf("BuildJSONSchemaDocument(%s) = %v, want unsupported reflect kind interface error", tc.name, err)
			}
		})
	}
}

func TestBuildJSONSchemaDocumentRejectsInvalidDefaults(t *testing.T) {
	t.Parallel()

	var nilPtr *sampleCfg
	for _, tc := range []struct {
		name     string
		defaults any
	}{
		{name: "nil", defaults: nil},
		{name: "typed_nil_pointer", defaults: nilPtr},
		{name: "scalar_int", defaults: 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := config.BuildJSONSchemaDocument("", "Invalid Defaults", tc.defaults); err == nil {
				t.Fatalf("BuildJSONSchemaDocument(%s) unexpectedly succeeded", tc.name)
			}
		})
	}
}

func makeLocalConfigA() reflect.Type {
	type sharedConfig struct {
		Alpha string `json:"alpha"`
	}
	return reflect.TypeFor[sharedConfig]()
}

func makeLocalConfigB() reflect.Type {
	type sharedConfig struct {
		Beta int `json:"beta"`
	}
	return reflect.TypeFor[sharedConfig]()
}

func TestBuildJSONSchemaDocumentDisambiguatesCollidingDefNames(t *testing.T) {
	t.Parallel()

	doc, err := config.BuildJSONSchemaDocument("", "Colliding Config", collidingRootConfig{})
	if err != nil {
		t.Fatalf("BuildJSONSchemaDocument failed: %v", err)
	}

	primaryRef := strings.TrimPrefix(doc.Properties["primary"].Ref, "#/$defs/")
	secondaryRef := strings.TrimPrefix(doc.Properties["secondary"].Ref, "#/$defs/")
	if primaryRef == "" || secondaryRef == "" || primaryRef == secondaryRef {
		t.Fatalf("expected distinct $defs refs, got primary=%q secondary=%q", primaryRef, secondaryRef)
	}
	if doc.Defs[primaryRef] == nil || doc.Defs[primaryRef].Properties["first"] == nil || doc.Defs[primaryRef].Properties["second"] != nil {
		t.Fatalf("unexpected primary $defs[%q]: %+v", primaryRef, doc.Defs[primaryRef])
	}
	if doc.Defs[secondaryRef] == nil || doc.Defs[secondaryRef].Properties["second"] == nil || doc.Defs[secondaryRef].Properties["first"] != nil {
		t.Fatalf("unexpected secondary $defs[%q]: %+v", secondaryRef, doc.Defs[secondaryRef])
	}

	dynamicRoot := reflect.StructOf([]reflect.StructField{
		{Name: "Left", Type: makeLocalConfigA(), Tag: `json:"left"`},
		{Name: "Right", Type: makeLocalConfigB(), Tag: `json:"right"`},
	})
	dynamicDefaults := reflect.New(dynamicRoot).Elem().Interface()
	dynA, err := config.BuildJSONSchemaDocument("", "Dynamic Collision", dynamicDefaults)
	if err != nil {
		t.Fatalf("BuildJSONSchemaDocument(dynamicRoot) A failed: %v", err)
	}
	dynB, err := config.BuildJSONSchemaDocument("", "Dynamic Collision", dynamicDefaults)
	if err != nil {
		t.Fatalf("BuildJSONSchemaDocument(dynamicRoot) B failed: %v", err)
	}

	leftRef := strings.TrimPrefix(dynA.Properties["left"].Ref, "#/$defs/")
	rightRef := strings.TrimPrefix(dynA.Properties["right"].Ref, "#/$defs/")
	if leftRef == "" || rightRef == "" || leftRef == rightRef {
		t.Fatalf("expected distinct dynamic $defs refs, got left=%q right=%q", leftRef, rightRef)
	}
	if dynA.Defs[leftRef] == nil || dynA.Defs[leftRef].Properties["alpha"] == nil {
		t.Fatalf("expected alpha in left def %q, got %+v", leftRef, dynA.Defs[leftRef])
	}
	if dynA.Defs[rightRef] == nil || dynA.Defs[rightRef].Properties["beta"] == nil {
		t.Fatalf("expected beta in right def %q, got %+v", rightRef, dynA.Defs[rightRef])
	}

	encA, err := json.Marshal(dynA, json.Deterministic(true))
	if err != nil {
		t.Fatalf("marshal dynA: %v", err)
	}
	encB, err := json.Marshal(dynB, json.Deterministic(true))
	if err != nil {
		t.Fatalf("marshal dynB: %v", err)
	}
	if !bytes.Equal(encA, encB) {
		t.Fatalf("expected deterministic schema output across runs")
	}
}

func TestBuildJSONSchemaDocumentIDDefaultsDurationAndUnsigned(t *testing.T) {
	t.Parallel()

	const (
		schemaID = "https://example.com/schemas/hardened.schema.json"
		sentinel = "dev-internal-rpc-shared-secret-change-me"
	)

	defaults := hardenedLeafConfig{
		BoolFalse:       false,
		BoolTrue:        true,
		PtrBoolNil:      nil,
		PtrBoolFalse:    new(false),
		CountZero:       0,
		CountPos:        42,
		UnsignedZero:    0,
		UnsignedPos:     16,
		Ratio:           0.25,
		EmptyStr:        "",
		NonEmptyStr:     "memoh",
		EmptySlice:      nil,
		NonEmptySlice:   []string{"a", "b"},
		EmptyMap:        map[string]string{},
		NonEmptyMap:     map[string]string{"zeta": "last", "alpha": "first"},
		SecretMap:       map[string]config.Secret{"v1": config.NewSecret(sentinel)},
		ZeroDuration:    0,
		NonZeroDuration: 5 * time.Second,
		ZeroTime:        time.Time{},
		NonZeroTime:     time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC),
		Secret:          config.NewSecret(sentinel),
		SecretItems:     []secretItem{{Name: "dev", Token: config.NewSecret(sentinel)}},
		PublicItems: []publicItem{{
			Name:    "primary",
			Timeout: 250 * time.Millisecond,
			Labels:  map[string]string{"env": "dev", "tier": "edge"},
		}},
	}

	doc, err := config.BuildJSONSchemaDocument(schemaID, "Hardened Leaf Config", defaults)
	if err != nil {
		t.Fatalf("BuildJSONSchemaDocument failed: %v", err)
	}

	encoded, err := json.Marshal(doc, json.Deterministic(true), jsontext.WithIndent("  "))
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}

	if bytes.Contains(encoded, []byte(sentinel)) || bytes.Contains(encoded, []byte("[REDACTED]")) {
		t.Fatalf("schema output leaked secret material:\n%s", string(encoded))
	}

	var rawDoc map[string]any
	if err := json.Unmarshal(encoded, &rawDoc); err != nil {
		t.Fatalf("unmarshal raw schema: %v", err)
	}
	if rawDoc["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
		t.Fatalf("unexpected $schema: %v", rawDoc["$schema"])
	}
	if rawDoc["$id"] != schemaID {
		t.Fatalf("unexpected $id: %v, want %q", rawDoc["$id"], schemaID)
	}
	if _, hasReq := rawDoc["required"]; hasReq {
		t.Fatalf("root schema must not mark env-injectable fields required: %v", rawDoc["required"])
	}

	rawProps, ok := rawDoc["properties"].(map[string]any)
	if !ok {
		t.Fatalf("missing properties object in raw schema")
	}

	assertRawPropDefault(t, rawProps, "bool_false", false)
	assertRawPropDefault(t, rawProps, "bool_true", true)
	assertRawPropDefault(t, rawProps, "ptr_bool_false", false)
	assertRawPropDefault(t, rawProps, "count_zero", float64(0))
	assertRawPropDefault(t, rawProps, "count_pos", float64(42))
	assertRawPropDefault(t, rawProps, "unsigned_zero", float64(0))
	assertRawPropDefault(t, rawProps, "unsigned_pos", float64(16))
	assertRawPropDefault(t, rawProps, "ratio", 0.25)
	assertRawPropDefault(t, rawProps, "non_empty_str", "memoh")
	assertRawPropDefault(t, rawProps, "non_zero_duration", "5s")
	assertRawPropDefault(t, rawProps, "non_zero_time", "2026-12-21T10:00:00Z")

	for _, omitted := range []string{
		"ptr_bool_nil",
		"empty_str",
		"empty_slice",
		"empty_map",
		"secret_map",
		"zero_duration",
		"zero_time",
		"secret",
		"secret_items",
	} {
		prop := mustRawProp(t, rawProps, omitted)
		if _, exists := prop["default"]; exists {
			t.Fatalf("property %q must not emit default, got %v", omitted, prop["default"])
		}
	}

	nonEmptySlice := mustRawProp(t, rawProps, "non_empty_slice")
	if !reflect.DeepEqual(nonEmptySlice["default"], []any{"a", "b"}) {
		t.Fatalf("non_empty_slice default = %#v, want [a b]", nonEmptySlice["default"])
	}
	nonEmptyMap := mustRawProp(t, rawProps, "non_empty_map")
	wantMapDefault := map[string]any{"alpha": "first", "zeta": "last"}
	if !reflect.DeepEqual(nonEmptyMap["default"], wantMapDefault) {
		t.Fatalf("non_empty_map default = %#v, want %#v", nonEmptyMap["default"], wantMapDefault)
	}
	publicItems := mustRawProp(t, rawProps, "public_items")
	wantPublicItems := []any{map[string]any{
		"name":    "primary",
		"timeout": "250ms",
		"labels":  map[string]any{"env": "dev", "tier": "edge"},
	}}
	if !reflect.DeepEqual(publicItems["default"], wantPublicItems) {
		t.Fatalf("public_items default = %#v, want %#v", publicItems["default"], wantPublicItems)
	}

	for _, fieldName := range []string{"unsigned_zero", "unsigned_pos"} {
		prop := mustRawProp(t, rawProps, fieldName)
		minVal, hasMin := prop["minimum"]
		if !hasMin || minVal != float64(0) {
			t.Fatalf("unsigned property %q minimum = (%v, %v), want (0, true)", fieldName, minVal, hasMin)
		}
	}
	for _, fieldName := range []string{"count_zero", "count_pos"} {
		prop := mustRawProp(t, rawProps, fieldName)
		if _, hasMin := prop["minimum"]; hasMin {
			t.Fatalf("signed property %q must not emit minimum, got %v", fieldName, prop["minimum"])
		}
	}

	for _, fieldName := range []string{"zero_duration", "non_zero_duration"} {
		prop := mustRawProp(t, rawProps, fieldName)
		pattern, ok := prop["pattern"].(string)
		if !ok || pattern == "" {
			t.Fatalf("duration property %q missing non-empty pattern, got %#v", fieldName, prop["pattern"])
		}
		if !reflect.DeepEqual(prop["examples"], []any{"5s", "250ms"}) {
			t.Fatalf("duration property %q examples = %#v, want [5s 250ms]", fieldName, prop["examples"])
		}
	}
	if desc := mustRawProp(t, rawProps, "non_zero_duration")["description"]; desc != "Explicit duration field" {
		t.Fatalf("doc tag should override default duration description, got %v", desc)
	}

	compiled := compileOfflineSchema(t, schemaID, encoded)
	if compiled.DraftVersion != 2020 {
		t.Fatalf("compiled schema draft = %d, want 2020", compiled.DraftVersion)
	}

	for _, validDur := range []string{
		"0", "+0", "-0", "-1ns",
		".5s", "-.5s", "+.5s", "1.s", "1h.5m", "+5s", "-5s",
		"5s", "250ms", "1h30m", "500us", "500µs", "500μs", "1.5s",
	} {
		if _, parseErr := time.ParseDuration(validDur); parseErr != nil {
			t.Fatalf("sanity check: time.ParseDuration(%q) unexpectedly failed: %v", validDur, parseErr)
		}
		if err := compiled.Validate(map[string]any{"non_zero_duration": validDur}); err != nil {
			t.Fatalf("expected valid duration %q to pass schema validation, got %v", validDur, err)
		}
	}
	for _, invalidDur := range []string{"", ".", ".s", "+.s", "-.s", "00", "5", "-1", "5秒", "30d", "abc"} {
		if _, parseErr := time.ParseDuration(invalidDur); parseErr == nil {
			t.Fatalf("sanity check: time.ParseDuration(%q) unexpectedly succeeded", invalidDur)
		}
		if err := compiled.Validate(map[string]any{"non_zero_duration": invalidDur}); err == nil {
			t.Fatalf("expected invalid duration %q to be rejected by schema", invalidDur)
		}
	}

	if err := compiled.Validate(map[string]any{"unsigned_zero": 0, "unsigned_pos": 10}); err != nil {
		t.Fatalf("expected non-negative unsigned integers to pass, got %v", err)
	}
	if err := compiled.Validate(map[string]any{"unsigned_zero": -1}); err == nil {
		t.Fatal("expected negative unsigned_zero to be rejected by minimum: 0")
	}
	if err := compiled.Validate(map[string]any{"unknown_field": true}); err == nil {
		t.Fatal("expected unknown field to be rejected by additionalProperties: false")
	}
}

func TestBuildJSONSchemaDocumentSharedDefsDefaultConsistency(t *testing.T) {
	t.Parallel()

	defaults := sharedDefsRootConfig{
		DB: sharedPoolDefaults{
			MaxConns:    20,
			MinConns:    2,
			Timeout:     5 * time.Second,
			Name:        "primary",
			Flag:        true,
			CommonFalse: false,
		},
		AdminDB: sharedPoolDefaults{
			MaxConns:    8,
			MinConns:    2,
			Timeout:     5 * time.Second,
			Name:        "",
			Flag:        false,
			CommonFalse: false,
		},
		Public: sharedServerDefaults{
			Addr:    ":18080",
			Timeout: 5 * time.Second,
		},
		Internal: sharedServerDefaults{
			Addr:    ":19090",
			Timeout: 5 * time.Second,
		},
		Admin: embeddedAdminServerDefaults{
			Enabled: true,
			sharedServerDefaults: sharedServerDefaults{
				Addr:    ":18081",
				Timeout: 5 * time.Second,
			},
		},
	}

	doc, err := config.BuildJSONSchemaDocument("", "Shared Defs Config", defaults)
	if err != nil {
		t.Fatalf("BuildJSONSchemaDocument failed: %v", err)
	}

	poolDefName := strings.TrimPrefix(doc.Properties["db"].Ref, "#/$defs/")
	poolProps := doc.Defs[poolDefName].Properties
	for _, conflicting := range []string{"max_conns", "name", "flag"} {
		if poolProps[conflicting].Default != nil {
			t.Fatalf("shared %s.%s has inconsistent defaults across mounts, must omit default (got %#v)", poolDefName, conflicting, poolProps[conflicting].Default)
		}
	}
	if poolProps["min_conns"].Default != int64(2) {
		t.Fatalf("shared %s.min_conns default = %#v, want int64(2)", poolDefName, poolProps["min_conns"].Default)
	}
	if poolProps["timeout"].Default != "5s" {
		t.Fatalf("shared %s.timeout default = %#v, want 5s", poolDefName, poolProps["timeout"].Default)
	}
	if poolProps["common_false"].Default != false {
		t.Fatalf("shared %s.common_false default = %#v, want false", poolDefName, poolProps["common_false"].Default)
	}

	srvDefName := strings.TrimPrefix(doc.Properties["public"].Ref, "#/$defs/")
	srvProps := doc.Defs[srvDefName].Properties
	if srvProps["addr"].Default != nil {
		t.Fatalf("shared %s.addr differs between :18080 and :19090, must omit default (got %#v)", srvDefName, srvProps["addr"].Default)
	}
	if srvProps["timeout"].Default != "5s" {
		t.Fatalf("shared %s.timeout default = %#v, want 5s", srvDefName, srvProps["timeout"].Default)
	}

	adminDefName := strings.TrimPrefix(doc.Properties["admin"].Ref, "#/$defs/")
	adminProps := doc.Defs[adminDefName].Properties
	if adminProps["enabled"].Default != true {
		t.Fatalf("embedded owner %s.enabled default = %#v, want true", adminDefName, adminProps["enabled"].Default)
	}
	if adminProps["addr"].Default != ":18081" {
		t.Fatalf("embedded owner %s.addr default = %#v, want :18081", adminDefName, adminProps["addr"].Default)
	}
	if !slices.Equal(adminProps["timeout"].Examples, []string{"5s", "250ms"}) {
		t.Fatalf("embedded owner %s.timeout examples = %v, want [5s 250ms]", adminDefName, adminProps["timeout"].Examples)
	}

	itemDefName := strings.TrimPrefix(doc.Properties["items"].Items.Ref, "#/$defs/")
	itemProps := doc.Defs[itemDefName].Properties
	for _, fieldName := range []string{"enabled", "retries"} {
		if itemProps[fieldName].Default != nil {
			t.Fatalf("uninstantiated slice element %s.%s must not synthesize default, got %#v", itemDefName, fieldName, itemProps[fieldName].Default)
		}
	}
}

func TestBuildJSONSchemaDocumentNilPointerStructConflictAndShadowing(t *testing.T) {
	t.Parallel()

	t.Run("nil_pointer_conflicts_with_populated_sibling_and_nested_struct", func(t *testing.T) {
		t.Parallel()
		doc, err := config.BuildJSONSchemaDocument("", "Nil Pointer Conflict", nilPtrConflictRoot{
			Primary: optionalMountDefaults{
				Host: "db.internal",
				Sub:  nestedSubDefaults{Timeout: 5 * time.Second},
			},
			Secondary: nil,
		})
		if err != nil {
			t.Fatalf("BuildJSONSchemaDocument failed: %v", err)
		}
		optDefName := strings.TrimPrefix(doc.Properties["primary"].Ref, "#/$defs/")
		optProps := doc.Defs[optDefName].Properties
		if optProps["host"].Default != nil {
			t.Fatalf("shared %s.host must omit default when sibling mount is nil *T, got %#v", optDefName, optProps["host"].Default)
		}
		subDefName := strings.TrimPrefix(optProps["sub"].Ref, "#/$defs/")
		subProps := doc.Defs[subDefName].Properties
		if subProps["timeout"].Default != nil {
			t.Fatalf("nested %s.timeout must omit default when parent sibling mount is nil *T, got %#v", subDefName, subProps["timeout"].Default)
		}
	})

	t.Run("nil_pointer_field_shadows_later_embedded_struct_field", func(t *testing.T) {
		t.Parallel()
		doc, err := config.BuildJSONSchemaDocument("", "Nil Pointer Shadow", nilPtrShadowRoot{
			Target:                   nil,
			shadowedEmbeddedDefaults: shadowedEmbeddedDefaults{Target: "leaked-embedded-default"},
		})
		if err != nil {
			t.Fatalf("BuildJSONSchemaDocument failed: %v", err)
		}
		targetProp := doc.Properties["target"]
		if targetProp == nil || targetProp.Ref == "" {
			t.Fatalf("expected direct target *optionalMountDefaults $ref to shadow embedded string field, got %+v", targetProp)
		}
		if targetProp.Default != nil {
			t.Fatalf("shadowed embedded default must not leak onto direct nil *T property, got %#v", targetProp.Default)
		}
	})

	t.Run("cyclic_slice_element_terminates_and_omits_default", func(t *testing.T) {
		t.Parallel()
		node := &cyclicSliceElement{Name: "loop"}
		node.Next = node
		doc, err := config.BuildJSONSchemaDocument("", "Cyclic Slice", cyclicSliceRoot{
			Nodes: []*cyclicSliceElement{node},
		})
		if err != nil {
			t.Fatalf("BuildJSONSchemaDocument failed: %v", err)
		}
		if doc.Properties["nodes"].Default != nil {
			t.Fatalf("cyclic slice must omit default safely, got %#v", doc.Properties["nodes"].Default)
		}
	})

	t.Run("cyclic_map_value_terminates_and_omits_default", func(t *testing.T) {
		t.Parallel()
		node := &cyclicMapElement{Name: "loop"}
		node.Children = map[string]*cyclicMapElement{"self": node}
		doc, err := config.BuildJSONSchemaDocument("", "Cyclic Map Value", cyclicMapElementRoot{
			Nodes: map[string]*cyclicMapElement{"root": node},
		})
		if err != nil {
			t.Fatalf("BuildJSONSchemaDocument failed: %v", err)
		}
		if doc.Properties["nodes"].Default != nil {
			t.Fatalf("cyclic map value must omit default safely, got %#v", doc.Properties["nodes"].Default)
		}
	})

	t.Run("recursive_map_type_returns_error_without_overflow", func(t *testing.T) {
		t.Parallel()
		g := make(cyclicMap)
		g["self"] = g
		if _, err := config.BuildJSONSchemaDocument("", "Recursive Map Type", cyclicMapRoot{Graph: g}); err == nil {
			t.Fatal("expected recursive non-struct map type to return error")
		}
	})
}

func TestBuildJSONSchemaDocumentSchemaIDValidation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		id   string
	}{
		{name: "whitespace_only", id: "   "},
		{name: "leading_space", id: " https://example.com/a.schema.json"},
		{name: "embedded_space", id: "https://example.com/a b.schema.json"},
		{name: "control_newline", id: "https://example.com/a\n.schema.json"},
		{name: "fragment", id: "https://example.com/a.schema.json#defs"},
		{name: "empty_fragment", id: "https://example.com/a.schema.json#"},
		{name: "bare_hash", id: "#"},
		{name: "malformed_scheme", id: "://invalid"},
		{name: "malformed_ipv6", id: "https://[::1/a.json"},
		{name: "empty_authority", id: "https://"},
		{name: "query_only", id: "?version=1"},
	} {
		t.Run("rejects_"+tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := config.BuildJSONSchemaDocument(tc.id, "Bad ID", sampleCfg{}); err == nil {
				t.Fatalf("BuildJSONSchemaDocument(%q) unexpectedly succeeded", tc.id)
			}
		})
	}

	for _, validID := range []string{
		"",
		"https://example.com/schemas/sample.schema.json",
		"schemas/sample.schema.json",
		"urn:memoh:config:sample",
	} {
		t.Run("accepts_"+validID, func(t *testing.T) {
			t.Parallel()
			doc, err := config.BuildJSONSchemaDocument(validID, "Valid ID", sampleCfg{})
			if err != nil {
				t.Fatalf("BuildJSONSchemaDocument(%q) failed: %v", validID, err)
			}
			if doc.ID != validID {
				t.Fatalf("doc.ID = %q, want %q", doc.ID, validID)
			}
		})
	}
}

func TestBuildJSONSchemaDocumentDirectAndCollectionMixedMount(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		peers          []mixedMountPeer
		wantSliceDef   bool
		wantFirstTimer string
	}{
		{
			name:         "nil_slice",
			peers:        nil,
			wantSliceDef: false,
		},
		{
			name:           "differing_slice_element",
			peers:          []mixedMountPeer{{Timeout: 10 * time.Second, Enabled: false}},
			wantSliceDef:   true,
			wantFirstTimer: "10s",
		},
		{
			name:           "same_value_slice_element",
			peers:          []mixedMountPeer{{Timeout: 5 * time.Second, Enabled: true}},
			wantSliceDef:   true,
			wantFirstTimer: "5s",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			doc, err := config.BuildJSONSchemaDocument("", "Mixed Slice Mount", mixedSliceMountRoot{
				Primary: mixedMountPeer{Timeout: 5 * time.Second, Enabled: true},
				Peers:   tc.peers,
			})
			if err != nil {
				t.Fatalf("BuildJSONSchemaDocument failed: %v", err)
			}
			peerDefName := strings.TrimPrefix(doc.Properties["primary"].Ref, "#/$defs/")
			peerProps := doc.Defs[peerDefName].Properties
			for _, fieldName := range []string{"timeout", "enabled"} {
				if peerProps[fieldName].Default != nil {
					t.Fatalf("shared %s.%s must omit default when also mounted in slice, got %#v", peerDefName, fieldName, peerProps[fieldName].Default)
				}
			}
			if !tc.wantSliceDef {
				if doc.Properties["peers"].Default != nil {
					t.Fatalf("nil peers slice must omit default, got %#v", doc.Properties["peers"].Default)
				}
				return
			}
			sliceDef, ok := doc.Properties["peers"].Default.([]any)
			if !ok || len(sliceDef) != 1 {
				t.Fatalf("expected 1-item peers default, got %#v", doc.Properties["peers"].Default)
			}
			firstItem, _ := sliceDef[0].(map[string]any)
			if firstItem["timeout"] != tc.wantFirstTimer {
				t.Fatalf("peers default[0].timeout = %#v, want %q", firstItem["timeout"], tc.wantFirstTimer)
			}
		})
	}

	t.Run("direct_and_map_mixed_mount", func(t *testing.T) {
		t.Parallel()
		doc, err := config.BuildJSONSchemaDocument("", "Mixed Map Mount", mixedMapMountRoot{
			Primary: mixedMountPeer{Timeout: 5 * time.Second, Enabled: true},
			Peers: map[string]mixedMountPeer{
				"eu": {Timeout: 10 * time.Second, Enabled: false},
			},
		})
		if err != nil {
			t.Fatalf("BuildJSONSchemaDocument failed: %v", err)
		}
		peerDefName := strings.TrimPrefix(doc.Properties["primary"].Ref, "#/$defs/")
		peerProps := doc.Defs[peerDefName].Properties
		for _, fieldName := range []string{"timeout", "enabled"} {
			if peerProps[fieldName].Default != nil {
				t.Fatalf("shared %s.%s must omit default when also mounted in map, got %#v", peerDefName, fieldName, peerProps[fieldName].Default)
			}
		}
		wantMap := map[string]any{"eu": map[string]any{"timeout": "10s", "enabled": false}}
		if !reflect.DeepEqual(doc.Properties["peers"].Default, wantMap) {
			t.Fatalf("peers map default = %#v, want %#v", doc.Properties["peers"].Default, wantMap)
		}
	})
}

func TestBuildJSONSchemaDocumentOffsetZeroPointerNotFalseCycle(t *testing.T) {
	t.Parallel()

	box := &offsetZeroBox{first: offsetZeroInner{Label: "offset-zero-ok"}}
	box.Alias = &box.first

	doc, err := config.BuildJSONSchemaDocument("", "Offset Zero", offsetZeroRoot{
		Box:   box,
		Boxes: []*offsetZeroBox{box},
	})
	if err != nil {
		t.Fatalf("BuildJSONSchemaDocument failed: %v", err)
	}

	boxDefName := strings.TrimPrefix(doc.Properties["box"].Ref, "#/$defs/")
	innerDefName := strings.TrimPrefix(doc.Defs[boxDefName].Properties["alias"].Ref, "#/$defs/")
	if got := doc.Defs[innerDefName].Properties["label"].Default; got != nil {
		// Box is also mounted via Boxes []*offsetZeroBox, so $defs leaf omits default;
		// verify the slice element itself did NOT drop the offset-zero Alias pointer.
		t.Fatalf("expected mixed direct+slice mount to omit $defs leaf default, got %#v", got)
	}
	wantBoxes := []any{map[string]any{"alias": map[string]any{"label": "offset-zero-ok"}}}
	if !reflect.DeepEqual(doc.Properties["boxes"].Default, wantBoxes) {
		t.Fatalf("offset-zero pointer inside slice element was falsely flagged as cycle: got %#v, want %#v", doc.Properties["boxes"].Default, wantBoxes)
	}

	// Direct-only mount (without Boxes) must preserve offsetZeroInner.label default via Alias.
	directDoc, err := config.BuildJSONSchemaDocument("", "Offset Zero Direct", struct {
		Box *offsetZeroBox `json:"box"`
	}{Box: box})
	if err != nil {
		t.Fatalf("BuildJSONSchemaDocument(direct) failed: %v", err)
	}
	directBoxDef := strings.TrimPrefix(directDoc.Properties["box"].Ref, "#/$defs/")
	directInnerDef := strings.TrimPrefix(directDoc.Defs[directBoxDef].Properties["alias"].Ref, "#/$defs/")
	if got := directDoc.Defs[directInnerDef].Properties["label"].Default; got != "offset-zero-ok" {
		t.Fatalf("direct offset-zero pointer default = %#v, want %q", got, "offset-zero-ok")
	}
}

func TestBuildJSONSchemaDocumentEmbeddedDepthPriorityShadowing(t *testing.T) {
	t.Parallel()

	var defaults depthPriorityRoot
	defaults.depthDeepInner.Shared = "deep-shadowed"
	defaults.DeepOnly = "kept-deep"
	defaults.Shared = 42

	doc, err := config.BuildJSONSchemaDocument("", "Depth Priority", defaults)
	if err != nil {
		t.Fatalf("BuildJSONSchemaDocument failed: %v", err)
	}
	sharedProp := doc.Properties["shared"]
	if sharedProp == nil || sharedProp.Type != "integer" || sharedProp.Default != int64(42) {
		t.Fatalf("shallower embedded field must shadow deeper embedded field: got %+v", sharedProp)
	}
	deepProp := doc.Properties["deep_only"]
	if deepProp == nil || deepProp.Type != "string" || deepProp.Default != "kept-deep" {
		t.Fatalf("non-shadowed deeper embedded field must remain promoted: got %+v", deepProp)
	}
}

func TestBuildJSONSchemaDocumentSameDepthDominantFieldRules(t *testing.T) {
	t.Parallel()

	t.Run("same_depth_collision_cancels_out_and_blocks_deeper_field", func(t *testing.T) {
		t.Parallel()
		rootType := reflect.StructOf([]reflect.StructField{
			{Name: "CollisionLeft", Type: reflect.TypeFor[collisionLeft](), Anonymous: true},
			{Name: "CollisionRight", Type: reflect.TypeFor[collisionRight](), Anonymous: true},
			{Name: "CollisionDeepWrapper", Type: reflect.TypeFor[collisionDeepWrapper](), Anonymous: true},
		})
		rootVal := reflect.New(rootType).Elem()
		var deepWrap collisionDeepWrapper
		deepWrap.Shared = "deep-must-not-resurrect"
		rootVal.Field(0).Set(reflect.ValueOf(collisionLeft{Shared: "left", LeftOnly: "only-left"}))
		rootVal.Field(1).Set(reflect.ValueOf(collisionRight{Shared: 7, RightOnly: "only-right"}))
		rootVal.Field(2).Set(reflect.ValueOf(deepWrap))

		doc, err := config.BuildJSONSchemaDocument("", "Same Depth Collision", rootVal.Interface())
		if err != nil {
			t.Fatalf("BuildJSONSchemaDocument failed: %v", err)
		}
		if prop, exists := doc.Properties["shared"]; exists {
			t.Fatalf("colliding same-depth field must cancel out without falling back to deeper level, got %+v", prop)
		}
		if prop := doc.Properties["left_only"]; prop == nil || prop.Default != "only-left" {
			t.Fatalf("non-colliding left_only must remain promoted, got %+v", prop)
		}
		if prop := doc.Properties["right_only"]; prop == nil || prop.Default != "only-right" {
			t.Fatalf("non-colliding right_only must remain promoted, got %+v", prop)
		}
	})

	t.Run("diamond_embedding_at_same_depth_cancels_ambiguous_fields", func(t *testing.T) {
		t.Parallel()
		var defaults diamondCollisionRoot
		defaults.diamondBranchA.Ambiguous = "from-a"
		defaults.diamondBranchB.Ambiguous = "from-b"
		defaults.BranchA = "a"
		defaults.BranchB = "b"

		doc, err := config.BuildJSONSchemaDocument("", "Diamond Collision", defaults)
		if err != nil {
			t.Fatalf("BuildJSONSchemaDocument failed: %v", err)
		}
		if prop, exists := doc.Properties["ambiguous"]; exists {
			t.Fatalf("diamond-embedded field at same depth must cancel out, got %+v", prop)
		}
		if prop := doc.Properties["branch_a"]; prop == nil || prop.Default != "a" {
			t.Fatalf("unique branch_a must remain promoted, got %+v", prop)
		}
		if prop := doc.Properties["branch_b"]; prop == nil || prop.Default != "b" {
			t.Fatalf("unique branch_b must remain promoted, got %+v", prop)
		}
	})

	t.Run("explicit_json_tag_beats_untagged_field_at_same_depth", func(t *testing.T) {
		t.Parallel()
		var untaggedFirst tagPrecedenceUntaggedFirstRoot
		untaggedFirst.Title = "untagged"
		untaggedFirst.Label = 99
		docA, err := config.BuildJSONSchemaDocument("", "Untagged First", untaggedFirst)
		if err != nil {
			t.Fatalf("BuildJSONSchemaDocument(untaggedFirst) failed: %v", err)
		}
		if prop := docA.Properties["Title"]; prop == nil || prop.Type != "integer" || prop.Default != int64(99) {
			t.Fatalf("explicit json tag must beat untagged field declared earlier, got %+v", prop)
		}

		var taggedFirst tagPrecedenceTaggedFirstRoot
		taggedFirst.Title = "untagged"
		taggedFirst.Label = 88
		docB, err := config.BuildJSONSchemaDocument("", "Tagged First", taggedFirst)
		if err != nil {
			t.Fatalf("BuildJSONSchemaDocument(taggedFirst) failed: %v", err)
		}
		if prop := docB.Properties["Title"]; prop == nil || prop.Type != "integer" || prop.Default != int64(88) {
			t.Fatalf("explicit json tag must beat untagged field declared later, got %+v", prop)
		}
	})

	t.Run("unique_explicit_tag_beats_diamond_untagged_at_same_depth", func(t *testing.T) {
		t.Parallel()
		var defaults diamondWithUniqueTaggedRoot
		defaults.diamondUntaggedBranchA.Value = "a"
		defaults.diamondUntaggedBranchB.Value = "b"
		defaults.Num = 123

		doc, err := config.BuildJSONSchemaDocument("", "Diamond Plus Unique Tag", defaults)
		if err != nil {
			t.Fatalf("BuildJSONSchemaDocument failed: %v", err)
		}
		if prop := doc.Properties["Value"]; prop == nil || prop.Type != "integer" || prop.Default != int64(123) {
			t.Fatalf("unique explicit json tag must beat untagged diamond at same depth, got %+v", prop)
		}
	})
}

func TestBuildJSONSchemaDocumentRangeTag(t *testing.T) {
	t.Parallel()

	type rangeValidConfig struct {
		Required        int  `json:"required" schema:"range=1..8"`
		Optional        *int `json:"optional,omitzero" schema:"range=1..8"`
		ZeroMin         int  `json:"zero_min" schema:"range=0..8"`
		OptionalZeroMin *int `json:"optional_zero_min,omitzero" schema:"range=0..8"`
		ZeroMax         int  `json:"zero_max" schema:"range=-2..0"`
		ExactZero       *int `json:"exact_zero,omitzero" schema:"range=0..0"`
	}

	const schemaID = "https://example.com/schemas/range.schema.json"
	doc, err := config.BuildJSONSchemaDocument(schemaID, "Range Config", rangeValidConfig{
		Required: 3,
		ZeroMin:  0,
		ZeroMax:  0,
	})
	if err != nil {
		t.Fatalf("BuildJSONSchemaDocument(rangeValidConfig) failed: %v", err)
	}

	encoded, err := json.Marshal(doc, json.Deterministic(true), jsontext.WithIndent("  "))
	if err != nil {
		t.Fatalf("marshal range schema: %v", err)
	}

	var rawDoc map[string]any
	if err := json.Unmarshal(encoded, &rawDoc); err != nil {
		t.Fatalf("unmarshal raw range schema: %v", err)
	}
	rawProps, ok := rawDoc["properties"].(map[string]any)
	if !ok {
		t.Fatal("missing properties in raw range schema")
	}

	for _, tc := range []struct {
		field   string
		wantMin float64
		wantMax float64
	}{
		{field: "required", wantMin: 1, wantMax: 8},
		{field: "optional", wantMin: 1, wantMax: 8},
		{field: "zero_min", wantMin: 0, wantMax: 8},
		{field: "optional_zero_min", wantMin: 0, wantMax: 8},
		{field: "zero_max", wantMin: -2, wantMax: 0},
		{field: "exact_zero", wantMin: 0, wantMax: 0},
	} {
		prop := mustRawProp(t, rawProps, tc.field)
		if prop["type"] != "integer" {
			t.Fatalf("property %q type = %v, want integer", tc.field, prop["type"])
		}
		gotMin, hasMin := prop["minimum"]
		if !hasMin || gotMin != tc.wantMin {
			t.Fatalf("property %q minimum = (%v, %v), want (%v, true)", tc.field, gotMin, hasMin, tc.wantMin)
		}
		gotMax, hasMax := prop["maximum"]
		if !hasMax || gotMax != tc.wantMax {
			t.Fatalf("property %q maximum = (%v, %v), want (%v, true)", tc.field, gotMax, hasMax, tc.wantMax)
		}
	}

	compiled := compileOfflineSchema(t, schemaID, encoded)
	for _, valid := range []map[string]any{
		{},
		{"required": 1, "optional": 1, "zero_min": 0, "optional_zero_min": 0, "zero_max": -2, "exact_zero": 0},
		{"required": 8, "optional": 8, "zero_min": 8, "optional_zero_min": 8, "zero_max": 0, "exact_zero": 0},
	} {
		if err := compiled.Validate(valid); err != nil {
			t.Fatalf("expected %v to satisfy range schema, got %v", valid, err)
		}
	}
	for _, invalid := range []map[string]any{
		{"required": 0},
		{"required": -1},
		{"required": 9},
		{"optional": 0},
		{"optional": 9},
		{"zero_min": -1},
		{"zero_min": 9},
		{"optional_zero_min": -1},
		{"optional_zero_min": 9},
		{"zero_max": -3},
		{"zero_max": 1},
		{"exact_zero": -1},
		{"exact_zero": 1},
	} {
		if err := compiled.Validate(invalid); err == nil {
			t.Fatalf("expected %v to be rejected by range schema", invalid)
		}
	}

	for _, tc := range []struct {
		name     string
		defaults any
	}{
		{
			name: "reversed_bounds",
			defaults: struct {
				Val int `json:"val" schema:"range=8..1"`
			}{},
		},
		{
			name: "missing_upper_bound",
			defaults: struct {
				Val int `json:"val" schema:"range=1.."`
			}{},
		},
		{
			name: "missing_lower_bound",
			defaults: struct {
				Val int `json:"val" schema:"range=..8"`
			}{},
		},
		{
			name: "missing_separator",
			defaults: struct {
				Val int `json:"val" schema:"range=1"`
			}{},
		},
		{
			name: "extra_separator",
			defaults: struct {
				Val int `json:"val" schema:"range=1..4..8"`
			}{},
		},
		{
			name: "non_integer_bound",
			defaults: struct {
				Val int `json:"val" schema:"range=a..8"`
			}{},
		},
		{
			name: "non_int_string",
			defaults: struct {
				Val string `json:"val" schema:"range=1..8"`
			}{},
		},
		{
			name: "non_int_int64",
			defaults: struct {
				Val int64 `json:"val" schema:"range=1..8"`
			}{},
		},
		{
			name: "non_int_uint",
			defaults: struct {
				Val uint `json:"val" schema:"range=1..8"`
			}{},
		},
		{
			name: "non_int_ptr_string",
			defaults: struct {
				Val *string `json:"val" schema:"range=1..8"`
			}{},
		},
	} {
		t.Run("rejects_"+tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := config.BuildJSONSchemaDocument("", "Invalid Range", tc.defaults); err == nil || !strings.Contains(err.Error(), "schema range") {
				t.Fatalf("BuildJSONSchemaDocument(%s) = %v, want schema range error", tc.name, err)
			}
		})
	}
}

func mustRawProp(t *testing.T, props map[string]any, name string) map[string]any {
	t.Helper()
	raw, ok := props[name].(map[string]any)
	if !ok {
		t.Fatalf("missing property %q in marshaled schema", name)
	}
	return raw
}

func assertRawPropDefault(t *testing.T, props map[string]any, name string, want any) {
	t.Helper()
	prop := mustRawProp(t, props, name)
	got, exists := prop["default"]
	if !exists {
		t.Fatalf("property %q missing default in marshaled JSON, want %#v", name, want)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("property %q default = %#v, want %#v", name, got, want)
	}
}

func compileOfflineSchema(t *testing.T, schemaID string, schemaBytes []byte) *jsonschema.Schema {
	t.Helper()
	schemaDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaBytes))
	if err != nil {
		t.Fatalf("jsonschema.UnmarshalJSON: %v", err)
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.AssertFormat()
	c.UseLoader(offlineRejectLoader{})
	if addErr := c.AddResource(schemaID, schemaDoc); addErr != nil {
		t.Fatalf("AddResource(%q): %v", schemaID, addErr)
	}
	sch, err := c.Compile(schemaID)
	if err != nil {
		t.Fatalf("Compile(%q): %v", schemaID, err)
	}
	return sch
}

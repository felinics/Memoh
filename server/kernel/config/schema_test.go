package config_test

import (
	"bytes"
	"encoding/json/v2"
	"reflect"
	"strings"
	"testing"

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

func TestBuildJSONSchemaDocumentRejectsMapStringAny(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		typ  reflect.Type
	}{
		{name: "map_string_any", typ: reflect.TypeFor[opaqueMapConfig]()},
		{name: "bare_any", typ: reflect.TypeFor[opaqueAnyConfig]()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := config.BuildJSONSchemaDocument("Opaque Config", tc.typ); err == nil || !strings.Contains(err.Error(), "unsupported reflect kind interface") {
				t.Fatalf("BuildJSONSchemaDocument(%s) = %v, want unsupported reflect kind interface error", tc.name, err)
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

	doc, err := config.BuildJSONSchemaDocument("Colliding Config", reflect.TypeFor[collidingRootConfig]())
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
	dynA, err := config.BuildJSONSchemaDocument("Dynamic Collision", dynamicRoot)
	if err != nil {
		t.Fatalf("BuildJSONSchemaDocument(dynamicRoot) A failed: %v", err)
	}
	dynB, err := config.BuildJSONSchemaDocument("Dynamic Collision", dynamicRoot)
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

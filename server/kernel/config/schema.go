package config

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"
)

const (
	draft202012URI      = "https://json-schema.org/draft/2020-12/schema"
	durationPattern     = `^(?:[+-]?0|[+-]?(?:(?:\d+(?:\.\d*)?|\.\d+)(?:ns|us|µs|μs|ms|s|m|h))+)$`
	tagDoc              = "doc"
	tagSchema           = "schema"
	schemaEnumPrefix    = "enum="
	schemaTypeObject    = "object"
	schemaTypeString    = "string"
	schemaTypeBoolean   = "boolean"
	schemaTypeInteger   = "integer"
	schemaTypeNumber    = "number"
	schemaTypeArray     = "array"
	schemaFormatDate    = "date-time"
	schemaDefsRefPrefix = "#/$defs/"
	schemaDirPerm       = 0o750
	schemaFilePerm      = 0o644
)

var (
	secretType       = reflect.TypeFor[Secret]()
	durationType     = reflect.TypeFor[time.Duration]()
	timeType         = reflect.TypeFor[time.Time]()
	durationExamples = []string{"5s", "250ms"}
)

// JSONSchema represents a JSON Schema Draft 2020-12 node serialized deterministically via encoding/json/v2.
type JSONSchema struct {
	// Schema declares the JSON Schema specification URI on the root document.
	Schema string `json:"$schema,omitzero"`
	// ID declares the canonical schema URI on the root document.
	ID string `json:"$id,omitzero"`
	// Title is the human-readable schema title.
	Title string `json:"title,omitzero"`
	// Description documents the configuration node or field.
	Description string `json:"description,omitzero"`
	// Type specifies the JSON Schema primitive or composite type.
	Type string `json:"type,omitzero"`
	// WriteOnly marks secret fields that should not be echoed back.
	WriteOnly bool `json:"writeOnly,omitzero"`
	// Default records the single-source default value derived from a default configuration instance.
	Default any `json:"default,omitzero"`
	// Enum lists allowed string enum values when constrained.
	Enum []string `json:"enum,omitempty"`
	// Format narrows string representation (such as date-time).
	Format string `json:"format,omitzero"`
	// Pattern constrains string values with a regular expression.
	Pattern string `json:"pattern,omitzero"`
	// Minimum sets the inclusive numeric lower bound (pointer preserves explicit 0).
	Minimum *int `json:"minimum,omitzero"`
	// Examples lists illustrative valid values for editors and documentation.
	Examples []string `json:"examples,omitempty"`
	// Ref points to a shared sub-schema in $defs.
	Ref string `json:"$ref,omitzero"`
	// AdditionalProperties configures whether extra keys or typed map values are permitted.
	AdditionalProperties any `json:"additionalProperties,omitzero"`
	// Properties maps object property names to their schemas.
	Properties map[string]*JSONSchema `json:"properties,omitempty"`
	// Items describes the element schema for array types.
	Items *JSONSchema `json:"items,omitzero"`
	// Defs holds reusable named object schemas referenced via $ref.
	Defs map[string]*JSONSchema `json:"$defs,omitempty"`
}

type fieldDefaultKey struct {
	owner reflect.Type
	name  string
}

type fieldDefaultCandidate struct {
	hasValue bool
	value    any
}

type observedDefault struct {
	seen     bool
	conflict bool
	hasValue bool
	value    any
	encoded  string
}

type structChild struct {
	typ reflect.Type
	val reflect.Value
	ptr uintptr
}

type instanceEntry struct {
	isStruct     bool
	absentStruct reflect.Type
	child        structChild
	cand         fieldDefaultCandidate
}

type schemaBuilder struct {
	defs         map[string]*JSONSchema
	building     map[reflect.Type]bool
	typeDefNames map[reflect.Type]string
	defaults     map[fieldDefaultKey]*observedDefault
}

// BuildJSONSchemaDocument reflects defaults into a complete Draft 2020-12 JSONSchema document
// and derives non-secret field defaults from the provided default configuration struct instance.
func BuildJSONSchemaDocument(id, title string, defaults any) (*JSONSchema, error) {
	rootVal, err := unwrapStructValue(defaults)
	if err != nil {
		return nil, err
	}
	rootType := rootVal.Type()

	b := &schemaBuilder{
		defs:         make(map[string]*JSONSchema),
		building:     make(map[reflect.Type]bool),
		typeDefNames: make(map[reflect.Type]string),
		defaults:     make(map[fieldDefaultKey]*observedDefault),
	}
	b.assignDefNames(rootType)
	if collectErr := b.collectStructDefaults(rootType, rootVal, make(map[uintptr]bool)); collectErr != nil {
		return nil, collectErr
	}
	props, err := b.buildStructProperties(rootType, rootType)
	if err != nil {
		return nil, err
	}

	doc := &JSONSchema{
		Schema:               draft202012URI,
		ID:                   strings.TrimSpace(id),
		Title:                title,
		Type:                 schemaTypeObject,
		AdditionalProperties: false,
		Properties:           props,
	}
	if len(b.defs) > 0 {
		doc.Defs = b.defs
	}
	return doc, nil
}

// WriteJSONSchemaFile builds and writes a deterministic schema document to dir/filename.
func WriteJSONSchemaFile(dir, filename, id, title string, defaults any) error {
	doc, err := BuildJSONSchemaDocument(id, title, defaults)
	if err != nil {
		return fmt.Errorf("build schema %s: %w", filename, err)
	}

	encoded, err := json.Marshal(doc, json.Deterministic(true), jsontext.WithIndent("  "))
	if err != nil {
		return fmt.Errorf("marshal %s: %w", filename, err)
	}
	encoded = append(encoded, '\n')

	if mkErr := os.MkdirAll(dir, schemaDirPerm); mkErr != nil {
		return fmt.Errorf("create dir %q: %w", dir, mkErr)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open root %q: %w", dir, err)
	}
	defer func() { _ = root.Close() }()

	if writeErr := root.WriteFile(filename, encoded, schemaFilePerm); writeErr != nil {
		return fmt.Errorf("write %q: %w", filepath.Join(dir, filename), writeErr)
	}
	return nil
}

func (b *schemaBuilder) collectStructDefaults(ownerType reflect.Type, structVal reflect.Value, visiting map[uintptr]bool) error {
	entries := make(map[string]instanceEntry)
	collectInstanceEntries(structVal, entries, visiting)

	for name, entry := range entries {
		if entry.isStruct {
			if entry.absentStruct != nil {
				if err := b.collectAbsentStructDefaults(entry.absentStruct, make(map[reflect.Type]bool)); err != nil {
					return err
				}
				continue
			}
			if err := b.collectChildStructDefaults(entry.child, visiting); err != nil {
				return err
			}
			continue
		}
		if err := b.recordDefault(fieldDefaultKey{owner: ownerType, name: name}, entry.cand); err != nil {
			return err
		}
	}
	return nil
}

func (b *schemaBuilder) collectAbsentStructDefaults(ownerType reflect.Type, seen map[reflect.Type]bool) error {
	if ownerType == nil || seen[ownerType] {
		return nil
	}
	seen[ownerType] = true

	entries := make(map[string]instanceEntry)
	collectAbsentStructEntries(ownerType, entries, make(map[reflect.Type]bool))
	for name, entry := range entries {
		if entry.isStruct {
			if err := b.collectAbsentStructDefaults(entry.absentStruct, seen); err != nil {
				return err
			}
			continue
		}
		if err := b.recordDefault(fieldDefaultKey{owner: ownerType, name: name}, fieldDefaultCandidate{}); err != nil {
			return err
		}
	}
	return nil
}

func (b *schemaBuilder) collectChildStructDefaults(child structChild, visiting map[uintptr]bool) error {
	if child.ptr != 0 {
		if visiting[child.ptr] {
			return nil
		}
		visiting[child.ptr] = true
		defer delete(visiting, child.ptr)
	}
	return b.collectStructDefaults(child.typ, child.val, visiting)
}

func (b *schemaBuilder) recordDefault(key fieldDefaultKey, cand fieldDefaultCandidate) error {
	encoded := ""
	if cand.hasValue {
		raw, err := json.Marshal(cand.value, json.Deterministic(true))
		if err != nil {
			return fmt.Errorf("encode default for %s.%s: %w", key.owner.Name(), key.name, err)
		}
		encoded = string(raw)
	}

	obs, exists := b.defaults[key]
	if !exists {
		b.defaults[key] = &observedDefault{
			seen:     true,
			hasValue: cand.hasValue,
			value:    cand.value,
			encoded:  encoded,
		}
		return nil
	}
	if obs.conflict {
		return nil
	}
	if obs.hasValue != cand.hasValue || obs.encoded != encoded {
		obs.conflict = true
		obs.hasValue = false
		obs.value = nil
		obs.encoded = ""
	}
	return nil
}

func (b *schemaBuilder) lookupDefault(ownerType reflect.Type, jsonName string) (any, bool) {
	obs, ok := b.defaults[fieldDefaultKey{owner: ownerType, name: jsonName}]
	if !ok || !obs.seen || obs.conflict || !obs.hasValue {
		return nil, false
	}
	return obs.value, true
}

func (b *schemaBuilder) buildStructProperties(ownerType, structType reflect.Type) (map[string]*JSONSchema, error) {
	props := make(map[string]*JSONSchema)
	for field := range structType.Fields() {
		rawJSONTag := field.Tag.Get(tagJSON)
		if rawJSONTag == "-" {
			continue
		}
		jsonName, _, _ := strings.Cut(rawJSONTag, ",")
		jsonName = strings.TrimSpace(jsonName)

		if handled, err := b.mergeEmbeddedProperties(ownerType, field, jsonName, props); err != nil {
			return nil, err
		} else if handled {
			continue
		}
		if !field.IsExported() {
			continue
		}

		if jsonName == "" {
			jsonName = field.Name
		}

		propSchema, err := b.buildFieldSchema(ownerType, structType, field, jsonName)
		if err != nil {
			return nil, err
		}
		props[jsonName] = propSchema
	}
	return props, nil
}

func (b *schemaBuilder) mergeEmbeddedProperties(ownerType reflect.Type, field reflect.StructField, jsonName string, props map[string]*JSONSchema) (bool, error) {
	if !isEmbeddedStructField(field, jsonName) {
		return false, nil
	}
	ft := unwrapPointers(field.Type)
	embeddedProps, err := b.buildStructProperties(ownerType, ft)
	if err != nil {
		return false, err
	}
	for k, v := range embeddedProps {
		if _, exists := props[k]; !exists {
			props[k] = v
		}
	}
	return true, nil
}

func (b *schemaBuilder) buildFieldSchema(ownerType, structType reflect.Type, field reflect.StructField, jsonName string) (*JSONSchema, error) {
	propSchema, err := b.buildType(field.Type)
	if err != nil {
		return nil, fmt.Errorf("field %s.%s: %w", structType.Name(), field.Name, err)
	}
	propCopy := *propSchema
	if doc := strings.TrimSpace(field.Tag.Get(tagDoc)); doc != "" {
		propCopy.Description = doc
	}
	if tag, ok := field.Tag.Lookup(tagSchema); ok {
		values, found := strings.CutPrefix(tag, schemaEnumPrefix)
		if !found || unwrapPointers(field.Type).Kind() != reflect.String {
			return nil, fmt.Errorf("field %s.%s: schema tag must declare a string enum", structType.Name(), field.Name)
		}
		propCopy.Enum = strings.Split(values, "|")
		if slices.Contains(propCopy.Enum, "") {
			return nil, fmt.Errorf("field %s.%s: schema enum contains an empty value", structType.Name(), field.Name)
		}
	}
	if !propCopy.WriteOnly && propCopy.Ref == "" && !containsSecretType(field.Type, make(map[reflect.Type]bool)) {
		if defVal, ok := b.lookupDefault(ownerType, jsonName); ok {
			propCopy.Default = defVal
		}
	}
	return &propCopy, nil
}

func (b *schemaBuilder) buildType(t reflect.Type) (*JSONSchema, error) {
	t = unwrapPointers(t)

	switch t {
	case secretType:
		return &JSONSchema{Type: schemaTypeString, WriteOnly: true}, nil
	case durationType:
		return &JSONSchema{
			Type:        schemaTypeString,
			Description: "Go duration string (e.g. 5s, 250ms)",
			Pattern:     durationPattern,
			Examples:    slices.Clone(durationExamples),
		}, nil
	case timeType:
		return &JSONSchema{
			Type:   schemaTypeString,
			Format: schemaFormatDate,
		}, nil
	}

	switch t.Kind() {
	case reflect.String:
		return &JSONSchema{Type: schemaTypeString}, nil
	case reflect.Bool:
		return &JSONSchema{Type: schemaTypeBoolean}, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return &JSONSchema{Type: schemaTypeInteger}, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		minZero := 0
		return &JSONSchema{Type: schemaTypeInteger, Minimum: &minZero}, nil
	case reflect.Float32, reflect.Float64:
		return &JSONSchema{Type: schemaTypeNumber}, nil
	case reflect.Slice, reflect.Array, reflect.Map, reflect.Struct:
		return b.buildCompositeType(t)
	default:
		return nil, fmt.Errorf("unsupported reflect kind %s (%v)", t.Kind(), t)
	}
}

func (b *schemaBuilder) buildCompositeType(t reflect.Type) (*JSONSchema, error) {
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		elemSchema, err := b.buildType(t.Elem())
		if err != nil {
			return nil, err
		}
		return &JSONSchema{
			Type:  schemaTypeArray,
			Items: elemSchema,
		}, nil
	case reflect.Map:
		if unwrapPointers(t.Key()).Kind() != reflect.String {
			return nil, fmt.Errorf("unsupported map key kind %s", t.Key().Kind())
		}
		valSchema, err := b.buildType(t.Elem())
		if err != nil {
			return nil, err
		}
		return &JSONSchema{
			Type:                 schemaTypeObject,
			AdditionalProperties: valSchema,
		}, nil
	case reflect.Struct:
		return b.buildStructSchema(t)
	default:
		return nil, fmt.Errorf("unsupported reflect kind %s (%v)", t.Kind(), t)
	}
}

func (b *schemaBuilder) buildStructSchema(t reflect.Type) (*JSONSchema, error) {
	if t.Name() == "" {
		props, err := b.buildStructProperties(t, t)
		if err != nil {
			return nil, err
		}
		return &JSONSchema{
			Type:                 schemaTypeObject,
			AdditionalProperties: false,
			Properties:           props,
		}, nil
	}

	defName := b.defName(t)
	if _, exists := b.defs[defName]; !exists && !b.building[t] {
		b.building[t] = true
		props, err := b.buildStructProperties(t, t)
		delete(b.building, t)
		if err != nil {
			return nil, err
		}
		b.defs[defName] = &JSONSchema{
			Type:                 schemaTypeObject,
			AdditionalProperties: false,
			Properties:           props,
		}
	}
	return &JSONSchema{Ref: schemaDefsRefPrefix + defName}, nil
}

func (b *schemaBuilder) defName(t reflect.Type) string {
	t = unwrapPointers(t)
	if name, ok := b.typeDefNames[t]; ok {
		return name
	}
	return schemaDefName(t)
}

func (b *schemaBuilder) assignDefNames(rootType reflect.Type) {
	var order []reflect.Type
	collectNamedStructs(rootType, make(map[reflect.Type]bool), &order)

	groups := make(map[string][]reflect.Type, len(order))
	baseOrder := make([]string, 0, len(order))
	for _, t := range order {
		base := schemaDefName(t)
		if _, ok := groups[base]; !ok {
			baseOrder = append(baseOrder, base)
		}
		groups[base] = append(groups[base], t)
	}

	usedNames := make(map[string]bool, len(order))
	for _, base := range baseOrder {
		if len(groups[base]) == 1 {
			b.typeDefNames[groups[base][0]] = base
			usedNames[base] = true
		}
	}
	for _, base := range baseOrder {
		if len(groups[base]) > 1 {
			b.disambiguateGroup(base, groups[base], usedNames)
		}
	}
}

func (b *schemaBuilder) disambiguateGroup(base string, group []reflect.Type, usedNames map[string]bool) {
	sorted := slices.Clone(group)
	slices.SortStableFunc(sorted, func(a, c reflect.Type) int {
		return cmp.Or(cmp.Compare(a.PkgPath(), c.PkgPath()), cmp.Compare(a.Name(), c.Name()))
	})

	allSegs := make([][]string, len(sorted))
	for i, t := range sorted {
		allSegs[i] = splitPkgSegments(t.PkgPath())
	}
	prefixLen := commonSegmentPrefixLen(allSegs)
	suffixLen := commonSegmentSuffixLen(allSegs, prefixLen)

	for i, t := range sorted {
		segs := allSegs[i]
		distinct := segs[prefixLen : len(segs)-suffixLen]
		baseCandidate := pascalSegments(distinct) + base
		candidate := nextUniqueDefName(baseCandidate, usedNames)
		usedNames[candidate] = true
		b.typeDefNames[t] = candidate
	}
}

func unwrapStructValue(defaults any) (reflect.Value, error) {
	if defaults == nil {
		return reflect.Value{}, errors.New("root config defaults must be a non-nil struct")
	}
	v := reflect.ValueOf(defaults)
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}, fmt.Errorf("root config defaults must be a non-nil struct, got nil %v", v.Type())
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return reflect.Value{}, fmt.Errorf("root config defaults must be a struct, got %v", v.Type())
	}
	return v, nil
}

func collectInstanceEntries(structVal reflect.Value, entries map[string]instanceEntry, visiting map[uintptr]bool) {
	structType := structVal.Type()
	for i := range structType.NumField() {
		field := structType.Field(i)
		rawJSONTag := field.Tag.Get(tagJSON)
		if rawJSONTag == "-" {
			continue
		}
		jsonName, _, _ := strings.Cut(rawJSONTag, ",")
		jsonName = strings.TrimSpace(jsonName)

		if isEmbeddedStructField(field, jsonName) {
			mergeEmbeddedEntries(field.Type, structVal.Field(i), entries, visiting)
			continue
		}
		if !field.IsExported() {
			continue
		}
		if jsonName == "" {
			jsonName = field.Name
		}
		setDirectEntry(entries, jsonName, field.Type, structVal.Field(i))
	}
}

func mergeEmbeddedEntries(fieldType reflect.Type, fieldVal reflect.Value, entries map[string]instanceEntry, visiting map[uintptr]bool) {
	embedded := make(map[string]instanceEntry)
	if embeddedVal, ptr, ok := derefStructField(fieldVal); ok {
		if ptr == 0 || !visiting[ptr] {
			if ptr != 0 {
				visiting[ptr] = true
				defer delete(visiting, ptr)
			}
			collectInstanceEntries(embeddedVal, embedded, visiting)
		}
	} else {
		collectAbsentStructEntries(unwrapPointers(fieldType), embedded, make(map[reflect.Type]bool))
	}
	for k, v := range embedded {
		if _, exists := entries[k]; !exists {
			entries[k] = v
		}
	}
}

func collectAbsentStructEntries(structType reflect.Type, entries map[string]instanceEntry, seen map[reflect.Type]bool) {
	if structType == nil || seen[structType] {
		return
	}
	seen[structType] = true
	defer delete(seen, structType)

	for field := range structType.Fields() {
		rawJSONTag := field.Tag.Get(tagJSON)
		if rawJSONTag == "-" {
			continue
		}
		jsonName, _, _ := strings.Cut(rawJSONTag, ",")
		jsonName = strings.TrimSpace(jsonName)
		if isEmbeddedStructField(field, jsonName) {
			embedded := make(map[string]instanceEntry)
			collectAbsentStructEntries(unwrapPointers(field.Type), embedded, seen)
			for k, v := range embedded {
				if _, exists := entries[k]; !exists {
					entries[k] = v
				}
			}
			continue
		}
		if !field.IsExported() {
			continue
		}
		if jsonName == "" {
			jsonName = field.Name
		}
		ft := unwrapPointers(field.Type)
		if ft.Kind() == reflect.Struct && ft != secretType && ft != timeType {
			entries[jsonName] = instanceEntry{isStruct: true, absentStruct: ft}
			continue
		}
		entries[jsonName] = instanceEntry{}
	}
}

func setDirectEntry(entries map[string]instanceEntry, jsonName string, fieldType reflect.Type, fieldVal reflect.Value) {
	ft := unwrapPointers(fieldType)
	if ft == secretType {
		entries[jsonName] = instanceEntry{}
		return
	}
	if ft.Kind() == reflect.Struct && ft != timeType {
		if childVal, ptr, ok := derefStructField(fieldVal); ok {
			entries[jsonName] = instanceEntry{
				isStruct: true,
				child:    structChild{typ: ft, val: childVal, ptr: ptr},
			}
		} else {
			entries[jsonName] = instanceEntry{
				isStruct:     true,
				absentStruct: ft,
			}
		}
		return
	}
	val, hasVal := extractDefaultValue(fieldVal)
	entries[jsonName] = instanceEntry{
		cand: fieldDefaultCandidate{hasValue: hasVal, value: val},
	}
}

func isEmbeddedStructField(field reflect.StructField, jsonName string) bool {
	if !field.Anonymous || jsonName != "" {
		return false
	}
	ft := unwrapPointers(field.Type)
	return ft.Kind() == reflect.Struct && ft != secretType && ft != timeType
}

func derefStructField(v reflect.Value) (reflect.Value, uintptr, bool) {
	var ptr uintptr
	for v.IsValid() && v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}, 0, false
		}
		ptr = v.Pointer()
		v = v.Elem()
	}
	if !v.IsValid() || v.Kind() != reflect.Struct {
		return reflect.Value{}, 0, false
	}
	return v, ptr, true
}

func unwrapValue(v reflect.Value) (reflect.Value, bool) {
	for v.IsValid() && v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}, false
		}
		v = v.Elem()
	}
	return v, v.IsValid()
}

func extractDefaultValue(v reflect.Value) (any, bool) {
	v, ok := unwrapValue(v)
	if !ok {
		return nil, false
	}
	if val, hasVal, handled := extractSpecialValue(v, true); handled {
		return val, hasVal
	}
	if v.Kind() == reflect.Slice || v.Kind() == reflect.Array {
		return extractSliceDefault(v)
	}
	return extractPrimitiveValue(v, true)
}

func extractElementValue(v reflect.Value, visiting map[uintptr]bool) (any, bool) {
	var ptrs []uintptr
	for v.IsValid() && v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil, false
		}
		ptr := v.Pointer()
		if visiting[ptr] {
			return nil, false
		}
		visiting[ptr] = true
		ptrs = append(ptrs, ptr)
		v = v.Elem()
	}
	defer func() {
		for _, ptr := range ptrs {
			delete(visiting, ptr)
		}
	}()
	if !v.IsValid() {
		return nil, false
	}
	if val, hasVal, handled := extractSpecialValue(v, false); handled {
		return val, hasVal
	}
	switch v.Kind() {
	case reflect.Slice, reflect.Array:
		return extractSliceElements(v, visiting)
	case reflect.Struct:
		return extractStructElementMap(v, visiting)
	default:
		return extractPrimitiveValue(v, false)
	}
}

func extractSpecialValue(v reflect.Value, omitZero bool) (any, bool, bool) {
	switch v.Type() {
	case secretType:
		return nil, false, true
	case durationType:
		d := time.Duration(v.Int())
		if omitZero && d == 0 {
			return nil, false, true
		}
		return d.String(), true, true
	case timeType:
		ts, ok := reflect.TypeAssert[time.Time](v)
		if !ok || (omitZero && ts.IsZero()) {
			return nil, false, true
		}
		return ts.Format(time.RFC3339Nano), true, true
	default:
		return nil, false, false
	}
}

func extractPrimitiveValue(v reflect.Value, omitEmptyString bool) (any, bool) {
	switch v.Kind() {
	case reflect.String:
		s := v.String()
		if omitEmptyString && s == "" {
			return nil, false
		}
		return s, true
	case reflect.Bool:
		return v.Bool(), true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int(), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return v.Uint(), true
	case reflect.Float32, reflect.Float64:
		f := v.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		return f, true
	default:
		return nil, false
	}
}

func extractSliceDefault(v reflect.Value) (any, bool) {
	if v.Len() == 0 || containsSecretType(v.Type(), make(map[reflect.Type]bool)) {
		return nil, false
	}
	return extractSliceElements(v, make(map[uintptr]bool))
}

func extractSliceElements(v reflect.Value, visiting map[uintptr]bool) (any, bool) {
	if v.Kind() == reflect.Slice && !v.IsNil() {
		ptr := v.Pointer()
		if visiting[ptr] {
			return nil, false
		}
		visiting[ptr] = true
		defer delete(visiting, ptr)
	}
	items := make([]any, 0, v.Len())
	for i := range v.Len() {
		item, ok := extractElementValue(v.Index(i), visiting)
		if !ok {
			return nil, false
		}
		items = append(items, item)
	}
	return items, true
}

func extractStructElementMap(v reflect.Value, visiting map[uintptr]bool) (map[string]any, bool) {
	if containsSecretType(v.Type(), make(map[reflect.Type]bool)) {
		return nil, false
	}
	out := make(map[string]any)
	if !populateStructElementMap(v, out, visiting) {
		return nil, false
	}
	return out, true
}

func populateStructElementMap(v reflect.Value, out map[string]any, visiting map[uintptr]bool) bool {
	st := v.Type()
	for i := range st.NumField() {
		field := st.Field(i)
		rawJSONTag := field.Tag.Get(tagJSON)
		if rawJSONTag == "-" {
			continue
		}
		jsonName, opts, _ := strings.Cut(rawJSONTag, ",")
		jsonName = strings.TrimSpace(jsonName)
		if isEmbeddedStructField(field, jsonName) {
			if !mergeEmbeddedElementMap(v.Field(i), out, visiting) {
				return false
			}
			continue
		}
		if !field.IsExported() {
			continue
		}
		if jsonName == "" {
			jsonName = field.Name
		}
		if !setElementMapField(v.Field(i), opts, jsonName, out, visiting) {
			return false
		}
	}
	return true
}

func mergeEmbeddedElementMap(fieldVal reflect.Value, out map[string]any, visiting map[uintptr]bool) bool {
	embeddedVal, ptr, ok := derefStructField(fieldVal)
	if !ok {
		return true
	}
	if ptr != 0 {
		if visiting[ptr] {
			return false
		}
		visiting[ptr] = true
		defer delete(visiting, ptr)
	}
	nested := make(map[string]any)
	if !populateStructElementMap(embeddedVal, nested, visiting) {
		return false
	}
	for k, val := range nested {
		if _, exists := out[k]; !exists {
			out[k] = val
		}
	}
	return true
}

func setElementMapField(fv reflect.Value, opts, jsonName string, out map[string]any, visiting map[uintptr]bool) bool {
	if hasOmitTagOption(opts) && fv.IsZero() {
		return true
	}
	val, ok := extractElementValue(fv, visiting)
	if !ok {
		return fv.Kind() == reflect.Pointer && fv.IsNil()
	}
	out[jsonName] = val
	return true
}

func hasOmitTagOption(opts string) bool {
	for opt := range strings.SplitSeq(opts, ",") {
		switch strings.TrimSpace(opt) {
		case "omitempty", "omitzero":
			return true
		}
	}
	return false
}

func containsSecretType(t reflect.Type, seen map[reflect.Type]bool) bool {
	t = unwrapPointers(t)
	if t == nil {
		return false
	}
	if t == secretType {
		return true
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		return containsSecretType(t.Elem(), seen)
	case reflect.Map:
		return containsSecretType(t.Key(), seen) || containsSecretType(t.Elem(), seen)
	case reflect.Struct:
		if t == timeType || seen[t] {
			return false
		}
		seen[t] = true
		for field := range t.Fields() {
			rawJSONTag := field.Tag.Get(tagJSON)
			if rawJSONTag == "-" {
				continue
			}
			jsonName, _, _ := strings.Cut(rawJSONTag, ",")
			if !field.IsExported() && !isEmbeddedStructField(field, strings.TrimSpace(jsonName)) {
				continue
			}
			if containsSecretType(field.Type, seen) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func collectNamedStructs(structType reflect.Type, seen map[reflect.Type]bool, order *[]reflect.Type) {
	for field := range structType.Fields() {
		rawJSONTag := field.Tag.Get(tagJSON)
		if rawJSONTag == "-" {
			continue
		}
		jsonName, _, _ := strings.Cut(rawJSONTag, ",")
		jsonName = strings.TrimSpace(jsonName)

		if isEmbeddedStructField(field, jsonName) {
			collectNamedStructs(unwrapPointers(field.Type), seen, order)
			continue
		}
		if !field.IsExported() {
			continue
		}
		collectNamedType(field.Type, seen, order)
	}
}

func collectNamedType(t reflect.Type, seen map[reflect.Type]bool, order *[]reflect.Type) {
	t = unwrapPointers(t)
	if t == nil || t == secretType || t == durationType || t == timeType {
		return
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array, reflect.Map:
		collectNamedType(t.Elem(), seen, order)
	case reflect.Struct:
		if t.Name() == "" {
			collectNamedStructs(t, seen, order)
			return
		}
		if seen[t] {
			return
		}
		seen[t] = true
		*order = append(*order, t)
		collectNamedStructs(t, seen, order)
	default:
	}
}

func splitPkgSegments(pkgPath string) []string {
	if pkgPath == "" {
		return nil
	}
	parts := strings.Split(pkgPath, "/")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func commonSegmentPrefixLen(all [][]string) int {
	if len(all) == 0 {
		return 0
	}
	minLen := len(all[0])
	for _, segs := range all[1:] {
		if len(segs) < minLen {
			minLen = len(segs)
		}
	}
	n := 0
	for n < minLen {
		first := all[0][n]
		for _, segs := range all[1:] {
			if segs[n] != first {
				return n
			}
		}
		n++
	}
	return n
}

func commonSegmentSuffixLen(all [][]string, prefixLen int) int {
	if len(all) == 0 {
		return 0
	}
	minRem := len(all[0]) - prefixLen
	for _, segs := range all[1:] {
		if rem := len(segs) - prefixLen; rem < minRem {
			minRem = rem
		}
	}
	n := 0
	for n < minRem {
		first := all[0][len(all[0])-1-n]
		for _, segs := range all[1:] {
			if segs[len(segs)-1-n] != first {
				return n
			}
		}
		n++
	}
	return n
}

func pascalSegments(segs []string) string {
	var sb strings.Builder
	for _, seg := range segs {
		clean := sanitizeIdent(seg)
		if clean == "" {
			continue
		}
		sb.WriteString(strings.ToUpper(clean[:1]) + clean[1:])
	}
	return sb.String()
}

func nextUniqueDefName(baseCandidate string, used map[string]bool) string {
	if !used[baseCandidate] {
		return baseCandidate
	}
	for n := 2; ; n++ {
		candidate := fmt.Sprintf("%s%d", baseCandidate, n)
		if !used[candidate] {
			return candidate
		}
	}
}

func unwrapPointers(t reflect.Type) reflect.Type {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}

func schemaDefName(t reflect.Type) string {
	t = unwrapPointers(t)
	base := sanitizeIdent(t.Name())
	pkgPath := t.PkgPath()
	pkgShort := sanitizeIdent(path.Base(pkgPath))
	if pkgShort == "" || pkgShort == "bootstrap" {
		return base
	}
	prefix := strings.ToUpper(pkgShort[:1]) + pkgShort[1:]
	if strings.HasPrefix(strings.ToLower(base), strings.ToLower(prefix)) {
		return base
	}
	return prefix + base
}

func sanitizeIdent(raw string) string {
	var sb strings.Builder
	upperNext := false
	for _, r := range raw {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !isAlphaNum {
			upperNext = true
			continue
		}
		if upperNext && r >= 'a' && r <= 'z' {
			sb.WriteRune(r - ('a' - 'A'))
		} else {
			sb.WriteRune(r)
		}
		upperNext = false
	}
	return sb.String()
}

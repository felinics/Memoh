package config

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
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
	secretType   = reflect.TypeFor[Secret]()
	durationType = reflect.TypeFor[time.Duration]()
	timeType     = reflect.TypeFor[time.Time]()
)

// JSONSchema represents a JSON Schema Draft 2020-12 node serialized deterministically via encoding/json/v2.
type JSONSchema struct {
	// Schema declares the JSON Schema specification URI on the root document.
	Schema string `json:"$schema,omitzero"`
	// Title is the human-readable schema title.
	Title string `json:"title,omitzero"`
	// Description documents the configuration node or field.
	Description string `json:"description,omitzero"`
	// Type specifies the JSON Schema primitive or composite type.
	Type string `json:"type,omitzero"`
	// WriteOnly marks secret fields that should not be echoed back.
	WriteOnly bool `json:"writeOnly,omitzero"`
	// Enum lists allowed string enum values when constrained.
	Enum []string `json:"enum,omitempty"`
	// Format narrows string representation (such as date-time).
	Format string `json:"format,omitzero"`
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

type schemaBuilder struct {
	defs         map[string]*JSONSchema
	building     map[reflect.Type]bool
	typeDefNames map[reflect.Type]string
}

// BuildJSONSchemaDocument reflects rootType into a complete Draft 2020-12 JSONSchema document.
func BuildJSONSchemaDocument(title string, rootType reflect.Type) (*JSONSchema, error) {
	rootType = unwrapPointers(rootType)
	if rootType == nil || rootType.Kind() != reflect.Struct {
		return nil, fmt.Errorf("root config type must be a struct, got %v", rootType)
	}

	b := &schemaBuilder{
		defs:         make(map[string]*JSONSchema),
		building:     make(map[reflect.Type]bool),
		typeDefNames: make(map[reflect.Type]string),
	}
	b.assignDefNames(rootType)
	props, err := b.buildStructProperties(rootType)
	if err != nil {
		return nil, err
	}

	doc := &JSONSchema{
		Schema:               draft202012URI,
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
func WriteJSONSchemaFile(dir, filename, title string, cfgType reflect.Type) error {
	doc, err := BuildJSONSchemaDocument(title, cfgType)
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

func (b *schemaBuilder) buildStructProperties(structType reflect.Type) (map[string]*JSONSchema, error) {
	props := make(map[string]*JSONSchema)
	for field := range structType.Fields() {
		if !field.IsExported() {
			continue
		}

		rawJSONTag := field.Tag.Get(tagJSON)
		if rawJSONTag == "-" {
			continue
		}
		jsonName, _, _ := strings.Cut(rawJSONTag, ",")
		jsonName = strings.TrimSpace(jsonName)

		if handled, err := b.mergeEmbeddedProperties(field, jsonName, props); err != nil {
			return nil, err
		} else if handled {
			continue
		}

		if jsonName == "" {
			jsonName = field.Name
		}

		propSchema, err := b.buildFieldSchema(structType, field)
		if err != nil {
			return nil, err
		}
		props[jsonName] = propSchema
	}
	return props, nil
}

func (b *schemaBuilder) mergeEmbeddedProperties(field reflect.StructField, jsonName string, props map[string]*JSONSchema) (bool, error) {
	if !field.Anonymous || jsonName != "" {
		return false, nil
	}
	ft := unwrapPointers(field.Type)
	if ft.Kind() != reflect.Struct || ft == secretType || ft == timeType {
		return false, nil
	}
	embeddedProps, err := b.buildStructProperties(ft)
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

func (b *schemaBuilder) buildFieldSchema(structType reflect.Type, field reflect.StructField) (*JSONSchema, error) {
	propSchema, err := b.buildType(field.Type)
	if err != nil {
		return nil, fmt.Errorf("field %s.%s: %w", structType.Name(), field.Name, err)
	}
	if doc := strings.TrimSpace(field.Tag.Get(tagDoc)); doc != "" {
		propCopy := *propSchema
		propCopy.Description = doc
		propSchema = &propCopy
	}
	if tag, ok := field.Tag.Lookup(tagSchema); ok {
		values, found := strings.CutPrefix(tag, schemaEnumPrefix)
		if !found || unwrapPointers(field.Type).Kind() != reflect.String {
			return nil, fmt.Errorf("field %s.%s: schema tag must declare a string enum", structType.Name(), field.Name)
		}
		propSchema.Enum = strings.Split(values, "|")
		if slices.Contains(propSchema.Enum, "") {
			return nil, fmt.Errorf("field %s.%s: schema enum contains an empty value", structType.Name(), field.Name)
		}
	}
	return propSchema, nil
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
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint32, reflect.Uint16, reflect.Uint64:
		return &JSONSchema{Type: schemaTypeInteger}, nil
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
		props, err := b.buildStructProperties(t)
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
		props, err := b.buildStructProperties(t)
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

func collectNamedStructs(structType reflect.Type, seen map[reflect.Type]bool, order *[]reflect.Type) {
	for field := range structType.Fields() {
		if !field.IsExported() {
			continue
		}
		rawJSONTag := field.Tag.Get(tagJSON)
		if rawJSONTag == "-" {
			continue
		}
		jsonName, _, _ := strings.Cut(rawJSONTag, ",")
		jsonName = strings.TrimSpace(jsonName)

		ft := unwrapPointers(field.Type)
		if field.Anonymous && jsonName == "" && ft.Kind() == reflect.Struct && ft != secretType && ft != timeType {
			collectNamedStructs(ft, seen, order)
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

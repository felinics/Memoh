package config

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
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
	// Maximum sets the inclusive numeric upper bound.
	Maximum *int `json:"maximum,omitzero"`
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

type resolvedStructField struct {
	field     reflect.StructField
	owner     reflect.Type
	jsonName  string
	omitEmpty bool
	omitZero  bool
	index     []int
}

type structWalkNode struct {
	typ   reflect.Type
	index []int
}

type fieldCandidate struct {
	resolved  resolvedStructField
	tagged    bool
	ambiguous bool
}

type structLevelState struct {
	visited    map[reflect.Type]bool
	seenNames  map[string]bool
	candidates map[string][]fieldCandidate
	names      []string
	next       []structWalkNode
	nextCount  map[reflect.Type]int
}

type schemaBuilder struct {
	defs         map[string]*JSONSchema
	building     map[reflect.Type]bool
	inlineStack  map[reflect.Type]bool
	typeDefNames map[reflect.Type]string
	defaults     map[fieldDefaultKey]*observedDefault
	absentSeen   map[reflect.Type]bool
}

// BuildJSONSchemaDocument reflects defaults into a complete Draft 2020-12 JSONSchema document
// and derives non-secret field defaults from the provided default configuration struct instance.
// When id is non-empty, it must be a valid fragment-free URI reference without whitespace.
func BuildJSONSchemaDocument(id, title string, defaults any) (*JSONSchema, error) {
	validatedID, err := validateSchemaID(id)
	if err != nil {
		return nil, err
	}
	rootVal, rootKeys, err := unwrapStructValue(defaults)
	if err != nil {
		return nil, err
	}
	rootType := rootVal.Type()

	b := &schemaBuilder{
		defs:         make(map[string]*JSONSchema),
		building:     make(map[reflect.Type]bool),
		inlineStack:  make(map[reflect.Type]bool),
		typeDefNames: make(map[reflect.Type]string),
		defaults:     make(map[fieldDefaultKey]*observedDefault),
		absentSeen:   make(map[reflect.Type]bool),
	}
	b.assignDefNames(rootType)
	visiting := make(map[visitKey]bool, len(rootKeys))
	for _, key := range rootKeys {
		visiting[key] = true
	}
	if collectErr := b.collectStructDefaults(rootType, rootVal, visiting); collectErr != nil {
		return nil, collectErr
	}
	props, err := b.buildStructProperties(rootType)
	if err != nil {
		return nil, err
	}

	doc := &JSONSchema{
		Schema:               draft202012URI,
		ID:                   validatedID,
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

func (b *schemaBuilder) buildStructProperties(structType reflect.Type) (map[string]*JSONSchema, error) {
	fields := resolveStructFields(structType)
	props := make(map[string]*JSONSchema, len(fields))
	for _, rf := range fields {
		propSchema, err := b.buildFieldSchema(structType, rf)
		if err != nil {
			return nil, err
		}
		props[rf.jsonName] = propSchema
	}
	return props, nil
}

func (b *schemaBuilder) buildFieldSchema(ownerType reflect.Type, rf resolvedStructField) (*JSONSchema, error) {
	propSchema, err := b.buildType(rf.field.Type)
	if err != nil {
		return nil, fmt.Errorf("field %s.%s: %w", rf.owner.Name(), rf.field.Name, err)
	}
	propCopy := *propSchema
	propCopy.Description = cmp.Or(strings.TrimSpace(rf.field.Tag.Get(tagDoc)), propCopy.Description)
	tag, tagged := rf.field.Tag.Lookup(tagSchema)
	if bounds, ok := strings.CutPrefix(tag, "range="); ok {
		lower, upper, _ := strings.Cut(bounds, "..")
		minimum, minErr := strconv.Atoi(lower)
		maximum, maxErr := strconv.Atoi(upper)
		if unwrapPointers(rf.field.Type).Kind() != reflect.Int || minErr != nil || maxErr != nil || minimum > maximum {
			return nil, fmt.Errorf("field %s.%s: schema range requires an int and ordered integer bounds", rf.owner.Name(), rf.field.Name)
		}
		propCopy.Minimum, propCopy.Maximum = &minimum, &maximum
	} else if tagged {
		values, found := strings.CutPrefix(tag, schemaEnumPrefix)
		if !found || unwrapPointers(rf.field.Type).Kind() != reflect.String {
			return nil, fmt.Errorf("field %s.%s: schema tag must declare a string enum", rf.owner.Name(), rf.field.Name)
		}
		propCopy.Enum = strings.Split(values, "|")
		if slices.Contains(propCopy.Enum, "") {
			return nil, fmt.Errorf("field %s.%s: schema enum contains an empty value", rf.owner.Name(), rf.field.Name)
		}
	}
	if !propCopy.WriteOnly && propCopy.Ref == "" && !containsSecretType(rf.field.Type, make(map[reflect.Type]bool)) {
		if defVal, ok := b.lookupDefault(ownerType, rf.jsonName); ok {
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
		if b.inlineStack[t] {
			return nil, fmt.Errorf("unsupported recursive collection type %v", t)
		}
		b.inlineStack[t] = true
		elemSchema, err := b.buildType(t.Elem())
		delete(b.inlineStack, t)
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
		if b.inlineStack[t] {
			return nil, fmt.Errorf("unsupported recursive map type %v", t)
		}
		b.inlineStack[t] = true
		valSchema, err := b.buildType(t.Elem())
		delete(b.inlineStack, t)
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
		prevInline := b.inlineStack
		b.inlineStack = make(map[reflect.Type]bool)
		props, err := b.buildStructProperties(t)
		b.inlineStack = prevInline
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

func validateSchemaID(id string) (string, error) {
	if id == "" {
		return "", nil
	}
	if strings.ContainsFunc(id, isSpaceOrControl) {
		return "", fmt.Errorf("schema $id %q must not contain whitespace or control characters", id)
	}
	if strings.ContainsRune(id, '#') {
		return "", fmt.Errorf("schema $id %q must not contain a fragment", id)
	}
	parsed, err := url.Parse(id)
	if err != nil {
		return "", fmt.Errorf("invalid schema $id %q: %w", id, err)
	}
	if parsed.Scheme != "" && parsed.Host == "" && parsed.Path == "" && parsed.Opaque == "" {
		return "", fmt.Errorf("invalid schema $id %q: missing authority or path", id)
	}
	if parsed.Scheme == "" && parsed.Host == "" && parsed.Path == "" {
		return "", fmt.Errorf("invalid schema $id %q: missing URI path", id)
	}
	return id, nil
}

func isSpaceOrControl(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsControl(r)
}

// resolveStructFields flattens exported JSON-tagged struct fields in breadth-first order
// following Go encoding/json dominant-field rules: shallower fields shadow deeper ones,
// explicit JSON tags beat untagged fields at the same depth, and remaining same-depth
// collisions or diamond embeddings cancel out without falling back to deeper fields.
func resolveStructFields(rootType reflect.Type) []resolvedStructField {
	visited := make(map[reflect.Type]bool)
	seenNames := make(map[string]bool)
	var fields []resolvedStructField
	current := []structWalkNode{{typ: rootType}}
	currentCount := map[reflect.Type]int{rootType: 1}

	for len(current) > 0 {
		state := &structLevelState{
			visited:    visited,
			seenNames:  seenNames,
			candidates: make(map[string][]fieldCandidate),
			nextCount:  make(map[reflect.Type]int),
		}
		for _, node := range current {
			if node.typ == nil || visited[node.typ] {
				continue
			}
			visited[node.typ] = true
			collectStructNodeFields(node, currentCount[node.typ], state)
		}
		for _, name := range state.names {
			seenNames[name] = true
			if winner, ok := resolveDominantCandidate(state.candidates[name]); ok {
				fields = append(fields, winner)
			}
		}
		current = state.next
		currentCount = state.nextCount
	}
	return fields
}

func collectStructNodeFields(node structWalkNode, nodeCount int, state *structLevelState) {
	for i := range node.typ.NumField() {
		sf := node.typ.Field(i)
		rawJSONTag := sf.Tag.Get(tagJSON)
		if rawJSONTag == "-" {
			continue
		}
		rawName, opts, _ := strings.Cut(rawJSONTag, ",")
		jsonName := strings.TrimSpace(rawName)
		idxPath := appendFieldIndex(node.index, i)

		if isEmbeddedStructField(sf, jsonName) {
			enqueueEmbeddedType(unwrapPointers(sf.Type), idxPath, nodeCount, state)
			continue
		}
		if !sf.IsExported() {
			continue
		}
		tagged := jsonName != ""
		if jsonName == "" {
			jsonName = sf.Name
		}
		if state.seenNames[jsonName] {
			continue
		}
		if _, exists := state.candidates[jsonName]; !exists {
			state.names = append(state.names, jsonName)
		}
		omitEmpty, omitZero := parseOmitTagOptions(opts)
		state.candidates[jsonName] = append(state.candidates[jsonName], fieldCandidate{
			resolved: resolvedStructField{
				field:     sf,
				owner:     node.typ,
				jsonName:  jsonName,
				omitEmpty: omitEmpty,
				omitZero:  omitZero,
				index:     idxPath,
			},
			tagged:    tagged,
			ambiguous: nodeCount > 1,
		})
	}
}

func enqueueEmbeddedType(embType reflect.Type, idxPath []int, nodeCount int, state *structLevelState) {
	if embType == nil || state.visited[embType] {
		return
	}
	if state.nextCount[embType] == 0 {
		state.next = append(state.next, structWalkNode{
			typ:   embType,
			index: idxPath,
		})
	}
	state.nextCount[embType] += nodeCount
}

func resolveDominantCandidate(candidates []fieldCandidate) (resolvedStructField, bool) {
	if len(candidates) == 1 {
		if candidates[0].ambiguous {
			return resolvedStructField{}, false
		}
		return candidates[0].resolved, true
	}
	var winner fieldCandidate
	taggedCount := 0
	for _, c := range candidates {
		if !c.tagged {
			continue
		}
		if c.ambiguous {
			return resolvedStructField{}, false
		}
		taggedCount++
		winner = c
	}
	if taggedCount == 1 {
		return winner.resolved, true
	}
	return resolvedStructField{}, false
}

func appendFieldIndex(base []int, fieldIdx int) []int {
	out := make([]int, len(base)+1)
	copy(out, base)
	out[len(base)] = fieldIdx
	return out
}

func isEmbeddedStructField(field reflect.StructField, jsonName string) bool {
	if !field.Anonymous || jsonName != "" {
		return false
	}
	return isNestedConfigStruct(unwrapPointers(field.Type))
}

func isNestedConfigStruct(t reflect.Type) bool {
	return t != nil && t.Kind() == reflect.Struct && t != secretType && t != timeType
}

func isCollectionKind(k reflect.Kind) bool {
	return k == reflect.Slice || k == reflect.Array || k == reflect.Map
}

func parseOmitTagOptions(opts string) (bool, bool) {
	var omitEmpty, omitZero bool
	for opt := range strings.SplitSeq(opts, ",") {
		switch strings.TrimSpace(opt) {
		case "omitempty":
			omitEmpty = true
		case "omitzero":
			omitZero = true
		}
	}
	return omitEmpty, omitZero
}

func containsSecretType(t reflect.Type, seen map[reflect.Type]bool) bool {
	t = unwrapPointers(t)
	if t == nil {
		return false
	}
	if t == secretType {
		return true
	}
	if seen[t] {
		return false
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		seen[t] = true
		return containsSecretType(t.Elem(), seen)
	case reflect.Map:
		seen[t] = true
		return containsSecretType(t.Key(), seen) || containsSecretType(t.Elem(), seen)
	case reflect.Struct:
		if t == timeType {
			return false
		}
		seen[t] = true
		for _, rf := range resolveStructFields(t) {
			if containsSecretType(rf.field.Type, seen) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func collectNamedStructs(structType reflect.Type, seen map[reflect.Type]bool, order *[]reflect.Type) {
	for _, rf := range resolveStructFields(structType) {
		collectNamedType(rf.field.Type, seen, order)
	}
}

func collectNamedType(t reflect.Type, seen map[reflect.Type]bool, order *[]reflect.Type) {
	t = unwrapPointers(t)
	if t == nil || t == secretType || t == durationType || t == timeType || seen[t] {
		return
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array, reflect.Map:
		seen[t] = true
		collectNamedType(t.Elem(), seen, order)
	case reflect.Struct:
		seen[t] = true
		if t.Name() != "" {
			*order = append(*order, t)
		}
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

package config

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"reflect"
	"time"
)

const (
	fieldValueOK uint8 = iota
	fieldValueNilEmbedded
	fieldValueCyclic
)

type visitKey struct {
	typ reflect.Type
	ptr uintptr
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
	typ  reflect.Type
	val  reflect.Value
	keys []visitKey
}

func (b *schemaBuilder) collectStructDefaults(ownerType reflect.Type, structVal reflect.Value, visiting map[visitKey]bool) error {
	for _, rf := range resolveStructFields(ownerType) {
		fv, keys, status := resolveFieldValue(structVal, rf.index, visiting)
		if status != fieldValueOK {
			if err := b.recordAbsentField(ownerType, rf); err != nil {
				return err
			}
			continue
		}
		err := b.collectResolvedField(ownerType, rf, fv, visiting)
		deleteVisitKeys(visiting, keys)
		if err != nil {
			return err
		}
	}
	return nil
}

func (b *schemaBuilder) collectResolvedField(
	ownerType reflect.Type,
	rf resolvedStructField,
	fv reflect.Value,
	visiting map[visitKey]bool,
) error {
	ft := unwrapPointers(rf.field.Type)
	if ft == secretType {
		return b.recordDefault(fieldDefaultKey{owner: ownerType, name: rf.jsonName}, fieldDefaultCandidate{})
	}
	if isNestedConfigStruct(ft) {
		if childVal, childKeys, ok := derefStructField(fv); ok {
			return b.collectChildStructDefaults(structChild{typ: ft, val: childVal, keys: childKeys}, visiting)
		}
		return b.collectAbsentStructDefaults(ft)
	}
	if isCollectionKind(ft.Kind()) {
		if err := b.collectAbsentCollectionStructs(ft.Elem()); err != nil {
			return err
		}
	}
	val, hasVal := extractDefaultValue(fv, visiting)
	return b.recordDefault(fieldDefaultKey{owner: ownerType, name: rf.jsonName}, fieldDefaultCandidate{
		hasValue: hasVal,
		value:    val,
	})
}

func (b *schemaBuilder) recordAbsentField(ownerType reflect.Type, rf resolvedStructField) error {
	ft := unwrapPointers(rf.field.Type)
	if isNestedConfigStruct(ft) {
		return b.collectAbsentStructDefaults(ft)
	}
	if isCollectionKind(ft.Kind()) {
		if err := b.collectAbsentCollectionStructs(ft.Elem()); err != nil {
			return err
		}
	}
	return b.recordDefault(fieldDefaultKey{owner: ownerType, name: rf.jsonName}, fieldDefaultCandidate{})
}

func (b *schemaBuilder) collectAbsentStructDefaults(ownerType reflect.Type) error {
	if ownerType == nil || b.absentSeen[ownerType] {
		return nil
	}
	b.absentSeen[ownerType] = true

	for _, rf := range resolveStructFields(ownerType) {
		if err := b.recordAbsentField(ownerType, rf); err != nil {
			return err
		}
	}
	return nil
}

func (b *schemaBuilder) collectAbsentCollectionStructs(t reflect.Type) error {
	t = unwrapPointers(t)
	if t == nil || t == secretType || t == durationType || t == timeType || b.absentSeen[t] {
		return nil
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array, reflect.Map:
		b.absentSeen[t] = true
		return b.collectAbsentCollectionStructs(t.Elem())
	case reflect.Struct:
		return b.collectAbsentStructDefaults(t)
	default:
		return nil
	}
}

func (b *schemaBuilder) collectChildStructDefaults(child structChild, visiting map[visitKey]bool) error {
	for _, key := range child.keys {
		if visiting[key] {
			return nil
		}
	}
	for _, key := range child.keys {
		visiting[key] = true
	}
	defer deleteVisitKeys(visiting, child.keys)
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

func unwrapStructValue(defaults any) (reflect.Value, []visitKey, error) {
	if defaults == nil {
		return reflect.Value{}, nil, errors.New("root config defaults must be a non-nil struct")
	}
	v := reflect.ValueOf(defaults)
	var keys []visitKey
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}, nil, fmt.Errorf("root config defaults must be a non-nil struct, got nil %v", v.Type())
		}
		keys = append(keys, visitKey{typ: v.Type(), ptr: v.Pointer()})
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return reflect.Value{}, nil, fmt.Errorf("root config defaults must be a struct, got %v", v.Type())
	}
	return v, keys, nil
}

func resolveFieldValue(rootVal reflect.Value, index []int, visiting map[visitKey]bool) (reflect.Value, []visitKey, uint8) {
	cur := rootVal
	var pushed []visitKey
	for step, fieldIdx := range index {
		cur = cur.Field(fieldIdx)
		if step == len(index)-1 {
			return cur, pushed, fieldValueOK
		}
		for cur.IsValid() && cur.Kind() == reflect.Pointer {
			if cur.IsNil() {
				deleteVisitKeys(visiting, pushed)
				return reflect.Value{}, nil, fieldValueNilEmbedded
			}
			key := visitKey{typ: cur.Type(), ptr: cur.Pointer()}
			if visiting[key] {
				deleteVisitKeys(visiting, pushed)
				return reflect.Value{}, nil, fieldValueCyclic
			}
			visiting[key] = true
			pushed = append(pushed, key)
			cur = cur.Elem()
		}
		if !cur.IsValid() || cur.Kind() != reflect.Struct {
			deleteVisitKeys(visiting, pushed)
			return reflect.Value{}, nil, fieldValueNilEmbedded
		}
	}
	return cur, pushed, fieldValueOK
}

func derefStructField(v reflect.Value) (reflect.Value, []visitKey, bool) {
	var keys []visitKey
	for v.IsValid() && v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}, nil, false
		}
		keys = append(keys, visitKey{typ: v.Type(), ptr: v.Pointer()})
		v = v.Elem()
	}
	if !v.IsValid() || v.Kind() != reflect.Struct {
		return reflect.Value{}, nil, false
	}
	return v, keys, true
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

func deleteVisitKeys(visiting map[visitKey]bool, keys []visitKey) {
	for _, key := range keys {
		delete(visiting, key)
	}
}

func extractDefaultValue(v reflect.Value, visiting map[visitKey]bool) (any, bool) {
	v, ok := unwrapValue(v)
	if !ok {
		return nil, false
	}
	if val, hasVal, handled := extractSpecialValue(v, true); handled {
		return val, hasVal
	}
	switch v.Kind() {
	case reflect.Slice, reflect.Array:
		return extractSliceDefault(v, visiting)
	case reflect.Map:
		return extractMapDefault(v, visiting)
	default:
		return extractPrimitiveValue(v, true)
	}
}

func extractElementValue(v reflect.Value, visiting map[visitKey]bool) (any, bool) {
	var keys []visitKey
	defer func() { deleteVisitKeys(visiting, keys) }()
	for v.IsValid() && v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil, false
		}
		key := visitKey{typ: v.Type(), ptr: v.Pointer()}
		if visiting[key] {
			return nil, false
		}
		visiting[key] = true
		keys = append(keys, key)
		v = v.Elem()
	}

	if !v.IsValid() {
		return nil, false
	}
	if val, hasVal, handled := extractSpecialValue(v, false); handled {
		return val, hasVal
	}
	switch v.Kind() {
	case reflect.Slice, reflect.Array:
		return extractSliceElements(v, visiting)
	case reflect.Map:
		return extractMapElements(v, visiting)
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

func extractSliceDefault(v reflect.Value, visiting map[visitKey]bool) (any, bool) {
	if v.Len() == 0 || containsSecretType(v.Type(), make(map[reflect.Type]bool)) {
		return nil, false
	}
	return extractSliceElements(v, visiting)
}

func extractSliceElements(v reflect.Value, visiting map[visitKey]bool) (any, bool) {
	if v.Kind() == reflect.Slice && !v.IsNil() && v.Len() > 0 {
		key := visitKey{typ: v.Type(), ptr: v.Pointer()}
		if visiting[key] {
			return nil, false
		}
		visiting[key] = true
		defer delete(visiting, key)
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

func extractMapDefault(v reflect.Value, visiting map[visitKey]bool) (any, bool) {
	if v.Len() == 0 || v.Type().Key().Kind() != reflect.String || containsSecretType(v.Type(), make(map[reflect.Type]bool)) {
		return nil, false
	}
	return extractMapElements(v, visiting)
}

func extractMapElements(v reflect.Value, visiting map[visitKey]bool) (any, bool) {
	if v.Type().Key().Kind() != reflect.String || containsSecretType(v.Type(), make(map[reflect.Type]bool)) {
		return nil, false
	}
	if !v.IsNil() && v.Len() > 0 {
		key := visitKey{typ: v.Type(), ptr: v.Pointer()}
		if visiting[key] {
			return nil, false
		}
		visiting[key] = true
		defer delete(visiting, key)
	}
	out := make(map[string]any, v.Len())
	iter := v.MapRange()
	for iter.Next() {
		val, ok := extractElementValue(iter.Value(), visiting)
		if !ok {
			return nil, false
		}
		out[iter.Key().String()] = val
	}
	return out, true
}

func extractStructElementMap(v reflect.Value, visiting map[visitKey]bool) (map[string]any, bool) {
	if containsSecretType(v.Type(), make(map[reflect.Type]bool)) {
		return nil, false
	}
	out := make(map[string]any)
	if !populateStructElementMap(v, out, visiting) {
		return nil, false
	}
	return out, true
}

func populateStructElementMap(v reflect.Value, out map[string]any, visiting map[visitKey]bool) bool {
	for _, rf := range resolveStructFields(v.Type()) {
		fv, keys, status := resolveFieldValue(v, rf.index, visiting)
		switch status {
		case fieldValueNilEmbedded:
			continue
		case fieldValueCyclic:
			return false
		case fieldValueOK:
			ok := setElementMapField(fv, rf, out, visiting)
			deleteVisitKeys(visiting, keys)
			if !ok {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func setElementMapField(fv reflect.Value, rf resolvedStructField, out map[string]any, visiting map[visitKey]bool) bool {
	if isOmittedElementField(fv, rf) {
		return true
	}
	val, ok := extractElementValue(fv, visiting)
	if !ok {
		return fv.Kind() == reflect.Pointer && fv.IsNil()
	}
	out[rf.jsonName] = val
	return true
}

func isOmittedElementField(fv reflect.Value, rf resolvedStructField) bool {
	if rf.omitZero && fv.IsZero() {
		return true
	}
	if !rf.omitEmpty {
		return false
	}
	if fv.IsZero() {
		return true
	}
	return (fv.Kind() == reflect.Slice || fv.Kind() == reflect.Map) && fv.Len() == 0
}

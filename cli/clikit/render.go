package clikit

import (
	"encoding/base64"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	maxFlattenDepth = 2
	wktTimestamp    = "google.protobuf.Timestamp"
	wktDuration     = "google.protobuf.Duration"
)

// Section is one block of rendered output: either a key/value listing or a table.
type Section struct {
	// Title labels the section; it is the proto field name for nested lists.
	Title string
	// Fields holds key/value rows when Table is nil.
	Fields Fields
	// Table holds tabular rows.
	Table *Table
}

// MessageSections converts a proto message into renderable sections: populated scalar and
// nested fields become a key/value listing and every repeated message field becomes a table.
func MessageSections(m proto.Message) []Section {
	if m == nil {
		return nil
	}
	msg := m.ProtoReflect()
	var fields Fields
	var tables []Section
	fds := msg.Descriptor().Fields()
	for i := range fds.Len() {
		fd := fds.Get(i)
		if !msg.Has(fd) {
			continue
		}
		if fd.IsList() && fd.Message() != nil && !isWellKnownScalar(fd.Message()) {
			tables = append(tables, Section{Title: string(fd.Name()), Table: ListTable(msg.Get(fd).List(), fd.Message())})
			continue
		}
		flattenField(&fields, "", fd, msg.Get(fd), 0)
	}
	var out []Section
	if len(fields) > 0 {
		out = append(out, Section{Fields: fields})
	}
	return append(out, tables...)
}

// ListTable renders a repeated message value as a table whose columns are the flattened scalar
// fields of md; columns empty in every row are dropped.
func ListTable(list protoreflect.List, md protoreflect.MessageDescriptor) *Table {
	var columns []string
	index := map[string]int{}
	rows := make([]map[string]string, 0, list.Len())
	for i := range list.Len() {
		var fields Fields
		item := list.Get(i).Message()
		flattenMessage(&fields, "", item, 0)
		row := make(map[string]string, len(fields))
		for _, f := range fields {
			if _, ok := index[f.Key]; !ok {
				index[f.Key] = len(columns)
				columns = append(columns, f.Key)
			}
			row[f.Key] = f.Value
		}
		rows = append(rows, row)
	}
	columns = orderColumns(columns, md)
	t := &Table{Columns: columns}
	for _, row := range rows {
		cells := make([]string, len(columns))
		for i, col := range columns {
			cells[i] = row[col]
		}
		t.Rows = append(t.Rows, cells)
	}
	return t
}

// orderColumns keeps descriptor declaration order so tables are stable across rows.
func orderColumns(columns []string, md protoreflect.MessageDescriptor) []string {
	order := map[string]int{}
	var walk func(prefix string, d protoreflect.MessageDescriptor, depth int)
	walk = func(prefix string, d protoreflect.MessageDescriptor, depth int) {
		fds := d.Fields()
		for i := range fds.Len() {
			fd := fds.Get(i)
			key := prefix + string(fd.Name())
			if _, ok := order[key]; !ok {
				order[key] = len(order)
			}
			if fd.Message() != nil && !fd.IsList() && !fd.IsMap() && !isWellKnownScalar(fd.Message()) && depth < maxFlattenDepth {
				walk(key+".", fd.Message(), depth+1)
			}
		}
	}
	walk("", md, 0)
	slices.SortStableFunc(columns, func(a, b string) int {
		ia, oka := order[a]
		ib, okb := order[b]
		switch {
		case oka && okb:
			return ia - ib
		case oka:
			return -1
		case okb:
			return 1
		default:
			return strings.Compare(a, b)
		}
	})
	return columns
}

func flattenMessage(out *Fields, prefix string, msg protoreflect.Message, depth int) {
	fds := msg.Descriptor().Fields()
	for i := range fds.Len() {
		fd := fds.Get(i)
		if !msg.Has(fd) {
			continue
		}
		flattenField(out, prefix, fd, msg.Get(fd), depth)
	}
}

func flattenField(out *Fields, prefix string, fd protoreflect.FieldDescriptor, v protoreflect.Value, depth int) {
	key := prefix + string(fd.Name())
	switch {
	case fd.IsMap():
		*out = append(*out, Field{Key: key, Value: formatMap(fd, v.Map())})
	case fd.IsList():
		*out = append(*out, Field{Key: key, Value: formatList(fd, v.List())})
	case fd.Message() != nil && !isWellKnownScalar(fd.Message()):
		if depth >= maxFlattenDepth {
			*out = append(*out, Field{Key: key, Value: "{...}"})
			return
		}
		flattenMessage(out, key+".", v.Message(), depth+1)
	default:
		*out = append(*out, Field{Key: key, Value: FormatValue(fd, v)})
	}
}

func formatList(fd protoreflect.FieldDescriptor, list protoreflect.List) string {
	parts := make([]string, 0, list.Len())
	for i := range list.Len() {
		if fd.Message() != nil && !isWellKnownScalar(fd.Message()) {
			parts = append(parts, "{...}")
			continue
		}
		parts = append(parts, FormatValue(fd, list.Get(i)))
	}
	return strings.Join(parts, ",")
}

func formatMap(fd protoreflect.FieldDescriptor, m protoreflect.Map) string {
	parts := make([]string, 0, m.Len())
	m.Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
		parts = append(parts, k.String()+"="+FormatValue(fd.MapValue(), v))
		return true
	})
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

// FormatValue renders a single (non-repeated) proto value for table output.
func FormatValue(fd protoreflect.FieldDescriptor, v protoreflect.Value) string {
	switch fd.Kind() {
	case protoreflect.EnumKind:
		return EnumShortName(fd.Enum(), v.Enum())
	case protoreflect.BytesKind:
		return base64.StdEncoding.EncodeToString(v.Bytes())
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return formatWellKnown(v.Message())
	case protoreflect.BoolKind:
		return strconv.FormatBool(v.Bool())
	case protoreflect.StringKind:
		return v.String()
	default:
		return fmt.Sprint(v.Interface())
	}
}

// EnumShortName returns the enum value name without its type-derived SCREAMING_SNAKE prefix.
func EnumShortName(ed protoreflect.EnumDescriptor, n protoreflect.EnumNumber) string {
	ev := ed.Values().ByNumber(n)
	if ev == nil {
		return strconv.Itoa(int(n))
	}
	name := string(ev.Name())
	if short, ok := strings.CutPrefix(name, enumPrefix(ed)); ok && short != "" {
		return short
	}
	return name
}

func enumPrefix(ed protoreflect.EnumDescriptor) string {
	return ScreamingSnake(string(ed.Name())) + "_"
}

// ScreamingSnake converts a CamelCase identifier into SCREAMING_SNAKE_CASE.
func ScreamingSnake(s string) string {
	var b strings.Builder
	runes := []rune(s)
	for i, r := range runes {
		upper := r >= 'A' && r <= 'Z'
		if upper && i > 0 {
			prevLower := runes[i-1] >= 'a' && runes[i-1] <= 'z' || runes[i-1] >= '0' && runes[i-1] <= '9'
			nextLower := i+1 < len(runes) && runes[i+1] >= 'a' && runes[i+1] <= 'z'
			if prevLower || (nextLower && runes[i-1] >= 'A' && runes[i-1] <= 'Z') {
				b.WriteByte('_')
			}
		}
		b.WriteString(strings.ToUpper(string(r)))
	}
	return b.String()
}

func isWellKnownScalar(md protoreflect.MessageDescriptor) bool {
	switch md.FullName() {
	case wktTimestamp, wktDuration,
		"google.protobuf.StringValue", "google.protobuf.BoolValue",
		"google.protobuf.Int32Value", "google.protobuf.Int64Value",
		"google.protobuf.UInt32Value", "google.protobuf.UInt64Value",
		"google.protobuf.DoubleValue", "google.protobuf.FloatValue",
		"google.protobuf.BytesValue":
		return true
	default:
		return false
	}
}

func formatWellKnown(m protoreflect.Message) string {
	fields := m.Descriptor().Fields()
	switch m.Descriptor().FullName() {
	case wktTimestamp:
		secs := m.Get(fields.ByName("seconds")).Int()
		nanos := m.Get(fields.ByName("nanos")).Int()
		return time.Unix(secs, nanos).UTC().Format(time.RFC3339)
	case wktDuration:
		secs := m.Get(fields.ByName("seconds")).Int()
		nanos := m.Get(fields.ByName("nanos")).Int()
		return (time.Duration(secs)*time.Second + time.Duration(nanos)).String()
	default:
		if fd := fields.ByName("value"); fd != nil {
			return FormatValue(fd, m.Get(fd))
		}
		return "{...}"
	}
}

// primaryRepeatedMessageField finds the primary repeated message field on md (preferring
// a field named "items", otherwise the first repeated non-well-known message field).
func primaryRepeatedMessageField(md protoreflect.MessageDescriptor) protoreflect.FieldDescriptor {
	if md == nil {
		return nil
	}
	fds := md.Fields()
	if fd := fds.ByName("items"); fd != nil && fd.IsList() && fd.Message() != nil && !isWellKnownScalar(fd.Message()) {
		return fd
	}
	for i := range fds.Len() {
		fd := fds.Get(i)
		if fd.IsList() && fd.Message() != nil && !isWellKnownScalar(fd.Message()) {
			return fd
		}
	}
	return nil
}

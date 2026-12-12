package clikit

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"io"
	"reflect"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	// FormatTable renders aligned human-readable tables and key/value sections.
	FormatTable Format = "table"
	// FormatJSON renders JSON documents (indented by default, or single-line with --compact).
	FormatJSON Format = "json"
	// FormatJSONL renders newline-delimited compact JSON objects (one item per line).
	FormatJSONL Format = "jsonl"
	// FormatAuto resolves to FormatTable when stdout is a terminal and FormatJSON otherwise.
	FormatAuto Format = "auto"
)

// Format names an output rendering mode.
type Format string

// Result pairs a typed structured payload for machine output with a human-oriented view
// rendered in table mode.
type Result struct {
	// Data is encoded for json and jsonl formats.
	Data any
	// View is rendered in table format; when nil, Data is rendered instead.
	View any
}

// Table is a rectangular result rendered as aligned columns or a JSON array of objects.
type Table struct {
	// Columns are the column headers.
	Columns []string
	// Rows hold one cell per column.
	Rows [][]string
}

// Fields is an ordered key/value result rendered as a two-column listing or a JSON object.
type Fields []Field

// Field is a single labeled value.
type Field struct {
	// Key is the label.
	Key string
	// Value is the rendered value.
	Value string
}

// Message is a plain human-oriented text result; JSON output wraps it as {"message": ...}.
type Message string

// Printer renders results to W in the selected format.
type Printer struct {
	// W is the destination stream.
	W io.Writer
	// Format is the selected output format.
	Format Format
	// Color enables ANSI emphasis in table output.
	Color bool
	// Compact emits single-line JSON instead of indented JSON.
	Compact bool
	// Fields restricts output to the specified top-level or dotted field paths.
	Fields []string
}

// WriteJSON encodes v with encoding/json/v2 as indented JSON followed by a newline.
func WriteJSON(w io.Writer, v any) error {
	raw, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		return err
	}
	return writeFormattedJSON(w, raw, false)
}

// WriteCompactJSON encodes v with encoding/json/v2 as single-line JSON followed by a newline.
func WriteCompactJSON(w io.Writer, v any) error {
	raw, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		return err
	}
	return writeFormattedJSON(w, raw, true)
}

// WriteProtoJSON encodes m with protojson using proto field names, indented by jsontext.
func WriteProtoJSON(w io.Writer, m proto.Message) error {
	raw, err := marshalProtoRaw(m)
	if err != nil {
		return err
	}
	return writeFormattedJSON(w, raw, false)
}

// WriteCompactProtoJSON encodes m with protojson as a single-line JSON document followed by a newline.
func WriteCompactProtoJSON(w io.Writer, m proto.Message) error {
	raw, err := marshalProtoRaw(m)
	if err != nil {
		return err
	}
	return writeFormattedJSON(w, raw, true)
}

// Print renders v according to the printer's Format, Compact, Fields, and Color settings.
func (p *Printer) Print(v any) error {
	v = unwrapResult(v, p.Format)
	switch p.Format {
	case FormatJSON:
		return p.printJSON(v)
	case FormatJSONL:
		return p.printJSONL(v)
	case FormatTable, FormatAuto:
		return p.printTableMode(v)
	default:
		return p.printTableMode(v)
	}
}

func (p *Printer) printTableMode(v any) error {
	switch val := v.(type) {
	case proto.Message:
		return p.printSections(filterSections(MessageSections(val), p.Fields))
	case *Table:
		return p.printTable(filterTable(val, p.Fields))
	case Fields:
		return p.printFields(filterFields(val, p.Fields))
	case Message:
		_, err := fmt.Fprintln(p.W, string(val))
		return err
	case string:
		_, err := fmt.Fprintln(p.W, val)
		return err
	default:
		return p.printJSON(v)
	}
}

func (p *Printer) printJSON(v any) error {
	raw, err := encodeRawJSON(v)
	if err != nil {
		return err
	}
	if len(p.Fields) > 0 {
		raw, err = projectJSON(raw, p.Fields)
		if err != nil {
			return err
		}
	}
	return writeFormattedJSON(p.W, raw, p.Compact)
}

func (p *Printer) printJSONL(v any) error {
	switch val := v.(type) {
	case proto.Message:
		return p.printProtoJSONL(val)
	case *Table:
		return p.printTableJSONL(val)
	default:
		return p.printGenericJSONL(v)
	}
}

func (p *Printer) printProtoJSONL(m proto.Message) error {
	if m == nil {
		return nil
	}
	msg := m.ProtoReflect()
	if fd := primaryRepeatedMessageField(msg.Descriptor()); fd != nil {
		list := msg.Get(fd).List()
		for i := range list.Len() {
			if err := p.writeJSONLLine(list.Get(i).Message().Interface()); err != nil {
				return err
			}
		}
		return nil
	}
	return p.writeJSONLLine(m)
}

func (p *Printer) printTableJSONL(t *Table) error {
	for _, row := range tableToObjects(t) {
		if err := p.writeJSONLLine(row); err != nil {
			return err
		}
	}
	return nil
}

func (p *Printer) printGenericJSONL(v any) error {
	if v == nil {
		return nil
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
		if _, isBytes := v.([]byte); !isBytes && !isFieldsType(v) {
			for i := range rv.Len() {
				if err := p.writeJSONLLine(rv.Index(i).Interface()); err != nil {
					return err
				}
			}
			return nil
		}
	}
	return p.writeJSONLLine(v)
}

func (p *Printer) writeJSONLLine(item any) error {
	raw, err := encodeRawJSON(item)
	if err != nil {
		return err
	}
	if len(p.Fields) > 0 {
		raw, err = projectJSON(raw, p.Fields)
		if err != nil {
			return err
		}
	}
	return writeFormattedJSON(p.W, raw, true)
}

func (p *Printer) printSections(sections []Section) error {
	if len(sections) == 0 {
		_, err := fmt.Fprintln(p.W, "OK")
		return err
	}
	for i, sec := range sections {
		if i > 0 {
			if _, err := fmt.Fprintln(p.W); err != nil {
				return err
			}
		}
		if sec.Title != "" && (len(sections) > 1 || sec.Table != nil) {
			if _, err := fmt.Fprintf(p.W, "%s:\n", p.emphasize(sec.Title)); err != nil {
				return err
			}
		}
		var err error
		if sec.Table != nil {
			err = p.printTable(sec.Table)
		} else {
			err = p.printFields(sec.Fields)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (p *Printer) printTable(t *Table) error {
	if t == nil || len(t.Columns) == 0 || len(t.Rows) == 0 {
		_, err := fmt.Fprintln(p.W, "(no results)")
		return err
	}
	widths := make([]int, len(t.Columns))
	for i, col := range t.Columns {
		widths[i] = utf8.RuneCountInString(col)
	}
	for _, row := range t.Rows {
		for i := range widths {
			if i < len(row) {
				widths[i] = max(widths[i], utf8.RuneCountInString(row[i]))
			}
		}
	}
	header := make([]string, len(t.Columns))
	for i, col := range t.Columns {
		header[i] = p.emphasize(pad(strings.ToUpper(col), widths[i], i == len(t.Columns)-1))
	}
	if _, err := fmt.Fprintln(p.W, strings.Join(header, "  ")); err != nil {
		return err
	}
	for _, row := range t.Rows {
		cells := make([]string, len(t.Columns))
		for i := range t.Columns {
			cell := ""
			if i < len(row) {
				cell = row[i]
			}
			cells[i] = pad(cell, widths[i], i == len(t.Columns)-1)
		}
		if _, err := fmt.Fprintln(p.W, strings.Join(cells, "  ")); err != nil {
			return err
		}
	}
	return nil
}

func (p *Printer) printFields(fields Fields) error {
	width := 0
	for _, f := range fields {
		width = max(width, utf8.RuneCountInString(f.Key))
	}
	for _, f := range fields {
		if _, err := fmt.Fprintf(p.W, "%s  %s\n", p.emphasize(pad(f.Key, width, false)), f.Value); err != nil {
			return err
		}
	}
	return nil
}

func (p *Printer) emphasize(s string) string {
	if !p.Color {
		return s
	}
	return "\x1b[1m" + s + "\x1b[0m"
}

func unwrapResult(v any, format Format) any {
	switch r := v.(type) {
	case Result:
		return pickResultSide(r, format)
	case *Result:
		if r == nil {
			return nil
		}
		return pickResultSide(*r, format)
	default:
		return v
	}
}

func pickResultSide(r Result, format Format) any {
	if format == FormatJSON || format == FormatJSONL {
		if r.Data != nil {
			return r.Data
		}
		return r.View
	}
	if r.View != nil {
		return r.View
	}
	return r.Data
}

func isFieldsType(v any) bool {
	_, ok := v.(Fields)
	return ok
}

func encodeRawJSON(v any) ([]byte, error) {
	switch val := v.(type) {
	case proto.Message:
		return marshalProtoRaw(val)
	case jsontext.Value:
		return []byte(val), nil
	case *Table:
		return json.Marshal(tableToObjects(val), json.Deterministic(true))
	case Fields:
		return encodeFieldsJSON(val)
	case Message:
		return json.Marshal(map[string]string{"message": string(val)}, json.Deterministic(true))
	default:
		return json.Marshal(v, json.Deterministic(true))
	}
}

func marshalProtoRaw(m proto.Message) ([]byte, error) {
	return protojson.MarshalOptions{UseProtoNames: true}.Marshal(m)
}

func tableToObjects(t *Table) []map[string]string {
	if t == nil {
		return nil
	}
	rows := make([]map[string]string, 0, len(t.Rows))
	for _, row := range t.Rows {
		obj := make(map[string]string, len(t.Columns))
		for i, col := range t.Columns {
			if i < len(row) {
				obj[jsonKey(col)] = row[i]
			}
		}
		rows = append(rows, obj)
	}
	return rows
}

func encodeFieldsJSON(fields Fields) ([]byte, error) {
	var buf bytes.Buffer
	enc := jsontext.NewEncoder(&buf)
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return nil, err
	}
	for _, f := range fields {
		if err := enc.WriteToken(jsontext.String(jsonKey(f.Key))); err != nil {
			return nil, err
		}
		if err := enc.WriteToken(jsontext.String(f.Value)); err != nil {
			return nil, err
		}
	}
	if err := enc.WriteToken(jsontext.EndObject); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeFormattedJSON(w io.Writer, raw []byte, compact bool) error {
	val := jsontext.Value(bytes.Clone(raw))
	if compact {
		if err := val.Compact(); err != nil {
			return err
		}
	} else {
		if err := val.Indent(jsontext.WithIndent("  ")); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(w, "%s\n", val)
	return err
}

func jsonKey(label string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(label)), " ", "_")
}

func pad(s string, width int, last bool) string {
	if last {
		return s
	}
	n := utf8.RuneCountInString(s)
	if n >= width {
		return s
	}
	return s + strings.Repeat(" ", width-n)
}

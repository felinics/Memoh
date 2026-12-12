package clikit

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"flag"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	// FormatTable renders aligned human-readable tables.
	FormatTable Format = "table"
	// FormatJSON renders indented JSON documents.
	FormatJSON Format = "json"
)

// Format names an output rendering mode.
type Format string

// OutputOptions holds the --output and --json global flags.
type OutputOptions struct {
	// Format is the raw --output value.
	Format string
	// JSON is the --json shorthand.
	JSON bool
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
}

// Register binds the output flags on fs.
func (o *OutputOptions) Register(fs *flag.FlagSet) {
	if fs.Lookup("output") == nil {
		fs.StringVar(&o.Format, "output", string(FormatTable), "output format: table|json")
	}
	if fs.Lookup("json") == nil {
		fs.BoolVar(&o.JSON, "json", false, "shorthand for --output json")
	}
}

// Resolve validates and returns the selected format.
func (o *OutputOptions) Resolve() (Format, error) {
	if o.JSON {
		return FormatJSON, nil
	}
	switch Format(strings.ToLower(strings.TrimSpace(o.Format))) {
	case "", FormatTable:
		return FormatTable, nil
	case FormatJSON:
		return FormatJSON, nil
	default:
		return FormatTable, Usagef("invalid --output %q (want table or json)", o.Format)
	}
}

// Print renders v; proto messages, *Table, Fields, and Message have dedicated renderers and
// other values are encoded as JSON or printed with fmt.
func (p *Printer) Print(v any) error {
	if p.Format == FormatJSON {
		return p.printJSON(v)
	}
	switch val := v.(type) {
	case proto.Message:
		return p.printSections(MessageSections(val))
	case *Table:
		return p.printTable(val)
	case Fields:
		return p.printFields(val)
	case Message:
		_, err := fmt.Fprintln(p.W, string(val))
		return err
	case string:
		_, err := fmt.Fprintln(p.W, val)
		return err
	default:
		return WriteJSON(p.W, v)
	}
}

func (p *Printer) printJSON(v any) error {
	switch val := v.(type) {
	case proto.Message:
		return WriteProtoJSON(p.W, val)
	case *Table:
		rows := make([]map[string]string, 0, len(val.Rows))
		for _, row := range val.Rows {
			obj := make(map[string]string, len(val.Columns))
			for i, col := range val.Columns {
				if i < len(row) {
					obj[jsonKey(col)] = row[i]
				}
			}
			rows = append(rows, obj)
		}
		return WriteJSON(p.W, rows)
	case Fields:
		var buf bytes.Buffer
		enc := jsontext.NewEncoder(&buf)
		if err := enc.WriteToken(jsontext.BeginObject); err != nil {
			return err
		}
		for _, f := range val {
			if err := enc.WriteToken(jsontext.String(jsonKey(f.Key))); err != nil {
				return err
			}
			if err := enc.WriteToken(jsontext.String(f.Value)); err != nil {
				return err
			}
		}
		if err := enc.WriteToken(jsontext.EndObject); err != nil {
			return err
		}
		return writeIndented(p.W, buf.Bytes())
	case Message:
		return WriteJSON(p.W, map[string]string{"message": string(val)})
	default:
		return WriteJSON(p.W, v)
	}
}

func jsonKey(label string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(label)), " ", "_")
}

// WriteJSON encodes v with encoding/json/v2 as indented JSON followed by a newline.
func WriteJSON(w io.Writer, v any) error {
	raw, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		return err
	}
	return writeIndented(w, raw)
}

// WriteProtoJSON encodes m with protojson using proto field names, indented by jsontext.
func WriteProtoJSON(w io.Writer, m proto.Message) error {
	raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(m)
	if err != nil {
		return err
	}
	return writeIndented(w, raw)
}

func writeIndented(w io.Writer, raw []byte) error {
	val := jsontext.Value(raw)
	if err := val.Indent(jsontext.WithIndent("  ")); err != nil {
		return err
	}
	_, err := fmt.Fprintf(w, "%s\n", val)
	return err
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
	if len(t.Rows) == 0 {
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

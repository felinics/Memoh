package clikit

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"strings"
)

type fieldNode struct {
	leaf     bool
	children map[string]*fieldNode
}

func buildFieldTree(paths []string) *fieldNode {
	root := &fieldNode{}
	for _, raw := range paths {
		parts := splitFieldPath(raw)
		if len(parts) == 0 {
			continue
		}
		cur := root
		for _, part := range parts {
			if cur.children == nil {
				cur.children = make(map[string]*fieldNode)
			}
			next, ok := cur.children[part]
			if !ok {
				next = &fieldNode{}
				cur.children[part] = next
			}
			cur = next
		}
		cur.leaf = true
	}
	return root
}

func splitFieldPath(raw string) []string {
	var out []string
	for part := range strings.SplitSeq(raw, ".") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// projectJSON restricts a JSON document to the requested top-level and dotted field paths.
// When the root document is a list envelope (for example {"items":[...],"next_page_token":"..."}),
// projection applies to each element inside the list field while preserving sibling metadata.
func projectJSON(raw []byte, paths []string) ([]byte, error) {
	if len(paths) == 0 {
		return raw, nil
	}
	tree := buildFieldTree(paths)
	if len(tree.children) == 0 {
		return raw, nil
	}
	val := jsontext.Value(raw)
	out, ok, err := projectRootValue(val, tree)
	if err != nil {
		return nil, err
	}
	if !ok {
		return []byte("{}"), nil
	}
	return []byte(out), nil
}

func projectRootValue(val jsontext.Value, tree *fieldNode) (jsontext.Value, bool, error) {
	switch val.Kind() {
	case '[':
		return projectArrayValue(val, tree)
	case '{':
		return projectRootObject(val, tree)
	default:
		return val, true, nil
	}
}

func projectRootObject(val jsontext.Value, tree *fieldNode) (jsontext.Value, bool, error) {
	var obj map[string]jsontext.Value
	if err := json.Unmarshal(val, &obj); err != nil {
		return nil, false, err
	}
	if listKey, isEnv := detectListEnvelopeKey(obj, tree); isEnv {
		return projectListEnvelope(obj, listKey, tree)
	}
	return projectObjectMap(obj, tree)
}

func detectListEnvelopeKey(obj map[string]jsontext.Value, tree *fieldNode) (string, bool) {
	for k := range tree.children {
		if _, exists := obj[k]; exists {
			return "", false
		}
	}
	if v, ok := obj["items"]; ok && v.Kind() == '[' {
		return "items", true
	}
	candidate := ""
	arrayCount := 0
	for k, v := range obj {
		if v.Kind() != '[' {
			continue
		}
		if !isArrayOfObjectsOrEmpty(v) {
			continue
		}
		candidate = k
		arrayCount++
	}
	if arrayCount == 1 {
		return candidate, true
	}
	return "", false
}

func isArrayOfObjectsOrEmpty(val jsontext.Value) bool {
	var elems []jsontext.Value
	if err := json.Unmarshal(val, &elems); err != nil {
		return false
	}
	if len(elems) == 0 {
		return true
	}
	return elems[0].Kind() == '{'
}

func projectListEnvelope(obj map[string]jsontext.Value, listKey string, tree *fieldNode) (jsontext.Value, bool, error) {
	projectedList, _, err := projectArrayValue(obj[listKey], tree)
	if err != nil {
		return nil, false, err
	}
	out := make(map[string]jsontext.Value, len(obj))
	for k, v := range obj {
		if k == listKey {
			out[k] = projectedList
			continue
		}
		if v.Kind() != '[' {
			out[k] = v
		}
	}
	raw, err := json.Marshal(out, json.Deterministic(true))
	if err != nil {
		return nil, false, err
	}
	return jsontext.Value(raw), true, nil
}

func projectValue(val jsontext.Value, node *fieldNode) (jsontext.Value, bool, error) {
	if node.leaf {
		return val, true, nil
	}
	switch val.Kind() {
	case '[':
		return projectArrayValue(val, node)
	case '{':
		var obj map[string]jsontext.Value
		if err := json.Unmarshal(val, &obj); err != nil {
			return nil, false, err
		}
		return projectObjectMap(obj, node)
	default:
		return nil, false, nil
	}
}

func projectArrayValue(val jsontext.Value, node *fieldNode) (jsontext.Value, bool, error) {
	var elems []jsontext.Value
	if err := json.Unmarshal(val, &elems); err != nil {
		return nil, false, err
	}
	out := make([]jsontext.Value, 0, len(elems))
	for _, elem := range elems {
		projected, ok, err := projectValue(elem, node)
		if err != nil {
			return nil, false, err
		}
		if ok {
			out = append(out, projected)
		} else {
			out = append(out, jsontext.Value("{}"))
		}
	}
	raw, err := json.Marshal(out, json.Deterministic(true))
	if err != nil {
		return nil, false, err
	}
	return jsontext.Value(raw), true, nil
}

func projectObjectMap(obj map[string]jsontext.Value, node *fieldNode) (jsontext.Value, bool, error) {
	out := make(map[string]jsontext.Value, len(node.children))
	for key, child := range node.children {
		val, exists := obj[key]
		if !exists {
			continue
		}
		projected, ok, err := projectValue(val, child)
		if err != nil {
			return nil, false, err
		}
		if ok {
			out[key] = projected
		}
	}
	if len(out) == 0 {
		return nil, false, nil
	}
	raw, err := json.Marshal(out, json.Deterministic(true))
	if err != nil {
		return nil, false, err
	}
	return jsontext.Value(raw), true, nil
}

func filterTable(t *Table, paths []string) *Table {
	if t == nil || len(paths) == 0 {
		return t
	}
	var keepIdx []int
	var keepCols []string
	for i, col := range t.Columns {
		if matchesAnyFieldPath(col, paths) {
			keepIdx = append(keepIdx, i)
			keepCols = append(keepCols, col)
		}
	}
	if len(keepCols) == 0 {
		return &Table{}
	}
	rows := make([][]string, 0, len(t.Rows))
	for _, row := range t.Rows {
		cells := make([]string, len(keepIdx))
		for j, idx := range keepIdx {
			if idx < len(row) {
				cells[j] = row[idx]
			}
		}
		rows = append(rows, cells)
	}
	return &Table{Columns: keepCols, Rows: rows}
}

func filterFields(fields Fields, paths []string) Fields {
	if len(paths) == 0 {
		return fields
	}
	out := make(Fields, 0, len(fields))
	for _, f := range fields {
		if matchesAnyFieldPath(f.Key, paths) {
			out = append(out, f)
		}
	}
	return out
}

func filterSections(sections []Section, paths []string) []Section {
	if len(paths) == 0 {
		return sections
	}
	out := make([]Section, 0, len(sections))
	for _, sec := range sections {
		if sec.Table != nil {
			ft := filterTable(sec.Table, paths)
			if len(ft.Columns) > 0 || len(sec.Table.Rows) == 0 {
				out = append(out, Section{Title: sec.Title, Table: ft})
			}
			continue
		}
		ff := filterFields(sec.Fields, paths)
		if len(ff) > 0 {
			out = append(out, Section{Title: sec.Title, Fields: ff})
		}
	}
	return out
}

func matchesAnyFieldPath(key string, paths []string) bool {
	normKey := normalizeFieldKey(key)
	for _, raw := range paths {
		normPath := normalizeFieldKey(raw)
		if normPath == "" {
			continue
		}
		if normKey == normPath || strings.HasPrefix(normKey, normPath+".") {
			return true
		}
	}
	return false
}

func normalizeFieldKey(s string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), " ", "_")
}

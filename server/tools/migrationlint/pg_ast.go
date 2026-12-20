package main

import (
	"slices"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v18"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/felinics/memoh/v2/server/tools/internal/sqllex"
)

const sqlcNameDirectivePrefix = "name:"

func parsePGSQL(sqlText string) (*pg_query.ParseResult, error) {
	return pg_query.Parse(sqlText, 0)
}

func walkAST(root protoreflect.ProtoMessage, visit func(any) bool) {
	if root == nil {
		return
	}
	msg := root.ProtoReflect()
	if !msg.IsValid() {
		return
	}
	walkProtoMessage(msg, visit)
}

func walkProtoMessage(msg protoreflect.Message, visit func(any) bool) {
	if !msg.IsValid() {
		return
	}
	iface := msg.Interface()
	if _, isWrapper := iface.(*pg_query.Node); !isWrapper {
		if !visit(iface) {
			return
		}
	}
	msg.Range(func(fd protoreflect.FieldDescriptor, val protoreflect.Value) bool {
		if fd.Kind() != protoreflect.MessageKind || fd.IsMap() {
			return true
		}
		if fd.IsList() {
			list := val.List()
			for i := range list.Len() {
				walkProtoMessage(list.Get(i).Message(), visit)
			}
			return true
		}
		walkProtoMessage(val.Message(), visit)
		return true
	})
}

func walkASTImmediateChildren(node any, visit func(any)) {
	pm, ok := node.(protoreflect.ProtoMessage)
	if !ok || pm == nil {
		return
	}
	msg := pm.ProtoReflect()
	if !msg.IsValid() {
		return
	}
	msg.Range(func(fd protoreflect.FieldDescriptor, val protoreflect.Value) bool {
		if fd.Kind() != protoreflect.MessageKind || fd.IsMap() {
			return true
		}
		if fd.IsList() {
			list := val.List()
			for i := range list.Len() {
				if child := list.Get(i).Message(); child.IsValid() {
					visit(child.Interface())
				}
			}
			return true
		}
		if child := val.Message(); child.IsValid() {
			visit(child.Interface())
		}
		return true
	})
}

func rangeVarRef(rv *pg_query.RangeVar) sqllex.TableRef {
	if rv == nil {
		return sqllex.TableRef{}
	}
	return sqllex.TableRef{
		Schema: strings.ToLower(rv.GetSchemaname()),
		Table:  strings.ToLower(rv.GetRelname()),
	}
}

func nodeStringList(nodes []*pg_query.Node) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if s := n.GetString_(); s != nil {
			out = append(out, strings.ToLower(s.GetSval()))
		}
	}
	return out
}

func listToTableRef(nodes []*pg_query.Node) (sqllex.TableRef, bool) {
	parts := nodeStringList(nodes)
	switch len(parts) {
	case 0:
		return sqllex.TableRef{}, false
	case 1:
		return sqllex.TableRef{Table: parts[0]}, true
	default:
		return sqllex.TableRef{Schema: parts[len(parts)-2], Table: parts[len(parts)-1]}, true
	}
}

func dropMemberTableRef(nodes []*pg_query.Node) (sqllex.TableRef, bool) {
	parts := nodeStringList(nodes)
	if len(parts) < 2 {
		return sqllex.TableRef{}, false
	}
	return listToTableRef(nodes[:len(nodes)-1])
}

func funcCallParts(fc *pg_query.FuncCall) (string, string) {
	if fc == nil {
		return "", ""
	}
	parts := nodeStringList(fc.GetFuncname())
	switch len(parts) {
	case 0:
		return "", ""
	case 1:
		return "", parts[0]
	default:
		return parts[len(parts)-2], parts[len(parts)-1]
	}
}

func sqlcArgName(node *pg_query.Node) (string, bool) {
	return sqlcArgNameFromFuncCall(node.GetFuncCall())
}

func sqlcArgNameFromFuncCall(fc *pg_query.FuncCall) (string, bool) {
	if fc == nil || len(fc.GetArgs()) != 1 {
		return "", false
	}
	schema, name := funcCallParts(fc)
	if schema != "sqlc" || (name != "arg" && name != "narg") {
		return "", false
	}
	arg := fc.GetArgs()[0]
	if cr := arg.GetColumnRef(); cr != nil {
		parts := nodeStringList(cr.GetFields())
		if len(parts) == 1 {
			return parts[0], true
		}
	}
	if ac := arg.GetAConst(); ac != nil && ac.GetSval() != nil {
		return strings.ToLower(ac.GetSval().GetSval()), true
	}
	return "", false
}

func unwrapTypeCast(node *pg_query.Node) *pg_query.Node {
	for node != nil {
		tc := node.GetTypeCast()
		if tc == nil {
			break
		}
		node = tc.GetArg()
	}
	return node
}

func isNullAConst(node *pg_query.Node) bool {
	ac := node.GetAConst()
	return ac != nil && ac.GetIsnull()
}

func isUUIDTypeName(tn *pg_query.TypeName) bool {
	if tn == nil {
		return false
	}
	parts := nodeStringList(tn.GetNames())
	if len(parts) == 1 {
		return parts[0] == "uuid"
	}
	return len(parts) == 2 && parts[0] == schemaPGCatalog && parts[1] == "uuid"
}

func isTextTypeName(tn *pg_query.TypeName) (string, bool) {
	if tn == nil {
		return "", false
	}
	parts := nodeStringList(tn.GetNames())
	if len(parts) == 0 {
		return "", false
	}
	name := parts[len(parts)-1]
	if len(parts) == 2 && parts[0] != schemaPGCatalog {
		return "", false
	}
	switch name {
	case "text", "varchar", "bpchar":
		return name, true
	default:
		return "", false
	}
}

func defElemString(el *pg_query.DefElem) (string, bool) {
	if el == nil || el.GetArg() == nil {
		return "", false
	}
	if s := el.GetArg().GetString_(); s != nil {
		return s.GetSval(), true
	}
	if l := el.GetArg().GetList(); l != nil && len(l.GetItems()) > 0 {
		if s := l.GetItems()[0].GetString_(); s != nil {
			return s.GetSval(), true
		}
	}
	return "", false
}

// extractLeadingComments returns the contiguous "--" comment block immediately preceding the statement
// starting at byte offset stmtLoc, stopping at a blank line or preceding SQL tokens.
func extractLeadingComments(src string, stmtLoc int32) []string {
	pos := int(stmtLoc)
	if pos <= 0 || pos > len(src) {
		return nil
	}
	prefix := src[:pos]
	lines := strings.Split(prefix, "\n")
	// Skip the partial line holding the start of the statement itself (typically indentation only).
	idx := len(lines) - 1
	if strings.TrimSpace(lines[idx]) != "" {
		return nil
	}
	idx--
	return collectContiguousLineComments(lines, idx)
}

func extractLeadingCommentsBeforeLine(src string, lineNo int) []string {
	if lineNo <= 1 {
		return nil
	}
	lines := strings.Split(src, "\n")
	idx := lineNo - 2
	if idx >= len(lines) {
		idx = len(lines) - 1
	}
	return collectContiguousLineComments(lines, idx)
}

func collectContiguousLineComments(lines []string, idx int) []string {
	sawBlankBeforeComments := false
	var rev []string
	for ; idx >= 0; idx-- {
		trimmed := strings.TrimSpace(lines[idx])
		if trimmed == "" {
			if len(rev) > 0 {
				break
			}
			sawBlankBeforeComments = true
			continue
		}
		if strings.HasPrefix(trimmed, "--") {
			rev = append(rev, trimmed)
			continue
		}
		break
	}
	slices.Reverse(rev)
	if sawBlankBeforeComments && extractSQLCQueryName(rev) == "" {
		return nil
	}
	return rev
}

func extractSQLCQueryName(comments []string) string {
	for _, line := range comments {
		after, ok := strings.CutPrefix(strings.TrimSpace(line), "--")
		if !ok {
			continue
		}
		rest, hasName := strings.CutPrefix(strings.TrimSpace(after), sqlcNameDirectivePrefix)
		if !hasName {
			continue
		}
		if fields := strings.Fields(rest); len(fields) > 0 {
			return fields[0]
		}
	}
	return ""
}

func extractSQLCQueryCommand(comments []string) string {
	for _, line := range comments {
		after, ok := strings.CutPrefix(strings.TrimSpace(line), "--")
		if !ok {
			continue
		}
		rest, hasName := strings.CutPrefix(strings.TrimSpace(after), sqlcNameDirectivePrefix)
		if !hasName {
			continue
		}
		if fields := strings.Fields(rest); len(fields) >= 2 {
			return fields[1]
		}
	}
	return ""
}

func hasWhitelistDirective(comments []string, directive string) bool {
	for _, line := range comments {
		after, ok := strings.CutPrefix(strings.TrimSpace(line), "--")
		if !ok {
			continue
		}
		rest, matched := strings.CutPrefix(strings.TrimSpace(after), directive)
		if !matched || rest == "" {
			continue
		}
		if rest[0] == ':' {
			rest = rest[1:]
		} else if rest[0] != ' ' && rest[0] != '\t' {
			continue
		}
		if strings.TrimSpace(rest) != "" {
			return true
		}
	}
	return false
}

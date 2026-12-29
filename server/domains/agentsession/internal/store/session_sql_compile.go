package store

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxSQLBytes = 64 << 10
	maxSQLRows  = 1000
	maxSQLCell  = 8192
)

// Compile a small SELECT grammar rather than filtering PostgreSQL text.
// Only grammar terminals, bounded numbers, quoted identifiers and bind
// positions can reach pgx. The original statement is never executed.
var (
	sqlToken      = regexp.MustCompile(`^(?:[ \t\r\n]+|--[^\r\n]*|/\*[^*]*\*+(?:[^/*][^*]*\*+)*/|'(?:[^']|'')*'|[A-Za-z_][A-Za-z_0-9]*|[0-9]+(?:\.[0-9]+)?|->>?|::|<>|!=|[<>]=|[.,;()*+/%=<>-])`)
	sqlIdentifier = regexp.MustCompile(`^[a-z_][a-z_0-9]{0,62}$`)
	sqlFunctions  = []string{"count", "sum", "avg", "max", "min", "lower", "upper", "length", "left", "round", "date_trunc", "coalesce"}
)

type selectCompiler struct {
	tokens  []string
	out     []string
	args    []any
	ctes    []string
	sources int
}

func compileSelect(input string) (string, []any, bool) {
	p := new(selectCompiler)
	if len(input) > maxSQLBytes || !utf8.ValidString(input) || strings.IndexByte(input, 0) >= 0 || !p.scan(input) {
		return "", nil, false
	}
	if p.take("with") && !p.list(p.cte) || !p.query() || !p.limit(maxSQLRows+1) {
		return "", nil, false
	}
	p.skip(";")
	if len(p.tokens) != 0 {
		return "", nil, false
	}
	return strings.Join(p.out, " "), p.args, true
}

func (p *selectCompiler) limit(capRows int) bool {
	if p.skip("limit") {
		n, err := strconv.Atoi(p.peek())
		if err != nil || n < 0 {
			return false
		}
		p.tokens = p.tokens[1:]
		capRows = min(n, capRows)
	}
	p.out = append(p.out, "LIMIT", strconv.Itoa(capRows))
	return true
}

func (p *selectCompiler) scan(input string) bool {
	for input != "" {
		t := sqlToken.FindString(input)
		if t == "" || len(p.tokens) >= 1024 {
			return false
		}
		input = input[len(t):]
		if strings.TrimSpace(t) == "" || strings.HasPrefix(t, "--") || strings.HasPrefix(t, "/*") {
			continue
		}
		if t[0] != '\'' {
			t = strings.ToLower(t)
		}
		p.tokens = append(p.tokens, t)
	}
	return true
}

func (p *selectCompiler) peek() string {
	if len(p.tokens) == 0 {
		return ""
	}
	return p.tokens[0]
}

func (p *selectCompiler) skip(t string) bool {
	if p.peek() != t {
		return false
	}
	p.tokens = p.tokens[1:]
	return true
}

func (p *selectCompiler) take(options ...string) bool {
	for _, t := range options {
		if p.skip(t) {
			p.out = append(p.out, t)
			return true
		}
	}
	return false
}

func (p *selectCompiler) list(item func() bool) bool {
	for item() {
		if !p.take(",") {
			return true
		}
	}
	return false
}

func (p *selectCompiler) identifier() bool {
	name := p.peek()
	if !sqlIdentifier.MatchString(name) {
		return false
	}
	p.out = append(p.out, `"`+name+`"`)
	p.tokens = p.tokens[1:]
	return true
}

func (p *selectCompiler) cte() bool {
	name := p.peek()
	if len(p.ctes) >= 4 || !p.identifier() || !p.take("as") {
		return false
	}
	// Prevent repeated references from multiplying the planner's input.
	p.out = append(p.out, "MATERIALIZED")
	if !p.take("(") || !p.query() || p.take("limit") && !p.number() || !p.take(")") {
		return false
	}
	p.ctes = append(p.ctes, name)
	return true
}

func (p *selectCompiler) query() bool {
	if !p.take("select") {
		return false
	}
	p.take("distinct")
	if !p.list(p.target) || p.take("from") && !p.from() {
		return false
	}
	if p.take("where") && !p.expr() || p.take("group") && (!p.take("by") || !p.list(p.expr)) {
		return false
	}
	if p.take("having") && !p.expr() {
		return false
	}
	return !p.take("order") || p.take("by") && p.list(p.order)
}

func (p *selectCompiler) target() bool {
	return p.take("*") || p.expr() && (!p.take("as") || p.identifier())
}

func (p *selectCompiler) order() bool {
	if !p.expr() {
		return false
	}
	p.take("asc", "desc")
	return !p.take("nulls") || p.take("first", "last")
}

func (p *selectCompiler) from() bool {
	if !p.source() {
		return false
	}
	for p.peek() == "join" || p.take("inner", "left") {
		if !p.take("join") || !p.source() || !p.take("on") || !p.expr() {
			return false
		}
	}
	return true
}

func (p *selectCompiler) source() bool {
	p.sources++
	if p.sources > 8 {
		return false
	}
	name := p.peek()
	switch {
	case slices.Contains(p.ctes, name):
		if !p.identifier() {
			return false
		}
	case sqlRelations[name] != nil:
		p.tokens = p.tokens[1:]
		p.out = append(p.out, `public.agent_sql_`+name)
	default:
		return false
	}
	if p.take("as") {
		return p.identifier()
	}
	switch p.peek() {
	case "join", "left", "inner", "on", "where", "group", "having", "order", "limit":
	default:
		if sqlIdentifier.MatchString(p.peek()) {
			return p.identifier()
		}
	}
	p.out = append(p.out, `AS "`+name+`"`)
	return true
}

func (p *selectCompiler) expr() bool {
	for p.atom() {
		if !p.postfix() {
			return false
		}
		if !p.take("=", "<>", "!=", "<", ">", "<=", ">=", "and", "or", "like", "ilike", "+", "-", "*", "/", "%", "->", "->>") {
			return true
		}
	}
	return false
}

func (p *selectCompiler) postfix() bool {
	for p.take("::") {
		if !p.take("int", "bigint", "numeric", "text", "boolean", "uuid", "timestamptz", "date") {
			return false
		}
	}
	if p.take("is") {
		p.take("not")
		return p.take("null", "true", "false")
	}
	if p.take("in") {
		return p.take("(") && p.list(p.expr) && p.take(")")
	}
	return true
}

func (p *selectCompiler) number() bool {
	t := p.peek()
	if t == "" || t[0] < '0' || t[0] > '9' || len(t) > 32 {
		return false
	}
	return p.take(t)
}

func (p *selectCompiler) atom() bool {
	p.take("not", "-")
	if p.take("(") {
		return p.expr() && p.take(")")
	}
	if p.take("true", "false", "null") || p.number() {
		return true
	}
	t := p.peek()
	if strings.HasPrefix(t, "'") {
		p.args = append(p.args, strings.ReplaceAll(t[1:len(t)-1], "''", "'"))
		p.out = append(p.out, "$"+strconv.Itoa(len(p.args)))
		p.tokens = p.tokens[1:]
		return true
	}
	if len(p.tokens) > 1 && p.tokens[1] == "(" {
		return p.call(t)
	}
	return p.identifier() && (!p.take(".") || p.take("*") || p.identifier())
}

func (p *selectCompiler) call(name string) bool {
	if !slices.Contains(sqlFunctions, name) {
		return false
	}
	p.tokens = p.tokens[2:]
	if name == "coalesce" {
		p.out = append(p.out, "COALESCE(")
	} else {
		p.out = append(p.out, "pg_catalog."+name+"(")
	}
	if name == "count" && p.take("*") {
		return p.take(")")
	}
	p.take("distinct")
	return p.list(p.expr) && p.take(")")
}

package research

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

var (
	errSQLShape  = errors.New("SQL_SHAPE: use one SELECT from a registered handle; materialize nested steps separately")
	errSQLSource = errors.New("SQL_SOURCE: only unqualified authorized input handles are allowed")
	errSQLJoin   = errors.New("SQL_JOIN: use two inputs with explicit INNER JOIN ON a.key=b.key")
	errSQLExpr   = errors.New("SQL_EXPRESSION: use simple columns, scalar arithmetic, CASE or supported aggregates")
	errSQLParams = errors.New("SQL_PARAMETER: use ? or consecutive positional parameters starting with $1")
	errSQLOrder  = errors.New("SQL_ORDER: use explicit window ordering keys; omit LIMIT, OFFSET and sampling")
)

// ValidateSQL parses but never prepares or executes the submitted text. The
// caller binds primitive parameters and materializes the exact projections in
// the same locked, isolated DuckDB; a handle must never name a view or path.
func ValidateSQL(ctx context.Context, db *sql.DB, query string, handles map[string]int) error {
	return validateProjection(ctx, db, query, handles, false)
}

func validateProjection(ctx context.Context, db *sql.DB, query string, handles map[string]int, requireData bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if db == nil || len(query) > 8192 || !utf8.ValidString(query) || strings.ContainsRune(query, 0) {
		return errSQLShape
	}
	var raw string
	err := db.QueryRowContext(ctx, `SELECT json_serialize_sql(?,skip_null:=true,skip_empty:=true,skip_default:=true)::VARCHAR`, query).Scan(&raw)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return errors.New("SQL_PARSER: isolated SQL parser unavailable")
	}
	if len(raw) > 256<<10 {
		return errBudget
	}
	var tree sqlNode
	if json.Unmarshal([]byte(raw), &tree) != nil || tree["error"] != false || !tree.only("error statements") || len(tree.list("statements")) != 1 {
		return errSQLShape
	}
	stmt := sqlObject(tree.list("statements")[0])
	node := stmt.obj("node")
	if !stmt.only("node named_param_map") || node["type"] != "SELECT_NODE" ||
		!node.only("type modifiers cte_map select_list from_table where_clause group_expressions group_sets aggregate_handling having qualify") ||
		!node.obj("cte_map").only("") || node["aggregate_handling"] != "STANDARD_HANDLING" ||
		len(node.list("group_sets")) > 1 || len(node.list("select_list")) == 0 {
		return errSQLShape
	}
	params := stmt.list("named_param_map")
	if len(params) > 32 {
		return errSQLParams
	}
	for _, v := range params {
		p := sqlObject(v)
		i, e := strconv.Atoi(p.str("key"))
		if !p.only("key value") || e != nil || i < 1 || i > len(params) || p["value"] != float64(i) {
			return errSQLParams
		}
	}
	if err := sqlFrom(node.obj("from_table"), handles); err != nil {
		return err
	}
	for _, m := range node.list("modifiers") {
		mod := sqlObject(m)
		switch mod["type"] {
		case "DISTINCT_MODIFIER":
			if !mod.only("type") {
				return errSQLOrder
			}
		case "ORDER_MODIFIER":
			if !mod.only("type orders") || !sqlOrders(mod, 0) {
				return errSQLOrder
			}
		default:
			return errSQLOrder
		}
	}
	for _, key := range []string{"select_list", "group_expressions"} {
		for _, e := range node.list(key) {
			if !sqlExpression(sqlObject(e), 0) {
				return errSQLExpr
			}
		}
	}
	for _, key := range []string{"where_clause", "having", "qualify"} {
		if node[key] != nil && !sqlExpression(node.obj(key), 0) {
			return errSQLExpr
		}
	}
	if requireData {
		for _, item := range node.list("select_list") {
			if !usesData(item) {
				return errors.New("SQL_NO_EVIDENCE: 输出列不能仅由常量或参数构成，请引用输入字段或样本统计")
			}
		}
	}
	return nil
}

// This is a minimum lineage check, not a proof of the analyst's interpretation.
// Only inspect validated output expressions, never the WHERE or FROM clauses.
func usesData(v any) bool {
	switch x := v.(type) {
	case map[string]any:
		if x["class"] == "COLUMN_REF" || x["class"] == "STAR" || x["class"] == "WINDOW" {
			return true
		}
		if x["class"] == "FUNCTION" && (x["function_name"] == "count" || x["function_name"] == "count_star") {
			return true
		}
		for _, child := range x {
			if usesData(child) {
				return true
			}
		}
	case []any:
		for _, child := range x {
			if usesData(child) {
				return true
			}
		}
	}
	return false
}

// Match every emitted field, not just the top-level node tags. In particular,
// FILTER, window frames, alternate STAR projections and DISTINCT ON can carry
// expressions outside the regular argument list. Unknown AST shapes fail shut.
type sqlNode map[string]any

func sqlObject(v any) sqlNode            { n, _ := v.(map[string]any); return n }
func (n sqlNode) obj(key string) sqlNode { return sqlObject(n[key]) }
func (n sqlNode) list(key string) []any  { v, _ := n[key].([]any); return v }
func (n sqlNode) str(key string) string  { v, _ := n[key].(string); return v }
func (n sqlNode) only(fields string) bool {
	if n == nil {
		return false
	}
	for k := range n {
		if k != "query_location" && k != "query_location_length" && !strings.Contains(" "+fields+" ", " "+k+" ") {
			return false
		}
	}
	return true
}
func (n sqlNode) unqualified(name string) bool {
	q := n.obj("qualified_name")
	p := q.list("path")
	return q.only("path") && len(p) == 1 && p[0] == name
}
func sqlName(name string) bool {
	name = strings.ToLower(name)
	// DuckDB serializes these SQL value functions as ordinary COLUMN_REFs.
	switch name {
	case "current_date", "current_timestamp", "current_time", "localtime", "localtimestamp", "current_catalog", "current_schema", "current_user", "current_role", "session_user", "system_user", "user", "rowid":
		return false
	}
	return identifier.MatchString(name)
}
func sqlBase(n sqlNode, handles map[string]int) (string, int) {
	table := n.str("table_name")
	rows, ok := handles[strings.ToLower(table)]
	if !ok || rows < 0 || !sqlName(table) || n["type"] != "BASE_TABLE" || !n.only("type alias table_name qualified_name") || !n.unqualified(table) {
		return "", 0
	}
	if a := n.str("alias"); a != "" {
		if !sqlName(a) {
			return "", 0
		}
		table = a
	}
	return strings.ToLower(table), rows
}
func sqlFrom(n sqlNode, handles map[string]int) error {
	if n["type"] != "JOIN" {
		if name, _ := sqlBase(n, handles); name == "" {
			return errSQLSource
		}
		return nil
	}
	if !n.only("type left right condition join_type ref_type is_implicit") || n["join_type"] != "INNER" || n["ref_type"] != "REGULAR" || n["is_implicit"] != false {
		return errSQLJoin
	}
	a, x := sqlBase(n.obj("left"), handles)
	b, y := sqlBase(n.obj("right"), handles)
	if a == "" || b == "" {
		return errSQLSource
	}
	// No uniqueness assumptions: duplicate keys can produce the full product.
	if x > 0 && y > 1_000_000/x {
		return errBudget
	}
	cond := n.obj("condition")
	if a == b || !sqlExpression(cond, 0) {
		return errSQLJoin
	}
	terms := []any{n["condition"]}
	if cond["type"] == "CONJUNCTION_AND" {
		terms = cond.list("children")
	}
	if len(terms) == 0 {
		return errSQLJoin
	}
	for _, t := range terms {
		eq := sqlObject(t)
		left, right := eq.obj("left").list("column_names"), eq.obj("right").list("column_names")
		if eq["type"] != "COMPARE_EQUAL" || len(left) != 2 || len(right) != 2 {
			return errSQLJoin
		}
		l, r := strings.ToLower(left[0].(string)), strings.ToLower(right[0].(string))
		if !(l == a && r == b || l == b && r == a) {
			return errSQLJoin
		}
	}
	return nil
}
func sqlOrders(n sqlNode, depth int) bool {
	for _, v := range n.list("orders") {
		o := sqlObject(v)
		if !o.only("type null_order expression") ||
			!slices.Contains([]string{"ORDER_DEFAULT", "ASCENDING", "DESCENDING"}, o.str("type")) ||
			!slices.Contains([]string{"ORDER_DEFAULT", "NULLS FIRST", "NULLS LAST"}, o.str("null_order")) ||
			!sqlExpression(o.obj("expression"), depth+1) {
			return false
		}
		// Window ORDER BY 1 is a constant, not a projection ordinal. Require
		// explicit columns; the caller still needs tie-breakers for peers.
		if n["class"] == "WINDOW" && o.obj("expression")["class"] != "COLUMN_REF" {
			return false
		}
	}
	return true
}
func sqlExpression(n sqlNode, depth int) bool {
	if depth > 32 || n["alias"] != nil && !sqlName(n.str("alias")) {
		return false
	}
	fields := func(f string) bool { return n.only("class type alias " + f) }
	sub := func(key string) bool { return sqlExpression(n.obj(key), depth+1) }
	kind := n.str("type")
	switch n["class"] {
	case "COLUMN_REF":
		names := n.list("column_names")
		if kind != "COLUMN_REF" || !fields("column_names") || len(names) < 1 || len(names) > 2 {
			return false
		}
		for _, v := range names {
			if s, ok := v.(string); !ok || !sqlName(s) {
				return false
			}
		}
		return true
	case "STAR":
		return kind == "STAR" && fields("relation_name") && (n["relation_name"] == nil || sqlName(n.str("relation_name")))
	case "PARAMETER":
		i, err := strconv.Atoi(n.str("identifier"))
		return kind == "VALUE_PARAMETER" && fields("identifier") && err == nil && i > 0 && i <= 32
	case "CONSTANT":
		literal := n.obj("literal")
		return kind == "VALUE_CONSTANT" && fields("literal") && literal.only("kind text") && slices.Contains([]string{"INTEGER", "NUMERIC", "STRING", "BOOLEAN", "NULL_LITERAL"}, literal.str("kind"))
	case "CAST":
		t := n.obj("type_expr")
		name := t.str("type_name")
		return kind == "OPERATOR_CAST" && fields("child try_cast type_expr") && sub("child") && t.only("class type type_name qualified_name") && t["class"] == "TYPE" && t["type"] == "TYPE" && t.unqualified(name) && slices.Contains([]string{"bigint", "integer", "double", "float", "boolean", "varchar"}, strings.ToLower(name))
	case "CASE":
		if kind != "CASE_EXPR" || !fields("case_checks else_expr") || !sub("else_expr") {
			return false
		}
		for _, v := range n.list("case_checks") {
			c := sqlObject(v)
			if !c.only("when_expr then_expr") || !sqlExpression(c.obj("when_expr"), depth+1) || !sqlExpression(c.obj("then_expr"), depth+1) {
				return false
			}
		}
		return true
	case "BETWEEN":
		return kind == "COMPARE_BETWEEN" && fields("input lower upper") && sub("input") && sub("lower") && sub("upper")
	case "COMPARISON":
		return slices.Contains([]string{"COMPARE_EQUAL", "COMPARE_NOTEQUAL", "COMPARE_LESSTHAN", "COMPARE_GREATERTHAN", "COMPARE_LESSTHANOREQUALTO", "COMPARE_GREATERTHANOREQUALTO", "COMPARE_DISTINCT_FROM", "COMPARE_NOT_DISTINCT_FROM"}, kind) && fields("left right") && sub("left") && sub("right")
	case "CONJUNCTION", "OPERATOR":
		if !fields("children") || !slices.Contains([]string{"CONJUNCTION_AND", "CONJUNCTION_OR", "OPERATOR_NOT", "OPERATOR_IS_NULL", "OPERATOR_IS_NOT_NULL", "OPERATOR_COALESCE", "COMPARE_IN", "COMPARE_NOT_IN"}, kind) {
			return false
		}
		for _, v := range n.list("children") {
			if !sqlExpression(sqlObject(v), depth+1) {
				return false
			}
		}
		return true
	case "FUNCTION", "WINDOW":
		return sqlCall(n, depth)
	}
	return false
}

func sqlCall(n sqlNode, depth int) bool {
	name := n.str("function_name")
	args := n.list("arguments")
	if !n.unqualified(name) || len(args) > 8 {
		return false
	}
	for _, v := range args {
		a := sqlObject(v)
		if !a.only("expression") || !sqlExpression(a.obj("expression"), depth+1) {
			return false
		}
	}
	const common = "class type alias function_name qualified_name arguments distinct "
	aggregate := slices.Contains([]string{"count", "count_star", "count_if", "sum", "avg", "min", "max", "median", "stddev", "stddev_pop", "stddev_samp", "var_pop", "var_samp", "corr", "covar_pop", "covar_samp", "quantile_cont", "quantile_disc", "bool_and", "bool_or"}, name)
	if (name == "min" || name == "max") && len(args) != 1 {
		return false
	}
	if n["class"] == "FUNCTION" {
		if n["type"] != "FUNCTION" || !n.only(common+"is_operator filter order_bys") || !n.obj("order_bys").only("type") || n.obj("order_bys")["type"] != "ORDER_MODIFIER" || n["filter"] != nil && !sqlExpression(n.obj("filter"), depth+1) {
			return false
		}
		return aggregate || slices.Contains([]string{"+", "-", "*", "/", "//", "%", "^", "abs", "round", "floor", "ceil", "sqrt", "pow", "power", "ln", "exp", "log", "sign", "least", "greatest", "nullif", "isfinite"}, name)
	}
	if !n.only(common+"partitions orders start end start_expr end_expr filter_expr") || !sqlOrders(n, depth) {
		return false
	}
	for _, v := range n.list("partitions") {
		if !sqlExpression(sqlObject(v), depth+1) {
			return false
		}
	}
	for _, k := range []string{"start_expr", "end_expr", "filter_expr"} {
		if n[k] != nil && !sqlExpression(n.obj(k), depth+1) {
			return false
		}
	}
	if !slices.Contains([]string{"UNBOUNDED_PRECEDING", "EXPR_PRECEDING_ROWS", "CURRENT_ROW_ROWS", "CURRENT_ROW_RANGE"}, n.str("start")) || !slices.Contains([]string{"CURRENT_ROW_RANGE", "CURRENT_ROW_ROWS", "UNBOUNDED_FOLLOWING", "EXPR_FOLLOWING_ROWS", "EXPR_PRECEDING_ROWS"}, n.str("end")) {
		return false
	}
	if len(n.list("orders")) == 0 && (!aggregate || n["start"] != "UNBOUNDED_PRECEDING" || n["end"] != "CURRENT_ROW_RANGE") {
		return false
	}
	if aggregate {
		return n["type"] == "WINDOW_AGGREGATE"
	}
	switch n["type"] {
	case "WINDOW_ROW_NUMBER", "WINDOW_LAG", "WINDOW_LEAD", "WINDOW_RANK", "WINDOW_RANK_DENSE", "WINDOW_PERCENT_RANK", "WINDOW_CUME_DIST":
		return slices.Contains([]string{"row_number", "lag", "lead", "rank", "dense_rank", "percent_rank", "cume_dist"}, name)
	}
	return false
}

package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	agentQueryDefaultLimit = 200
	agentQueryMaxLimit     = 1000
	agentQueryTimeout      = 10 * time.Second
)

// agentBlockedTables lists tables containing API keys, webhooks, or credentials
// that must never be exposed to external agents.
var agentBlockedTables = map[string]bool{
	"system_setting":             true,
	"llm_provider":               true,
	"llm_setting":                true,
	"notification_setting":       true,
	"email_notification_setting": true,
}

var (
	agentForbiddenKeywordsRe = regexp.MustCompile(`(?i)\b(INSERT|UPDATE|DELETE|DROP|ALTER|CREATE|REPLACE|ATTACH|DETACH|PRAGMA|VACUUM|REINDEX|COPY|EXPORT|IMPORT|CALL|LOAD|INSTALL|SET|TRUNCATE|MERGE|GRANT|REVOKE)\b`)
	agentBlockedTablesRe     = regexp.MustCompile(`(?i)\b(system_setting|llm_provider|llm_setting|notification_setting|email_notification_setting)\b`)
)

type agentColumnInfo struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type agentTableInfo struct {
	Name    string            `json:"name"`
	Columns []agentColumnInfo `json:"columns,omitempty"`
}

// agentDataSchema returns table and column metadata for DuckDB and SQLite,
// excluding credential-bearing tables.
// Query params:
//   - db: "duckdb" | "sqlite" (optional, default both)
//   - table: filter to a single table name (optional)
//   - columns: "false" to omit column details (optional, default true)
func (a *API) agentDataSchema(_ http.ResponseWriter, r *http.Request) (any, error) {
	dbFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("db")))
	if dbFilter != "" && dbFilter != "duckdb" && dbFilter != "sqlite" {
		return nil, badRequest("db 参数仅支持 duckdb 或 sqlite")
	}
	tableFilter := strings.TrimSpace(r.URL.Query().Get("table"))
	if tableFilter != "" && agentBlockedTables[strings.ToLower(tableFilter)] {
		return nil, badRequest("该表包含敏感配置，禁止访问")
	}
	includeColumns := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("columns"))) != "false"

	ctx, cancel := context.WithTimeout(r.Context(), agentQueryTimeout)
	defer cancel()

	out := map[string]any{
		"blocked_tables": sortedBlockedTables(),
	}

	if dbFilter == "" || dbFilter == "duckdb" {
		tables, err := a.listDuckDBTables(ctx, tableFilter, includeColumns)
		if err != nil {
			return nil, fmt.Errorf("read duckdb schema: %w", err)
		}
		out["duckdb"] = tables
	}
	if dbFilter == "" || dbFilter == "sqlite" {
		tables, err := a.listSQLiteTables(ctx, tableFilter, includeColumns)
		if err != nil {
			return nil, fmt.Errorf("read sqlite schema: %w", err)
		}
		out["sqlite"] = tables
	}
	return out, nil
}

func sortedBlockedTables() []string {
	keys := make([]string, 0, len(agentBlockedTables))
	for k := range agentBlockedTables {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (a *API) listDuckDBTables(ctx context.Context, tableFilter string, includeColumns bool) ([]agentTableInfo, error) {
	if a.store == nil || a.store.OLAP == nil || a.store.OLAP.DB == nil {
		return nil, fmt.Errorf("duckdb store is not available")
	}
	query := `SELECT table_name FROM information_schema.tables WHERE table_schema = 'main' AND table_type = 'BASE TABLE'`
	args := []any{}
	if tableFilter != "" {
		query += ` AND lower(table_name) = lower(?)`
		args = append(args, tableFilter)
	}
	query += ` ORDER BY table_name`

	rows, err := a.store.OLAP.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if agentBlockedTables[strings.ToLower(name)] {
			continue
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	colMap := map[string][]agentColumnInfo{}
	if includeColumns && len(names) > 0 {
		colQuery := `SELECT table_name, column_name, data_type FROM information_schema.columns WHERE table_schema = 'main'`
		colArgs := []any{}
		if tableFilter != "" {
			colQuery += ` AND lower(table_name) = lower(?)`
			colArgs = append(colArgs, tableFilter)
		}
		colQuery += ` ORDER BY table_name, ordinal_position`
		crows, err := a.store.OLAP.DB.QueryContext(ctx, colQuery, colArgs...)
		if err != nil {
			return nil, err
		}
		defer crows.Close()
		for crows.Next() {
			var tname, cname, dtype string
			if err := crows.Scan(&tname, &cname, &dtype); err != nil {
				return nil, err
			}
			colMap[tname] = append(colMap[tname], agentColumnInfo{Name: cname, Type: dtype})
		}
		if err := crows.Err(); err != nil {
			return nil, err
		}
	}

	result := make([]agentTableInfo, 0, len(names))
	for _, name := range names {
		info := agentTableInfo{Name: name}
		if includeColumns {
			info.Columns = colMap[name]
		}
		result = append(result, info)
	}
	return result, nil
}

func (a *API) listSQLiteTables(ctx context.Context, tableFilter string, includeColumns bool) ([]agentTableInfo, error) {
	if a.store == nil || a.store.OLTP == nil || a.store.OLTP.Reader == nil {
		return nil, fmt.Errorf("sqlite store is not available")
	}
	query := `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`
	args := []any{}
	if tableFilter != "" {
		query += ` AND lower(name) = lower(?)`
		args = append(args, tableFilter)
	}
	query += ` ORDER BY name`

	rows, err := a.store.OLTP.Reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if agentBlockedTables[strings.ToLower(name)] {
			continue
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	result := make([]agentTableInfo, 0, len(names))
	for _, name := range names {
		info := agentTableInfo{Name: name}
		if includeColumns {
			cols, err := a.sqliteTableColumns(ctx, name)
			if err != nil {
				return nil, err
			}
			info.Columns = cols
		}
		result = append(result, info)
	}
	return result, nil
}

func (a *API) sqliteTableColumns(ctx context.Context, table string) ([]agentColumnInfo, error) {
	quoted := `"` + strings.ReplaceAll(table, `"`, `""`) + `"`
	rows, err := a.store.OLTP.Reader.QueryContext(ctx, "PRAGMA table_info("+quoted+")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var cols []agentColumnInfo
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols = append(cols, agentColumnInfo{Name: name, Type: colType})
	}
	return cols, rows.Err()
}

type agentQueryRequest struct {
	DB    string `json:"db"`
	SQL   string `json:"sql"`
	Limit int    `json:"limit"`
}

// agentDataQuery executes a strictly read-only SQL query against DuckDB or SQLite
// using the server's existing connections, enforcing table blacklists and row limits.
func (a *API) agentDataQuery(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req agentQueryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return nil, badRequest("请求体 JSON 无效")
	}

	dbName := strings.ToLower(strings.TrimSpace(req.DB))
	if dbName != "duckdb" && dbName != "sqlite" {
		return nil, badRequest("db 必须为 duckdb 或 sqlite")
	}

	cleanedSQL, err := validateReadOnlySQL(req.SQL)
	if err != nil {
		return nil, badRequest(err.Error())
	}

	limit := req.Limit
	if limit <= 0 {
		limit = agentQueryDefaultLimit
	}
	if limit > agentQueryMaxLimit {
		limit = agentQueryMaxLimit
	}

	var db *sql.DB
	if dbName == "duckdb" {
		if a.store == nil || a.store.OLAP == nil || a.store.OLAP.DB == nil {
			return nil, fmt.Errorf("duckdb store is not available")
		}
		db = a.store.OLAP.DB
	} else {
		if a.store == nil || a.store.OLTP == nil || a.store.OLTP.Reader == nil {
			return nil, fmt.Errorf("sqlite store is not available")
		}
		db = a.store.OLTP.Reader
	}

	ctx, cancel := context.WithTimeout(r.Context(), agentQueryTimeout)
	defer cancel()

	start := time.Now()
	rows, err := db.QueryContext(ctx, cleanedSQL)
	if err != nil {
		return nil, badRequest("SQL 执行失败: " + err.Error())
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	items := make([]map[string]any, 0, min(limit, 64))
	truncated := false

	for rows.Next() {
		if len(items) >= limit {
			truncated = true
			break
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		rowMap := make(map[string]any, len(cols))
		for i, col := range cols {
			rowMap[col] = normalizeSQLValue(vals[i])
		}
		items = append(items, rowMap)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return map[string]any{
		"db":          dbName,
		"columns":     cols,
		"rows":        items,
		"row_count":   len(items),
		"truncated":   truncated,
		"duration_ms": time.Since(start).Milliseconds(),
	}, nil
}

// validateReadOnlySQL ensures the SQL is a single read-only query (SELECT/WITH/EXPLAIN)
// and does not reference blocked credential tables or write/DDL statements.
func validateReadOnlySQL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("sql 不能为空")
	}
	// Allow a single trailing semicolon.
	s = strings.TrimRight(s, " \t\r\n;")
	if s == "" {
		return "", fmt.Errorf("sql 不能为空")
	}

	stripped := stripSQLStringLiterals(s)
	if strings.Contains(stripped, ";") {
		return "", fmt.Errorf("禁止一次执行多条 SQL 语句")
	}

	noLeadingComments := strings.TrimSpace(stripLeadingSQLComments(stripped))
	upper := strings.ToUpper(noLeadingComments)
	if !strings.HasPrefix(upper, "SELECT") && !strings.HasPrefix(upper, "WITH") && !strings.HasPrefix(upper, "EXPLAIN") {
		return "", fmt.Errorf("仅允许 SELECT / WITH / EXPLAIN 只读查询")
	}

	if m := agentForbiddenKeywordsRe.FindString(noLeadingComments); m != "" {
		return "", fmt.Errorf("包含禁止的 SQL 关键字: %s", strings.ToUpper(m))
	}

	if m := agentBlockedTablesRe.FindString(noLeadingComments); m != "" {
		return "", fmt.Errorf("禁止查询包含敏感凭据的表: %s", strings.ToLower(m))
	}

	return s, nil
}

func stripLeadingSQLComments(s string) string {
	for {
		s = strings.TrimSpace(s)
		if strings.HasPrefix(s, "--") {
			if idx := strings.IndexByte(s, '\n'); idx >= 0 {
				s = s[idx+1:]
				continue
			}
			return ""
		}
		if strings.HasPrefix(s, "/*") {
			if idx := strings.Index(s, "*/"); idx >= 0 {
				s = s[idx+2:]
				continue
			}
			return ""
		}
		return s
	}
}

func stripSQLStringLiterals(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inSingle := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inSingle {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		if ch == '\'' {
			inSingle = true
			b.WriteString("''")
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}

func normalizeSQLValue(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case []byte:
		if utf8.Valid(x) {
			return string(x)
		}
		return fmt.Sprintf("<binary:%d bytes>", len(x))
	case time.Time:
		return x.Format(time.RFC3339)
	default:
		return x
	}
}

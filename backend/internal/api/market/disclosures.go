package market

import (
	"database/sql"
	"errors"
	"net/http"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/executor"
	"hi-stock/backend/internal/httpserver"
)

func validDisclosureDay(day string) bool {
	_, err := time.Parse(time.DateOnly, day)
	return err == nil && day <= time.Now().In(shanghaiLocation).Format(time.DateOnly)
}

func (a *API) syncDisclosures(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	body, err := readObjectBody(r)
	if err != nil {
		return 0, nil, err
	}
	day, _ := body["date"].(string)
	if len(body) == 2 && body["reports_only"] == true && validDisclosureDay(day) {
		out, err := executor.SyncReports(r.Context(), a.store, day)
		return 0, out, err
	}
	if len(body) != 1 || !validDisclosureDay(day) {
		return 0, nil, httpserver.BadRequest("仅接受不晚于今天的 date")
	}
	out, err := executor.SyncDisclosures(r.Context(), a.store, day)
	return 0, out, err
}

func (a *API) disclosures(r *http.Request) (any, error) {
	q := r.URL.Query()
	day, code := q.Get("date"), q.Get("code")
	kind := q.Get("kind")
	if (code == "" && day == "") || (code != "" && !isResearchCode(code)) || (day != "" && !validDisclosureDay(day)) {
		return nil, httpserver.BadRequest("指定有效 date 或股票 code")
	}
	limit, err := parseQueryInt(q.Get("limit"), 50, 1, 200, "limit")
	if err != nil {
		return nil, err
	}
	offset, err := parseQueryInt(q.Get("offset"), 0, 0, 1000000, "offset")
	if err != nil {
		return nil, err
	}
	cutoff := time.Now().UTC()
	if raw := q.Get("cutoff"); raw != "" {
		t, e := time.Parse(time.RFC3339Nano, raw)
		if e != nil || t.After(cutoff) {
			return nil, httpserver.BadRequest("cutoff 须为已发生的带时区时刻")
		}
		cutoff = t
	}
	where := " WHERE fetched_at<=? AND disclosure_day<=?"
	args := []any{cutoff.UTC().Format("2006-01-02T15:04:05.000000000Z"), cutoff.In(shanghaiLocation).Format(time.DateOnly)}
	if day != "" {
		where += " AND disclosure_day=?"
		args = append(args, day)
	}
	if code != "" {
		where += " AND code=?"
		args = append(args, code)
	}
	if kind != "" {
		where += " AND kind=?"
		args = append(args, kind)
	}
	rows, err := a.store.OLTP.Reader.QueryContext(r.Context(), `SELECT id,code,notice_id,disclosure_day,title,source_url,kind,report_period,fetched_at,fetch_run_id,financial_run_id FROM company_disclosure`+where+` ORDER BY disclosure_day DESC,id DESC LIMIT ? OFFSET ?`, append(args, limit+1, offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []map[string]any{}
	more := false
	for rows.Next() {
		if len(items) == limit {
			more = true
			break
		}
		var x datasource.Disclosure
		var id, run int64
		var fin *int64
		var at string
		if err := rows.Scan(&id, &x.Code, &x.ID, &x.Day, &x.Title, &x.URL, &x.Kind, &x.Period, &at, &run, &fin); err != nil {
			return nil, err
		}
		if q.Get("cutoff") != "" {
			fin = nil
		} // Current processing status is not historical evidence.
		items = append(items, map[string]any{"id": id, "notice": x, "fetched_at": at, "fetch_run_id": run, "financial_run_id": fin})
	}
	return map[string]any{"items": items, "has_more": more, "cutoff": cutoff, "source": "cninfo", "date_precision": "day"}, rows.Err()
}

// Separate live lookup: no provider commentary enters frozen research automatically.
func (a *API) providerNotices(r *http.Request) (any, error) {
	q := r.URL.Query()
	code := q.Get("code")
	if !isResearchCode(code) {
		return nil, httpserver.BadRequest("请提供完整股票代码")
	}
	limit, err := parseQueryInt(q.Get("limit"), 20, 1, 100, "limit")
	if err != nil {
		return nil, err
	}
	cursor := q.Get("ctime")
	if cursor == "" {
		cursor = "0"
	}
	if len(cursor) > 100 {
		return nil, httpserver.BadRequest("游标过长")
	}
	client, err := datasource.NewHithinkClientFromStore(r.Context(), a.store)
	if err != nil {
		return nil, err
	}
	page, err := client.FetchNotices(r.Context(), code, cursor, limit)
	if err != nil {
		return nil, errors.New("扶摇公告列表不可用，未使用缓存替代")
	}
	seq := q.Get("seq")
	if seq == "" {
		return page, nil
	}
	for _, n := range page.Items {
		if n.Seq == seq {
			d, err := client.FetchNoticeDetail(r.Context(), seq)
			if err != nil || d.Title != n.Title {
				return nil, errors.New("扶摇公告详情不可用或标题不一致")
			}
			return map[string]any{"notice": n, "interpretation": d}, nil
		}
	}
	return nil, httpserver.BadRequest("仅能查当前股票和当前页内的 seq")
}

// Explicit bounded batches, not a scheduler. History uses a stock cursor, daily refresh only actual reports.
func (a *API) financialBatch(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	var b struct {
		Mode  string `json:"mode"`
		Date  string `json:"date"`
		After string `json:"after"`
		Limit int    `json:"limit"`
	}
	if err := httpserver.ReadJSON(r, &b); err != nil {
		return 0, nil, err
	}
	if b.Limit < 1 || b.Limit > 5 || (b.After != "" && !isResearchCode(b.After)) {
		return 0, nil, httpserver.BadRequest("limit 为1–5，after 为完整代码")
	}
	ctx := r.Context()
	var rows *sql.Rows
	var err error
	switch {
	case b.Mode == "initialize" && b.Date == "" && b.After == "":
		b.After, err = a.initCursor(r)
		if err != nil {
			return 0, nil, err
		}
		fallthrough
	case b.Mode == "history" && b.Date == "":
		rows, err = a.store.OLAP.DB.QueryContext(ctx, `SELECT DISTINCT code FROM market_instrument WHERE kind='stock' AND lifecycle_status='active' AND code>? ORDER BY code LIMIT ?`, b.After, b.Limit+1)
	case b.Mode == "daily" && validDisclosureDay(b.Date):
		var synced bool
		if err = a.store.OLTP.Reader.QueryRowContext(ctx, `SELECT coalesce((SELECT json_extract(scope,'$.status')='success' FROM market_fetch_run WHERE channel IN ('cninfo','cninfo_reports') AND json_extract(scope,'$.date')=? ORDER BY id DESC LIMIT 1),0)`, b.Date).Scan(&synced); err != nil {
			return 0, nil, err
		}
		if !synced {
			return 0, nil, httpserver.BadRequest("该日尚无完整披露目录")
		}
		rows, err = a.store.OLTP.Reader.QueryContext(ctx, `SELECT DISTINCT code FROM company_disclosure WHERE disclosure_day=? AND report_period<>'' AND financial_run_id IS NULL AND code>? ORDER BY code`, b.Date, b.After)
	default:
		return 0, nil, httpserver.BadRequest("指定 history 或 daily 和披露日期")
	}
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	codes := []string{}
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return 0, nil, err
		}
		codes = append(codes, code)
	}
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	rows.Close()
	deferred := []string{}
	if b.Mode == "daily" && len(codes) > 0 {
		active, err := a.store.OLAP.DB.QueryContext(ctx, `SELECT code FROM market_instrument WHERE kind='stock' AND lifecycle_status='active' AND code IN (SELECT unnest(?::VARCHAR[]))`, codes)
		if err != nil {
			return 0, nil, err
		}
		live := map[string]bool{}
		for active.Next() {
			var c string
			if err := active.Scan(&c); err != nil {
				active.Close()
				return 0, nil, err
			}
			live[c] = true
		}
		active.Close()
		if err := active.Err(); err != nil {
			return 0, nil, err
		}
		available := []string{}
		for _, c := range codes {
			if live[c] {
				available = append(available, c)
			} else {
				deferred = append(deferred, c)
			}
		}
		codes = available
	}
	more := len(codes) > b.Limit
	if more {
		codes = codes[:b.Limit]
	}
	if len(codes) == 0 {
		if len(deferred) > 0 {
			return 0, map[string]any{"status": "partial", "inactive_or_unknown": deferred, "has_more": false, "rows_written": 0}, nil
		}
		return 0, map[string]any{"status": "no_pending", "has_more": false, "rows_written": 0}, nil
	}
	ids := map[string]int64{}
	for _, code := range codes {
		var id int64
		if err := a.store.OLAP.DB.QueryRowContext(ctx, `SELECT id FROM market_instrument WHERE code=? AND kind='stock'`, code).Scan(&id); err != nil {
			return 0, nil, httpserver.BadRequest("本地目录缺少标的：" + code)
		}
		ids[code] = id
	}
	if b.Mode == "initialize" {
		result, err := executor.InitFinancialHistory(ctx, a.store, codes, ids)
		if err != nil {
			return 0, nil, err
		}
		result["has_more"] = more || result["next_after"] == nil
		return 0, result, nil
	}
	result, err := executor.SyncFinancialHistory(ctx, a.store, codes, ids)
	if err != nil {
		return 0, nil, err
	}
	result["has_more"] = more
	if len(deferred) > 0 {
		result["inactive_or_unknown"] = deferred
		if result["status"] == "success" {
			result["status"] = "partial"
		}
	}
	result["next_after"] = codes[len(codes)-1]
	if b.Mode == "daily" {
		pending, err := executor.MatchDisclosures(ctx, a.store, b.Date, codes, result)
		if err != nil {
			return 0, nil, err
		}
		result["pending"] = pending
		if len(pending) > 0 && result["status"] == "success" {
			result["status"] = "partial"
		}
	}
	return 0, result, nil
}

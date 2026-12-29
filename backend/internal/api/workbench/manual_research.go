package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/httpserver"
	"net/http"
	"strings"
	"time"
)

const manualJobCode = "workbench_manual_research"

func manualSubject(kind, subject string) bool {
	if subject == "" || len(subject) > 100 || strings.ContainsAny(subject, "/: \t\r\n") {
		return false
	}
	switch kind {
	case "events", "digest":
		return subject == "all"
	case "topic":
		return subject != "all"
	case "watch", "pool":
		id, e := parseID(subject)
		return subject == "all" || e == nil && id > 0
	}
	return false
}

// Only avoid a guaranteed empty run. Per-symbol eligibility and partial
// coverage are still evaluated by the executor against the frozen cutoff.
func (w *Workbench) manualCloseReady(ctx context.Context, kind, phase string, now time.Time) (bool, error) {
	if phase != "postclose" || (kind != "watch" && kind != "pool" && kind != "topic") {
		return true, nil
	}
	var ready bool
	err := w.store.OLAP.DB.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id
 WHERE i.kind='stock' AND b.freq='day' AND b.bar_date=?::DATE
 AND b.fetched_at BETWEEN ((b.bar_date+INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai') AND ?
 AND b.bar_time BETWEEN (b.bar_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai') AND ((b.bar_date+INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai')
 AND b.close>0 AND isfinite(b.close) AND (coalesce(b.adjustment,'none') IN ('','raw','none') OR b.close_raw=b.close))`, beijingDate(now), now).Scan(&ready)
	return ready, err
}

func (w *Workbench) manualStart(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	var b struct {
		Kind     string   `json:"kind"`
		Subject  string   `json:"subject"`
		Question string   `json:"question"`
		AgentIDs []string `json:"agent_ids"`
		Force    bool     `json:"force_refresh"`
	}
	if err := httpserver.ReadJSON(r, &b); err != nil {
		return 0, nil, err
	}
	if !manualSubject(b.Kind, b.Subject) || len([]rune(b.Question)) > 2000 || len(b.AgentIDs) > 6 || ((len(b.AgentIDs) > 0 || b.Question != "") && (b.Kind != "watch" || b.Subject == "all")) {
		return 0, nil, httpserver.BadRequest("研究范围或参数无效")
	}
	now := w.now().In(beijingLocation())
	day := beijingDate(now)
	phase := "postclose"
	if now.Hour()*60+now.Minute() < 570 {
		return 0, nil, httpserver.BadRequest("请在开盘后发起研究")
	}
	if now.Hour() < 15 {
		phase = "intraday"
	}
	var open bool
	if err := w.store.OLAP.DB.QueryRowContext(r.Context(), `SELECT is_open FROM market_trading_day WHERE trade_date=?::DATE`, day).Scan(&open); err != nil || !open {
		return 0, nil, httpserver.BadRequest("今日不是已确认的交易日")
	}
	if ready, err := w.manualCloseReady(r.Context(), b.Kind, phase, now); err != nil {
		return 0, nil, err
	} else if !ready {
		return 0, nil, httpserver.BadRequest("今日股票正式收盘行情尚未就绪，请等待日线入库后重新分析。")
	}
	params := map[string]any{"kind": b.Kind, "subject": b.Subject, "question": b.Question, "agent_ids": b.AgentIDs, "force_refresh": phase == "intraday" && b.Force, "target_date": day, "session_phase": phase, "scope_key": "manual:" + b.Kind + ":" + b.Subject}
	out, called, err := w.callTrigger(r.Context(), "manual.research", params)
	if err != nil {
		return 0, nil, err
	}
	if !called {
		return 0, nil, httpserver.BadRequest("研究执行器未配置")
	}
	value := triggerMap(out)
	if value == nil {
		return 0, nil, httpserver.BadRequest("未取得运行编号")
	}
	value["phase"] = phase
	return 202, value, nil
}
func (w *Workbench) manualList(ctx context.Context, id int64, scope string) ([]map[string]any, error) {
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT r.id,r.status,r.target_date,r.session_phase,r.scope_key,coalesce(r.evidence_anchor_at,''),coalesce(r.artifacts,'[]'),coalesce(r.data_gaps,'[]'),coalesce(r.log,'') FROM job_run r JOIN job_definition j ON j.id=r.job_id WHERE j.code=? AND ((?>0 AND r.id=?) OR (?=0 AND r.scope_key=?)) ORDER BY r.id DESC LIMIT 20`, manualJobCode, id, id, id, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []map[string]any{}
	for rows.Next() {
		var n int64
		var status, day, phase, key, at, raw, missing, msg string
		if err = rows.Scan(&n, &status, &day, &phase, &key, &at, &raw, &missing, &msg); err != nil {
			return nil, err
		}
		parts := strings.SplitN(key, ":", 3)
		if len(parts) != 3 || parts[0] != "manual" {
			continue
		}
		raw, err = w.resolveText(raw)
		if err != nil {
			return nil, err
		}
		var artifacts []struct {
			Kind, Domain, Subject string
			Results               []map[string]any `json:"results"`
		}
		if raw != "" && json.Unmarshal([]byte(raw), &artifacts) != nil {
			return nil, errors.New("研究报告不可读")
		}
		results := []map[string]any{}
		if len(artifacts) > 0 && artifacts[0].Results != nil {
			if artifacts[0].Kind != "manual_research" || artifacts[0].Domain != parts[1] || artifacts[0].Subject != parts[2] {
				return nil, errors.New("研究报告与原始范围不符")
			}
			results = artifacts[0].Results
		}
		gaps := []string{}
		if json.Unmarshal([]byte(missing), &gaps) != nil || gaps == nil {
			gaps = []string{}
		}
		if status == "failed" && len(gaps) == 0 && msg != "" {
			gaps = append(gaps, msg)
		}
		list = append(list, map[string]any{"run_id": strconvFormat(n), "status": status, "kind": parts[1], "subject": parts[2], "phase": phase, "day": day, "as_of": at, "results": results, "gaps": gaps})
	}
	return list, rows.Err()
}
func (w *Workbench) manualReports(_ http.ResponseWriter, r *http.Request) (any, error) {
	if raw := r.PathValue("id"); raw != "" {
		id, e := parseID(raw)
		if e != nil || id <= 0 {
			return nil, httpserver.BadRequest("运行编号无效")
		}
		list, e := w.manualList(r.Context(), id, "")
		if e != nil {
			return nil, e
		}
		if len(list) == 0 {
			return nil, httpserver.NotFound("未找到手动研究")
		}
		return list[0], nil
	}
	k, sub := r.URL.Query().Get("kind"), r.URL.Query().Get("subject")
	if !manualSubject(k, sub) {
		return nil, httpserver.BadRequest("研究范围无效")
	}
	return w.manualList(r.Context(), 0, "manual:"+k+":"+sub)
}
func (w *Workbench) manualPrices(_ http.ResponseWriter, r *http.Request) (any, error) {
	report, err := w.manualReports(nil, r)
	if err != nil {
		return nil, err
	}
	v := report.(map[string]any)
	now := w.now().In(beijingLocation())
	if (v["kind"] != "watch" && v["kind"] != "pool") || (v["status"] != "success" && v["status"] != "partial") {
		return nil, httpserver.BadRequest("仅已完成或部分完成的两池研究可核价")
	}
	if v["day"] != beijingDate(now) || v["phase"] != "intraday" || now.Hour()*60+now.Minute() < 570 || now.Hour() >= 15 {
		return nil, httpserver.BadRequest("仅当日盘中研究可重新核价")
	}
	codes := []string{}
	seen := map[string]bool{}
	for _, row := range v["results"].([]map[string]any) {
		if row["status"] != "success" {
			continue
		}
		c := asString(row["code"])
		if looksLikeStockCode(c) && !seen[c] {
			codes = append(codes, c)
			seen[c] = true
		}
	}
	items := []map[string]any{}
	for len(codes) > 0 {
		n := min(len(codes), 200)
		bars := w.recheckStocks(r.Context(), codes[:n], now)
		for _, c := range codes[:n] {
			b := bars[c]
			if b.Close > 0 && datasource.FreshStockRecheck(b.BarTime, w.now()) {
				items = append(items, map[string]any{"code": c, "price": b.Close, "as_of": b.BarTime})
			}
		}
		codes = codes[n:]
	}
	if len(items) == 0 {
		return nil, httpserver.BadRequest("无可核实的当期报价")
	}
	return map[string]any{"items": items}, nil
}

func (w *Workbench) recheckStocks(ctx context.Context, codes []string, now time.Time) map[string]datasource.BarRecord {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	client, err := datasource.NewHithinkClientFromStore(ctx, w.store)
	if err != nil {
		return nil
	}
	bars, err := client.FetchStockRecheck(ctx, codes, now)
	if err != nil {
		return nil
	}
	return bars
}

func (w *Workbench) manualRetry(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	v, err := w.manualReports(nil, r)
	if err != nil {
		return 0, nil, err
	}
	report := v.(map[string]any)
	if report["as_of"] == "" || report["status"] != "partial" && report["status"] != "failed" {
		return 0, nil, httpserver.BadRequest("仅支持有冻结输入的失败或部分成功研究")
	}
	out, called, err := w.callTrigger(r.Context(), "manual.retry", map[string]any{"run_id": report["run_id"]})
	if !called && err == nil {
		err = httpserver.BadRequest("未配置研究执行器")
	}
	return 202, out, err
}

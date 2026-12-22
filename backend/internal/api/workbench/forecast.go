package workbench

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"time"

	"hi-stock/backend/internal/httpserver"
)

// Read-only projection: original submissions and timestamps remain untouched.
func (w *Workbench) marketForecast(_ http.ResponseWriter, r *http.Request) (any, error) {
	id, err := parseID(r.PathValue("runId"))
	if err != nil || id <= 0 {
		return nil, httpserver.BadRequest("无效大盘运行号")
	}
	ctx := r.Context()
	run, err := w.loadRunByID(ctx, id, reviewDomains["market"])
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, httpserver.NotFound("未找到大盘运行")
	}
	result, err := w.readDomainResult(ctx, "market", id)
	if err != nil {
		return nil, err
	}
	freeze := asMap(asMap(result["recap_json"])["forecast_freeze"])
	indices := asSlice(result["indices_json"])
	if run.Code == "market_preopen_adjust" {
		for _, item := range run.Artifacts {
			a := asMap(item)
			if a["kind"] == "preopen" {
				freeze = asMap(a["forecast_freeze"])
				indices = asSlice(a["indices"])
				break
			}
		}
	}
	out := map[string]any{"run_id": id, "status": "no_frozen_forecast", "eligible": false}
	if freeze == nil {
		return out, nil
	}
	if freeze["rule"] != "index_close_v1" || asInt(freeze["run_id"]) != id {
		return nil, errors.New("不支持或不匹配的预测版本")
	}
	now := w.now()
	out["freeze"] = freeze
	out["evaluated_at"] = now
	date := asString(freeze["for_date"])
	day, e := time.ParseInLocation(time.DateOnly, date, beijingLocation())
	locked, e1 := time.Parse(time.RFC3339Nano, asString(freeze["locked_at"]))
	cut, e2 := time.Parse(time.RFC3339Nano, asString(freeze["cutoff_at"]))
	due := day.Add(15 * time.Hour)
	deadline := day.Add(9*time.Hour + 30*time.Minute)
	if freeze["kind"] == "intraday" {
		deadline = due
	}
	exclusion := ""
	switch {
	case e != nil || e1 != nil || e2 != nil || cut.IsZero() || cut.After(locked) || locked.After(now):
		exclusion = "invalid_time"
	case freeze["replay"] != false:
		exclusion = "replay"
	case !locked.Before(deadline) || !cut.Before(deadline):
		exclusion = "late"
	case !run.Formal || freeze["formal"] != true || run.TriggerKind != "cron" || run.AttemptCount != 1:
		exclusion = "nonformal"
	case run.Status != "success" && run.Status != "partial":
		exclusion = "unpublished"
	}
	out["eligible"] = exclusion == ""
	out["exclusion"] = exclusion
	out["due_at"] = due
	entries := []map[string]any{}
	counts := map[string]int{}
	byCode := map[string]map[string]any{}
	for _, v := range indices {
		m := asMap(v)
		byCode[asString(m["index_code"])] = m
	}
	for _, code := range []string{"000001.SH", "000300.SH", "399006.SZ", "000688.SH"} {
		m := byCode[code]
		p := asMap(m["close_forecast"])
		row := map[string]any{"code": code, "forecast": p, "facts_refs": m["facts_refs"], "evidence_refs": m["evidence_refs"], "summary": m["trend_summary"]}
		state := "pending"
		switch {
		case p == nil:
			state = "missing_forecast"
		case !validCloseForecast(p):
			state = "invalid_forecast"
		case exclusion != "":
			state = "excluded"
		case !now.Before(due):
			state, err = scoreClose(ctx, w.store.OLAP.DB, code, date, due, now, p, row)
			if err != nil {
				return nil, err
			}
		}
		counts[state]++
		row["status"] = state
		entries = append(entries, row)
	}
	out["indices"], out["counts"] = entries, counts
	switch {
	case exclusion != "":
		out["status"] = "excluded"
	case counts["scored"] == len(entries):
		out["status"] = "scored"
	case counts["pending"] == len(entries):
		out["status"] = "pending"
	default:
		out["status"] = "partial"
	}
	return out, nil
}

func validCloseForecast(p map[string]any) bool {
	low, point, high, up := asFloat(p["low_pct"]), asFloat(p["point_pct"]), asFloat(p["high_pct"]), asFloat(p["up_probability_pct"])
	return low != nil && point != nil && high != nil && up != nil && *low >= -100 && *low <= *point && *point <= *high && *high <= 100 && *up >= 0 && *up <= 100
}

func scoreClose(ctx context.Context, db *sql.DB, code, date string, due, now time.Time, p, row map[string]any) (string, error) {
	var closePrice, prev float64
	var fetched time.Time
	var source string
	err := db.QueryRowContext(ctx, `SELECT b.close,b.prev_close,b.fetched_at,b.channel FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id
 WHERE i.code=? AND i.kind='index' AND b.freq='day' AND b.bar_date=?::DATE AND b.bar_time BETWEEN (b.bar_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai') AND ?
 AND b.fetched_at BETWEEN ? AND ? AND coalesce(b.adjustment,'none') IN ('none','raw','') AND b.close>0 AND b.prev_close>0 AND isfinite(b.close) AND isfinite(b.prev_close) AND nullif(trim(b.channel),'') IS NOT NULL
 ORDER BY b.fetched_at,b.channel,b.bar_time LIMIT 1`, code, date, due, due, now).Scan(&closePrice, &prev, &fetched, &source)
	if errors.Is(err, sql.ErrNoRows) {
		return "missing_actual", nil
	}
	if err != nil {
		return "", err
	}
	actual := (closePrice - prev) / prev * 100
	event := 0.0
	if closePrice > prev {
		event = 1
	}
	low, point, high, up := *asFloat(p["low_pct"]), *asFloat(p["point_pct"]), *asFloat(p["high_pct"]), *asFloat(p["up_probability_pct"])/100
	outside := max(0, low-actual, actual-high)
	row["actual"] = map[string]any{"channel": source, "available_at": fetched, "close": closePrice, "prev_close": prev, "return_pct": actual}
	row["score"] = map[string]any{"absolute_error_pp": math.Abs(actual - point), "flat_error_pp": math.Abs(actual), "covered": outside == 0, "width_pp": high - low, "interval_score_80": high - low + 10*outside, "brier": (up - event) * (up - event), "baseline_brier": 0.25}
	return "scored", nil
}

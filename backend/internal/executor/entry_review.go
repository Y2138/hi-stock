package executor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"hi-stock/backend/internal/api/workbench"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

// Raw prices must be compared with the dated plan, not with today's adjusted series.
func entryPlanBar(ctx context.Context, s *storage.Store, code, board, day string, cutoff time.Time) (map[string]any, error) {
	var o, h, l, c, prev, amount, pct sql.NullFloat64
	err := s.OLAP.DB.QueryRowContext(ctx, `SELECT b.open_raw,b.high_raw,b.low_raw,b.close_raw,b.prev_close,b.turnover,
 (SELECT 100*(x.close/nullif(x.prev_close,0)-1) FROM market_bar x JOIN market_instrument j ON j.id=x.instrument_id
 WHERE j.code=? AND x.freq='day' AND x.bar_date=b.bar_date AND x.fetched_at<=? ORDER BY x.fetched_at DESC LIMIT 1)
 FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id
 WHERE i.kind='stock' AND i.code=? AND b.freq='day' AND b.bar_date=?::DATE AND b.fetched_at<=? AND b.volume>0
 ORDER BY b.fetched_at DESC LIMIT 1`, board, cutoff, code, day, cutoff).Scan(&o, &h, &l, &c, &prev, &amount, &pct)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !c.Valid || c.Float64 <= 0 {
		return nil, nil
	}
	bar := map[string]any{"date": day, "code": code, "close": c.Float64}
	for key, val := range map[string]sql.NullFloat64{"open": o, "high": h, "low": l, "prev_close": prev, "turnover": amount, "board_return_pct": pct} {
		if val.Valid {
			bar[key] = val.Float64
		}
	}
	return bar, nil
}

func runEntryReview(ctx context.Context, s *storage.Store, id int64, day string, now time.Time, raw string, snap map[string]any) (string, error) {
	req := manualRequest{Kind: "pool", Subject: "all", Day: day, Phase: "postclose", Cutoff: now}
	targets, err := manualPoolTargets(ctx, s, req)
	if err != nil {
		return "", err
	}
	if len(targets) == 0 {
		return "当前没有活跃关注来源", nil
	}
	renew := snap["renew"] == true
	var plans workbench.EntryPlanState
	if renew {
		plans, err = workbench.EntryPlansAt(ctx, s, now)
		if err != nil {
			return "", err
		}
		if plans.NextDay == "" {
			return "", errors.New("交易日历不足，无法确认下一开市日")
		}
		targets = slices.DeleteFunc(targets, func(t manualTarget) bool { return plans.Due[t.ID] == nil })
		if len(targets) == 0 {
			return "", errors.New("本轮没有待更新的观察计划")
		}
	}
	if ref, ok := snap["review_from"].(string); ok {
		var prior string
		if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT artifacts FROM job_run WHERE id=? AND job_id=(SELECT job_id FROM job_run WHERE id=?) AND scope_key='pool-review' AND status='partial' AND formal=0 AND target_date=?`, ref, id, day).Scan(&prior); err != nil {
			return "", errors.New("仅可补核当日未完成的存量复核")
		}
		var previous []map[string]any
		if err := sectorDecode(s, prior, &previous); err != nil {
			return "", err
		}
		wanted := map[string]bool{}
		for _, row := range previous {
			if row["kind"] == "entry_review" && row["decision"] == "verify" && (row["model_failed"] == true || row["reason"] == "模型未返回可核结论，不改动来源") {
				wanted[fmt.Sprint(row["entry_id"])] = true
			}
		}
		targets = slices.DeleteFunc(targets, func(t manualTarget) bool { return !wanted[t.ID] })
		if len(targets) == 0 {
			return "", errors.New("没有仍然活跃的模型失败来源")
		}
	}
	codes := []string{}
	for _, t := range targets {
		if !slices.Contains(codes, t.Code) {
			codes = append(codes, t.Code)
		}
	}
	stocks, cutoff, err := entryQuotes(ctx, s, day, "postclose", codes)
	if err != nil {
		return "", err
	}
	frozen := manualFrozen{Request: req, Targets: targets, Stocks: stocks, StockCutoff: &cutoff}
	manualFinance(ctx, s, &frozen)
	rows := make([]map[string]any, len(targets))
	byID := map[string]int{}
	groups := map[int64][]manualTarget{}
	var versions []int64
	for i, t := range targets {
		facts := t.Facts.(map[string]any)
		var name, label, ref, preset string
		err = s.OLTP.Reader.QueryRowContext(ctx, `SELECT coalesce(i.name,''),coalesce(p.preset_key,a.name,''),e.source_ref,coalesce(p.preset_key,'') FROM workbench_pool_entry e LEFT JOIN market_instrument i ON i.code=e.instrument_code LEFT JOIN agent a ON a.id=e.agent_id LEFT JOIN agent_preset p ON p.agent_id=a.id AND p.kind='subagent' WHERE e.id=? AND e.instrument_code=? AND e.updated_at=?`, t.ID, t.Code, facts["updated_at"]).Scan(&name, &label, &ref, &preset)
		if err != nil {
			return "", errors.New("来源已变化，需重新读取后复核")
		}
		facts["name"], facts["label"] = name, label
		facts["preset"] = preset
		st := stocks[t.Code]
		planDay := ""
		if plan, ok := facts["original_plan"].(sectorCandidate); ok {
			planDay = plan.Entry.Date
			facts["plan_day"] = planDay
			if _, e := time.Parse(time.DateOnly, planDay); e == nil && planDay <= day {
				bar, e := entryPlanBar(ctx, s, t.Code, plan.BoardCode, planDay, cutoff)
				if e != nil {
					return "", e
				}
				if bar == nil && planDay == day && st.Price > 0 {
					if f, ok := st.Facts.(manualStockFacts); ok && f.Price != nil {
						bar = map[string]any{"date": day, "code": t.Code, "close": st.Price, "open": f.Price.Open, "high": f.Price.High, "low": f.Price.Low, "prev_close": f.Price.PrevClose, "turnover": f.Price.Turnover}
					}
				}
				if bar != nil {
					if !slices.Contains(t.Tools, "board") {
						delete(bar, "board_return_pct")
					}
					facts["plan_bar"] = bar
				} else {
					targets[i].Gaps = append(targets[i].Gaps, "缺计划适用日日线，不能用最新收盘追认触发")
				}
			}
		}
		row := map[string]any{"kind": "entry_review", "entry_id": t.ID, "code": t.Code, "name": name, "label": label, "day": day, "plan_day": planDay, "source_ref": ref, "phase": "postclose", "gaps": targets[i].Gaps}
		if renew {
			row["plan_version"] = "style.v2"
			prior := plans.Due[t.ID]
			if prior["source_ref"] != ref || prior["code"] != t.Code {
				return "", errors.New("来源已变化，请重新复核")
			}
			facts["review_reason"], facts["review_next_check"] = prior["reason"], prior["next_check"]
			row["kind"], row["for_date"], row["run_id"] = "entry_plan", plans.NextDay, fmt.Sprint(id)
			row["review_id"], row["review_reason"], row["review_next_check"] = prior["run_id"], prior["reason"], prior["next_check"]
			row["reviewer_version"] = t.VersionID
		}
		if st.Price > 0 {
			row["price"], row["quote_at"] = st.Price, st.AsOf.In(marketTZ).Format(time.RFC3339Nano)
		}
		rows[i] = row
		byID[t.ID] = i
		if t.VersionID == 0 || t.ModelID == 0 || !slices.Contains(t.Tools, "market") || st.Price <= 0 {
			row["decision"], row["reason"] = "verify", "责任人权限或当日收盘行情待核"
			continue
		}
		if len(groups[t.VersionID]) == 0 {
			versions = append(versions, t.VersionID)
		}
		groups[t.VersionID] = append(groups[t.VersionID], targets[i])
	}
	snap["entry_check"] = frozen
	stored, err := valueJSON(s, snap)
	if err != nil {
		return "", err
	}
	payload, err := valueJSON(s, rows)
	if err != nil {
		return "", err
	}
	stamp := cutoff.Format(time.RFC3339Nano)
	res, err := s.OLTP.Exec(ctx, `UPDATE job_run SET run_snapshot=?,artifacts=?,status='running',evidence_anchor_at=?,evidence_cutoff_at=? WHERE id=? AND status IN ('running','acquiring') AND attempt_count=1 AND run_snapshot=? AND trigger_kind='manual'`, stored, payload, stamp, stamp, id, raw)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", errors.New("复核范围已变化")
	}
	var batches [][]manualTarget
	batchSize := 3
	if snap["review_from"] != nil || renew {
		batchSize = 1
	}
	for _, v := range versions {
		for b := range slices.Chunk(groups[v], batchSize) {
			batches = append(batches, b)
		}
	}
	// A single batch at a time leaves a model slot for interactive checks.
	for _, b := range batches {
		var results map[string]map[string]any
		if renew {
			t := b[0]
			result, e := entryRenewModel(ctx, s, id, day, plans.NextDay, cutoff, t, stocks[t.Code])
			if e == nil {
				results = map[string]map[string]any{t.ID: result}
			} else if ctx.Err() == nil {
				rows[byID[t.ID]]["gaps"] = append(t.Gaps, e.Error())
			}
		} else {
			results, _ = entryReassess(ctx, s, id, day, cutoff, b, stocks)
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		for _, t := range b {
			r := rows[byID[t.ID]]
			item := results[t.ID]
			if item == nil {
				r["model_failed"] = true
				r["decision"], r["reason"] = "verify", "模型未返回可核结论，不改动来源"
				continue
			}
			for _, key := range []string{"decision", "reason", "next_check", "gaps", "condition", "invalidation", "focus"} {
				if val, ok := item[key]; ok {
					r[key] = val
				}
			}
		}
		payload, err = valueJSON(s, rows)
		if err != nil {
			return "", err
		}
		res, err = s.OLTP.Exec(ctx, `UPDATE job_run SET artifacts=? WHERE id=? AND status='running' AND attempt_count=1`, payload, id)
		if err != nil {
			return "", err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return "", errors.New("复核已中止")
		}
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	counts := map[string]int{}
	for _, r := range rows {
		key, _ := r["decision"].(string)
		counts[key]++
	}
	summary := fmt.Sprintf("盘后存量复核：%d 股 %d 条来源；继续关注 %d，更新计划 %d，建议失效 %d，待核 %d。未修改关注池。", len(codes), len(rows), counts["keep"], counts["renew"], counts["retire"], counts["verify"])
	if renew {
		summary = fmt.Sprintf("%s 观察计划：%d 股 %d 条来源，已更新 %d，待核 %d。仅适用该交易日，不追认成交。", plans.NextDay, len(codes), len(rows), counts["ready"], counts["verify"])
	}
	if counts["verify"] > 0 {
		return summary, scheduler.PartialResult("部分来源仍需核实")
	}
	return summary, nil
}

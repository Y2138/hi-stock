package executor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

const entryFocusLimit = 5

func NewEntryCheckHandler(s *storage.Store) scheduler.JobHandler {
	return func(ctx context.Context, id int64, input map[string]any) (string, error) {
		var day, phase, raw, scope string
		err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT target_date,session_phase,run_snapshot,scope_key FROM job_run WHERE id=? AND job_id=(SELECT id FROM job_definition WHERE code=?) AND status IN ('running','acquiring') AND formal=0 AND side_effect_policy='none' AND attempt_count=1 AND COALESCE(evidence_replay_only,0)=0`, id, scheduler.EntryCheckJobCode).Scan(&day, &phase, &raw, &scope)
		if err != nil {
			return "", err
		}
		now := time.Now().In(marketTZ)
		if day != now.Format(time.DateOnly) || (phase != "intraday" && phase != "postclose") {
			return "", errors.New("仅可检查当日有效行情")
		}
		snap := map[string]any{}
		if err = sectorDecode(s, raw, &snap); err != nil || snap == nil || snap["entry_check"] != nil {
			return "", errors.New("买点检查快照无效或已冻结")
		}
		requested, _ := input["code"].(string)
		frozenCode, _ := snap["code"].(string)
		if requested != frozenCode {
			return "", errors.New("检查对象与本次受理范围不符")
		}
		if snap["renew"] == true {
			if input["renew"] != true || phase != "postclose" || scope != "pool-renew" || requested != "" || snap["trigger_kind"] != "manual" {
				return "", errors.New("观察计划仅支持手动盘后续研")
			}
			return runEntryReview(ctx, s, id, day, now, raw, snap)
		}
		if snap["review"] == true {
			expected := "pool-review"
			if ref, ok := snap["review_from"].(string); ok {
				expected += ":" + ref
			}
			if input["review"] != true || phase != "postclose" || scope != expected || requested != "" || snap["trigger_kind"] != "manual" {
				return "", errors.New("存量复核仅支持手动盘后全池检查")
			}
			return runEntryReview(ctx, s, id, day, now, raw, snap)
		}
		targets, err := entryTargets(ctx, s, day, now)
		if err != nil {
			return "", err
		}
		if requested != "" {
			t, ok := targets[requested]
			if !ok {
				return "", errors.New("该公司不在当前有效研究或关注池范围")
			}
			targets = map[string]manualTarget{requested: t}
		}
		if len(targets) == 0 {
			return "当前没有可检查的关注来源。", nil
		}
		codes := make([]string, 0, len(targets))
		for code := range targets {
			codes = append(codes, code)
		}
		slices.Sort(codes)
		stocks, cutoff, err := entryQuotes(ctx, s, day, phase, codes)
		if err != nil {
			return "", err
		}
		if cutoff.Before(now) || cutoff.In(marketTZ).Format(time.DateOnly) != day {
			return "", errors.New("本轮行情冻结时间异常")
		}
		results, focus := entryRows(targets, stocks, codes, day, phase, cutoff, requested)
		snap["entry_check"] = map[string]any{"sources_at": now, "cutoff_at": cutoff, "targets": targets, "stocks": stocks, "focus": focus}
		frozen, err := valueJSON(s, snap)
		if err != nil {
			return "", err
		}
		initial, err := valueJSON(s, results)
		if err != nil {
			return "", err
		}
		stamp := cutoff.Format(time.RFC3339Nano)
		res, err := s.OLTP.Exec(ctx, `UPDATE job_run SET status='running',run_snapshot=?,artifacts=?,evidence_scope_key=?,evidence_anchor_at=?,evidence_cutoff_at=? WHERE id=? AND attempt_count=1 AND status IN ('running','acquiring') AND run_snapshot=?`, frozen, initial, scope, stamp, stamp, id, raw)
		if err != nil {
			return "", err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return "", errors.New("检查已变更")
		}
		for i, code := range focus {
			row := results[i]
			t := targets[code]
			t.ID = code
			t.Code = code
			t.AsOf = stocks[code].AsOf
			// Keep every source visible in the report, but do not send stale or
			// pending-review theses to the model as an entry rationale.
			var usable []map[string]any
			for _, source := range row["sources"].([]map[string]any) {
				if source["eligible"] == true {
					usable = append(usable, source)
				}
			}
			t.Facts = map[string]any{"sources": usable}
			outcome, modelErr := entryModel(ctx, s, id, day, phase, cutoff, t, stocks[code])
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if modelErr != nil || outcome == nil {
				row["decision"] = "blocked"
				row["reason"] = "模型未完成有效确认，请稍后按股重试"
				if modelErr != nil && ctx.Err() == nil && !errors.Is(modelErr, context.DeadlineExceeded) {
					row["reason"] = modelErr.Error()
				}
			} else {
				for _, key := range []string{"decision", "score", "summary", "reason", "risk", "target", "target_basis", "stop", "rr", "reference_pressure", "reference_basis", "rr_note"} {
					if v, ok := outcome[key]; ok {
						row[key] = v
					}
				}
				if gaps, ok := outcome["gaps"].([]string); ok {
					row["gaps"] = append(row["gaps"].([]string), gaps...)
				}
			}
			row["finished_at"] = time.Now().In(marketTZ).Format(time.RFC3339Nano)
			payload, e := valueJSON(s, results)
			if e != nil {
				return "", e
			}
			res, e = s.OLTP.Exec(ctx, `UPDATE job_run SET artifacts=? WHERE id=? AND attempt_count=1 AND status='running'`, payload, id)
			if e != nil {
				return "", e
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return "", errors.New("检查已结束")
			}
		}
		return entryReport(results, phase)
	}
}

func entryRows(targets map[string]manualTarget, stocks map[string]manualStock, codes []string, day, phase string, cutoff time.Time, requested string) ([]map[string]any, []string) {
	rows := make(map[string]map[string]any, len(codes))
	valid := map[string]manualTarget{}
	for _, code := range codes {
		t, stock := targets[code], stocks[code]
		facts, _ := t.Facts.(map[string]any)
		sources, _ := facts["sources"].([]map[string]any)
		row := map[string]any{"kind": "entry_check", "day": day, "phase": phase, "code": code, "name": facts["name"], "source_count": len(sources), "sources": sources, "focused": false, "decision": "observe", "reason": "本轮仅观察行情，未调用模型", "gaps": append(slices.Clone(t.Gaps), stock.Gaps...)}
		rows[code] = row
		if stock.Code != code || stock.Price <= 0 || stock.AsOf.After(cutoff) || stock.AsOf.In(marketTZ).Format(time.DateOnly) != day || phase == "intraday" && !quoteFresh(stock.AsOf, cutoff, day) {
			row["decision"], row["reason"] = "blocked", "缺少对应时段的有效行情"
			continue
		}
		row["price"], row["quote_at"] = stock.Price, stock.AsOf.In(marketTZ).Format(time.RFC3339Nano)
		f, ok := stock.Facts.(manualStockFacts)
		if !ok || f.Price == nil || f.Volume == nil || *f.Volume <= 0 {
			row["decision"], row["reason"] = "blocked", "无有效成交量或报价依据，不能确认"
			continue
		}
		row["pct"] = f.Price.Return
		if f.Price.Name != "" && f.Price.Name != code {
			row["name"] = f.Price.Name
		}
		if facts["eligible"] != true || t.AgentID <= 0 || t.ModelID <= 0 || !slices.Contains(t.Tools, "market") {
			row["decision"], row["reason"] = "blocked", "来源需复核或缺少有效研究权限"
			continue
		}
		valid[code] = t
	}
	var focus []string
	if requested != "" {
		if _, ok := valid[requested]; ok {
			focus = []string{requested}
		}
	} else {
		focus = entryFocus(valid, stocks, entryFocusLimit)
	}
	out := make([]map[string]any, 0, len(rows))
	for _, code := range focus {
		row := rows[code]
		row["focused"] = true
		row["reason"] = "正在确认"
		out = append(out, row)
	}
	for _, code := range codes {
		if !slices.Contains(focus, code) {
			out = append(out, rows[code])
		}
	}
	return out, focus
}

func entryReport(rows []map[string]any, phase string) (string, error) {
	heading := "盘中买点检查"
	if phase == "postclose" {
		heading = "盘后观察，非当前买点"
	}
	var text strings.Builder
	fmt.Fprintf(&text, "# %s\n\n", heading)
	blocked, checked := 0, 0
	for _, r := range rows {
		if r["decision"] == "blocked" {
			blocked++
			continue
		}
		if r["focused"] == true {
			checked++
			fmt.Fprintf(&text, "- %v %v：%v\n", r["name"], r["code"], r["summary"])
		}
	}
	fmt.Fprintf(&text, "\n共 %d 家，模型确认 %d 家，仅观察 %d 家，受阻 %d 家。", len(rows), checked, len(rows)-checked-blocked, blocked)
	if blocked > 0 {
		return text.String(), scheduler.PartialResult("部分来源或行情无法确认，请查看逐股缺口")
	}
	return text.String(), nil
}

package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

// Resolve membership exactly as the planner does; never fall back after the split.
func valueMembers(ctx context.Context, s *storage.Store) (map[string]sectorIdentity, error) {
	members, err := scheduler.ValuePlanMembers(ctx, s)
	if err != nil {
		return nil, err
	}
	var enabled []string
	for _, m := range members {
		if m.Enabled {
			enabled = append(enabled, m.ID)
		}
	}
	ids, err := json.Marshal(enabled)
	if err != nil {
		return nil, err
	}
	rows, err := s.OLTP.Reader.QueryContext(ctx, `SELECT k.preset_key,a.id,v.id,v.version_no,COALESCE(v.model_id,0),COALESCE(v.tools,'[]'),COALESCE(p.content,'')
 FROM agent_preset k JOIN agent a ON a.id=k.agent_id AND a.status='enabled'
 JOIN agent_version v ON v.id=(SELECT id FROM agent_version WHERE agent_id=a.id ORDER BY version_no DESC,id DESC LIMIT 1)
 LEFT JOIN job_prompt_revision p ON p.id=v.prompt_revision_id
 WHERE k.kind='subagent' AND k.preset_key IN ('价值一-便宜与预期派','价值二-企业质量派','A股-价值派')
 AND CAST(a.id AS TEXT) IN (SELECT CAST(value AS TEXT) FROM json_each(?))`, string(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]sectorIdentity{}
	for rows.Next() {
		var key, tools string
		var b sectorIdentity
		if err = rows.Scan(&key, &b.Agent, &b.Version, &b.VersionNo, &b.Model, &tools, &b.Prompt); err != nil {
			return nil, err
		}
		if err = sectorDecode(s, tools, &b.Tools); err != nil {
			return nil, err
		}
		b.Prompt, err = s.Blobs.Resolve(b.Prompt)
		if err != nil {
			return nil, err
		}
		b.Branch = "agent:" + strconv.FormatInt(b.Agent, 10)
		out[key] = b
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("没有已启用并参与价值研究的流派")
	}
	return out, nil
}

func NewValueResearchHandler(s *storage.Store) scheduler.JobHandler {
	return func(ctx context.Context, id int64, _ map[string]any) (string, error) {
		r := sectorRun{ID: id, Scope: "global", Policy: "none", Trigger: "manual", Attempt: 1}
		var raw string
		err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT target_date,session_phase,COALESCE(run_snapshot,'{}'),trigger_kind,formal FROM job_run WHERE id=? AND job_id=(SELECT id FROM job_definition WHERE code=?) AND status IN ('running','acquiring') AND ((trigger_kind='manual' AND formal=0) OR (trigger_kind='cron' AND formal=1 AND session_phase='intraday' AND scheduled_for IS NOT NULL)) AND side_effect_policy='none' AND scope_key='global' AND attempt_count=1 AND COALESCE(evidence_replay_only,0)=0`, id, scheduler.ValueResearchJobCode).Scan(&r.Day, &r.Phase, &raw, &r.Trigger, &r.Formal)
		if err != nil || r.Day != time.Now().In(marketTZ).Format(time.DateOnly) {
			return "", errors.New("价值研究仅支持当日定时正式运行或手动非正式试跑")
		}
		snap := map[string]any{}
		if err = sectorDecode(s, raw, &snap); err != nil || snap == nil || snap["value_discovery"] != nil {
			return "", errors.New("价值研究快照无效或已冻结")
		}
		if r.Formal && (snap["value_planned"] != true || snap["trigger_kind"] != "cron" || snap["formal"] != true || snap["simulation"] == true || snap["shadow_product"] == true) {
			return "", scheduler.ErrValuePlanUnavailable
		}
		members, err := valueMembers(ctx, s)
		if err != nil {
			return "", err
		}
		if snap["value_planned"] == true {
			plan, err := scheduler.ValuePlanForRun(ctx, s, time.Now(), r.Formal)
			if err != nil {
				return "", err
			}
			if r.Formal && (!plan.Enabled || !plan.Independent) || !plan.CanRun || plan.Day != r.Day || len(plan.Presets) == 0 || marketJSONString(plan.Presets) != marketJSONString(snap["value_presets"]) {
				return "", scheduler.ErrValuePlanUnavailable
			}
			for k := range members {
				if !slices.Contains(plan.Presets, k) {
					delete(members, k)
				}
			}
			if len(members) != len(plan.Presets) {
				return "", scheduler.ErrValuePlanUnavailable
			}
		}
		keys := make([]string, 0, len(members))
		for k := range members {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		discovered := map[string]map[string]any{}
		results := make([]map[string]any, len(keys))
		for i, k := range keys {
			b := members[k]
			r.Agents = append(r.Agents, b)
			item := map[string]any{"kind": "value_branch", "preset": k, "agent_id": b.Agent, "agent_version_id": b.Version, "status": "running", "formal": r.Formal}
			results[i] = item
			if r.Formal && (!slices.Contains(b.Tools, "market") || !slices.Contains(b.Tools, "financial") || !slices.Contains(b.Tools, "valuation")) {
				item["status"], item["issue"] = "failed", "正式研究缺少行情、财务或估值权限，请检查当前版本"
				continue
			}
			d, e := valueDiscovery(ctx, s, r.Day, k)
			if e != nil {
				item["status"] = "failed"
				item["issue"] = "公司线索读取失败"
				continue
			}
			discovered[k] = d
			item["coverage"] = d["coverage"]
		}
		var quotes *intradayQuotes
		if r.Phase == "intraday" && len(discovered) > 0 {
			quotes, _ = loadIntradayQuotes(ctx, s, r.Day, false)
		}
		r.Cutoff = time.Now().In(marketTZ)
		r.Anchor = r.Cutoff
		if quotes != nil && !quotes.CapturedAt.After(r.Cutoff) && !quotes.AsOf.After(quotes.CapturedAt) && quoteFresh(quotes.AsOf, r.Cutoff, r.Day) {
			r.Anchor = quotes.AsOf
			for i, k := range keys {
				d := discovered[k]
				if !slices.Contains(members[k].Tools, "market") {
					continue
				}
				var latest time.Time
				count := 0
				companies, _ := d["companies"].([]map[string]any)
				for _, c := range companies {
					code, _ := c["code"].(string)
					bar, ok := quotes.Stocks[code]
					at, e := time.Parse(time.RFC3339Nano, bar.BarTime)
					if ok && e == nil && bar.BarDate == r.Day && dailyOHLC(bar) && !at.After(r.Anchor) && quoteFresh(at, r.Cutoff, r.Day) {
						c["quote_price"] = bar.Close
						c["quote_at"] = at.In(marketTZ).Format(time.RFC3339Nano)
						count++
						if at.After(latest) {
							latest = at
						}
					}
				}
				if count > 0 {
					results[i]["quote_count"] = count
					results[i]["quote_at"] = latest.In(marketTZ).Format(time.RFC3339Nano)
				}
			}
		}
		for _, item := range results {
			item["cutoff_at"] = r.Cutoff.Format(time.RFC3339Nano)
		}
		snap["value_discovery"], snap["agents"], snap["value_protocol"] = discovered, r.Agents, valueReceiptVersion
		frozen, err := valueJSON(s, snap)
		if err != nil {
			return "", err
		}
		initial, err := valueJSON(s, results)
		if err != nil {
			return "", err
		}
		res, err := s.OLTP.Exec(ctx, `UPDATE job_run SET status='running',run_snapshot=?,artifacts=?,pipeline_protocol=?,evidence_scope_key='global',evidence_anchor_at=?,evidence_cutoff_at=? WHERE id=? AND attempt_count=1 AND status IN ('running','acquiring') AND COALESCE(run_snapshot,'{}')=?`, frozen, initial, EvidenceProtocol, r.Anchor.Format(time.RFC3339Nano), r.Cutoff.Format(time.RFC3339Nano), id, raw)
		if err != nil {
			return "", err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return "", errors.New("价值研究已变更")
		}
		type finished struct {
			index int
			data  map[string]any
			err   error
		}
		done := make(chan finished, len(keys))
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		for i, k := range keys {
			if discovered[k] == nil {
				continue
			}
			go func() {
				f := finished{index: i}
				defer func() {
					if recover() != nil {
						f.err = errors.New("价值分支执行异常")
					}
					done <- f
				}()
				f.data, f.err = executeValueBranch(ctx, s, r, members[k], k, discovered[k])
			}()
		}
		var saveErr error
		for range discovered {
			f := <-done
			item := results[f.index]
			for key, val := range f.data {
				item[key] = val
			}
			findings, _ := item["conclusions"].([]map[string]any)
			companies, _ := discovered[keys[f.index]]["companies"].([]map[string]any)
			for _, finding := range findings {
				for _, company := range companies {
					if company["code"] == finding["code"] && company["quote_at"] != nil {
						finding["quote_at"] = company["quote_at"]
						break
					}
				}
			}
			item["finished_at"] = time.Now().In(marketTZ).Format(time.RFC3339Nano)
			if f.err != nil {
				item["status"] = "failed"
				if item["issue"] == nil {
					item["issue"] = "分支执行未完成，请查看运行时间线"
				}
			}
			if cov, ok := item["coverage"].(map[string]any); ok {
				cov["queried_count"], cov["verified_count"] = item["checked_count"], item["verified_count"]
			}
			if saveErr != nil {
				continue
			}
			var payload string
			payload, saveErr = valueJSON(s, results)
			if saveErr == nil {
				saveErr = s.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
					res, err := tx.ExecContext(ctx, `UPDATE job_run SET artifacts=? WHERE id=? AND status='running' AND attempt_count=1`, payload, id)
					if err != nil {
						return err
					}
					if n, _ := res.RowsAffected(); n != 1 {
						return errors.New("价值研究已终止")
					}
					if item["status"] != "completed" {
						return nil
					}
					return registerValueFilings(ctx, tx, id, members[keys[f.index]], findings, time.Now().UTC())
				})
			}
			if saveErr != nil {
				cancel()
			}
		}
		if saveErr != nil {
			return "", saveErr
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return valueReport(results)
	}
}

// Only explicit windows in a completed, authorized branch are tracked. The
// text of next_check and review_on never supply a predicted disclosure date.
func registerValueFilings(ctx context.Context, tx *sql.Tx, id int64, b sectorIdentity, findings []map[string]any, at time.Time) error {
	for _, f := range findings {
		w, _ := f["filing"].(*filingWindow)
		if w == nil {
			continue
		}
		if f["role"] != "watch" || !slices.Contains(b.Tools, "financial") {
			return errors.New("VALUE_FILING_NOT_AUTHORIZED")
		}
		code, _ := f["code"].(string)
		c, err := w.claim(code, at)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(c)
		if err != nil {
			return err
		}
		key := fmt.Sprintf("filing:%d:%d:%s:%s", id, b.Agent, code, c.ReportPeriod)
		_, err = tx.ExecContext(ctx, `INSERT INTO research_claim(claim_id,run_id,domain,for_date,published_at,body) VALUES(?,?,'disclosure_shadow',?,?,?)`, key, id, c.ForDate, at.Format(time.RFC3339Nano), string(raw))
		if err != nil {
			return err
		}
	}
	return nil
}

func valueJSON(s *storage.Store, v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	text, _, err := s.Blobs.MaybeOffload(string(raw), storage.DefaultOffloadThreshold)
	return text, err
}

func valueReport(items []map[string]any) (string, error) {
	var report strings.Builder
	mode := "非正式试跑"
	if len(items) > 0 && items[0]["formal"] == true {
		mode = "正式研究"
	}
	fmt.Fprintf(&report, "# 价值研究 · %s\n\n仅供研究，不自动入池，不代表当前买点。\n", mode)
	completed, blocked := 0, false
	for _, item := range items {
		fmt.Fprintf(&report, "\n## %s\n\n", item["preset"])
		if item["status"] != "completed" {
			fmt.Fprintln(&report, item["issue"])
			continue
		}
		completed++
		counts, _ := item["counts"].(map[string]int)
		blocked = blocked || counts["blocked"] > 0
		fmt.Fprintf(&report, "发现机会 %d · 待验证 %d · 暂无机会 %d · 研究受阻 %d\n\n%s\n", counts["opportunity"], counts["pending"], counts["no_opportunity"], counts["blocked"], item["summary"])
	}
	if completed == 0 {
		return report.String(), errors.New("价值研究分支均未完成")
	}
	if completed < len(items) || blocked {
		return report.String(), scheduler.PartialResult("部分分支未完成或有公司研究受阻")
	}
	return report.String(), nil
}

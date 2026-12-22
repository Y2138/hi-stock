package executor

import (
	"context"
	"errors"
	"hi-stock/backend/internal/storage"
	"slices"
	"strings"
	"time"
)

type manualTopicResult struct {
	Code       string    `json:"code"`
	Name       string    `json:"name"`
	RunID      int64     `json:"run_id"`
	Source     string    `json:"source"`
	FinishedAt time.Time `json:"finished_at"`
	AsOf       time.Time `json:"as_of,omitzero"`
	Summary    string    `json:"summary"`
}

func manualTopicDigest(ctx context.Context, s *storage.Store, r manualRequest) ([]manualTarget, error) {
	t, err := manualTopicAgent(ctx, s, TopicDailyDigestJobCode)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(t.Tools, "get_daily_topic_results") {
		return nil, errors.New("未授权汇总主题结论")
	}
	t.ID, t.Label = "digest", "主题综合汇总"
	t.Instruction = "按同日同阶段已有研究归纳跨主题强弱、产业到 A 股传导和关注条件。注明原运行和时点；未完成、过时和无结论分别写明，不推测缺失主题，不把历史价格作为当前价。只返回手动研究文本，不投递邮件或写正式日报。"
	rows, err := s.OLTP.Reader.QueryContext(ctx, `SELECT code,name,job_code FROM research_topic WHERE enabled=1 ORDER BY sort_order,code`)
	if err != nil {
		return nil, err
	}
	type topic struct{ code, name, job string }
	var roster []topic
	for rows.Next() {
		var a topic
		if err = rows.Scan(&a.code, &a.name, &a.job); err != nil {
			rows.Close()
			return nil, err
		}
		roster = append(roster, a)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	results := []manualTopicResult{}
	for _, a := range roster {
		out, gaps, e := manualTopicLatest(ctx, s, r, a.code, a.job)
		if e != nil {
			return nil, e
		}
		for _, g := range gaps {
			t.Gaps = append(t.Gaps, a.name+"："+g)
		}
		if out.RunID == 0 {
			t.Gaps = append(t.Gaps, a.name+"：无同日同阶段成功结论")
			continue
		}
		out.Code, out.Name = a.code, a.name
		if out.AsOf.After(t.AsOf) {
			t.AsOf = out.AsOf
		}
		results = append(results, out)
	}
	if len(results) == 0 {
		return nil, errors.New("无同日同阶段成功主题结论，请先执行主题研究：" + strings.Join(t.Gaps, "；"))
	}
	t.Facts = results
	return []manualTarget{t}, nil
}

func manualTopicLatest(ctx context.Context, s *storage.Store, r manualRequest, code, job string) (manualTopicResult, []string, error) {
	var out manualTopicResult
	var gaps []string
	rows, err := s.OLTP.Reader.QueryContext(ctx, `SELECT j.id,d.code,j.status,coalesce(j.finished_at,''),coalesce(j.artifacts,'[]'),coalesce(j.evidence_anchor_at,'') FROM job_run j JOIN job_definition d ON d.id=j.job_id WHERE j.target_date=? AND coalesce(j.evidence_replay_only,0)=0 AND ((d.code='workbench_manual_research' AND j.session_phase=? AND j.scope_key=?) OR (d.code=? AND ?='postclose' AND coalesce(j.session_phase,'postclose')='postclose' AND j.formal=1)) AND julianday(coalesce(j.started_at,j.created_at))<=julianday(?) ORDER BY julianday(coalesce(j.finished_at,j.started_at,j.created_at)) DESC,j.id DESC`, r.Day, r.Phase, "manual:topic:"+code, job, r.Phase, r.Cutoff.Format(time.RFC3339Nano))
	if err != nil {
		return out, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var task, status, finished, raw, anchor string
		if err = rows.Scan(&id, &task, &status, &finished, &raw, &anchor); err != nil {
			return out, nil, err
		}
		at, e := time.Parse(time.RFC3339Nano, finished)
		if status != "success" || e != nil || at.After(r.Cutoff) {
			if len(gaps) == 0 {
				gaps = append(gaps, "存在未成功或尚未完成的版本")
			}
			continue
		}
		var texts []string
		asOf, _ := time.Parse(time.RFC3339Nano, anchor)
		if task == job {
			var text string
			err = s.OLTP.Reader.QueryRowContext(ctx, `SELECT coalesce(group_concat(symbol_code||' '||verdict||' '||coalesce(recommend_score,'')||' '||summary_md,char(10)),'') FROM research_daily_verdict WHERE topic_code=? AND run_id=? AND trade_date=? AND julianday(created_at)<=julianday(?)`, code, id, r.Day, finished).Scan(&text)
			if err != nil {
				return out, nil, err
			}
			if text != "" {
				texts = append(texts, text)
			}
			day, _ := time.ParseInLocation(time.DateOnly, r.Day, marketTZ)
			asOf = day.Add(15 * time.Hour)
		} else {
			var parts []struct {
				Kind, Domain, Subject string
				Results               []struct {
					Label, Text, Status string
					AsOf                time.Time `json:"as_of"`
				}
			}
			if err = sectorDecode(s, raw, &parts); err != nil {
				gaps = append(gaps, "手动研究产物不可读")
				continue
			}
			for _, p := range parts {
				if p.Kind != "manual_research" || p.Domain != "topic" || p.Subject != code {
					continue
				}
				for _, v := range p.Results {
					if v.Status == "success" && strings.TrimSpace(v.Text) != "" {
						texts = append(texts, v.Label+"："+v.Text)
						if v.AsOf.After(asOf) {
							asOf = v.AsOf
						}
					}
				}
			}
		}
		if len(texts) == 0 || asOf.After(at) || asOf.In(marketTZ).Format(time.DateOnly) != r.Day {
			continue
		}
		// A matching phase label alone is not evidence of a closing price.
		local := asOf.In(marketTZ)
		if r.Phase == "postclose" && (local.Hour() != 15 || local.Minute() != 0 || local.Second() != 0 || local.Nanosecond() != 0) {
			continue
		}
		if r.Phase == "intraday" && !quoteFresh(asOf, asOf, r.Day) {
			continue
		}
		out = manualTopicResult{RunID: id, Source: task, FinishedAt: at, AsOf: asOf, Summary: newsShort(strings.Join(texts, "\n"), 3000)}
		if r.Phase == "intraday" && !quoteFresh(asOf, r.Cutoff, r.Day) {
			gaps = append(gaps, "原行情非新鲜报价，仅作阶段对照")
		}
		return out, gaps, nil
	}
	return out, gaps, rows.Err()
}

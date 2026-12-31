package executor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

const industryTime = "2006-01-02T15:04:05.000000000Z"

type industryReading struct {
	datasource.IndustryPoint
	Source    string `json:"source"`
	URL       string `json:"source_url"`
	Published string `json:"published_on"`
	Fetched   string `json:"fetched_at"`
	RunID     int64  `json:"run_id"`
	Stale     bool   `json:"stale"`
}

func NewIndustryHandler(s *storage.Store) scheduler.JobHandler {
	return func(ctx context.Context, id int64, input map[string]any) (string, error) {
		today := time.Now().In(marketTZ).Format(time.DateOnly)
		if input["simulation"] == true || input["target_date"] != today {
			return "", errors.New("产业采集仅支持当日实际运行，历史数据按发布日回看")
		}
		configs, err := LoadCyclicalTopicConfigs(ctx, s, "")
		if err != nil {
			return "", err
		}
		active := map[string]string{}
		wind := map[string]bool{}
		for _, cfg := range configs {
			active[cfg.Code] = cfg.Name
			if cfg.Code == "wind" {
				for _, symbol := range cfg.Symbols {
					wind[symbol.Code] = true
				}
			}
		}
		if len(active) == 0 {
			return "", errors.New("没有启用的周期行业")
		}
		batch := datasource.FetchIndustry(ctx, active, wind, today)
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return saveIndustry(ctx, s, id, batch, active)
	}
}

func saveIndustry(ctx context.Context, s *storage.Store, id int64, batch datasource.IndustryBatch, active map[string]string) (string, error) {
	refs := make([]string, len(batch.Documents))
	coverage := map[string]int{}
	for i, d := range batch.Documents {
		for _, p := range d.Points {
			if active[p.Topic] == "" {
				continue
			}
			coverage[p.Topic]++
			if refs[i] == "" {
				ref, _, err := s.Blobs.Put(d.Body)
				if err != nil {
					return "", err
				}
				refs[i] = ref
			}
		}
	}
	gaps := batch.Gaps
	for code, name := range active {
		if coverage[code] == 0 {
			gaps = append(gaps, name+"：本次未取得产业数据")
		}
	}
	slices.Sort(gaps)
	gaps = slices.Compact(gaps)
	inserted := int64(0)
	err := s.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		stamp := time.Now().UTC().Format(industryTime)
		// Compare with the latest revision only, so a correction back to an
		// earlier value is still a new observation with its own evidence time.
		stmt, err := tx.PrepareContext(ctx, `
   INSERT INTO industry_observation(topic_code,indicator,period_end,period_label,value,unit,source,source_url,
                                      published_on,fetched_at,content_ref,run_id,change_label,change_pct)
   SELECT ?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12,?13,?14
   WHERE NOT EXISTS(
     SELECT 1 FROM (
       SELECT * FROM industry_observation WHERE topic_code=?1 AND indicator=?2 AND period_end=?3 AND source=?7
       ORDER BY id DESC LIMIT 1
     ) WHERE value=?5 AND unit=?6 AND source_url=?8 AND published_on=?9 AND change_label=?13 AND change_pct IS ?14
   )`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i, d := range batch.Documents {
			for _, p := range d.Points {
				if active[p.Topic] == "" {
					continue
				}
				result, err := stmt.ExecContext(ctx, p.Topic, p.Indicator, p.PeriodEnd, p.Period, p.Value, p.Unit, d.Source, d.URL, d.Published, stamp, refs[i], id, p.ChangeLabel, p.ChangePct)
				if err != nil {
					return err
				}
				n, err := result.RowsAffected()
				if err != nil {
					return err
				}
				inserted += n
			}
		}
		artifact := map[string]any{"kind": "industry", "topic_counts": coverage, "rows_written": inserted}
		_, err = tx.ExecContext(ctx, `UPDATE data_job_run SET data_gaps=?,artifacts=? WHERE id=? AND job_code=?`, marketJSONString(gaps), marketJSONString([]any{artifact}), id, IndustryJobCode)
		return err
	})
	if err != nil {
		return "", err
	}
	summary := fmt.Sprintf("产业数据覆盖 %d/%d 个行业，新增 %d 条观测，%d 项缺口", len(coverage), len(active), inserted, len(gaps))
	if len(coverage) == 0 {
		return summary, errors.New(summary)
	}
	if len(gaps) > 0 {
		return summary, scheduler.PartialResult(summary)
	}
	return summary, nil
}

// Both the publication date and local availability constrain a replay.
// Revisions are collapsed before choosing the most recent two distinct periods.
func industryReadings(ctx context.Context, s *storage.Store, cfg CyclicalTopicConfig, day string, cutoff time.Time) ([]industryReading, []string, error) {
	out := []industryReading{}
	var gaps []string
	rows, err := s.OLTP.Reader.QueryContext(ctx, `
 WITH versions AS (
  SELECT *,row_number() OVER(PARTITION BY indicator,source,period_end ORDER BY published_on DESC,id DESC) AS rev
  FROM industry_observation WHERE topic_code=? AND period_end<=? AND published_on<=? AND fetched_at<=?
 ), periods AS (
  SELECT *,row_number() OVER w AS rank,lead(value) OVER w AS prior,lead(period_end) OVER w AS prior_end
  FROM versions WHERE rev=1
  WINDOW w AS (PARTITION BY indicator,source,unit ORDER BY period_end DESC)
 )
 SELECT indicator,period_end,period_label,value,unit,source,source_url,published_on,fetched_at,run_id,
        change_label,change_pct,prior,prior_end FROM periods WHERE rank=1
 ORDER BY published_on DESC,id`, cfg.Code, day, day, cutoff.UTC().Format(industryTime))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r industryReading
		var prior *float64
		var priorEnd *string
		if err := rows.Scan(&r.Indicator, &r.PeriodEnd, &r.Period, &r.Value, &r.Unit, &r.Source, &r.URL, &r.Published, &r.Fetched, &r.RunID,
			&r.ChangeLabel, &r.ChangePct, &prior, &priorEnd); err != nil {
			return nil, nil, err
		}
		expiry := 45
		switch r.Source {
		case "风电头条周报":
			expiry = 14
			if prior != nil && *prior > 0 && priorEnd != nil {
				prev, _ := time.Parse(time.DateOnly, *priorEnd)
				if prev.AddDate(0, 0, 7).Format(time.DateOnly) == r.PeriodEnd {
					pct := math.Round((r.Value / *prior - 1)*10000) / 100
					r.ChangeLabel, r.ChangePct = "较上周", &pct
				}
			}
		case "中国黄金协会":
			expiry = 150
		case "上海航运交易所", "上海航运交易研究所（筹）", "上海期货交易所":
			expiry = 14
		case "国家统计局":
			if strings.HasSuffix(r.Period, "旬") {
				expiry = 21
			} else if cfg.Code == "livestock" {
				expiry = 135
			}
		case "东方财富数据中心":
			expiry = 14
		default:
			if strings.HasSuffix(r.Source, "定期报告") {
				if !slices.ContainsFunc(cfg.Symbols, func(sym CyclicalSymbolConfig) bool { return sym.Name+"定期报告" == r.Source }) {
					continue
				}
				expiry = 210
			} else if strings.Contains(r.Indicator, "新增并网") {
				expiry = 135
			}
		}
		published, _ := time.Parse(time.DateOnly, r.Published)
		r.Stale = published.AddDate(0, 0, expiry).Format(time.DateOnly) < day
		if r.Stale {
			gaps = append(gaps, "产业数据过期："+r.Indicator+"（"+r.Period+"）")
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(out) == 0 {
		gaps = append(gaps, "产业数据缺失：截至该日没有可核验的已发布指标")
	}
	return out, gaps, nil
}

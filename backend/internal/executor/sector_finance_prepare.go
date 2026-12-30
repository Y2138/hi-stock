package executor

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

const sectorFinanceLimit = 16

// The host chooses the bounded refresh universe BEFORE any model call. A
// candidate outside it may still use local data, never trigger a late fetch.
func (run *sectorRun) prepareSectorFinance(ctx context.Context, store *storage.Store) {
	if run.Phase != "postclose" || !run.discoveryAllowed() || run.Day != time.Now().In(marketTZ).Format(time.DateOnly) {
		return
	}
	var financial, valuation bool
	for _, b := range run.Agents {
		if slices.Contains(b.Tools, "board") && slices.Contains(b.Tools, sectorSubmit) {
			financial = financial || slices.Contains(b.Tools, "financial")
			valuation = valuation || slices.Contains(b.Tools, "valuation")
		}
	}
	if !financial && !valuation {
		return
	}
	// The previous complete formal shortlist includes rank=0 initial picks.
	rows, err := store.OLTP.Reader.QueryContext(ctx, `WITH prior AS (
	 SELECT r.id FROM job_run r JOIN job_definition d ON d.id=r.job_id
	 WHERE d.code=? AND r.formal=1 AND r.status='success' AND r.session_phase='postclose'
	 AND r.target_date BETWEEN date(?,'-7 days') AND ? AND r.id<?
	 ORDER BY r.target_date DESC,r.id DESC LIMIT 1)
	 SELECT json_extract(i.value,'$.code') FROM task_submission s JOIN prior p ON s.run_id=p.id,
	 json_each(s.content,'$.items') i WHERE s.stage='sector_shortlist' AND s.task_code=?
	 ORDER BY json_extract(i.value,'$.rank')>0 DESC, s.id, i.key`, sectorTask, run.Day, run.Day, run.ID, sectorTask)
	var prior []string
	if err == nil {
		for rows.Next() {
			var code string
			if err = rows.Scan(&code); err != nil {
				break
			}
			prior = append(prior, code)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
	}
	if err != nil {
		run.Gaps = append(run.Gaps, "上次板块名单读取不完整，仅按可核名单与当日信号准备财报估值")
	}
	var targets []ResearchDataTarget
	for _, code := range sectorFinanceCodes(run.Daily.Stocks, prior) {
		targets = append(targets, ResearchDataTarget{Code: code, Financial: financial, FinancialHistory: financial, Valuation: valuation})
	}
	if len(targets) == 0 {
		return
	}
	// EnsureResearchData serializes vendor calls and rechecks availability.
	// Bound the preparation window independently of the model turn budget.
	bounded, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if gaps := EnsureResearchData(bounded, store, run.Day, targets); len(gaps) > 0 {
		run.Gaps = append(run.Gaps, "候选财报或估值预采不完整，逐股以冻结时可核记录为准："+gaps[0].Reason)
	}
	// Keep the original market anchor. Bind a single cutoff after acquisition,
	// before publishing the snapshot; subsequent reads and retries cannot move it.
	run.Cutoff = minMarketTime(time.Now(), run.Anchor.Add(9*time.Hour-time.Nanosecond))
	run.Daily.Context.Cutoff = run.Cutoff
	run.Daily.Context.FrozenAt = time.Now()
}

func sectorFinanceCodes(stocks map[string]sectorStock, prior []string) []string {
	var out, limits, trends []string
	add := func(code string) {
		if len(out) < sectorFinanceLimit && stocks[code].Price > 0 && manualShareCode.MatchString(code) && !slices.Contains(out, code) {
			out = append(out, code)
		}
	}
	for _, c := range prior {
		add(c)
	}
	for code, s := range stocks {
		if s.Streak > 0 {
			limits = append(limits, code)
		}
		if s.radarRank() > 0 {
			trends = append(trends, code)
		}
	}
	slices.SortFunc(limits, func(a, b string) int {
		return cmp.Or(cmp.Compare(stocks[b].Streak, stocks[a].Streak), cmp.Compare(a, b))
	})
	slices.SortFunc(trends, func(a, b string) int {
		return cmp.Or(cmp.Compare(stocks[b].radarRank(), stocks[a].radarRank()), cmp.Compare(a, b))
	})
	for i := 0; i < max(len(limits), len(trends)) && len(out) < sectorFinanceLimit; i++ {
		if i < len(limits) {
			add(limits[i])
		}
		if i < len(trends) {
			add(trends[i])
		}
	}
	return out
}

// Only fill missing or unverified periods. A bare three-statement response
// must never obscure an existing verified version with richer disclosure data.
func storeSectorHistory(ctx context.Context, db *sql.DB, id int64, day string, quotes []datasource.FundamentalQuote, clock func() time.Time) bool {
	covered := false
	for _, q := range quotes {
		if q.AsOfDate > day || q.ReportPeriod == "" || q.ReportPeriod > q.AsOfDate || (q.Revenue == nil && q.NetProfit == nil && q.OperatingCashflow == nil) {
			continue
		}
		var known bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM fundamental_snapshot WHERE instrument_id=? AND report_period=?::DATE AND source='hithink' AND as_of_date>=?::DATE AND json_extract_string(try_cast(raw_summary AS JSON),'disclosure_date_basis')='reported' AND (epoch_ms(try_cast(json_extract_string(try_cast(raw_summary AS JSON),'report_date_ms') AS BIGINT))+INTERVAL 8 HOUR)::DATE=as_of_date)`, id, q.ReportPeriod, q.AsOfDate).Scan(&known); err != nil {
			return false
		}
		if !known {
			if _, err := appendFinancialVersion(ctx, db, id, &q, clock()); err != nil {
				return false
			}
		}
		covered = true
	}
	return covered
}

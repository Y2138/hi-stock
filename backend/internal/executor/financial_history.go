package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

// Manual, bounded history import. Never edits an earlier snapshot or updates the stock pool.
func SyncFinancialHistory(ctx context.Context, s *storage.Store, codes []string, ids map[string]int64) (map[string]any, error) {
	return syncHistory(ctx, s, codes, ids, false)
}

func InitFinancialHistory(ctx context.Context, s *storage.Store, codes []string, ids map[string]int64) (map[string]any, error) {
	return syncHistory(ctx, s, codes, ids, true)
}

func syncHistory(ctx context.Context, s *storage.Store, codes []string, ids map[string]int64, bootstrap bool) (map[string]any, error) {
	start := time.Now()
	client, err := datasource.NewHithinkClientFromStore(ctx, s)
	if err != nil {
		return nil, err
	}
	gaps := []valueGap{}
	written, unchanged := 0, 0
	err = datasource.WithMarketMutationLock([]datasource.MarketWriteDomain{datasource.WriteDomainSpecial}, func() error {
		for _, code := range codes {
			quotes, missing, err := client.FetchFundamentalHistory(ctx, code, 16)
			if err != nil || len(quotes) == 0 {
				gaps = append(gaps, valueGap{code, "fundamental", "三表请求失败或无共同报告期"})
				if dailyVendorStop(err) {
					gaps = append(gaps, valueGap{"*", "provider", "限流或授权异常，已停止后续请求"})
					break
				}
				continue
			}
			supplementGaps := datasource.SupplementFinancialHistory(ctx, code, quotes)
			missing = append(missing, supplementGaps...)
			for _, g := range missing {
				gaps = append(gaps, valueGap{code, g.ReportPeriod, g.Reason})
			}
			for i := range quotes {
				q := &quotes[i]
				// Never shadow a richer verified snapshot with a failed supplement.
				incomplete := false
				for _, g := range supplementGaps {
					if g.ReportPeriod == "" || g.ReportPeriod == q.ReportPeriod {
						incomplete = true
						break
					}
				}
				if incomplete {
					continue
				}
				now := time.Now()
				if q.AsOfDate > now.In(marketTZ).Format(time.DateOnly) || q.Revenue == nil || q.NetProfit == nil || q.OperatingCashflow == nil {
					gaps = append(gaps, valueGap{code, q.ReportPeriod, "未来报告或三表核心字段缺失"})
					continue
				}
				added, err := appendFinancialVersion(ctx, s.OLAP.DB, ids[code], q, now)
				if err != nil {
					return err
				}
				if added {
					written++
				} else {
					unchanged++
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	summary := map[string]any{"pipeline": "financial_history", "codes": codes, "rows_written": written, "unchanged": unchanged, "status": "success"}
	if len(gaps) > 0 {
		summary["status"] = "partial"
	}
	if written+unchanged == 0 {
		summary["status"] = "failed"
	}
	if bootstrap {
		summary["pipeline"] = "financial_init"
		blocked := false
		for _, gap := range gaps {
			if gap.Domain == "provider" || gap.Domain == "fundamental" || gap.Domain == "" {
				blocked = true
			}
		}
		if !blocked && written+unchanged > 0 {
			summary["next_after"] = codes[len(codes)-1]
		}
	}
	scope, _ := json.Marshal(summary)
	gapJSON, _ := json.Marshal(gaps)
	var id int64
	err = s.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `INSERT INTO market_fetch_run(channel,scope,rows_written,gaps,started_at,finished_at) VALUES ('hithink+eastmoney',?,?,?,?,?) RETURNING id`, string(scope), written, string(gapJSON), start.UTC().Format(time.RFC3339Nano), time.Now().UTC().Format(time.RFC3339Nano)).Scan(&id)
	})
	summary["fetch_run_id"] = id
	summary["gaps"] = gaps
	return summary, err
}

func appendFinancialVersion(ctx context.Context, db *sql.DB, id int64, q *datasource.FundamentalQuote, now time.Time) (bool, error) {
	var same bool
	err := db.QueryRowContext(ctx, `SELECT as_of_date>?::DATE OR (as_of_date=?::DATE AND raw_summary IS NOT DISTINCT FROM ? AND revenue IS NOT DISTINCT FROM ? AND net_profit IS NOT DISTINCT FROM ? AND operating_cashflow IS NOT DISTINCT FROM ? AND roe IS NOT DISTINCT FROM ? AND gross_margin IS NOT DISTINCT FROM ? AND debt_ratio IS NOT DISTINCT FROM ?)
 FROM fundamental_snapshot WHERE instrument_id=? AND report_period=?::DATE AND source='hithink' ORDER BY as_of_date DESC,created_at DESC,id DESC LIMIT 1`, q.AsOfDate, q.AsOfDate, q.RawSummary, q.Revenue, q.NetProfit, q.OperatingCashflow, q.ROE, q.GrossMargin, q.DebtRatio, id, q.ReportPeriod).Scan(&same)
	if err != nil && err != sql.ErrNoRows {
		return false, err
	}
	if same {
		return false, nil
	}
	err = storeValueFundamental(ctx, db, id, q, now.UTC().Format(time.RFC3339Nano))
	return err == nil, err
}

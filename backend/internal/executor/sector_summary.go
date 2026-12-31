package executor

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

type sectorObservation struct {
	change     float64
	turnover   *float64
	at         string
	dailyRange string
}

type sectorMarketContext struct {
	RunID   int64  `json:"market_context_run_id,omitempty"`
	Summary string `json:"summary"`
}

// Only the same phase supplies the publication link. Earlier forecasts are
// comparisons, never a substitute for an unavailable intraday judgement.
func (run *sectorRun) freezeSectorMarket(ctx context.Context, store *storage.Store) error {
	day := run.Day
	var err error
	if run.Phase == "intraday" {
		day, err = marketAdjacentDay(ctx, store.OLAP.DB, run.Day, run.Cutoff, false)
		if err != nil {
			return err
		}
	}
	base, err := readFormalPrior(ctx, store, "postclose", day, run.ForDate, run.Cutoff)
	if err != nil {
		return err
	}
	run.Market = &sectorMarketContext{RunID: base.RunID}
	priors := []marketPrior{base}
	if base.RunID == 0 {
		run.Gaps = append(run.Gaps, "缺本适用日正式盘后大盘预期")
	}
	if run.Phase == "intraday" {
		pre, err := readFormalPrior(ctx, store, "preopen", run.Day, run.ForDate, run.Cutoff)
		if err != nil {
			return err
		}
		live, err := readIntradayPrior(ctx, store, run.Day, run.Cutoff)
		if err != nil {
			return err
		}
		if pre.RunID == 0 {
			run.Gaps = append(run.Gaps, "缺今日正式盘前调整")
		}
		if live.RunID == 0 {
			run.Gaps = append(run.Gaps, "缺同期盘中大盘判断，按冻结行情独立分析")
		}
		run.Market.RunID = live.RunID
		priors = append(priors, pre, live)
	}
	var summary strings.Builder
	for _, p := range priors {
		if p.RunID == 0 {
			continue
		}
		fmt.Fprintf(&summary, "%s 版本%s 发布%s", p.Ref, p.Version, p.PublishedAt.In(marketTZ).Format(time.RFC3339Nano))
		if !p.AnalysisAt.IsZero() {
			fmt.Fprintf(&summary, " 分析%s", p.AnalysisAt.In(marketTZ).Format(time.RFC3339Nano))
		}
		summary.WriteByte('\n')
		var indices []marketConclusion
		if err := json.Unmarshal(p.Indices, &indices); err != nil {
			return err
		}
		for _, c := range indices {
			fmt.Fprintf(&summary, "%s %s %s", c.IndexCode, newsShort(c.Decision, 12), newsShort(c.TrendSummary, 72))
			if probs := forecastProbabilities(p.Indices, c.IndexCode); probs != nil {
				fmt.Fprintf(&summary, " 多/基准/空%% %g/%g/%g", probs["bull"], probs["base"], probs["bear"])
			}
			if run.Phase == "postclose" {
				for _, scenario := range c.Scenarios {
					if path := scenario.Path; path != nil && scenario.Key != "bull" {
						fmt.Fprintf(&summary, " %s预估低点%g、收%g–%g", scenario.Label, path.Low, path.CloseLow, path.CloseHigh)
					}
				}
			}
			summary.WriteByte('\n')
		}
	}
	run.Market.Summary = summary.String()
	return nil
}

func (run sectorRun) summaryHash() string {
	text := run.snapshot().Summary
	if run.Daily != nil && run.Daily.TrendDiscovery != "" {
		text += "\n" + run.Daily.TrendDiscovery
	}
	if run.Market != nil {
		text = marketJSONString(run.Market) + "\n" + text
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
}

func (run sectorRun) snapshot() *sectorSnapshot {
	if run.Live != nil {
		return run.Live
	}
	return run.Daily
}

func (run sectorRun) validateSectorSummary() error {
	s := run.snapshot()
	if s == nil || (run.Live != nil) != (run.Phase == "intraday") || run.Live != nil && run.Daily != nil ||
		s.Context == nil || s.Context.validate() != nil || s.Context.Phase != run.Phase ||
		s.Context.TradeDate != run.Day || s.Context.ForDate != run.ForDate ||
		!s.Context.AsOf.Equal(run.Anchor) || !s.Context.Cutoff.Equal(run.Cutoff) || !s.AsOf.Equal(run.Anchor) ||
		s.CapturedAt.Before(run.Anchor) || s.CapturedAt.After(run.Cutoff) || len(s.Eligible) == 0 || len(s.Stocks) == 0 ||
		s.Summary == "" || s.Hash != run.summaryHash() {
		return errors.New("SECTOR_FROZEN_SCOPE_INVALID：板块摘要版本、时点或内容不一致")
	}
	return nil
}

func (run *sectorRun) buildSectorSummary(quotes map[string]sectorObservation) error {
	s := run.snapshot()
	s.Context = &researchContext{Version: researchPartKey, Phase: run.Phase, TradeDate: run.Day, ForDate: run.ForDate, AsOf: run.Anchor, Cutoff: run.Cutoff, FrozenAt: time.Now()}
	s.Eligible = map[string]bool{}
	var summary strings.Builder
	fmt.Fprintf(&summary, "%s %s ", run.Phase, run.Anchor.Format(time.RFC3339Nano))
	stamp := func(at string) string {
		if run.Daily != nil {
			return ""
		}
		t, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			return "-"
		}
		return t.In(marketTZ).Format(time.TimeOnly)
	}
	base, benchmark := quotes["000300.SH"]
	if benchmark {
		fmt.Fprintf(&summary, "沪深300 %.2f%% %s。", base.change, stamp(base.at))
	} else {
		run.Gaps = append(run.Gaps, "沪深300涨跌缺失，无法计算超额")
		summary.WriteString("沪深300缺失，超额不可比。")
	}
	summary.WriteString("行业I、概念C。各行：类别 代码 名称 涨幅% 超额百分点 成交亿元 上涨/可比/总成分")
	if run.Live != nil {
		summary.WriteString(" 行情源时间(上海)")
		if len(s.lunchMoves) > 0 {
			summary.WriteString(" 较11:30涨跌幅%(现价/午收-1)")
		}
	} else {
		summary.WriteString(" 低/收/高；全部为当日15:00收盘，源日线的日期标签不是成交时间")
	}
	summary.WriteString("；-为缺项，×不可选。仅代表已覆盖部分，重叠成分不可累加。\n")
	var noQuote, noRoster, noValid, partial, noTurnover, partialIndustry, partialConcept int
	var unavailable []string
	missingMembers := map[string]bool{}
	for _, code := range slices.Sorted(maps.Keys(run.Boards)) {
		board := run.Boards[code]
		kind := "I"
		if board.Kind == "concept" {
			kind = "C"
		}
		valid, up := 0, 0
		for stock, id := range board.Members {
			if row, ok := s.Stocks[stock]; ok && id > 0 {
				valid++
				if row.Change > 0 {
					up++
				}
			}
		}
		q, ok := quotes[code]
		change, excess, amount := "-", "-", "-"
		if ok {
			change = fmt.Sprintf("%.2f", q.change)
			if benchmark {
				excess = fmt.Sprintf("%.2f", q.change-base.change)
			}
			if q.turnover != nil {
				amount = fmt.Sprintf("%.2f", *q.turnover/1e8)
			}
		}
		fmt.Fprintf(&summary, "%s %s %s %s %s %s %d/%d/%d", kind, code, board.Name, change, excess, amount, up, valid, len(board.Members))
		if run.Live != nil {
			fmt.Fprintf(&summary, " %s", stamp(q.at))
			if len(s.lunchMoves) > 0 {
				if pct, exists := s.lunchMoves[code]; exists {
					fmt.Fprintf(&summary, " %.2f", pct)
				} else {
					summary.WriteString(" -")
				}
			}
		} else if q.dailyRange != "" {
			summary.WriteString(" " + q.dailyRange)
		} else {
			summary.WriteString(" -")
		}
		if !ok {
			noQuote++
			if run.Live != nil {
				summary.WriteString(" ×缺实时涨跌")
			} else {
				summary.WriteString(" ×缺日线或前收")
			}
		}
		if valid == 0 {
			if len(board.Members) == 0 {
				noRoster++
				summary.WriteString(" ×缺有效成分（无名单）")
			} else {
				noValid++
				summary.WriteString(" ×缺有效成分（均无可比行情）")
			}
		} else if ok {
			s.Eligible[code] = true
			if valid < len(board.Members) || q.turnover == nil {
				partial++
			}
			if q.turnover == nil {
				noTurnover++
			}
			if valid < len(board.Members) {
				if kind == "C" {
					partialConcept++
				} else {
					partialIndustry++
				}
				for stock, id := range board.Members {
					if _, found := s.Stocks[stock]; !found || id <= 0 {
						missingMembers[stock] = true
					}
				}
			}
		}
		if !s.Eligible[code] && len(unavailable) < 3 {
			unavailable = append(unavailable, board.Name+"("+code+")")
		}
		summary.WriteByte('\n')
	}
	if len(s.Eligible) == 0 {
		return errors.New("SECTOR_QUOTES_MISSING：没有同时具备当日行情和有效成分的板块")
	}
	if n := len(run.Boards) - len(s.Eligible); n > 0 {
		run.Gaps = append(run.Gaps, fmt.Sprintf("共%d个板块，%d个不可评估（原因可重叠：缺涨跌%d、缺成分名单%d、成分均无可比行情%d），如%s", len(run.Boards), n, noQuote, noRoster, noValid, strings.Join(unavailable, "、")))
	}
	if partial > 0 {
		run.Gaps = append(run.Gaps, fmt.Sprintf("可评估%d个板块中%d个覆盖不完整（原因可重叠）：缺成交额%d个，成分行情不全涉及行业%d个、概念%d个，缺可比行情的成分去重%d只；不能据此判定停牌", len(s.Eligible), partial, noTurnover, partialIndustry, partialConcept, len(missingMembers)))
	}
	s.Summary = summary.String()
	s.Hash = run.summaryHash()
	return run.validateSectorSummary()
}

// Freeze one daily cross-section before launching any branch. A missing previous
// close is comparable only across matching adjustments and no ex-date event.
func (run *sectorRun) freezeSectorDaily(ctx context.Context, store *storage.Store) error {
	rows, err := store.OLAP.DB.QueryContext(ctx, `WITH params AS (SELECT ?::DATE AS day, ?::TIMESTAMPTZ AS cutoff),
 prior AS (SELECT max(trade_date) AS day FROM market_trading_day,params WHERE is_open AND trade_date<params.day AND fetched_at<=params.cutoff),
 bars AS (SELECT b.*,coalesce(b.adjustment,'') AS adj FROM market_bar b, params p, prior
 WHERE b.freq='day' AND b.bar_date IN (p.day,prior.day) AND b.fetched_at<=p.cutoff
 AND b.bar_time BETWEEN (b.bar_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai') AND ((b.bar_date + INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai')
 AND b.fetched_at>=((b.bar_date + INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai')
 QUALIFY row_number() OVER(PARTITION BY b.instrument_id,b.bar_date ORDER BY b.fetched_at DESC,b.bar_time DESC,b.channel,b.adjustment,b.close,b.prev_close,b.volume,b.turnover)=1),
 facts AS (SELECT b.*,coalesce(CASE WHEN b.prev_close>0 AND isfinite(b.prev_close) THEN b.prev_close END,old.close) AS previous
 FROM bars b CROSS JOIN params p CROSS JOIN prior
 LEFT JOIN (SELECT DISTINCT instrument_id FROM market_corporate_action,params WHERE ex_date=params.day AND fetched_at<=params.cutoff) a ON a.instrument_id=b.instrument_id
 LEFT JOIN bars old ON a.instrument_id IS NULL AND old.instrument_id=b.instrument_id AND old.bar_date=prior.day AND old.adj=b.adj AND b.adj IN ('none','raw','forward','backward','qfq','hfq')
 WHERE b.bar_date=p.day AND b.close>0 AND isfinite(b.close))
 SELECT i.code,coalesce(i.name,''),i.kind,b.bar_time,b.close,100*(b.close/b.previous-1),CASE WHEN isfinite(b.volume) THEN b.volume END,CASE WHEN isfinite(b.turnover) THEN b.turnover END,b.fetched_at,
 coalesce(b.low,0),coalesce(b.high,0),coalesce(b.volume_unit,''),
 CASE WHEN b.adj IN ('forward','none','raw') AND (b.close_raw IS NULL OR abs(b.close_raw-b.close)<0.005) THEN b.previous END
 FROM facts b JOIN market_instrument i ON i.id=b.instrument_id WHERE b.previous>0 AND isfinite(b.previous) AND isfinite(100*(b.close/b.previous-1))`, run.Day, run.Cutoff)
	if err != nil {
		return err
	}
	defer rows.Close()
	s := &sectorSnapshot{AsOf: run.Anchor, Stocks: map[string]sectorStock{}}
	quotes := map[string]sectorObservation{}
	anchors := map[string]datasource.BarRecord{}
	for rows.Next() {
		var stock sectorStock
		var kind string
		var at, available time.Time
		var previous *float64
		if err := rows.Scan(&stock.Code, &stock.Name, &kind, &at, &stock.Price, &stock.Change, &stock.Volume, &stock.Turnover, &available, &stock.Low, &stock.High, &stock.VolumeUnit, &previous); err != nil {
			return err
		}
		if !(stock.Low > 0 && stock.Low <= stock.Price && stock.Price <= stock.High && stock.High < math.Inf(1)) {
			stock.Low, stock.High = 0, 0
		}
		stock.At = at.In(marketTZ).Format(time.RFC3339Nano)
		if available.After(s.CapturedAt) {
			s.CapturedAt = available
		}
		if kind == "stock" {
			stock.Ref = "market_bar:" + stock.Code + ":" + run.Day
			s.Stocks[stock.Code] = stock
			if previous != nil {
				anchors[stock.Code] = datasource.BarRecord{PrevClose: previous}
			}
		} else if _, ok := run.Boards[stock.Code]; ok || stock.Code == "000300.SH" {
			q := sectorObservation{change: stock.Change, turnover: stock.Turnover, at: stock.At}
			if stock.Low > 0 {
				q.dailyRange = fmt.Sprintf("%g/%g/%g", stock.Low, stock.Price, stock.High)
			}
			quotes[stock.Code] = q
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	run.Daily = s
	if err := run.freezeSectorRadar(ctx, store, anchors); err != nil {
		return err
	}
	return run.buildSectorSummary(quotes)
}

func (run *sectorRun) reloadSectorStudyBars(ctx context.Context, store *storage.Store) error {
	if run.Daily == nil || len(run.Daily.Stocks) == 0 {
		return nil
	}
	rows, err := store.OLAP.DB.QueryContext(ctx, `WITH params AS (SELECT ?::DATE AS day, ?::TIMESTAMPTZ AS cutoff),
 prior AS (SELECT max(trade_date) AS day FROM market_trading_day,params WHERE is_open AND trade_date<params.day AND fetched_at<=params.cutoff),
 bars AS (SELECT b.*,coalesce(b.adjustment,'') AS adj FROM market_bar b, params p, prior
 WHERE b.freq='day' AND b.bar_date IN (p.day,prior.day) AND b.fetched_at<=p.cutoff
 AND b.bar_time BETWEEN (b.bar_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai') AND ((b.bar_date + INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai')
 AND b.fetched_at>=((b.bar_date + INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai')
 QUALIFY row_number() OVER(PARTITION BY b.instrument_id,b.bar_date ORDER BY b.fetched_at DESC,b.bar_time DESC,b.channel,b.adjustment,b.close,b.prev_close,b.volume,b.turnover)=1),
 facts AS (SELECT b.*,coalesce(CASE WHEN b.prev_close>0 AND isfinite(b.prev_close) THEN b.prev_close END,old.close) AS previous
 FROM bars b CROSS JOIN params p CROSS JOIN prior
 LEFT JOIN (SELECT DISTINCT instrument_id FROM market_corporate_action,params WHERE ex_date=params.day AND fetched_at<=params.cutoff) a ON a.instrument_id=b.instrument_id
 LEFT JOIN bars old ON a.instrument_id IS NULL AND old.instrument_id=b.instrument_id AND old.bar_date=prior.day AND old.adj=b.adj AND b.adj IN ('none','raw','forward','backward','qfq','hfq')
 WHERE b.bar_date=p.day AND b.close>0 AND isfinite(b.close))
 SELECT i.code, CASE WHEN b.adj IN ('forward','none','raw') AND (b.close_raw IS NULL OR abs(b.close_raw-b.close)<0.005) THEN b.previous END
 FROM facts b JOIN market_instrument i ON i.id=b.instrument_id
 WHERE i.kind='stock' AND b.previous>0 AND isfinite(b.previous) AND isfinite(100*(b.close/b.previous-1))`, run.Day, run.Cutoff)
	if err != nil {
		return err
	}
	defer rows.Close()
	anchors := map[string]datasource.BarRecord{}
	for rows.Next() {
		var code string
		var previous *float64
		if err := rows.Scan(&code, &previous); err != nil {
			return err
		}
		if previous != nil {
			anchors[code] = datasource.BarRecord{PrevClose: previous}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	bars, reasons, err := forwardPriceBarsWithReasons(ctx, store, run.Day, run.Cutoff, anchors, nil)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		run.Gaps = append(run.Gaps, "单派重跑前复权历史重载失败，请核对历史样本")
		return nil
	}
	run.Daily.studyBars = bars
	run.Daily.studyBreaks = reasons
	return nil
}

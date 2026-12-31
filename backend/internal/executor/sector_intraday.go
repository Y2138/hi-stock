package executor

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

// The summary and member rows belong to sector_runtime, not the expiring shared cache.
type sectorSnapshot struct {
	TrendDiscovery  string                 `json:"trend_discovery,omitempty"`
	ResearchVersion string                 `json:"research_version,omitempty"`
	PoolPullbacks   []string               `json:"pool_pullbacks,omitempty"`
	PriceBasis      string                 `json:"price_basis,omitempty"`
	Context         *researchContext       `json:"context,omitempty"`
	Hash            string                 `json:"summary_sha256,omitempty"`
	AsOf            time.Time              `json:"as_of"`
	CapturedAt      time.Time              `json:"captured_at"`
	Summary         string                 `json:"summary"`
	Eligible        map[string]bool        `json:"eligible"`
	Stocks          map[string]sectorStock `json:"stocks"`
	lunchMoves      map[string]float64
	// Shared read-only by first-attempt branches. Only requested slices are audited.
	studyBars   map[string][]indicators.TopicBar
	studyBreaks map[string]string
}

type sectorStock struct {
	Radar      *sectorRadar `json:"radar,omitempty"`
	Deep       string       `json:"deep,omitempty"`
	Streak     int          `json:"streak,omitempty"`
	VolumeUnit string       `json:"volume_unit,omitempty"`
	Code       string       `json:"code"`
	Name       string       `json:"name"`
	At         string       `json:"source_time"`
	Price      float64      `json:"price"`
	Change     float64      `json:"change_pct"`
	High       float64      `json:"high,omitempty"`
	Low        float64      `json:"low,omitempty"`
	Turnover   *float64     `json:"turnover"`
	Volume     *float64     `json:"volume"`
	PriorHigh  *float64     `json:"prior_high"`
	Resistance float64      `json:"resistance,omitempty"`
	Basis      string       `json:"resistance_basis,omitempty"`
	Evidence   string       `json:"resistance_evidence,omitempty"`
	Ref        string       `json:"ref"`
}

func (run *sectorRun) bindSectorQuotes(q *intradayQuotes, now time.Time) error {
	if q == nil || q.AsOf.After(q.CapturedAt) || q.CapturedAt.After(now) || !quoteFresh(q.AsOf, now, run.Day) || len(q.Stocks) == 0 || len(q.Boards) == 0 {
		if q != nil && len(q.Gaps) > 0 {
			return fmt.Errorf("SECTOR_QUOTE_INVALID：%s；未使用上一日收盘价", strings.Join(q.Gaps, "；"))
		}
		return errors.New("SECTOR_QUOTE_INVALID：缺失或过期的实时行情，未使用上一日收盘价")
	}
	run.Anchor, run.Cutoff = q.AsOf.In(marketTZ), now
	run.Live = &sectorSnapshot{AsOf: run.Anchor, CapturedAt: q.CapturedAt, Eligible: map[string]bool{}, Stocks: map[string]sectorStock{}}
	run.Gaps = append(run.Gaps, q.Gaps...)
	return nil
}

// Missing prev_close may use the last open day's unadjusted close as the
// comparison base only; it never supplies a current quote.
func (run sectorRun) quoteChange(b datasource.BarRecord, previous float64) (float64, bool) {
	at, err := time.Parse(time.RFC3339Nano, b.BarTime)
	if err != nil || b.BarDate != run.Day || !quoteFresh(at, run.Cutoff, run.Day) || at.After(run.Anchor) || at.After(run.Live.CapturedAt) || !(b.Close > 0) {
		return 0, false
	}
	if b.PrevClose != nil && *b.PrevClose > 0 {
		previous = *b.PrevClose
	}
	if !(previous > 0) || math.IsInf(previous, 0) {
		return 0, false
	}
	pct := 100 * (b.Close/previous - 1)
	return pct, !math.IsNaN(pct) && !math.IsInf(pct, 0)
}

type sectorHistory struct {
	name     string
	previous sql.NullFloat64
}

func (run sectorRun) sectorHistory(ctx context.Context, store *storage.Store) (map[string]sectorHistory, error) {
	rows, err := store.OLAP.DB.QueryContext(ctx, `WITH bars AS (SELECT instrument_id,close FROM market_bar WHERE freq='day' AND bar_date=(SELECT max(trade_date) FROM market_trading_day WHERE is_open AND trade_date<CAST(? AS DATE)) AND fetched_at<=? AND COALESCE(adjustment,'none') IN ('','raw','none') AND close>0 AND isfinite(close) QUALIFY row_number() OVER(PARTITION BY instrument_id ORDER BY fetched_at DESC,channel,close)=1)
 SELECT i.code,coalesce(i.name,''),b.close FROM market_instrument i LEFT JOIN bars b ON b.instrument_id=i.id`, run.Day, run.Cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	history := map[string]sectorHistory{}
	for rows.Next() {
		var code string
		var row sectorHistory
		if err := rows.Scan(&code, &row.name, &row.previous); err != nil {
			return nil, err
		}
		history[code] = row
	}
	return history, rows.Err()
}

func (run *sectorRun) freezeSectorQuotes(ctx context.Context, store *storage.Store, q *intradayQuotes) error {
	history, err := run.sectorHistory(ctx, store)
	if err != nil {
		return err
	}
	run.Live.PriceBasis = "forward.v1"
	bars, err := forwardPriceBars(ctx, store, run.Day, run.Cutoff, q.Stocks, nil)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		run.Gaps = append(run.Gaps, "前复权历史读取失败，本次不推算目标和盈亏比")
	}
	withHigh := 0
	for code, b := range q.Stocks {
		h := history[code]
		pct, ok := run.quoteChange(b, h.previous.Float64)
		if !ok {
			continue
		}
		target, basis, why := indicators.StrongResistance(bars[code], b.Close)
		if target > 0 {
			withHigh++
		}
		st := sectorStock{Code: code, Name: h.name, At: b.BarTime, Price: b.Close, Change: math.Round(pct*100) / 100, High: b.High, Low: b.Low, Turnover: b.Turnover, Volume: b.Volume, Resistance: target, Basis: basis, Evidence: why, Ref: "quote:" + code + ":" + run.Anchor.Format(time.RFC3339Nano)}
		st.Radar = sectorIntradayPullback(st, bars[code])
		run.Live.Stocks[code] = st
	}
	if withHigh < len(run.Live.Stocks) {
		run.Gaps = append(run.Gaps, fmt.Sprintf("盘中股票 %d/%d 可核同基准前复权强压力；其余无明确上方目标或基准不可比，不据此否决候选", withHigh, len(run.Live.Stocks)))
	}
	quotes := map[string]sectorObservation{}
	run.Live.lunchMoves = map[string]float64{}
	for code, b := range q.Boards {
		if pct, ok := run.quoteChange(b, history[code].previous.Float64); ok {
			quotes[code] = sectorObservation{change: pct, turnover: b.Turnover, at: b.BarTime}
			if move, ok := q.lunchMove(code); ok {
				run.Live.lunchMoves[code] = move.Change
			}
		}
	}
	b := q.Indices["000300.SH"]
	if pct, ok := run.quoteChange(b, history["000300.SH"].previous.Float64); ok {
		quotes["000300.SH"] = sectorObservation{change: pct, turnover: b.Turnover, at: b.BarTime}
	}
	run.Gaps = append(run.Gaps, "盘中行情不含资金流、消息及同期量能；财务与估值以另行核取的本地记录为准")
	if err := run.buildSectorSummary(quotes); err != nil {
		return err
	}
	run.Live.TrendDiscovery = run.radarPrompt()
	return nil
}

func sectorFocusSpec() map[string]any {
	return map[string]any{"type": "array", "items": marketJSONType("string"), "minItems": 1, "maxItems": 10, "uniqueItems": true}
}

func (run sectorRun) frozenMemberTool(state *sectorState) llm.RegisteredTool {
	snap := run.snapshot()
	version, kind, source := "sector-intraday.v1", "quote", "hithink.sector_snapshot"
	desc := "盘中成分，price为最新价，prior_high为前120个开市日完整未复权最高价，null表示缺失。"
	if snap.PriceBasis != "" {
		version = "sector-intraday.v2"
		desc = "盘中成分，price为最新价，resistance为同基准前复权强压力，resistance_basis及resistance_evidence为技术依据，缺失不外推。"
	}
	if run.Daily != nil {
		version, kind, source = "sector-daily.v2", "historical_bar", "local.market_bar"
		desc = "盘后成分，price为当日收盘价。"
		if snap.ResearchVersion != "" {
			version = "sector-daily.v3"
			// Keep the evidence cache key stable when a new snapshot is replayed.
			if snap.ResearchVersion == "entry.v2" {
				version = "sector-daily.v4"
			}
			desc += "deep为截止前核验证据，streak为连板数，缺失不推断。"
			if run.trendBranch {
				desc += "按回踩召回及当日强势交错展示，radar为观察信号非买点。"
			}
		}
	}
	if !run.trendBranch {
		desc += "按涨幅降序。"
	}
	fields := map[string]any{"board_code": marketJSONType("string"), "offset": map[string]any{"type": "integer", "minimum": 0}}
	if run.discoveryAllowed() {
		fields["codes"] = sectorFocusSpec()
		desc += "也可单独传 codes 精确核实本板1至10只股票，按请求顺序返回，不与 offset 同用。"
	}
	return llm.RegisteredTool{FrozenProjection: true, NativeSource: true, Version: version, Spec: llm.ToolSpec{Name: "read_board_members", Description: "仅展开已提交板块的冻结" + desc + "每页30只。", Parameters: marketObject(fields, "board_code")}, Handler: func(_ context.Context, raw json.RawMessage) (any, error) {
		var args struct {
			Board  string   `json:"board_code"`
			Offset int      `json:"offset"`
			Codes  []string `json:"codes"`
		}
		if decodeMarketSubmission(raw, &args) != nil || args.Offset < 0 || state == nil || snap == nil || !snap.Eligible[args.Board] || !slices.ContainsFunc(state.Boards, func(b sectorBoardPick) bool { return b.BoardCode == args.Board }) {
			return nil, errors.New("BOARD_NOT_SELECTED")
		}
		members := run.Boards[args.Board].Members
		var page []sectorStock
		available := 0
		if args.Codes == nil && !onlyReceiptFields(raw, "board_code") && !onlyReceiptFields(raw, "board_code", "offset") {
			return nil, llm.InvalidQuery
		}
		if args.Codes != nil {
			if !onlyReceiptFields(raw, "board_code", "codes") {
				return nil, llm.InvalidQuery
			}
			var err error
			page, err = run.focusedMembers(args.Board, args.Codes)
			if err != nil {
				return nil, err
			}
		} else {
			stocks := run.membersByChange(args.Board)
			if run.trendBranch {
				stocks = sectorDiscoveryOrder(stocks)
			}
			available = len(stocks)
			page = stocks[min(args.Offset, available):]
			page = page[:min(30, len(page))]
		}
		refs := make([]string, len(page))
		for i, s := range page {
			refs[i] = s.Ref
			if !run.trendBranch {
				page[i].Radar = nil
			}
		}
		payload := map[string]any{"as_of": run.Anchor.Format(time.RFC3339Nano), "board_code": args.Board, "total": len(members), "rows": page, "refs": refs}
		if args.Codes != nil {
			payload["matched_codes"] = args.Codes
		} else {
			payload["available"] = available
		}
		if snap.Context != nil {
			payload["summary_sha256"] = snap.Hash
			if next := args.Offset + len(page); args.Codes == nil && next < available {
				payload["next_offset"] = next
			}
		}
		return llm.EvidenceResult{Payload: payload, AsOf: run.Anchor, AvailableAt: snap.CapturedAt, DataKind: kind, Source: source, DataVersion: version}, nil
	}}
}

func (run sectorRun) membersByChange(board string) []sectorStock {
	members := run.Boards[board].Members
	stocks := make([]sectorStock, 0, len(members))
	for code, id := range members {
		if s, ok := run.snapshot().Stocks[code]; ok && id > 0 {
			stocks = append(stocks, s)
		}
	}
	slices.SortFunc(stocks, func(a, b sectorStock) int {
		return cmp.Or(cmp.Compare(b.Change, a.Change), cmp.Compare(a.Code, b.Code))
	})
	return stocks
}

func (run sectorRun) orderedSectorMembers(board string) []sectorStock {
	return sectorDiscoveryOrder(run.membersByChange(board))
}

const sectorDailyRisk = `按各自交易方法评估适用日盘中可执行性，突破、换手、接力与回踩分别论证，不按单日涨幅或提名次数机械排序。不能倒填昨天买点。
逐股用实数比较近段量价和同板块替代，区分质量和买价。给次日可达观察区、盘中何时以何种量价或板块信号确认、跳空不追和失效条件。收盘才知道的条件只作事后验证，不作为当日能买的依据。大跌收近低位评估惯性下杀；仅当收盘确实接近日低时，日低只作观察，不能直接当支撑。位置用(收-低)/(高-低)，缺项明示。连板数仅按已核streak，无记录不写首板；站回昨天涨停价不是今天回封。强压力只用核实前高或连续放量中枢。`

func (run sectorRun) summaryPrompt(visible map[string]bool) string {
	snap := run.snapshot()
	for code := range snap.Eligible {
		visible["sector:"+code+":"+run.Day] = true
	}
	mode, price, risk := "盘中分析，以本次实时行情为准，不能称收盘", "最新价", "仅有可核止损与前高时才可附加 stop_price、target_price（等于 prior_high）、target_basis（前高），须止损<现价<目标，否则省略，不得编数。"
	if snap.PriceBasis != "" {
		risk = "系统从同基准前复权历史确定强压力和类型。仅在有技术依据时给出 stop_price 并在 invalidation 说明具体失效依据；有明确价格区间时填 price_zone（下限-上限）。目标由系统依据 resistance 自动填写，禁止用均线或普通震荡高点替代。缺目标或止损仍可提交候选，不编数。"
	}
	if run.Daily != nil {
		mode, price, risk = "盘后分析，使用当日收盘行情", "收盘价", sectorDailyRisk
	}
	if snap.Context != nil {
		mode += fmt.Sprintf("。摘要版本 %s SHA256 %s", snap.Context.Version, snap.Hash)
	}
	if run.Market != nil && run.Market.Summary != "" {
		mode += "。大盘对照（仅作研究背景，不作本轮行情或证据引用）：\n" + run.Market.Summary + "请用冻结涨跌、超额与成分广度独立反证，在板块理由中说明与大盘判断一致或背离之处"
	}
	return fmt.Sprintf(`%s，适用日 %s，冻结行情截至 %s。以下为本次全量板块摘要，不要再查板块日线；不能由单次快照推断日内轮动。缺项：%s。
按 submit_sector_selection 分阶段提交：
1. 先提交 boards，evidence_refs 按 sector:板块代码:%s 生成，仅可选择摘要中未标×者。没有合格者提交空数组。已提交则跳过。
2. 仅对已提交的重点板块调用 read_board_members，可同轮并行。再提交 candidates。%s 候选 evidence_refs 与 indicators.evidence_ref 照抄成分 ref，指标至少含「%s」（price，value用字符串），observed_at 填冻结时点，entry.target_date 填适用日。%s
3. 最后提交 complete，无候选说明 empty_reason。
%s`, mode, run.ForDate, run.Anchor.Format(time.RFC3339Nano), strings.Join(run.Gaps, "；"), run.Day, sectorCandidateRule, price, risk, snap.Summary)
}

package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

// Manual research shares the topic roster, not the scheduled submission/notification path.
func manualTopicTargets(ctx context.Context, s *storage.Store, r manualRequest) ([]manualTarget, error) {
	day, err := time.ParseInLocation(time.DateOnly, r.Day, marketTZ)
	if err != nil || r.Cutoff.IsZero() || r.Cutoff.Before(day) {
		return nil, errors.New("主题研究日期或截止无效")
	}
	closeAt := day.Add(15 * time.Hour)
	switch r.Phase {
	case "intraday":
		if _, _, err = marketIntradayWindow(r.Cutoff, r.Day); err != nil {
			return nil, err
		}
	case "postclose":
		if r.Cutoff.Before(closeAt) {
			return nil, errors.New("主题研究尚未收盘")
		}
	default:
		return nil, errors.New("主题研究阶段无效")
	}
	if r.Kind == "digest" && r.Subject == "all" {
		return manualTopicDigest(ctx, s, r)
	}
	if r.Kind != "topic" || r.Subject == "" {
		return nil, errors.New("主题范围无效")
	}
	var job string
	if err = s.OLTP.Reader.QueryRowContext(ctx, `SELECT job_code FROM research_topic WHERE code=? AND enabled=1`, r.Subject).Scan(&job); err != nil {
		return nil, fmt.Errorf("无可用主题 %s: %w", r.Subject, err)
	}
	branches, err := loadTopicBranches(ctx, s, job)
	if err != nil {
		return nil, err
	}
	idx := slices.IndexFunc(branches, func(b topicBranch) bool { return b.TopicCode == r.Subject })
	if idx < 0 || len(branches[idx].Symbols) == 0 {
		return nil, errors.New("主题缺少已配置标的")
	}
	b := branches[idx]
	t, err := manualTopicAgent(ctx, s, job)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(t.Tools, "get_market_bars") {
		return nil, errors.New("主题研究员未授权行情读取")
	}
	t.ID, t.Label = b.TopicCode, b.TopicName
	t.Instruction = "按冻结主题剧本先判断商品或产业趋势及对公司售价、成本和利润的传导，再逐只分析 A 股价格位置、技术结构、事件和可核盈亏比、入场条件及1–100推荐度。不可交易仅观察。商品与股票各标来源及时间，不给期货交易建议；历史日线指标和扣费盈亏比只适用于标明的历史收盘，不得移作盘中现价，缺依据不编数。手动研究只输出报告，不调用正式提交工具。"
	facts := map[string]any{"topic_code": b.TopicCode, "industry_index": b.IndustryIndex, "focus": b.FocusPrompt, "category": b.Category}
	var quotes *intradayQuotes
	histDay := r.Day
	if r.Phase == "intraday" {
		histDay, err = marketAdjacentDay(ctx, s.OLAP.DB, r.Day, r.Cutoff, false)
		if err != nil {
			return nil, err
		}
		if histDay == "" {
			return nil, errors.New("缺上一开市日历")
		}
	}
	if len(b.CommodityCodes) > 0 {
		if slices.Contains(t.Tools, "get_commodity_macro") {
			prices, gaps, e := manualTopicCommodities(ctx, s, r, b.CommodityCodes, histDay)
			if e != nil {
				return nil, e
			}
			facts["commodities"] = prices
			t.Gaps = append(t.Gaps, gaps...)
		} else {
			t.Gaps = append(t.Gaps, "未授权商品行情，不能判断当日传导")
		}
	}
	if r.Phase == "intraday" {
		quotes, err = loadIntradayQuotes(ctx, s, r.Day, r.Force)
		if err != nil {
			return nil, err
		}
		if !quoteFresh(quotes.AsOf, time.Now(), r.Day) || len(quotes.Stocks) == 0 {
			return nil, errors.New("主题缺当期个股行情，不能用历史收盘代替")
		}
		t.Gaps = append(t.Gaps, quotes.Gaps...)
		if q, ok := quotes.Boards[b.IndustryIndex]; ok {
			facts["industry_quote"] = manualTopicQuote(q)
		} else {
			t.Gaps = append(t.Gaps, "缺主题行业指数实时行情")
		}
	}
	var industry []indicators.TopicBar
	if b.IndustryIndex != "" {
		industry, _, err = manualTopicBars(ctx, s, b.IndustryIndex, histDay, r.Cutoff)
		if err != nil {
			return nil, err
		}
	}
	stocks := []map[string]any{}
	for _, symbol := range b.Symbols {
		bars, adjustment, e := manualTopicBars(ctx, s, symbol.Code, histDay, r.Cutoff)
		if e != nil {
			return nil, e
		}
		row := map[string]any{"symbol": symbol, "daily_adjustment": adjustment}
		if canNews(t.Tools) {
			if out, err := ReadResearchNews(ctx, s, symbol.Code, "", r.Cutoff, r.Cutoff); err == nil {
				row["research_news"] = out.(llm.EvidenceResult).Payload
			} else {
				t.Gaps = append(t.Gaps, symbol.Code+" 无可核公司消息，不能推断无事件")
			}
		}
		if len(bars) > 0 && bars[len(bars)-1].Date == histDay {
			if slices.Contains(t.Tools, "calc_topic_metrics") {
				row["historical_metrics"] = indicators.ComputeTopicMetrics(bars, industry, histDay)
			}
		} else {
			t.Gaps = append(t.Gaps, symbol.Code+" 缺 "+histDay+" 完整日线")
		}
		if quotes != nil {
			q, ok := quotes.Stocks[symbol.Code]
			if !ok {
				t.Gaps = append(t.Gaps, symbol.Code+" 缺实时价，不评估当前入场")
				continue
			}
			at, e := time.Parse(time.RFC3339Nano, q.BarTime)
			if e != nil || at.After(quotes.CapturedAt) || !quoteFresh(at, time.Now(), r.Day) {
				t.Gaps = append(t.Gaps, symbol.Code+" 行情时点失效")
				continue
			}
			row["quote"] = manualTopicQuote(q)
			if at.After(t.AsOf) {
				t.AsOf = at
			}
		} else {
			if len(bars) == 0 || bars[len(bars)-1].Date != r.Day {
				continue
			}
			row["daily"] = bars[len(bars)-1]
			t.AsOf = closeAt
		}
		stocks = append(stocks, row)
	}
	if len(stocks) == 0 {
		return nil, errors.New("没有可核的当期主题标的行情")
	}
	facts["stocks"] = stocks
	t.Facts = facts
	return []manualTarget{t}, nil
}

func manualTopicQuote(q datasource.BarRecord) map[string]any {
	return map[string]any{"price": q.Close, "prev_close": q.PrevClose, "turnover": q.Turnover, "as_of": q.BarTime, "source": "hithink"}
}

// An explicit binding takes precedence. Do not assign an arbitrary agent when the built-in role is disabled.
func manualTopicAgent(ctx context.Context, s *storage.Store, job string) (manualTarget, error) {
	var raw string
	if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT coalesce(config,'{}') FROM job_definition WHERE code=?`, job).Scan(&raw); err != nil {
		return manualTarget{}, err
	}
	var cfg struct {
		AgentID int64 `json:"agent_id"`
	}
	if err := sectorDecode(s, raw, &cfg); err != nil {
		return manualTarget{}, err
	}
	name := storage.TopicResearcherAgentName
	if job == TopicDailyDigestJobCode {
		name = storage.TopicDigestAgentName
	}
	var t manualTarget
	var prompt, tools string
	err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT a.id,v.id,coalesce(v.model_id,0),coalesce(p.content,''),coalesce(v.tools,'[]') FROM agent a JOIN agent_version v ON v.agent_id=a.id LEFT JOIN job_prompt_revision p ON p.id=v.prompt_revision_id WHERE a.status='enabled' AND (a.id=? OR (?=0 AND a.name=?)) ORDER BY v.version_no DESC,v.id DESC LIMIT 1`, cfg.AgentID, cfg.AgentID, name).Scan(&t.AgentID, &t.VersionID, &t.ModelID, &prompt, &tools)
	if err != nil {
		return t, fmt.Errorf("找不到启用的主题 Agent：%w", err)
	}
	if t.ModelID <= 0 {
		return t, errors.New("主题 Agent 尚未配置模型")
	}
	if t.Prompt, err = s.Blobs.Resolve(prompt); err != nil {
		return t, err
	}
	if err = sectorDecode(s, tools, &t.Tools); err != nil {
		return t, err
	}
	return t, nil
}

// Select one adjustment basis across the whole series; never mix adjusted and unadjusted prices.
func manualTopicBars(ctx context.Context, s *storage.Store, code, day string, cutoff time.Time) ([]indicators.TopicBar, string, error) {
	rows, err := s.OLAP.DB.QueryContext(ctx, `WITH prices AS (
 SELECT b.*,coalesce(b.adjustment,'none') basis FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id
 WHERE i.code=? AND b.freq='day' AND b.bar_date<=?::DATE AND b.fetched_at<=? AND b.fetched_at>=((b.bar_date+INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai')
 AND b.bar_time BETWEEN (b.bar_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai') AND ((b.bar_date+INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai')
 AND b.close>0 AND isfinite(b.close) AND b.high>=greatest(b.close,b.open) AND b.low<=least(b.close,b.open) AND b.low>0 AND b.open>0 AND isfinite(b.high)
 QUALIFY row_number() OVER(PARTITION BY b.bar_date ORDER BY b.fetched_at DESC,b.channel,b.adjustment,b.close)=1)
 SELECT bar_date::VARCHAR,open,high,low,close,CASE WHEN isfinite(volume) AND volume>0 THEN volume ELSE 0 END,basis FROM prices
 WHERE basis=(SELECT basis FROM prices ORDER BY bar_date DESC LIMIT 1)
 AND (bar_date<>?::DATE OR basis IN ('none','raw','') OR close_raw=close)
 ORDER BY bar_date DESC LIMIT 260`, code, day, cutoff, day)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var bars []indicators.TopicBar
	var basis string
	for rows.Next() {
		var b indicators.TopicBar
		if err = rows.Scan(&b.Date, &b.Open, &b.High, &b.Low, &b.Close, &b.Volume, &basis); err != nil {
			return nil, "", err
		}
		bars = append(bars, b)
	}
	slices.Reverse(bars)
	return bars, basis, rows.Err()
}

func manualTopicCommodities(ctx context.Context, s *storage.Store, r manualRequest, codes []string, histDay string) ([]map[string]any, []string, error) {
	var out []map[string]any
	var gaps []string
	for _, configured := range codes {
		code := configured
		if strings.HasSuffix(code, "0") {
			err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT i.code FROM market_futures_contract c JOIN market_instrument i ON i.id=c.instrument_id WHERE c.commodity_code=? AND c.contract_kind='main_continuous' AND julianday(c.updated_at)<=julianday(?) ORDER BY c.updated_at DESC,i.code LIMIT 1`, strings.TrimSuffix(code, "0"), r.Cutoff.Format(time.RFC3339Nano)).Scan(&code)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, nil, err
			}
		}
		fact := map[string]any{"configured_code": configured, "code": code}
		history, err := commodityHistory(ctx, s, code, histDay, r.Cutoff, 5)
		if err != nil {
			return nil, nil, err
		}
		if len(history) == 0 || history[0]["trade_date"] != histDay {
			gaps = append(gaps, code+" 缺同期商品日线，旧价不作当前依据")
		} else {
			fact["daily_history"] = history
		}
		if r.Phase == "intraday" {
			if q := manualCommodityQuote(ctx, s, code, r.Day); q != nil {
				fact["quote"] = q
			} else {
				gaps = append(gaps, code+" 缺可核商品实时行情，不能推断当前涨跌")
			}
		}
		out = append(out, fact)
	}
	return out, gaps, nil
}

// Display relays may synthesize their timestamp. Require an actual provider timestamp for research.
func manualCommodityQuote(ctx context.Context, s *storage.Store, code, day string) map[string]any {
	ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	client, err := datasource.NewHithinkClientFromStore(ctx, s)
	if err != nil {
		return nil
	}
	raw, err := client.Get(ctx, "/api/futures/prices/snapshot", map[string]string{"thscodes": code})
	if err != nil {
		return nil
	}
	var payload struct {
		Timestamp int64 `json:"timestamp"`
		Item      []struct {
			Code  string   `json:"thscode"`
			Price float64  `json:"last_price"`
			Prev  *float64 `json:"prev_settlement"`
		} `json:"item"`
	}
	if json.Unmarshal(raw, &payload) != nil || len(payload.Item) != 1 || payload.Item[0].Code != code || payload.Item[0].Price <= 0 {
		return nil
	}
	at := time.UnixMilli(payload.Timestamp).In(marketTZ)
	if !quoteFresh(at, time.Now(), day) {
		return nil
	}
	return map[string]any{"source": "hithink", "as_of": at, "price": payload.Item[0].Price, "prev_settlement": payload.Item[0].Prev}
}

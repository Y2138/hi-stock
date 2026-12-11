package llm

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/storage"
)

// 主题研究 Tool 集。
//
// 口径见 specs/主题研究/评审说明.md 第 3、4 节：
//   - calc_topic_metrics：代码硬算，读取本地 market.duckdb，调用 indicators.ComputeTopicMetrics；
//   - get_topic_history：读 research_daily_verdict，保证跨日分析连续；
//   - submit_topic_verdict：经 SubmissionTool 幂等落库，同日同标的重跑 revision_no + 1 留痕；
//   - get_daily_topic_results：一次性汇总当日全部启用主题的结论、较前日变化与任务终态；
//   - submit_topic_digest：写 research_daily_digest 并发送汇总邮件。
//
// 所有工具的作用域（交易日、可信截止、run id、分支）都由执行器注入，模型只能选择主题与标的。

// 主题研究工具名。
const (
	ToolCalcTopicMetrics      = "calc_topic_metrics"
	ToolGetTopicHistory       = "get_topic_history"
	ToolSubmitTopicVerdict    = "submit_topic_verdict"
	ToolGetDailyTopicResults  = "get_daily_topic_results"
	ToolSubmitTopicDigest     = "submit_topic_digest"
	topicMetricsEvidenceKind  = "topic_metrics"
	topicDigestSchemaVersion  = "v1"
	TopicVerdictSchemaVersion = "v1"
)

// 进场推荐度结论四档。
const (
	VerdictWorthEntry = "worth_entry"
	VerdictSmallTry   = "small_try"
	VerdictWatch      = "watch"
	VerdictAvoid      = "avoid"
)

// TopicVerdictValues 返回四档结论的合法取值。
func TopicVerdictValues() []string {
	return []string{VerdictWorthEntry, VerdictSmallTry, VerdictWatch, VerdictAvoid}
}

// validTopicVerdict reports whether v is one of the four verdicts.
func validTopicVerdict(v string) bool {
	return slices.Contains(TopicVerdictValues(), strings.TrimSpace(v))
}

// TopicScope 由执行器注入，模型无法覆盖。
type TopicScope struct {
	// TradeDate 是本次研究的目标交易日（收盘后研究使用当日）。
	TradeDate string
	// CutoffAt 是可信截止时点。
	CutoffAt time.Time
	// TargetTopicCodes 限制可查询的主题；为空表示全部启用主题。
	TargetTopicCodes []string
	// Submission 是 submit_topic_verdict 的回执作用域，由执行器注入 run id 与分支。
	Submission SubmissionScope
	// PersistDigest 由执行器注入：submit_topic_digest 落库并发送后调用的回调，
	// 便于执行器记录产物与事件。
	PersistDigest func(ctx context.Context, day, title, summaryMD string, highlights, missing []string) (map[string]any, error)
}

// TopicDayBar 是主题工具回读的日线（带来源时点）。
type TopicDayBar struct {
	Date      string
	Open      float64
	High      float64
	Low       float64
	Close     float64
	Volume    float64
	BarTime   time.Time
	FetchedAt time.Time
}

// topicVerdictSubmission 是 submit_topic_verdict 的校验后结构。
type topicVerdictSubmission struct {
	TopicCode      string            `json:"topic_code"`
	SymbolCode     string            `json:"symbol_code"`
	TradeDate      string            `json:"trade_date"`
	RecommendScore int               `json:"recommend_score"`
	Verdict        string            `json:"verdict"`
	ClosePrice     *float64          `json:"close_price"`
	MAPosition     string            `json:"ma_position"`
	TechScore      *int              `json:"tech_score"`
	RRSummary      string            `json:"rr_summary"`
	SummaryMD      string            `json:"summary_md"`
	Metrics        map[string]any    `json:"metrics"`
	FourDims       map[string]any    `json:"four_dims"`
	DataGaps       []string          `json:"data_gaps"`
	Evidence       []string          `json:"evidence_refs"`
	topicSymbolRow topicSymbolRecord `json:"-"`
}

type topicSymbolRecord struct {
	TopicCode  string
	SymbolCode string
	SymbolName string
	Industry   string
	Tradable   bool
}

// topicHistoryRow 是一日的主题结论。
type topicHistoryRow struct {
	TopicCode      string   `json:"topic_code"`
	TopicName      string   `json:"topic_name"`
	SymbolCode     string   `json:"symbol_code"`
	SymbolName     string   `json:"symbol_name"`
	TradeDate      string   `json:"trade_date"`
	RevisionNo     int      `json:"revision_no"`
	RecommendScore *int     `json:"recommend_score"`
	Verdict        string   `json:"verdict"`
	ClosePrice     *float64 `json:"close_price"`
	MAPosition     string   `json:"ma_position"`
	SummaryMD      string   `json:"summary_md"`
	RunID          int64    `json:"run_id"`
}

// TopicTools 组装主题研究的 5 个工具。
//
// readOnlyTools 是复用的只读事实工具（get_market_bars / get_market_coverage /
// get_commodity_macro / get_stock_profile / get_news），按名称从 DefaultReadOnlyTools
// 里挑出；search_experiences 由调用方自行追加，便于单独审计。
func TopicTools(store *storage.Store, scope TopicScope) []RegisteredTool {
	if store == nil || store.OLTP == nil {
		return nil
	}
	if scope.CutoffAt.IsZero() {
		scope.CutoffAt = time.Now()
	}
	china := time.FixedZone("CST", 8*3600)
	if scope.TradeDate == "" {
		scope.TradeDate = scope.CutoffAt.In(china).Format(time.DateOnly)
	}
	tradeDate := scope.TradeDate
	cutoff := scope.CutoffAt
	allowedTopic := func(code string) bool {
		if code == "" {
			return false
		}
		return len(scope.TargetTopicCodes) == 0 || slices.Contains(scope.TargetTopicCodes, code)
	}
	return []RegisteredTool{
		calcTopicMetricsTool(store, tradeDate, cutoff, allowedTopic),
		getTopicHistoryTool(store, tradeDate, cutoff, allowedTopic),
		submitTopicVerdictTool(store, tradeDate, scope.Submission),
		getDailyTopicResultsTool(store, tradeDate, cutoff, allowedTopic),
		submitTopicDigestTool(store, tradeDate, cutoff, scope.PersistDigest),
	}
}

// TopicDigestTool 单独暴露 submit_topic_digest，供汇总任务按需替换作用域。
func TopicDigestTool(store *storage.Store, tradeDate string, persist func(ctx context.Context, day, title, summaryMD string, highlights, missing []string) (map[string]any, error)) RegisteredTool {
	return submitTopicDigestTool(store, tradeDate, time.Now(), persist)
}

// topicBars 读取某标的在 targetDate 及以前的日线（升序）。
//
// 只取 cutoff 之前已落库的日线，并且每 (bar_date, adjustment) 只留最新一条，
// 避免混用不同复权基准。
func topicBars(ctx context.Context, db *sql.DB, code, targetDate string, cutoff time.Time, limit int) ([]TopicDayBar, error) {
	if limit <= 0 || limit > 400 {
		limit = 260
	}
	rows, err := db.QueryContext(ctx, `
		SELECT CAST(b.bar_date AS VARCHAR), b.open, b.high, b.low, b.close, b.volume, b.bar_time, b.fetched_at
		FROM (
			SELECT b.bar_date, b.open, b.high, b.low, b.close, b.volume, b.bar_time, b.fetched_at
			FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
			WHERE i.code = ? AND b.freq = 'day' AND b.bar_date <= CAST(? AS DATE)
			  AND b.fetched_at <= ? AND b.bar_time <= ? AND b.close > 0
			QUALIFY row_number() OVER (PARTITION BY b.bar_date, COALESCE(b.adjustment, '') ORDER BY b.fetched_at DESC, b.bar_time DESC) = 1
			ORDER BY b.bar_date DESC
			LIMIT ?
		) b
		ORDER BY b.bar_date ASC
	`, code, targetDate, cutoff, cutoff, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]TopicDayBar, 0, limit)
	for rows.Next() {
		var bar TopicDayBar
		var open, high, low, volume sql.NullFloat64
		var barTime, fetchedAt sql.NullTime
		if err := rows.Scan(&bar.Date, &open, &high, &low, &bar.Close, &volume, &barTime, &fetchedAt); err != nil {
			return nil, err
		}
		bar.Open, bar.High, bar.Low, bar.Volume = open.Float64, high.Float64, low.Float64, volume.Float64
		bar.BarTime, bar.FetchedAt = barTime.Time, fetchedAt.Time
		out = append(out, bar)
	}
	return out, rows.Err()
}

// toTopicBars 转成指标引擎入参。
func toTopicBars(bars []TopicDayBar) []indicators.TopicBar {
	out := make([]indicators.TopicBar, 0, len(bars))
	for _, bar := range bars {
		out = append(out, indicators.TopicBar{
			Date: bar.Date, Open: bar.Open, High: bar.High, Low: bar.Low, Close: bar.Close, Volume: bar.Volume,
		})
	}
	return out
}

// findTopicSymbol 读取单个标的配置，并校验它属于该主题。
func findTopicSymbol(ctx context.Context, db *sql.DB, topicCode, symbolCode string) (topicSymbolRecord, error) {
	var row topicSymbolRecord
	var tradable int
	err := db.QueryRowContext(ctx, `
		SELECT topic_code, symbol_code, symbol_name, COALESCE(industry_code, ''), COALESCE(tradable, 1)
		  FROM research_topic_symbol WHERE topic_code = ? AND symbol_code = ?
	`, topicCode, symbolCode).Scan(&row.TopicCode, &row.SymbolCode, &row.SymbolName, &row.Industry, &tradable)
	if err != nil {
		return row, err
	}
	row.Tradable = tradable != 0
	return row, nil
}

// topicIndustryCode 优先使用标的主行业，缺失时回落到主题行业指数。
func topicIndustryCode(ctx context.Context, db *sql.DB, topicCode, symbolIndustry string) string {
	if strings.TrimSpace(symbolIndustry) != "" {
		return symbolIndustry
	}
	var code string
	_ = db.QueryRowContext(ctx, `SELECT COALESCE(industry_index_code, '') FROM research_topic WHERE code = ?`, topicCode).Scan(&code)
	return code
}

// calcTopicMetricsTool 返回 calc_topic_metrics。
func calcTopicMetricsTool(store *storage.Store, tradeDate string, cutoff time.Time, allowedTopic func(string) bool) RegisteredTool {
	str := map[string]any{"type": "string"}
	return RegisteredTool{
		Version: ToolCalcTopicMetrics + "@v1",
		Spec: ToolSpec{
			Name: ToolCalcTopicMetrics,
			Description: "Compute deterministic topic metrics from local daily bars: technical trend score (0-100), MA20/MA60 position, " +
				"ATR14, the strong resistance target (confirmed 250-day high or dense-volume VWAP cluster), multi-level reference supports " +
				"with net-of-fee reward/risk, and explicit data gaps. Accepts either {topic_code, symbol_code} or {symbol_code, industry_code}. " +
				"Never estimate a missing value yourself: report the returned gaps.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"topic_code":    map[string]any{"type": "string", "description": "Topic code, e.g. copper / steel / pv. Omit when passing industry_code."},
					"symbol_code":   str,
					"industry_code": map[string]any{"type": "string", "description": "Main industry index code, e.g. 881168.TI. Only used when topic_code is omitted."},
					"target_date":   map[string]any{"type": "string", "description": "YYYY-MM-DD; defaults to the run's trade date."},
				},
				"required":             []string{"symbol_code"},
				"additionalProperties": false,
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct {
				TopicCode    string `json:"topic_code"`
				SymbolCode   string `json:"symbol_code"`
				IndustryCode string `json:"industry_code"`
				TargetDate   string `json:"target_date"`
			}
			if err := json.Unmarshal(raw, &args); err != nil {
				return nil, err
			}
			if strings.TrimSpace(args.SymbolCode) == "" {
				return nil, errors.New("symbol_code 必填")
			}
			wantDate := tradeDate
			if strings.TrimSpace(args.TargetDate) != "" {
				parsed, err := time.Parse(time.DateOnly, strings.TrimSpace(args.TargetDate))
				if err != nil {
					return nil, errors.New("target_date 必须是 YYYY-MM-DD")
				}
				if parsed.Format(time.DateOnly) > tradeDate {
					return nil, errors.New("target_date 不能晚于本次研究的交易日")
				}
				wantDate = parsed.Format(time.DateOnly)
			}
			symbol := strings.TrimSpace(args.SymbolCode)
			topic := strings.TrimSpace(args.TopicCode)
			industry := strings.TrimSpace(args.IndustryCode)
			var record topicSymbolRecord
			if topic != "" {
				if !allowedTopic(topic) {
					return nil, errors.New("topic_code 不在本次执行范围内")
				}
				row, err := findTopicSymbol(ctx, store.OLTP.Reader, topic, symbol)
				if err != nil {
					return nil, errors.New("标的不在该主题配置中")
				}
				record = row
				industry = topicIndustryCode(ctx, store.OLTP.Reader, topic, row.Industry)
			}
			stockBars, err := topicBars(ctx, store.OLAP.DB, symbol, wantDate, cutoff, 260)
			if err != nil {
				return nil, err
			}
			var industryBars []TopicDayBar
			if industry != "" {
				if industryBars, err = topicBars(ctx, store.OLAP.DB, industry, wantDate, cutoff, 260); err != nil {
					return nil, err
				}
			}
			metrics := indicators.ComputeTopicMetrics(toTopicBars(stockBars), toTopicBars(industryBars), wantDate)
			gaps := append([]string{}, metrics.DataGaps...)
			if industry == "" {
				gaps = append(gaps, "未配置主行业指数，相对强弱项按缺项处理")
			} else if len(industryBars) == 0 {
				gaps = append(gaps, "行业指数 "+industry+" 在目标日前没有可信日线")
			}
			if len(stockBars) == 0 {
				gaps = append(gaps, "标的 "+symbol+" 在目标日前没有可信日线")
			}
			payload := map[string]any{
				"symbol_code":   symbol,
				"symbol_name":   record.SymbolName,
				"topic_code":    topic,
				"industry_code": industry,
				"target_date":   wantDate,
				"tradable":      record.Tradable,
				"cutoff_at":     cutoff.UTC().Format(time.RFC3339Nano),
				"metrics":       metrics,
				"data_gaps":     gaps,
			}
			var asOf, available time.Time
			for _, bar := range stockBars {
				if bar.BarTime.After(asOf) {
					asOf = bar.BarTime
				}
				if bar.FetchedAt.After(available) {
					available = bar.FetchedAt
				}
			}
			if asOf.IsZero() {
				// No bars means no provenance: the hook rejects it rather than
				// letting the model reason on an empty payload.
				return nil, errors.New("标的 " + symbol + " 在 " + wantDate + " 之前没有任何可信日线，无法计算主题指标")
			}
			encoded, err := json.Marshal(stockBars)
			if err != nil {
				return nil, err
			}
			return EvidenceResult{
				Payload:     payload,
				AsOf:        asOf,
				AvailableAt: available,
				DataKind:    "historical_bar",
				Source:      "market_bar",
				DataVersion: fmt.Sprintf("sha256:%x", sha256.Sum256(encoded)),
				Gaps:        gaps,
			}, nil
		},
	}
}

// getTopicHistoryTool 返回 get_topic_history。
func getTopicHistoryTool(store *storage.Store, tradeDate string, cutoff time.Time, allowedTopic func(string) bool) RegisteredTool {
	return RegisteredTool{
		Version: ToolGetTopicHistory + "@v1",
		Kind:    ToolKindAction,
		Spec: ToolSpec{
			Name: ToolGetTopicHistory,
			Description: "Read the latest stored verdicts of every symbol in one topic for the N trading days before before_date " +
				"(default 5). Use it to keep today's call continuous with the previous analysis: compare today's recommend_score " +
				"and verdict with what was recorded before.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"topic_code":  map[string]any{"type": "string", "description": "Topic code, e.g. copper."},
					"before_date": map[string]any{"type": "string", "description": "YYYY-MM-DD; only earlier trade dates are returned. Defaults to the run's trade date."},
					"limit":       map[string]any{"type": "integer", "minimum": 1, "maximum": 30, "description": "How many earlier trade dates to return (default 5)."},
				},
				"required":             []string{"topic_code"},
				"additionalProperties": false,
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct {
				TopicCode  string `json:"topic_code"`
				BeforeDate string `json:"before_date"`
				Limit      int    `json:"limit"`
			}
			if err := json.Unmarshal(raw, &args); err != nil {
				return nil, err
			}
			topic := strings.TrimSpace(args.TopicCode)
			if !allowedTopic(topic) {
				return nil, errors.New("topic_code 不在本次执行范围内")
			}
			limit := args.Limit
			if limit <= 0 {
				limit = 5
			}
			if limit > 30 {
				return nil, errors.New("limit 最大 30")
			}
			before := tradeDate
			if strings.TrimSpace(args.BeforeDate) != "" {
				parsed, err := time.Parse(time.DateOnly, strings.TrimSpace(args.BeforeDate))
				if err != nil {
					return nil, errors.New("before_date 必须是 YYYY-MM-DD")
				}
				if parsed.Format(time.DateOnly) < tradeDate {
					before = parsed.Format(time.DateOnly)
				}
			}
			rows, err := queryTopicHistory(ctx, store, topic, before, limit)
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"topic_code":  topic,
				"before_date": before,
				"cutoff_at":   cutoff.UTC().Format(time.RFC3339Nano),
				"dates":       len(rows),
				"rows":        rows,
			}, nil
		},
	}
}

// queryTopicHistory 取 beforeDate 之前最近 limit 个交易日的结论（每个标的取最新 revision）。
func queryTopicHistory(ctx context.Context, store *storage.Store, topicCode, beforeDate string, limit int) ([]map[string]any, error) {
	rows, err := store.OLTP.Reader.QueryContext(ctx, `
		WITH recent AS (
			SELECT DISTINCT trade_date FROM research_daily_verdict
			 WHERE topic_code = ? AND trade_date < ?
			 ORDER BY trade_date DESC LIMIT ?
		)
		SELECT v.topic_code, COALESCE(t.name, ''), v.symbol_code, COALESCE(s.symbol_name, v.symbol_code),
		       v.trade_date, COALESCE(v.revision_no, 1), v.recommend_score, COALESCE(v.verdict, ''),
		       v.close_price, COALESCE(v.ma_position, ''), COALESCE(v.summary_md, ''), COALESCE(v.run_id, 0)
		  FROM research_daily_verdict v
		  JOIN recent r ON r.trade_date = v.trade_date
		  LEFT JOIN research_topic t ON t.code = v.topic_code
		  LEFT JOIN research_topic_symbol s ON s.topic_code = v.topic_code AND s.symbol_code = v.symbol_code
		 WHERE v.topic_code = ?
		   AND v.revision_no = (SELECT MAX(v2.revision_no) FROM research_daily_verdict v2
		                         WHERE v2.topic_code = v.topic_code AND v2.symbol_code = v.symbol_code AND v2.trade_date = v.trade_date)
		 ORDER BY v.trade_date DESC, s.sort_order, v.symbol_code
	`, topicCode, beforeDate, limit, topicCode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var row topicHistoryRow
		var score sql.NullInt64
		var closePrice sql.NullFloat64
		if err := rows.Scan(&row.TopicCode, &row.TopicName, &row.SymbolCode, &row.SymbolName, &row.TradeDate,
			&row.RevisionNo, &score, &row.Verdict, &closePrice, &row.MAPosition, &row.SummaryMD, &row.RunID); err != nil {
			return nil, err
		}
		if score.Valid {
			value := int(score.Int64)
			row.RecommendScore = &value
		}
		if closePrice.Valid {
			value := closePrice.Float64
			row.ClosePrice = &value
		}
		if text, err := store.Blobs.Resolve(row.SummaryMD); err == nil {
			row.SummaryMD = text
		}
		out = append(out, map[string]any{
			"topic_code":      row.TopicCode,
			"topic_name":      row.TopicName,
			"symbol_code":     row.SymbolCode,
			"symbol_name":     row.SymbolName,
			"trade_date":      row.TradeDate,
			"revision_no":     row.RevisionNo,
			"recommend_score": scoreValue(row.RecommendScore),
			"verdict":         row.Verdict,
			"close_price":     floatValue(row.ClosePrice),
			"ma_position":     row.MAPosition,
			"summary_md":      row.SummaryMD,
			"run_id":          row.RunID,
			"data_source":     "research_daily_verdict",
		})
	}
	return out, rows.Err()
}

// submitTopicVerdictTool 返回 submit_topic_verdict。
//
// 使用 SubmissionTool 包装：校验通过后先写 task_submission 回执，
// 再按 topic_code + symbol_code + trade_date 幂等落 research_daily_verdict，
// 同日重跑只增加 revision_no 留痕，不静默覆盖历史结论。
func submitTopicVerdictTool(store *storage.Store, tradeDate string, submission SubmissionScope) RegisteredTool {
	str := map[string]any{"type": "string", "minLength": 1, "maxLength": 4000}
	props := map[string]any{
		"topic_code":      map[string]any{"type": "string", "description": "Topic code this verdict belongs to."},
		"symbol_code":     map[string]any{"type": "string", "description": "A-share symbol, e.g. 601899.SH."},
		"trade_date":      map[string]any{"type": "string", "description": "YYYY-MM-DD; must be the run's trade date."},
		"recommend_score": map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "description": "Entry recommendation 1-100, the primary metric."},
		"verdict":         map[string]any{"type": "string", "enum": TopicVerdictValues()},
		"close_price":     map[string]any{"type": "number", "minimum": 0},
		"ma_position":     map[string]any{"type": "string", "description": "Position versus MA20/MA60, e.g. 30日线上方."},
		"tech_score":      map[string]any{"type": "integer", "minimum": 0, "maximum": 100},
		"rr_summary":      map[string]any{"type": "string", "description": "Net-of-fee reward/risk against the strong resistance target."},
		"summary_md":      map[string]any{"type": "string", "minLength": 1, "description": "Core conclusion in Markdown: price position, observation levels, invalidation."},
		"metrics":         map[string]any{"type": "object", "description": "Key numbers copied from calc_topic_metrics; never invent values."},
		"four_dims":       map[string]any{"type": "object", "description": "Fundamental / technical / news / reward-risk readings."},
		"data_gaps":       map[string]any{"type": "array", "items": str, "maxItems": 30},
		"evidence_refs":   map[string]any{"type": "array", "items": str, "maxItems": 30},
	}
	persist := func(ctx context.Context, value any) (any, error) {
		in, ok := value.(topicVerdictSubmission)
		if !ok {
			return nil, errors.New("invalid topic verdict submission")
		}
		revision, err := PersistTopicVerdict(ctx, store, submission, in)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"accepted":        true,
			"topic_code":      in.TopicCode,
			"symbol_code":     in.SymbolCode,
			"trade_date":      in.TradeDate,
			"revision_no":     revision,
			"verdict":         in.Verdict,
			"recommend_score": in.RecommendScore,
		}, nil
	}
	validate := func(raw json.RawMessage) (any, error) {
		var in topicVerdictSubmission
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, fmt.Errorf("提交格式错误：%w", err)
		}
		in.TopicCode = strings.TrimSpace(in.TopicCode)
		in.SymbolCode = strings.TrimSpace(in.SymbolCode)
		in.TradeDate = strings.TrimSpace(in.TradeDate)
		if in.TopicCode == "" || in.SymbolCode == "" {
			return nil, errors.New("topic_code 与 symbol_code 必填")
		}
		if in.TradeDate == "" {
			in.TradeDate = tradeDate
		}
		if in.TradeDate != tradeDate {
			return nil, fmt.Errorf("trade_date 必须是本次研究的交易日 %s", tradeDate)
		}
		if in.RecommendScore < 1 || in.RecommendScore > 100 {
			return nil, errors.New("recommend_score 必须在 1–100 之间")
		}
		in.Verdict = strings.TrimSpace(in.Verdict)
		if !validTopicVerdict(in.Verdict) {
			return nil, errors.New("verdict 只能是 worth_entry / small_try / watch / avoid")
		}
		if strings.TrimSpace(in.SummaryMD) == "" {
			return nil, errors.New("summary_md 不能为空")
		}
		symbol, err := findTopicSymbol(context.Background(), store.OLTP.Reader, in.TopicCode, in.SymbolCode)
		if err != nil {
			return nil, errors.New("标的不在该主题配置中")
		}
		if !symbol.Tradable && (in.Verdict == VerdictWorthEntry || in.Verdict == VerdictSmallTry) {
			return nil, errors.New("该标的无交易权限，只能给出 watch 观察结论")
		}
		if in.DataGaps == nil {
			in.DataGaps = []string{}
		}
		if in.Evidence == nil {
			in.Evidence = []string{}
		}
		if in.Metrics == nil {
			in.Metrics = map[string]any{}
		}
		if in.FourDims == nil {
			in.FourDims = map[string]any{}
		}
		in.topicSymbolRow = symbol
		return topicVerdictValue{Submission: in, persist: persist}, nil
	}
	// The tool is constructed before the scheduler has a run row in some paths
	// (unit checks, digest preview), so a missing scope must fail the call with a
	// clear error instead of surfacing the generic SubmissionTool refusal.
	if submission.RunID <= 0 || submission.TaskCode == "" {
		return RegisteredTool{Version: ToolSubmitTopicVerdict + "@v1", Spec: ToolSpec{
			Name:        ToolSubmitTopicVerdict,
			Description: "主题结论提交未配置运行上下文，请由主题任务调用。",
			Parameters:  map[string]any{"type": "object", "properties": props, "additionalProperties": false},
		}, Handler: func(context.Context, json.RawMessage) (any, error) {
			return nil, errors.New("提交工具缺少运行上下文（run_id / task_code），无法落库")
		}}
	}
	submission.SchemaVersion = TopicVerdictSchemaVersion
	if submission.Stage == "" {
		submission.Stage = "topic_verdict"
	}
	// SubmissionTool only records the receipt; the validated payload it produces
	// (a TopicVerdictValue) carries the persistence step that writes
	// research_daily_verdict, so the model never receives a bare receipt.
	return SubmissionTool(store, submission, ToolSpec{
		Name:        ToolSubmitTopicVerdict,
		Description: "Submit one symbol's topic verdict for the run's trade date. Call once per symbol after calc_topic_metrics and the other reads. Scores must come from the tools: do not invent numbers.",
		Parameters:  map[string]any{"type": "object", "properties": props, "required": []string{"topic_code", "symbol_code", "recommend_score", "verdict", "summary_md", "data_gaps"}, "additionalProperties": false},
	}, validate)
}

// PersistTopicVerdict 把校验通过的结论写入 research_daily_verdict。
//
// 幂等：同主题 + 标的 + 交易日已有记录时不覆盖，只把 revision_no 加一并新增一行，
// 保留上一次结论可追溯。返回新写入的 revision_no。
func PersistTopicVerdict(ctx context.Context, store *storage.Store, scope SubmissionScope, value topicVerdictSubmission) (int, error) {
	if store == nil || store.OLTP == nil || store.OLTP.Writer == nil {
		return 0, errors.New("sqlite store is not open")
	}
	metricsJSON, err := json.Marshal(value.Metrics)
	if err != nil {
		return 0, err
	}
	dimsJSON, err := json.Marshal(value.FourDims)
	if err != nil {
		return 0, err
	}
	gapsJSON, err := json.Marshal(value.DataGaps)
	if err != nil {
		return 0, err
	}
	var revision int
	err = store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		var runArg any
		if scope.RunID > 0 {
			runArg = scope.RunID
		}
		var maxRevision sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MAX(revision_no) FROM research_daily_verdict WHERE topic_code=? AND symbol_code=? AND trade_date=?`,
			value.TopicCode, value.SymbolCode, value.TradeDate).Scan(&maxRevision); err != nil {
			return err
		}
		revision = int(maxRevision.Int64) + 1
		if value.ClosePrice != nil {
			_, err = tx.ExecContext(ctx, `
				INSERT INTO research_daily_verdict
					(topic_code, symbol_code, trade_date, run_id, revision_no, close_price, ma_position, tech_score,
					 recommend_score, verdict, rr_summary, metrics_json, four_dims_json, summary_md, data_gaps_json)
				VALUES (?, ?, ?, COALESCE(?, 0), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`, value.TopicCode, value.SymbolCode, value.TradeDate, runArg, revision, *value.ClosePrice,
				value.MAPosition, value.TechScore, value.RecommendScore, value.Verdict, value.RRSummary,
				string(metricsJSON), string(dimsJSON), value.SummaryMD, string(gapsJSON))
			return err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO research_daily_verdict
				(topic_code, symbol_code, trade_date, run_id, revision_no, close_price, ma_position, tech_score,
				 recommend_score, verdict, rr_summary, metrics_json, four_dims_json, summary_md, data_gaps_json)
			VALUES (?, ?, ?, COALESCE(?, 0), ?, NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, value.TopicCode, value.SymbolCode, value.TradeDate, runArg, revision, value.MAPosition, value.TechScore,
			value.RecommendScore, value.Verdict, value.RRSummary, string(metricsJSON), string(dimsJSON), value.SummaryMD, string(gapsJSON))
		return err
	})
	if err != nil {
		return 0, err
	}
	return revision, nil
}

// topicVerdictValue 是主题结论提交的落库载荷：校验后的结构与写库函数。
//
// SubmissionTool 只负责 task_submission 回执，真正写入 research_daily_verdict
// 由执行器在回执成功后调用 Persist。
type topicVerdictValue struct {
	Submission topicVerdictSubmission
	persist    func(ctx context.Context, value any) (any, error)
}

// Persist 把已回执的结论写入 research_daily_verdict（同日重跑 revision_no + 1）。
func (v topicVerdictValue) Persist(ctx context.Context) (any, error) {
	if v.persist == nil {
		return nil, errors.New("topic verdict persistence is not configured")
	}
	return v.persist(ctx, v.Submission)
}

// TopicVerdictValue 是 topicVerdictValue 的导出别名，供执行器类型断言。
type TopicVerdictValue = topicVerdictValue

// MarshalJSON 让回执内容与工具返回值一致，避免调用方看到空对象。
func (v topicVerdictValue) MarshalJSON() ([]byte, error) {
	return json.Marshal(v.Submission)
}

// getDailyTopicResultsTool 返回 get_daily_topic_results。
func getDailyTopicResultsTool(store *storage.Store, tradeDate string, cutoff time.Time, allowedTopic func(string) bool) RegisteredTool {
	return RegisteredTool{
		Version: ToolGetDailyTopicResults + "@v1",
		Kind:    ToolKindAction,
		Spec: ToolSpec{
			Name: ToolGetDailyTopicResults,
			Description: "Read every enabled topic's latest verdicts for one trade date, the change of recommend_score / verdict versus the " +
				"previous trade date, and the terminal state of the topic research job runs (including failed and not-finished ones). " +
				"Call it first when writing the evening digest.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"trade_date": map[string]any{"type": "string", "description": "YYYY-MM-DD; defaults to the run's trade date."},
				},
				"additionalProperties": false,
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct {
				TradeDate string `json:"trade_date"`
			}
			if err := json.Unmarshal(raw, &args); err != nil {
				return nil, err
			}
			day := strings.TrimSpace(args.TradeDate)
			if day == "" {
				day = tradeDate
			}
			if _, err := time.Parse(time.DateOnly, day); err != nil {
				return nil, errors.New("trade_date 必须是 YYYY-MM-DD")
			}
			result, err := DailyTopicResults(ctx, store, day, allowedTopic)
			if err != nil {
				return nil, err
			}
			result["cutoff_at"] = cutoff.UTC().Format(time.RFC3339Nano)
			return result, nil
		},
	}
}

// DailyTopicResults 汇总某一交易日全部启用主题的结论、较前日变化与任务终态。
//
// allowedTopic 为空表示不限主题；digest 任务执行时传入全部启用主题代码。
func DailyTopicResults(ctx context.Context, store *storage.Store, day string, allowedTopic func(string) bool) (map[string]any, error) {
	topics, err := loadEnabledTopics(ctx, store)
	if err != nil {
		return nil, err
	}
	previous, err := previousTradeDate(ctx, store, day)
	if err != nil {
		return nil, err
	}
	topicViews := make([]map[string]any, 0, len(topics))
	missing := []string{}
	verdictTotal := 0
	for _, topic := range topics {
		if allowedTopic != nil && !allowedTopic(topic.Code) {
			continue
		}
		current, err := topicVerdictsForDate(ctx, store, topic.Code, day)
		if err != nil {
			return nil, err
		}
		previousRows := map[string]map[string]any{}
		if previous != "" {
			prev, err := topicVerdictsForDate(ctx, store, topic.Code, previous)
			if err != nil {
				return nil, err
			}
			for _, row := range prev {
				previousRows[asStringValue(row["symbol_code"])] = row
			}
		}
		rows := make([]map[string]any, 0, len(current))
		counts := map[string]int{VerdictWorthEntry: 0, VerdictSmallTry: 0, VerdictWatch: 0, VerdictAvoid: 0}
		topScore := 0
		for _, row := range current {
			verdictTotal++
			code := asStringValue(row["symbol_code"])
			change := map[string]any{"score_delta": nil, "verdict_change": nil, "previous_verdict": nil, "previous_score": nil}
			if before, ok := previousRows[code]; ok {
				if a, okA := intOf(row["recommend_score"]); okA {
					if b, okB := intOf(before["recommend_score"]); okB {
						delta := a - b
						change["score_delta"] = delta
						change["previous_score"] = b
					}
				}
				prevVerdict := asStringValue(before["verdict"])
				change["previous_verdict"] = prevVerdict
				if prevVerdict != "" && prevVerdict != asStringValue(row["verdict"]) {
					change["verdict_change"] = prevVerdict + "→" + asStringValue(row["verdict"])
				}
			}
			row["change"] = change
			if verdict, ok := row["verdict"].(string); ok {
				if _, exists := counts[verdict]; exists {
					counts[verdict]++
				}
			}
			if score, ok := intOf(row["recommend_score"]); ok && score > topScore {
				topScore = score
			}
			rows = append(rows, row)
		}
		if len(rows) == 0 {
			missing = append(missing, topic.Code)
		}
		topicViews = append(topicViews, map[string]any{
			"topic_code":     topic.Code,
			"topic_name":     topic.Name,
			"job_code":       topic.JobCode,
			"category":       topic.Category,
			"verdict_count":  len(rows),
			"verdict_counts": counts,
			"top_score":      topScore,
			"verdicts":       rows,
		})
	}
	runs, err := topicJobRunStates(ctx, store, day)
	if err != nil {
		return nil, err
	}
	unfinished := []string{}
	for _, run := range runs {
		status := asStringValue(run["status"])
		if status != "success" && status != "partial" && status != "failed" {
			unfinished = append(unfinished, asStringValue(run["job_code"]))
		}
	}
	return map[string]any{
		"trade_date":      day,
		"previous_date":   previous,
		"topics":          topicViews,
		"verdict_total":   verdictTotal,
		"job_runs":        runs,
		"missing_topics":  missing,
		"unfinished_jobs": unfinished,
	}, nil
}

// topicConfig 是 research_topic 的一行配置。
type topicConfig struct {
	Code     string
	JobCode  string
	BranchID string
	Category string
	Name     string
}

func loadEnabledTopics(ctx context.Context, store *storage.Store) ([]topicConfig, error) {
	rows, err := store.OLTP.Reader.QueryContext(ctx, `
		SELECT code, job_code, branch_id, category, name
		  FROM research_topic WHERE enabled = 1 ORDER BY sort_order, code
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []topicConfig
	for rows.Next() {
		var row topicConfig
		if err := rows.Scan(&row.Code, &row.JobCode, &row.BranchID, &row.Category, &row.Name); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// topicVerdictsForDate 取某主题某交易日每个标的的最新 revision。
func topicVerdictsForDate(ctx context.Context, store *storage.Store, topicCode, day string) ([]map[string]any, error) {
	rows, err := store.OLTP.Reader.QueryContext(ctx, `
		SELECT v.symbol_code, COALESCE(s.symbol_name, v.symbol_code), v.recommend_score, COALESCE(v.verdict, ''),
		       v.close_price, COALESCE(v.ma_position, ''), COALESCE(v.rr_summary, ''), COALESCE(v.summary_md, ''),
		       COALESCE(v.revision_no, 1), COALESCE(v.run_id, 0), COALESCE(s.tradable, 1)
		  FROM research_daily_verdict v
		  LEFT JOIN research_topic_symbol s ON s.topic_code = v.topic_code AND s.symbol_code = v.symbol_code
		 WHERE v.topic_code = ? AND v.trade_date = ?
		   AND v.revision_no = (SELECT MAX(v2.revision_no) FROM research_daily_verdict v2
		                         WHERE v2.topic_code = v.topic_code AND v2.symbol_code = v.symbol_code AND v2.trade_date = v.trade_date)
		 ORDER BY COALESCE(s.sort_order, 999), v.symbol_code
	`, topicCode, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var symbolCode, symbolName, verdict, maPosition, rrSummary, summary string
		var score sql.NullInt64
		var closePrice sql.NullFloat64
		var revision int
		var runID int64
		var tradable int
		if err := rows.Scan(&symbolCode, &symbolName, &score, &verdict, &closePrice, &maPosition, &rrSummary, &summary, &revision, &runID, &tradable); err != nil {
			return nil, err
		}
		resolved, err := store.Blobs.Resolve(summary)
		if err != nil {
			return nil, err
		}
		row := map[string]any{
			"symbol_code": symbolCode,
			"symbol_name": symbolName,
			"verdict":     verdict,
			"ma_position": maPosition,
			"rr_summary":  rrSummary,
			"summary_md":  resolved,
			"revision_no": revision,
			"run_id":      runID,
			"tradable":    tradable != 0,
		}
		if score.Valid {
			row["recommend_score"] = int(score.Int64)
		} else {
			row["recommend_score"] = nil
		}
		if closePrice.Valid {
			row["close_price"] = closePrice.Float64
		} else {
			row["close_price"] = nil
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// previousTradeDate 返回 day 之前最近的开市日。
func previousTradeDate(ctx context.Context, store *storage.Store, day string) (string, error) {
	var prev sql.NullString
	err := store.OLAP.DB.QueryRowContext(ctx, `
		SELECT COALESCE(CAST(MAX(trade_date) AS VARCHAR), '')
		  FROM market_trading_day WHERE is_open AND trade_date < CAST(? AS DATE)
	`, day).Scan(&prev)
	if err != nil {
		return "", err
	}
	return prev.String, nil
}

// topicJobRunStates 读取当日 5 个主题任务的 job_run 终态。
func topicJobRunStates(ctx context.Context, store *storage.Store, day string) ([]map[string]any, error) {
	codes := []string{"topic_nonferrous", "topic_steel", "topic_pv", "topic_livestock", "topic_electronics"}
	out := make([]map[string]any, 0, len(codes))
	for _, code := range codes {
		var id int64
		var status, log string
		var finished sql.NullString
		var gapsRaw string
		err := store.OLTP.Reader.QueryRowContext(ctx, `
			SELECT r.id, COALESCE(r.status, ''), COALESCE(r.log, ''), r.finished_at, COALESCE(r.data_gaps, '[]')
			  FROM job_run r JOIN job_definition d ON d.id = r.job_id
			 WHERE d.code = ? AND r.target_date = ?
			 ORDER BY r.id DESC LIMIT 1
		`, code, day).Scan(&id, &status, &log, &finished, &gapsRaw)
		row := map[string]any{"job_code": code, "found": false}
		if err == nil {
			gaps, _ := store.Blobs.Resolve(gapsRaw)
			var gapList []string
			_ = json.Unmarshal([]byte(gaps), &gapList)
			if gapList == nil {
				gapList = []string{}
			}
			row = map[string]any{
				"job_code":    code,
				"found":       true,
				"run_id":      id,
				"status":      status,
				"log":         log,
				"finished_at": finished.String,
				"data_gaps":   gapList,
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		out = append(out, row)
	}
	return out, nil
}

// submitTopicDigestTool 返回 submit_topic_digest。
func submitTopicDigestTool(store *storage.Store, tradeDate string, cutoff time.Time, persist func(ctx context.Context, day, title, summaryMD string, highlights, missing []string) (map[string]any, error)) RegisteredTool {
	str := map[string]any{"type": "string", "minLength": 1, "maxLength": 4000}
	_ = cutoff
	type digestSubmission struct {
		TradeDate  string   `json:"trade_date"`
		Title      string   `json:"title"`
		SummaryMD  string   `json:"summary_md"`
		Highlights []string `json:"highlights"`
		Missing    []string `json:"missing_topics"`
	}
	return RegisteredTool{
		Version: ToolSubmitTopicDigest + "@v1",
		Kind:    ToolKindAction,
		Spec: ToolSpec{
			Name: ToolSubmitTopicDigest,
			Description: "Persist the evening digest for the run's trade date and email it to the configured default recipients. " +
				"Same-day idempotent: when mail_status is already sent the call returns skipped without resending. " +
				"summary_md must use Markdown with the three sections: today's action list, cross-topic overview, anomalies and gaps.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"trade_date":     map[string]any{"type": "string", "description": "YYYY-MM-DD; must be the run's trade date."},
					"title":          str,
					"summary_md":     map[string]any{"type": "string", "minLength": 1},
					"highlights":     map[string]any{"type": "array", "items": str, "maxItems": 40},
					"missing_topics": map[string]any{"type": "array", "items": str, "maxItems": 40},
				},
				"required":             []string{"title", "summary_md"},
				"additionalProperties": false,
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var in digestSubmission
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, fmt.Errorf("提交格式错误：%w", err)
			}
			day := strings.TrimSpace(in.TradeDate)
			if day == "" {
				day = tradeDate
			}
			if _, err := time.Parse(time.DateOnly, day); err != nil {
				return nil, errors.New("trade_date 必须是 YYYY-MM-DD")
			}
			if day != tradeDate {
				return nil, fmt.Errorf("trade_date 必须是本次汇总的交易日 %s", tradeDate)
			}
			if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.SummaryMD) == "" {
				return nil, errors.New("title 与 summary_md 不能为空")
			}
			if in.Highlights == nil {
				in.Highlights = []string{}
			}
			if in.Missing == nil {
				in.Missing = []string{}
			}
			if len(in.Highlights) > 40 || len(in.Missing) > 40 {
				return nil, errors.New("highlights / missing_topics 最多 40 条")
			}
			if persist != nil {
				return persist(ctx, day, in.Title, in.SummaryMD, in.Highlights, in.Missing)
			}
			return SubmitTopicDigest(ctx, store, day, in.Title, in.SummaryMD, in.Highlights, in.Missing)
		},
	}
}

// SubmitTopicDigest 写入 research_daily_digest 并按邮件状态幂等发送。
//
// summary_md == "" 时只做落库（例如汇总员还没写完），不发送邮件。
func SubmitTopicDigest(ctx context.Context, store *storage.Store, day, title, summaryMD string, highlights, missing []string) (map[string]any, error) {
	return SubmitTopicDigestWithRun(ctx, store, 0, day, title, summaryMD, highlights, missing)
}

// SubmitTopicDigestWithRun 与 SubmitTopicDigest 相同，并记录产生这份汇总的运行号；
// runID <= 0 时保留库里已有运行号，不清空历史。
func SubmitTopicDigestWithRun(ctx context.Context, store *storage.Store, runID int64, day, title, summaryMD string, highlights, missing []string) (map[string]any, error) {
	if store == nil || store.OLTP == nil || store.OLTP.Writer == nil {
		return nil, errors.New("sqlite store is not open")
	}
	highlightsJSON, err := json.Marshal(highlights)
	if err != nil {
		return nil, err
	}
	missingJSON, err := json.Marshal(missing)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	var status, mailStatus, mailErr string
	var mailSentAt sql.NullString
	err = store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		var existingStatus string
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(mail_status, 'pending') FROM research_daily_digest WHERE trade_date = ?`, day).Scan(&existingStatus)
		switch {
		case err == nil && existingStatus == "sent":
			// 已发过邮件：正文不再改写，但本次汇总运行号仍要回填，
			// 否则简报条的 #run_id 永远为空、点不开全局执行抽屉。
			if runID > 0 {
				if _, err := tx.ExecContext(ctx,
					`UPDATE research_daily_digest SET run_id = ? WHERE trade_date = ? AND COALESCE(run_id, 0) = 0`,
					runID, day); err != nil {
					return err
				}
			}
			mailStatus = "sent"
			return nil
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO research_daily_digest (trade_date, run_id, title, summary_md, highlights_json, missing_topics_json, mail_status, created_at, updated_at)
			VALUES (?, MAX(?, 0), ?, ?, ?, ?, 'pending', ?, ?)
			ON CONFLICT(trade_date) DO UPDATE SET
			  run_id = CASE WHEN excluded.run_id > 0 THEN excluded.run_id ELSE research_daily_digest.run_id END,
			  title = excluded.title,
			  summary_md = excluded.summary_md,
			  highlights_json = excluded.highlights_json,
			  missing_topics_json = excluded.missing_topics_json,
			  updated_at = excluded.updated_at
			  WHERE research_daily_digest.mail_status != 'sent'
		`, day, runID, title, summaryMD, string(highlightsJSON), string(missingJSON), now, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	if mailStatus == "sent" {
		return map[string]any{"trade_date": day, "mail_status": "sent", "skipped": true, "reason": "当日汇总邮件已发送"}, nil
	}
	subject := strings.TrimSpace(title)
	if subject == "" {
		subject = "主题研究晚间汇总 " + day
	}
	sendErr := SendTopicDigestMail(ctx, store, subject, summaryMD)
	status = "sent"
	if sendErr != nil {
		status = "failed"
	} else {
		mailSentAt.String = time.Now().UTC().Format(time.RFC3339Nano)
	}
	_, err = store.OLTP.Exec(ctx, `
		UPDATE research_daily_digest
		   SET mail_status = ?, mail_sent_at = NULLIF(?, ''), mail_error = ?, updated_at = ?
		 WHERE trade_date = ?
	`, status, mailSentAt.String, truncateMailError(sendErr), time.Now().UTC().Format(time.RFC3339Nano), day)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"trade_date": day, "mail_status": status, "subject": subject}
	if sendErr != nil {
		mailErr = sendErr.Error()
		out["mail_error"] = mailErr
	}
	return out, nil
}

// truncateMailError 把邮件错误压到 300 字符以内，避免把长正文写进日志表。
func truncateMailError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if len([]rune(msg)) > 300 {
		return string([]rune(msg)[:300])
	}
	return msg
}

// TopicDigestMailer 是主题汇总的邮件发送函数，由 scheduler 包在初始化时注入，
// 避免 storage/llm 包反向依赖 SMTP 配置加载。
var TopicDigestMailer func(ctx context.Context, store *storage.Store, subject, body string) error

// SendTopicDigestMail 调用注入的发信实现；未注入时返回明确的失败原因。
func SendTopicDigestMail(ctx context.Context, store *storage.Store, subject, body string) error {
	if TopicDigestMailer == nil {
		return errors.New("邮件发送能力未接入")
	}
	return TopicDigestMailer(ctx, store, subject, body)
}

// asStringValue 把任意 map 值读成字符串。
func asStringValue(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case nil:
		return ""
	default:
		return fmt.Sprintf("%v", v)
	}
}

// intOf 把任意 map 值读成整数。
func intOf(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	case json.Number:
		n, err := v.Int64()
		return int(n), err == nil
	default:
		return 0, false
	}
}

// scoreValue 把可选分数转成 JSON 友好值（nil 表示缺项）。
func scoreValue(value *int) any {
	if value == nil {
		return nil
	}
	return *value
}

// floatValue 把可选浮点转成 JSON 友好值（nil 表示缺项）。
func floatValue(value *float64) any {
	if value == nil {
		return nil
	}
	return *value
}

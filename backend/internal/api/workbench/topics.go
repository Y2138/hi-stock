package workbench

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"hi-stock/backend/internal/httpserver"
)

// 主题研究领域接口。
//
// 口径见 specs/主题研究/评审说明.md 第 4 节：
//   - GET /api/workbench/topics：主题列表（最新交易日摘要 + 当日汇总简报）；
//   - GET /api/workbench/topics/{code}：单主题结论、推荐度历史序列与归一化走势数据；
//   - POST /api/workbench/topics/{code}/run：手动触发该主题所属任务；
//   - GET /api/workbench/topics/digest：指定日期的汇总简报与邮件状态。
//
// 接口只读本地 SQLite / DuckDB 事实，不发起外部取数；写入只发生在手动触发时，
// 且统一走 scheduler 的 job_run 记录，前端可直接打开全局执行抽屉。

const (
	topicHistoryDays     = 60
	topicListHistoryDays = 60
)

// topicVerdictRow 是 research_daily_verdict 的一行（已解析 Blob 引用）。
type topicVerdictRow struct {
	TopicCode      string          `json:"topic_code"`
	SymbolCode     string          `json:"symbol_code"`
	SymbolName     string          `json:"symbol_name"`
	TradeDate      string          `json:"trade_date"`
	RunID          int64           `json:"run_id"`
	RevisionNo     int             `json:"revision_no"`
	ClosePrice     *float64        `json:"close_price"`
	MAPosition     string          `json:"ma_position"`
	TechScore      *int            `json:"tech_score"`
	RecommendScore *int            `json:"recommend_score"`
	Verdict        string          `json:"verdict"`
	RRSummary      string          `json:"rr_summary"`
	SummaryMD      string          `json:"summary_md"`
	Metrics        json.RawMessage `json:"metrics"`
	FourDims       json.RawMessage `json:"four_dims"`
	DataGaps       []string        `json:"data_gaps"`
	Tradable       bool            `json:"tradable"`
	AnchorType     string          `json:"anchor_type"`
	AnchorNote     string          `json:"anchor_note"`
}

// topicDigestView 是 research_daily_digest 的对外结构。
type topicDigestView struct {
	TradeDate  string          `json:"trade_date"`
	RunID      string          `json:"run_id"`
	Title      string          `json:"title"`
	SummaryMD  string          `json:"summary_md"`
	Highlights json.RawMessage `json:"highlights"`
	Missing    json.RawMessage `json:"missing_topics"`
	MailStatus string          `json:"mail_status"`
	MailError  *string         `json:"mail_error"`
	MailSentAt string          `json:"mail_sent_at"`
	UpdatedAt  string          `json:"updated_at"`
}

// topicListItem 是主题列表的一行。
type topicListItem struct {
	TopicCode      string                  `json:"topic_code"`
	Name           string                  `json:"name"`
	JobCode        string                  `json:"job_code"`
	BranchID       string                  `json:"branch_id"`
	Category       string                  `json:"category"`
	DriverMode     string                  `json:"driver_mode"`
	SpreadFormula  string                  `json:"spread_formula"`
	CommodityCodes []string                `json:"commodity_codes"`
	IndustryIndex  string                  `json:"industry_index_code"`
	SymbolCount    int                     `json:"symbol_count"`
	LatestDate     string                  `json:"latest_date"`
	TopScore       *int                    `json:"top_score"`
	VerdictCounts  map[string]int          `json:"verdict_counts"`
	VerdictCount   int                     `json:"verdict_count"`
	LatestRunID    string                  `json:"latest_run_id"`
	RunStatus      string                  `json:"run_status"`
	ScoreSeries    []topicScorePoint       `json:"score_series"`
	LatestMetrics  *cyclicalMetricsSummary `json:"latest_metrics"`
	LatestReport   *cyclicalReportView     `json:"latest_report"`
}

// topicScorePoint 是推荐度折线图的一个点（每个交易日取该主题当日最高分）。
type topicScorePoint struct {
	Date  string `json:"date"`
	Score int    `json:"score"`
}

// topicDetailView 是单主题详情。
type topicDetailView struct {
	TopicCode      string                      `json:"topic_code"`
	Name           string                      `json:"name"`
	JobCode        string                      `json:"job_code"`
	Category       string                      `json:"category"`
	DriverMode     string                      `json:"driver_mode"`
	SpreadFormula  string                      `json:"spread_formula"`
	Enabled        bool                        `json:"enabled"`
	IndustryIndex  string                      `json:"industry_index_code"`
	CommodityCodes []string                    `json:"commodity_codes"`
	FocusPrompt    string                      `json:"focus_prompt"`
	Date           string                      `json:"date"`
	AvailableDates []string                    `json:"available_dates"`
	Symbols        []topicSymbolView           `json:"symbols"`
	Verdicts       []topicVerdictRow           `json:"verdicts"`
	RunID          string                      `json:"run_id"`
	RunStatus      string                      `json:"run_status"`
	ScoreHistory   []topicScorePoint           `json:"score_history"`
	ScoreSeries    []topicScoreSeries          `json:"score_series"`
	Trends         []topicTrendSeries          `json:"trends"`
	Gaps           []string                    `json:"gaps"`
	LatestMetrics  json.RawMessage             `json:"latest_metrics"`
	MetricsDate    string                      `json:"metrics_date"`
	Report         *cyclicalReportView         `json:"report"`
	HistoryReports []cyclicalReportHistoryItem `json:"history_reports"`
	WatchCodes     []string                    `json:"watch_codes"`
}

// topicSymbolView 是主题标的配置。
type topicSymbolView struct {
	SymbolCode string `json:"symbol_code"`
	SymbolName string `json:"symbol_name"`
	Industry   string `json:"industry_code"`
	AnchorType string `json:"anchor_type"`
	AnchorNote string `json:"anchor_note"`
	ChainRole  string `json:"chain_role"`
	Tradable   bool   `json:"tradable"`
}

// topicScoreSeries 是某个标的的推荐度历史序列。
type topicScoreSeries struct {
	SymbolCode string            `json:"symbol_code"`
	SymbolName string            `json:"symbol_name"`
	Points     []topicScorePoint `json:"points"`
}

// topicTrendSeries 是归一化走势所需的一条收盘序列。
type topicTrendSeries struct {
	Code     string    `json:"code"`
	Name     string    `json:"name"`
	Kind     string    `json:"kind"`
	Dates    []string  `json:"dates"`
	Close    []float64 `json:"close"`
	Base     *float64  `json:"base"`
	Norm     []float64 `json:"norm"`
	Tradable bool      `json:"tradable"`
}

// topicRoute 处理 /api/workbench/topics 与 /api/workbench/topics/{code}。
//
// Go 1.22 的 ServeMux 会优先匹配更具体的 {code} 通配，但 /topics/digest 与
// /topics/{code} 同级，因此在处理器内部按 code 值分派，保证两条路由都可用。
func (w *Workbench) topicsList(_ http.ResponseWriter, r *http.Request) (any, error) {
	ctx := r.Context()
	day := strings.TrimSpace(r.URL.Query().Get("date"))
	if day != "" && !validDate(day) {
		return nil, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
	}
	topics, err := w.loadTopicConfigs(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]topicListItem, 0, len(topics))
	latestDay := ""
	metricsDate := ""
	for _, topic := range topics {
		commCodes := []string{}
		if topic.RawCommodityJSON != "" {
			_ = json.Unmarshal([]byte(topic.RawCommodityJSON), &commCodes)
		}
		item := topicListItem{
			TopicCode: topic.Code, Name: topic.Name, JobCode: topic.JobCode, BranchID: topic.BranchID,
			Category: topic.Category, DriverMode: topic.DriverMode, SpreadFormula: topic.SpreadFormula,
			CommodityCodes: commCodes, IndustryIndex: topic.IndustryIndex,
			VerdictCounts: map[string]int{"worth_entry": 0, "small_try": 0, "watch": 0, "avoid": 0},
			ScoreSeries:   []topicScorePoint{},
		}
		symbols, err := w.loadTopicSymbols(ctx, topic.Code)
		if err != nil {
			return nil, err
		}
		item.SymbolCount = len(symbols)
		if m, err := w.loadCyclicalMetricsSummary(ctx, topic.Code, day); err == nil && m != nil {
			item.LatestMetrics = m
			if m.TradeDate > metricsDate {
				metricsDate = m.TradeDate
			}
		}
		if rep, err := w.loadCyclicalReport(ctx, topic.Code, day); err == nil && rep != nil {
			item.LatestReport = rep
		}
		targetDay := day
		if targetDay == "" {
			if item.LatestReport != nil && item.LatestReport.TradeDate != "" {
				targetDay = item.LatestReport.TradeDate
			} else if item.LatestMetrics != nil && item.LatestMetrics.TradeDate != "" {
				targetDay = item.LatestMetrics.TradeDate
			} else {
				targetDay, err = w.topicLatestVerdictDate(ctx, topic.Code)
				if err != nil {
					return nil, err
				}
			}
		}
		item.LatestDate = targetDay
		if targetDay != "" {
			rows, err := w.loadTopicVerdicts(ctx, topic.Code, targetDay)
			if err != nil {
				return nil, err
			}
			for _, row := range rows {
				item.VerdictCount++
				if _, ok := item.VerdictCounts[row.Verdict]; ok {
					item.VerdictCounts[row.Verdict]++
				}
				if row.RecommendScore != nil && (item.TopScore == nil || *row.RecommendScore > *item.TopScore) {
					value := *row.RecommendScore
					item.TopScore = &value
				}
			}
			series, err := w.topicScoreSeriesByDay(ctx, topic.Code, topicListHistoryDays)
			if err != nil {
				return nil, err
			}
			item.ScoreSeries = series
		}
		runID, status, err := w.topicLatestRun(ctx, topic.JobCode, targetDay)
		if err != nil {
			return nil, err
		}
		if item.LatestReport != nil && item.LatestReport.RunID != "" {
			item.LatestRunID = item.LatestReport.RunID
		} else if runID > 0 {
			item.LatestRunID = strconvFormat(runID)
		} else if targetDay != "" {
			var legacyRunID int64
			_ = w.store.OLTP.Reader.QueryRowContext(ctx, `
				SELECT COALESCE(MAX(run_id), 0) FROM research_daily_verdict WHERE topic_code = ? AND trade_date = ?
			`, topic.Code, targetDay).Scan(&legacyRunID)
			if legacyRunID > 0 {
				item.LatestRunID = strconvFormat(legacyRunID)
			}
		}
		item.RunStatus = status
		if targetDay > latestDay {
			latestDay = targetDay
		}
		items = append(items, item)
	}
	digestDay := day
	if digestDay == "" {
		if metricsDate != "" {
			digestDay = metricsDate
		} else if latestDay != "" {
			digestDay = latestDay
		} else {
			digestDay, _ = w.topicLatestDigestDate(ctx)
		}
	}
	digest, err := w.loadTopicDigest(ctx, digestDay)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"date":         digestDay,
		"metrics_date": metricsDate,
		"topics":       items,
		"digest":       digest,
	}, nil
}

// topicsDetail 处理 GET /api/workbench/topics/{code}。
func (w *Workbench) topicsDetail(_ http.ResponseWriter, r *http.Request) (any, error) {
	code := topicCodeParam(r)
	if code == "" {
		return nil, httpserver.NotFound("主题不存在")
	}
	dateParam := strings.TrimSpace(r.URL.Query().Get("date"))
	if dateParam != "" && !validDate(dateParam) {
		return nil, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
	}
	ctx := r.Context()
	topic, err := w.loadTopicConfig(ctx, code)
	if err != nil {
		return nil, err
	}
	if topic == nil {
		return nil, httpserver.NotFound("主题不存在：" + code)
	}
	view := topicDetailView{
		TopicCode: topic.Code, Name: topic.Name, JobCode: topic.JobCode, Category: topic.Category,
		DriverMode: topic.DriverMode, SpreadFormula: topic.SpreadFormula, Enabled: topic.Enabled,
		IndustryIndex: topic.IndustryIndex, CommodityCodes: topic.CommodityCodes, FocusPrompt: topic.FocusPrompt,
		AvailableDates: []string{}, Symbols: []topicSymbolView{}, Verdicts: []topicVerdictRow{},
		ScoreHistory: []topicScorePoint{}, ScoreSeries: []topicScoreSeries{}, Trends: []topicTrendSeries{}, Gaps: []string{},
		HistoryReports: []cyclicalReportHistoryItem{}, WatchCodes: []string{},
	}
	if topic.RawCommodityJSON != "" {
		_ = json.Unmarshal([]byte(topic.RawCommodityJSON), &view.CommodityCodes)
		if view.CommodityCodes == nil {
			view.CommodityCodes = []string{}
		}
		topic.CommodityCodes = view.CommodityCodes
	}
	symbols, err := w.loadTopicSymbols(ctx, topic.Code)
	if err != nil {
		return nil, err
	}
	for _, symbol := range symbols {
		view.Symbols = append(view.Symbols, symbol)
	}
	day := dateParam
	legacyDates, err := w.topicVerdictDates(ctx, topic.Code, topicHistoryDays)
	if err != nil {
		return nil, err
	}
	dates, err := w.mergeCyclicalDates(ctx, topic.Code, legacyDates, topicHistoryDays)
	if err != nil {
		return nil, err
	}
	view.AvailableDates = dates
	if day == "" {
		if len(dates) > 0 {
			day = dates[0]
		} else {
			day, err = w.topicLatestRunDate(ctx, topic.JobCode)
			if err != nil {
				return nil, err
			}
		}
	}
	view.Date = day
	if metricsRaw, mDate, err := w.loadCyclicalMetricsFull(ctx, topic.Code, day); err == nil && metricsRaw != nil {
		view.LatestMetrics = metricsRaw
		view.MetricsDate = mDate
	}
	if rep, err := w.loadCyclicalReport(ctx, topic.Code, day); err == nil && rep != nil {
		view.Report = rep
	}
	if hist, err := w.loadCyclicalHistoryReports(ctx, topic.Code, 8); err == nil {
		view.HistoryReports = hist
	}
	view.WatchCodes = w.loadActiveWatchCodes(ctx)
	if day != "" {
		verdicts, err := w.loadTopicVerdicts(ctx, topic.Code, day)
		if err != nil {
			return nil, err
		}
		view.Verdicts = verdicts
	}
	runID, status, err := w.topicLatestRun(ctx, topic.JobCode, day)
	if err != nil {
		return nil, err
	}
	if view.Report != nil && view.Report.RunID != "" {
		view.RunID = view.Report.RunID
	} else if runID > 0 {
		view.RunID = strconvFormat(runID)
	}
	view.RunStatus = status
	history, err := w.topicScoreSeries(ctx, topic.Code, topicHistoryDays)
	if err != nil {
		return nil, err
	}
	view.ScoreSeries = history
	for _, series := range history {
		if series.SymbolCode == "" {
			view.ScoreHistory = series.Points
			continue
		}
	}
	if view.ScoreHistory == nil {
		view.ScoreHistory = []topicScorePoint{}
	}
	trends, gaps, err := w.topicTrendSeries(ctx, topic, symbols, day)
	if err != nil {
		return nil, err
	}
	view.Trends = trends
	view.Gaps = gaps
	return view, nil
}

// topicsRun 处理 POST /api/workbench/topics/{code}/run。
func (w *Workbench) topicsRun(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	code := topicCodeParam(r)
	if code == "" {
		return 0, nil, httpserver.NotFound("主题不存在")
	}
	ctx := r.Context()
	topic, err := w.loadTopicConfig(ctx, code)
	if err != nil {
		return 0, nil, err
	}
	if topic == nil {
		return 0, nil, httpserver.NotFound("主题不存在：" + code)
	}
	var body struct {
		Date string `json:"date"`
	}
	if r.ContentLength > 0 {
		if err := httpserver.ReadJSON(r, &body); err != nil {
			return 0, nil, err
		}
	}
	day := strings.TrimSpace(body.Date)
	if day != "" && !validDate(day) {
		return 0, nil, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
	}
	if day == "" {
		day = beijingDate(w.now())
	}
	if result, called, err := w.callTrigger(ctx, "topics.run", map[string]any{
		"date": day, "topic_code": topic.Code, "job_code": topic.JobCode,
	}); err != nil {
		return 0, nil, err
	} else if called {
		value := triggerMap(result)
		return http.StatusCreated, map[string]any{
			"run_id":     asString(value["run_id"]),
			"job_code":   topic.JobCode,
			"topic_code": topic.Code,
			"date":       day,
			"status":     asString(value["status"]),
			"reused":     value["reused"],
			"run_table":  asString(value["run_table"]),
		}, nil
	}
	return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "EXECUTOR_NOT_CONFIGURED", Message: "主题研究任务没有接入执行器"}
}

// topicsDigest 处理 GET /api/workbench/topics/digest。
func (w *Workbench) topicsDigest(_ http.ResponseWriter, r *http.Request) (any, error) {
	day := strings.TrimSpace(r.URL.Query().Get("date"))
	if day != "" && !validDate(day) {
		return nil, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
	}
	if day == "" {
		latest, err := w.topicLatestDigestDate(r.Context())
		if err != nil {
			return nil, err
		}
		day = latest
	}
	if day == "" {
		return map[string]any{"date": "", "digest": nil}, nil
	}
	digest, err := w.loadTopicDigest(r.Context(), day)
	if err != nil {
		return nil, err
	}
	return map[string]any{"date": day, "digest": digest}, nil
}

// topicCodeParam 读取顶层通配的 {code}；/topics/digest 走专用路由，因此
// 这里不需要再排除静态子路径。
func topicCodeParam(r *http.Request) string {
	return strings.TrimSpace(r.PathValue("code"))
}

// topicConfigRow 是 research_topic 的配置行。
type topicConfigRow struct {
	Code             string
	Name             string
	JobCode          string
	BranchID         string
	Category         string
	DriverMode       string
	SpreadFormula    string
	Enabled          bool
	IndustryIndex    string
	RawCommodityJSON string
	CommodityCodes   []string
	FocusPrompt      string
	SymbolCount      int
}

func (w *Workbench) loadTopicConfigs(ctx context.Context) ([]topicConfigRow, error) {
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `
		SELECT code, name, job_code, branch_id, category, COALESCE(driver_mode, 'futures'),
		       COALESCE(spread_formula, ''), COALESCE(enabled, 1), COALESCE(industry_index_code, ''),
		       COALESCE(commodity_codes_json, '[]'), COALESCE(focus_prompt, '')
		  FROM research_topic WHERE enabled = 1 ORDER BY sort_order, code
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []topicConfigRow
	for rows.Next() {
		var row topicConfigRow
		var enabled int
		if err := rows.Scan(&row.Code, &row.Name, &row.JobCode, &row.BranchID, &row.Category,
			&row.DriverMode, &row.SpreadFormula, &enabled, &row.IndustryIndex, &row.RawCommodityJSON, &row.FocusPrompt); err != nil {
			return nil, err
		}
		row.Enabled = enabled != 0
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if resolved, err := w.store.Blobs.Resolve(out[i].FocusPrompt); err == nil {
			out[i].FocusPrompt = resolved
		}
	}
	return out, nil
}

func (w *Workbench) loadTopicConfig(ctx context.Context, code string) (*topicConfigRow, error) {
	var row topicConfigRow
	var enabled int
	err := w.store.OLTP.Reader.QueryRowContext(ctx, `
		SELECT code, name, job_code, branch_id, category, COALESCE(driver_mode, 'futures'),
		       COALESCE(spread_formula, ''), COALESCE(enabled, 1), COALESCE(industry_index_code, ''),
		       COALESCE(commodity_codes_json, '[]'), COALESCE(focus_prompt, '')
		  FROM research_topic WHERE code = ?
	`, code).Scan(&row.Code, &row.Name, &row.JobCode, &row.BranchID, &row.Category,
		&row.DriverMode, &row.SpreadFormula, &enabled, &row.IndustryIndex, &row.RawCommodityJSON, &row.FocusPrompt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	row.Enabled = enabled != 0
	if resolved, err := w.store.Blobs.Resolve(row.FocusPrompt); err == nil {
		row.FocusPrompt = resolved
	}
	return &row, nil
}

func (w *Workbench) loadTopicSymbols(ctx context.Context, topicCode string) ([]topicSymbolView, error) {
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `
		SELECT symbol_code, symbol_name, COALESCE(industry_code, ''), COALESCE(anchor_type, 'none'),
		       COALESCE(anchor_note, ''), COALESCE(chain_role, 'integrated_leader'), COALESCE(tradable, 1)
		  FROM research_topic_symbol WHERE topic_code = ? ORDER BY sort_order, symbol_code
	`, topicCode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []topicSymbolView
	for rows.Next() {
		var symbol topicSymbolView
		var tradable int
		if err := rows.Scan(&symbol.SymbolCode, &symbol.SymbolName, &symbol.Industry, &symbol.AnchorType, &symbol.AnchorNote, &symbol.ChainRole, &tradable); err != nil {
			return nil, err
		}
		symbol.Tradable = tradable != 0
		if resolved, err := w.store.Blobs.Resolve(symbol.AnchorNote); err == nil {
			symbol.AnchorNote = resolved
		}
		out = append(out, symbol)
	}
	return out, rows.Err()
}

// topicVerdictDates 返回主题最近 limit 个有结论的交易日（倒序）。
func (w *Workbench) topicVerdictDates(ctx context.Context, topicCode string, limit int) ([]string, error) {
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `
		SELECT DISTINCT trade_date FROM research_daily_verdict
		 WHERE topic_code = ? ORDER BY trade_date DESC LIMIT ?
	`, topicCode, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var day string
		if err := rows.Scan(&day); err != nil {
			return nil, err
		}
		out = append(out, day)
	}
	return out, rows.Err()
}

func (w *Workbench) topicLatestVerdictDate(ctx context.Context, topicCode string) (string, error) {
	var day sql.NullString
	err := w.store.OLTP.Reader.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(trade_date), '') FROM research_daily_verdict WHERE topic_code = ?
	`, topicCode).Scan(&day)
	if err != nil {
		return "", err
	}
	return day.String, nil
}

// loadTopicVerdicts 读取某主题某日每个标的最新 revision。
func (w *Workbench) loadTopicVerdicts(ctx context.Context, topicCode, day string) ([]topicVerdictRow, error) {
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `
		SELECT v.topic_code, v.symbol_code, COALESCE(s.symbol_name, v.symbol_code), v.trade_date,
		       COALESCE(v.run_id, 0), COALESCE(v.revision_no, 1), v.close_price, COALESCE(v.ma_position, ''),
		       v.tech_score, v.recommend_score, COALESCE(v.verdict, 'watch'), COALESCE(v.rr_summary, ''),
		       COALESCE(v.summary_md, ''), COALESCE(v.metrics_json, '{}'), COALESCE(v.four_dims_json, '{}'),
		       COALESCE(v.data_gaps_json, '[]'), COALESCE(s.tradable, 1), COALESCE(s.anchor_type, 'none'),
		       COALESCE(s.anchor_note, '')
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
	out := []topicVerdictRow{}
	for rows.Next() {
		var row topicVerdictRow
		var closePrice sql.NullFloat64
		var techScore, score sql.NullInt64
		var summary, metrics, dims, gapsRaw, anchorNote string
		var tradable int
		if err := rows.Scan(&row.TopicCode, &row.SymbolCode, &row.SymbolName, &row.TradeDate, &row.RunID,
			&row.RevisionNo, &closePrice, &row.MAPosition, &techScore, &score, &row.Verdict, &row.RRSummary,
			&summary, &metrics, &dims, &gapsRaw, &tradable, &row.AnchorType, &anchorNote); err != nil {
			return nil, err
		}
		if closePrice.Valid {
			value := closePrice.Float64
			row.ClosePrice = &value
		}
		if techScore.Valid {
			value := int(techScore.Int64)
			row.TechScore = &value
		}
		if score.Valid {
			value := int(score.Int64)
			row.RecommendScore = &value
		}
		row.Tradable = tradable != 0
		if resolved, err := w.store.Blobs.Resolve(summary); err == nil {
			row.SummaryMD = resolved
		}
		if resolved, err := w.store.Blobs.Resolve(metrics); err == nil {
			row.Metrics = json.RawMessage(resolved)
		}
		if resolved, err := w.store.Blobs.Resolve(dims); err == nil {
			row.FourDims = json.RawMessage(resolved)
		}
		if resolved, err := w.store.Blobs.Resolve(gapsRaw); err == nil {
			gapsRaw = resolved
		}
		_ = json.Unmarshal([]byte(gapsRaw), &row.DataGaps)
		if row.DataGaps == nil {
			row.DataGaps = []string{}
		}
		if resolved, err := w.store.Blobs.Resolve(anchorNote); err == nil {
			row.AnchorNote = resolved
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// topicScoreSeries 返回近 N 日每个标的的推荐度序列，外加一条空 SymbolCode 的主题最高分序列。
func (w *Workbench) topicScoreSeries(ctx context.Context, topicCode string, days int) ([]topicScoreSeries, error) {
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `
		WITH recent AS (
			SELECT DISTINCT trade_date FROM research_daily_verdict
			 WHERE topic_code = ? ORDER BY trade_date DESC LIMIT ?
		)
		SELECT v.symbol_code, COALESCE(s.symbol_name, v.symbol_code), v.trade_date, v.recommend_score
		  FROM research_daily_verdict v
		  JOIN recent r ON r.trade_date = v.trade_date
		  LEFT JOIN research_topic_symbol s ON s.topic_code = v.topic_code AND s.symbol_code = v.symbol_code
		 WHERE v.topic_code = ? AND v.recommend_score IS NOT NULL
		   AND v.revision_no = (SELECT MAX(v2.revision_no) FROM research_daily_verdict v2
		                         WHERE v2.topic_code = v.topic_code AND v2.symbol_code = v.symbol_code AND v2.trade_date = v.trade_date)
		 ORDER BY v.symbol_code, v.trade_date
	`, topicCode, days, topicCode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	order := []string{}
	series := map[string]*topicScoreSeries{}
	for rows.Next() {
		var code, name, day string
		var score int
		if err := rows.Scan(&code, &name, &day, &score); err != nil {
			return nil, err
		}
		if _, ok := series[code]; !ok {
			series[code] = &topicScoreSeries{SymbolCode: code, SymbolName: name, Points: []topicScorePoint{}}
			order = append(order, code)
		}
		series[code].Points = append(series[code].Points, topicScorePoint{Date: day, Score: score})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]topicScoreSeries, 0, len(order))
	for _, code := range order {
		out = append(out, *series[code])
	}
	top, err := w.topicScoreSeriesByDay(ctx, topicCode, days)
	if err != nil {
		return nil, err
	}
	out = append(out, topicScoreSeries{SymbolCode: "", SymbolName: "主题最高推荐度", Points: top})
	return out, nil
}

// topicScoreSeriesByDay 返回该主题每日最高推荐度（升序，供折线图直接用）。
func (w *Workbench) topicScoreSeriesByDay(ctx context.Context, topicCode string, days int) ([]topicScorePoint, error) {
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `
		WITH recent AS (
			SELECT DISTINCT trade_date FROM research_daily_verdict
			 WHERE topic_code = ? ORDER BY trade_date DESC LIMIT ?
		),
		latest AS (
			SELECT v.trade_date, MAX(v.recommend_score) AS score
			  FROM research_daily_verdict v
			  JOIN recent r ON r.trade_date = v.trade_date
			 WHERE v.topic_code = ? AND v.recommend_score IS NOT NULL
			   AND v.revision_no = (SELECT MAX(v2.revision_no) FROM research_daily_verdict v2
			                         WHERE v2.topic_code = v.topic_code AND v2.symbol_code = v.symbol_code AND v2.trade_date = v.trade_date)
			 GROUP BY v.trade_date
		)
		SELECT trade_date, score FROM latest ORDER BY trade_date
	`, topicCode, days, topicCode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []topicScorePoint{}
	for rows.Next() {
		var point topicScorePoint
		if err := rows.Scan(&point.Date, &point.Score); err != nil {
			return nil, err
		}
		out = append(out, point)
	}
	return out, rows.Err()
}

// topicTrendSeries 生成归一化走势：每个标的与其主行业/商品主连的近 60 日收盘序列。
func (w *Workbench) topicTrendSeries(ctx context.Context, topic *topicConfigRow, symbols []topicSymbolView, day string) ([]topicTrendSeries, []string, error) {
	gaps := []string{}
	if day == "" {
		return []topicTrendSeries{}, append(gaps, "该主题还没有任何结论日期"), nil
	}
	target, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return nil, nil, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
	}
	start := target.AddDate(0, 0, -topicHistoryDays*2).Format(time.DateOnly)
	seen := map[string]bool{}
	out := []topicTrendSeries{}
	addSeries := func(code, name, kind string, tradable bool) error {
		if code == "" || seen[code] {
			return nil
		}
		seen[code] = true
		dates, closes, err := w.topicCloseSeries(ctx, code, kind, start, day)
		if err != nil {
			return err
		}
		if len(closes) == 0 {
			gaps = append(gaps, code+" 在 "+day+" 及之前 60 个交易日没有可信日线，走势图缺该序列")
			return nil
		}
		base := closes[0]
		norm := make([]float64, len(closes))
		for i, value := range closes {
			norm[i] = roundTo(value/base*100, 2)
		}
		series := topicTrendSeries{Code: code, Name: name, Kind: kind, Dates: dates, Close: closes, Norm: norm, Tradable: tradable}
		if base > 0 {
			series.Base = &base
		}
		out = append(out, series)
		return nil
	}
	for _, symbol := range symbols {
		if err := addSeries(symbol.SymbolCode, symbol.SymbolName, "symbol", symbol.Tradable); err != nil {
			return nil, nil, err
		}
		industry := symbol.Industry
		if industry == "" {
			industry = topic.IndustryIndex
		}
		if err := addSeries(industry, w.topicInstrumentName(ctx, industry), "industry", true); err != nil {
			return nil, nil, err
		}
	}
	for _, commodity := range topic.CommodityCodes {
		if err := addSeries(commodity, w.topicInstrumentName(ctx, commodity), "commodity", true); err != nil {
			return nil, nil, err
		}
	}
	if topic.IndustryIndex != "" {
		if err := addSeries(topic.IndustryIndex, w.topicInstrumentName(ctx, topic.IndustryIndex), "industry", true); err != nil {
			return nil, nil, err
		}
	}
	return out, gaps, nil
}

// topicCloseSeries 读取标的在 [start, end] 的日收盘（升序，最多 60 个交易日）。
// 商品主连优先读取 freq='futures_day'，股票与行业指数读取 freq='day'。
func (w *Workbench) topicCloseSeries(ctx context.Context, code, kind, start, end string) ([]string, []float64, error) {
	freqs := []string{"day"}
	if kind == "commodity" || strings.Contains(strings.ToUpper(code), "ZL.") {
		freqs = []string{"futures_day", "day"}
	}
	for _, freq := range freqs {
		rows, err := w.store.OLAP.DB.QueryContext(ctx, `
			SELECT CAST(bar_date AS VARCHAR), close FROM (
				SELECT b.bar_date, b.close
				  FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
				 WHERE i.code = ? AND b.freq = ? AND b.bar_date BETWEEN CAST(? AS DATE) AND CAST(? AS DATE)
				   AND b.close > 0
				 QUALIFY row_number() OVER (
				   PARTITION BY b.bar_date
				   ORDER BY CASE WHEN COALESCE(b.adjustment, '') = 'qfq' THEN 0 ELSE 1 END, b.fetched_at DESC, b.bar_time DESC
				 ) = 1
				 ORDER BY b.bar_date DESC
				 LIMIT 60
			) t
			ORDER BY bar_date
		`, code, freq, start, end)
		if err != nil {
			return nil, nil, err
		}
		dates := []string{}
		closes := []float64{}
		for rows.Next() {
			var day string
			var closeValue float64
			if err := rows.Scan(&day, &closeValue); err != nil {
				_ = rows.Close()
				return nil, nil, err
			}
			if len(day) >= 10 {
				day = day[:10]
			}
			dates = append(dates, day)
			closes = append(closes, closeValue)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		_ = rows.Close()
		if len(closes) > 0 {
			return dates, closes, nil
		}
	}
	return []string{}, []float64{}, nil
}

// topicLatestRun 返回某任务在指定日的最近一次运行。
func (w *Workbench) topicLatestRun(ctx context.Context, jobCode, day string) (int64, string, error) {
	if jobCode == "" {
		return 0, "", nil
	}
	var id int64
	var status string
	query := `
		SELECT r.id, COALESCE(r.status, '')
		  FROM job_run r JOIN job_definition d ON d.id = r.job_id
		 WHERE d.code = ?`
	args := []any{jobCode}
	if day != "" {
		query += " AND r.target_date = ?"
		args = append(args, day)
	}
	query += " ORDER BY r.id DESC LIMIT 1"
	err := w.store.OLTP.Reader.QueryRowContext(ctx, query, args...).Scan(&id, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	return id, status, nil
}

// topicLatestRunDate 返回任务最近一次运行的目标日。
func (w *Workbench) topicLatestRunDate(ctx context.Context, jobCode string) (string, error) {
	var day sql.NullString
	err := w.store.OLTP.Reader.QueryRowContext(ctx, `
		SELECT r.target_date FROM job_run r JOIN job_definition d ON d.id = r.job_id
		 WHERE d.code = ? ORDER BY r.id DESC LIMIT 1
	`, jobCode).Scan(&day)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return day.String, err
}

// topicLatestDigestDate 返回最近一条汇总日期。
func (w *Workbench) topicLatestDigestDate(ctx context.Context) (string, error) {
	var day sql.NullString
	err := w.store.OLTP.Reader.QueryRowContext(ctx, `SELECT COALESCE(MAX(trade_date), '') FROM research_daily_digest`).Scan(&day)
	if err != nil {
		return "", err
	}
	return day.String, nil
}

// loadTopicDigest 读取指定日期的汇总；不存在时返回 nil。
func (w *Workbench) loadTopicDigest(ctx context.Context, day string) (*topicDigestView, error) {
	if day == "" {
		return nil, nil
	}
	var view topicDigestView
	var runID int64
	var title, summary, highlights, missing, mailError sql.NullString
	var sentAt, updatedAt sql.NullString
	err := w.store.OLTP.Reader.QueryRowContext(ctx, `
		SELECT trade_date, COALESCE(run_id, 0), COALESCE(title, ''), COALESCE(summary_md, ''),
		       COALESCE(highlights_json, '[]'), COALESCE(missing_topics_json, '[]'),
		       COALESCE(mail_status, 'pending'), mail_error, mail_sent_at, COALESCE(updated_at, '')
		  FROM research_daily_digest WHERE trade_date = ?
	`, day).Scan(&view.TradeDate, &runID, &title, &summary, &highlights, &missing, &view.MailStatus,
		&mailError, &sentAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if resolved, err := w.store.Blobs.Resolve(title.String); err == nil {
		view.Title = resolved
	}
	if resolved, err := w.store.Blobs.Resolve(summary.String); err == nil {
		view.SummaryMD = resolved
	}
	if resolved, err := w.store.Blobs.Resolve(highlights.String); err == nil {
		view.Highlights = json.RawMessage(resolved)
	}
	if resolved, err := w.store.Blobs.Resolve(missing.String); err == nil {
		view.Missing = json.RawMessage(resolved)
	}
	if runID > 0 {
		view.RunID = strconvFormat(runID)
	}
	if mailError.String != "" {
		value := mailError.String
		view.MailError = &value
	}
	view.MailSentAt = sentAt.String
	view.UpdatedAt = updatedAt.String
	return &view, nil
}

// topicInstrumentName 返回标的名称；查不到时回转代码，保证前端标签总有可读值。
func (w *Workbench) topicInstrumentName(ctx context.Context, code string) string {
	if code == "" {
		return code
	}
	instruments, err := w.duckInstrumentsByCodes(ctx, []string{code})
	if err == nil {
		if name := instruments[code].Name; strings.TrimSpace(name) != "" {
			return name
		}
	}
	return code
}

func roundTo(value float64, digits int) float64 {
	factor := 1.0
	for i := 0; i < digits; i++ {
		factor *= 10
	}
	return float64(int64(value*factor+sign(value)*0.5)) / factor
}

func sign(value float64) float64 {
	if value < 0 {
		return -1
	}
	return 1
}

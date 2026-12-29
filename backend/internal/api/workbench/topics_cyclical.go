package workbench

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"hi-stock/backend/internal/httpserver"
)

// 周期研究读模型扩展、硬算面板查询与轻量配置维护。
// 口径见 specs/周期研究升级/评审说明.md 第 7 节。

type cyclicalMetricsSummary struct {
	TradeDate       string          `json:"trade_date"`
	DriverMode      string          `json:"driver_mode"`
	CommodityCode   string          `json:"commodity_code"`
	CommodityClose  *float64        `json:"commodity_close"`
	CommodityRet5D  *float64        `json:"commodity_ret_5d"`
	CommodityRet20D *float64        `json:"commodity_ret_20d"`
	CommodityRet60D *float64        `json:"commodity_ret_60d"`
	CommodityPct    *float64        `json:"commodity_pct_rank"`
	WindowDays      int             `json:"window_days"`
	TermStructure   string          `json:"term_structure"`
	RollYieldAnnual *float64        `json:"roll_yield_annual"`
	SpreadLabel     string          `json:"spread_label"`
	SpreadValue     *float64        `json:"spread_value"`
	SpreadDelta20D  *float64        `json:"spread_delta_20d"`
	SpreadPctRank   *float64        `json:"spread_pct_rank"`
	SpreadTrend     string          `json:"spread_trend"`
	DivergenceState string          `json:"divergence_state"`
	Divergence20D   *float64        `json:"divergence_20d"`
	IndustryRet20D  *float64        `json:"industry_ret_20d"`
	Signals         json.RawMessage `json:"signals"`
	DataGaps        json.RawMessage `json:"data_gaps"`
	ComputedAt      string          `json:"computed_at"`
}

type cyclicalReportView struct {
	TopicCode             string          `json:"topic_code"`
	TradeDate             string          `json:"trade_date"`
	RunID                 string          `json:"run_id"`
	RevisionNo            int             `json:"revision_no"`
	TriggerKind           string          `json:"trigger_kind"`
	CycleStage            string          `json:"cycle_stage"`
	ProfitTransmissionMD  string          `json:"profit_transmission_md"`
	WeeklyDeltaMD         string          `json:"weekly_delta_md"`
	CoreHypothesis        string          `json:"core_hypothesis"`
	CounterEvidence       string          `json:"counter_evidence"`
	FalsificationTriggers json.RawMessage `json:"falsification_triggers"`
	ValueHandoff          json.RawMessage `json:"value_handoff"`
	Symbols               json.RawMessage `json:"symbols"`
	SummaryMD             string          `json:"summary_md"`
	DataGaps              json.RawMessage `json:"data_gaps"`
	EvidenceRefs          json.RawMessage `json:"evidence_refs"`
	CreatedAt             string          `json:"created_at"`
}

type cyclicalReportHistoryItem struct {
	TradeDate     string `json:"trade_date"`
	RunID         string `json:"run_id"`
	RevisionNo    int    `json:"revision_no"`
	TriggerKind   string `json:"trigger_kind"`
	CycleStage    string `json:"cycle_stage"`
	WeeklyDeltaMD string `json:"weekly_delta_md"`
	CreatedAt     string `json:"created_at"`
}

func (w *Workbench) loadCyclicalMetricsSummary(ctx context.Context, topicCode, day string) (*cyclicalMetricsSummary, error) {
	query := `
		SELECT trade_date, COALESCE(driver_mode,'futures'), COALESCE(commodity_code,''),
		       commodity_close, commodity_ret_5d, commodity_ret_20d, commodity_ret_60d, commodity_pct_rank,
		       COALESCE(window_days,0), COALESCE(term_structure,'unknown'), roll_yield_annual,
		       COALESCE(spread_label,''), spread_value, spread_delta_20d, spread_pct_rank, COALESCE(spread_trend,''),
		       COALESCE(divergence_state,'unknown'), divergence_20d, industry_ret_20d,
		       COALESCE(signals_json,'[]'), COALESCE(data_gaps_json,'[]'), COALESCE(computed_at,'')
		  FROM cyclical_daily_metrics
		 WHERE topic_code = ?`
	args := []any{topicCode}
	if day != "" {
		query += ` AND trade_date <= ?`
		args = append(args, day)
	}
	query += ` ORDER BY trade_date DESC LIMIT 1`

	var m cyclicalMetricsSummary
	var cClose, r5, r20, r60, cPct, roll, sVal, sD20, sPct, d20, i20 sql.NullFloat64
	var sigRaw, gapRaw string
	err := w.store.OLTP.Reader.QueryRowContext(ctx, query, args...).Scan(
		&m.TradeDate, &m.DriverMode, &m.CommodityCode,
		&cClose, &r5, &r20, &r60, &cPct,
		&m.WindowDays, &m.TermStructure, &roll,
		&m.SpreadLabel, &sVal, &sD20, &sPct, &m.SpreadTrend,
		&m.DivergenceState, &d20, &i20,
		&sigRaw, &gapRaw, &m.ComputedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m.CommodityClose = floatPtrFromNull(cClose)
	m.CommodityRet5D = floatPtrFromNull(r5)
	m.CommodityRet20D = floatPtrFromNull(r20)
	m.CommodityRet60D = floatPtrFromNull(r60)
	m.CommodityPct = floatPtrFromNull(cPct)
	m.RollYieldAnnual = floatPtrFromNull(roll)
	m.SpreadValue = floatPtrFromNull(sVal)
	m.SpreadDelta20D = floatPtrFromNull(sD20)
	m.SpreadPctRank = floatPtrFromNull(sPct)
	m.Divergence20D = floatPtrFromNull(d20)
	m.IndustryRet20D = floatPtrFromNull(i20)
	m.Signals = json.RawMessage(defaultJSON(sigRaw, "[]"))
	m.DataGaps = json.RawMessage(defaultJSON(gapRaw, "[]"))
	return &m, nil
}

func (w *Workbench) loadCyclicalMetricsFull(ctx context.Context, topicCode, day string) (json.RawMessage, string, error) {
	query := `SELECT trade_date, COALESCE(metrics_json, '{}') FROM cyclical_daily_metrics WHERE topic_code = ?`
	args := []any{topicCode}
	if day != "" {
		query += ` AND trade_date <= ?`
		args = append(args, day)
	}
	query += ` ORDER BY trade_date DESC LIMIT 1`
	var d, raw string
	err := w.store.OLTP.Reader.QueryRowContext(ctx, query, args...).Scan(&d, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if resolved, e := w.store.Blobs.Resolve(raw); e == nil {
		raw = resolved
	}
	return json.RawMessage(defaultJSON(raw, "{}")), d, nil
}

func (w *Workbench) loadCyclicalReport(ctx context.Context, topicCode, day string) (*cyclicalReportView, error) {
	query := `
		SELECT topic_code, trade_date, COALESCE(run_id,0), COALESCE(revision_no,1),
		       COALESCE(trigger_kind,'weekly'), COALESCE(cycle_stage,'uncertain'),
		       COALESCE(profit_transmission_md,''), COALESCE(weekly_delta_md,''),
		       COALESCE(core_hypothesis,''), COALESCE(counter_evidence,''),
		       COALESCE(falsification_triggers_json,'[]'), COALESCE(value_handoff_json,'{}'),
		       COALESCE(symbols_json,'[]'), COALESCE(summary_md,''),
		       COALESCE(data_gaps_json,'[]'), COALESCE(evidence_refs_json,'[]'), COALESCE(created_at,'')
		  FROM cyclical_cycle_report
		 WHERE topic_code = ?`
	args := []any{topicCode}
	if day != "" {
		query += ` AND trade_date <= ?`
		args = append(args, day)
	}
	query += ` ORDER BY trade_date DESC, revision_no DESC, id DESC LIMIT 1`

	var v cyclicalReportView
	var runID int64
	var trigRaw, handoffRaw, symsRaw, gapsRaw, refsRaw string
	err := w.store.OLTP.Reader.QueryRowContext(ctx, query, args...).Scan(
		&v.TopicCode, &v.TradeDate, &runID, &v.RevisionNo,
		&v.TriggerKind, &v.CycleStage,
		&v.ProfitTransmissionMD, &v.WeeklyDeltaMD,
		&v.CoreHypothesis, &v.CounterEvidence,
		&trigRaw, &handoffRaw, &symsRaw, &v.SummaryMD,
		&gapsRaw, &refsRaw, &v.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if runID > 0 {
		v.RunID = strconvFormat(runID)
	}
	v.FalsificationTriggers = json.RawMessage(defaultJSON(trigRaw, "[]"))
	v.ValueHandoff = json.RawMessage(defaultJSON(handoffRaw, "{}"))
	v.Symbols = json.RawMessage(defaultJSON(symsRaw, "[]"))
	v.DataGaps = json.RawMessage(defaultJSON(gapsRaw, "[]"))
	v.EvidenceRefs = json.RawMessage(defaultJSON(refsRaw, "[]"))
	return &v, nil
}

func (w *Workbench) loadCyclicalHistoryReports(ctx context.Context, topicCode string, limit int) ([]cyclicalReportHistoryItem, error) {
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `
		SELECT trade_date, COALESCE(run_id,0), COALESCE(revision_no,1), COALESCE(trigger_kind,'weekly'),
		       COALESCE(cycle_stage,'uncertain'), COALESCE(weekly_delta_md,''), COALESCE(created_at,'')
		  FROM cyclical_cycle_report r
		 WHERE topic_code = ?
		   AND revision_no = (SELECT MAX(r2.revision_no) FROM cyclical_cycle_report r2 WHERE r2.topic_code = r.topic_code AND r2.trade_date = r.trade_date)
		 ORDER BY trade_date DESC
		 LIMIT ?
	`, topicCode, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []cyclicalReportHistoryItem{}
	for rows.Next() {
		var item cyclicalReportHistoryItem
		var runID int64
		if err := rows.Scan(&item.TradeDate, &runID, &item.RevisionNo, &item.TriggerKind, &item.CycleStage, &item.WeeklyDeltaMD, &item.CreatedAt); err != nil {
			return nil, err
		}
		if runID > 0 {
			item.RunID = strconvFormat(runID)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (w *Workbench) mergeCyclicalDates(ctx context.Context, topicCode string, legacyDates []string, limit int) ([]string, error) {
	set := map[string]bool{}
	for _, d := range legacyDates {
		if d != "" {
			set[d] = true
		}
	}
	for _, q := range []string{
		`SELECT DISTINCT trade_date FROM cyclical_cycle_report WHERE topic_code = ? ORDER BY trade_date DESC LIMIT ?`,
		`SELECT DISTINCT trade_date FROM cyclical_daily_metrics WHERE topic_code = ? ORDER BY trade_date DESC LIMIT ?`,
	} {
		rows, err := w.store.OLTP.Reader.QueryContext(ctx, q, topicCode, limit)
		if err != nil {
			continue
		}
		for rows.Next() {
			var d string
			if rows.Scan(&d) == nil && d != "" {
				set[d] = true
			}
		}
		_ = rows.Close()
	}
	out := make([]string, 0, len(set))
	for d := range set {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] > out[j] })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (w *Workbench) loadActiveWatchCodes(ctx context.Context) []string {
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `
		SELECT DISTINCT i.code
		  FROM workbench_watch_item wi
		  JOIN market_instrument i ON i.id = wi.instrument_id
		 WHERE wi.active = 1
	`)
	if err != nil {
		return []string{}
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var code string
		if rows.Scan(&code) == nil && code != "" {
			out = append(out, code)
		}
	}
	return out
}

// topicsMetricsRefresh 处理 POST /api/workbench/topics/metrics/refresh（触发零 Token 硬算刷新）。
func (w *Workbench) topicsMetricsRefresh(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	var body struct {
		Date      string `json:"date"`
		TopicCode string `json:"topic_code"`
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
	if result, called, err := w.callTrigger(r.Context(), "topics.metrics.refresh", map[string]any{
		"date":       day,
		"topic_code": strings.TrimSpace(body.TopicCode),
	}); err != nil {
		return 0, nil, err
	} else if called {
		value := triggerMap(result)
		return http.StatusCreated, map[string]any{
			"run_id":     asString(value["run_id"]),
			"job_code":   "data_cyclical_metrics",
			"topic_code": strings.TrimSpace(body.TopicCode),
			"date":       day,
			"status":     asString(value["status"]),
			"reused":     value["reused"],
		}, nil
	}
	return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "EXECUTOR_NOT_CONFIGURED", Message: "周期硬算任务没有接入执行器"}
}

// topicsConfigUpdate 处理 PUT /api/workbench/topics/{code}/config（轻量维护周期主题与标的）。
func (w *Workbench) topicsConfigUpdate(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := w.requireWrite(); err != nil {
		return nil, err
	}
	code := topicCodeParam(r)
	if code == "" {
		return nil, httpserver.NotFound("周期主题不存在")
	}
	existing, err := w.loadTopicConfig(r.Context(), code)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, httpserver.NotFound("周期主题不存在：" + code)
	}

	var body struct {
		Enabled        *bool    `json:"enabled"`
		DriverMode     *string  `json:"driver_mode"`
		SpreadFormula  *string  `json:"spread_formula"`
		CommodityCodes []string `json:"commodity_codes"`
		FocusPrompt    *string  `json:"focus_prompt"`
		Symbols        []struct {
			SymbolCode string `json:"symbol_code"`
			SymbolName string `json:"symbol_name"`
			Industry   string `json:"industry_code"`
			AnchorType string `json:"anchor_type"`
			AnchorNote string `json:"anchor_note"`
			ChainRole  string `json:"chain_role"`
			Tradable   *bool  `json:"tradable"`
		} `json:"symbols"`
	}
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return nil, err
	}

	driverMode := existing.DriverMode
	if body.DriverMode != nil {
		dm := strings.TrimSpace(*body.DriverMode)
		if dm != "futures" && dm != "capacity" {
			return nil, httpserver.BadRequest("driver_mode 必须是 futures 或 capacity")
		}
		driverMode = dm
	}
	spreadFormula := existing.SpreadFormula
	if body.SpreadFormula != nil {
		sf := strings.TrimSpace(*body.SpreadFormula)
		if sf != "" && !slices.Contains([]string{"steel_margin", "mto_margin"}, sf) {
			return nil, httpserver.BadRequest("spread_formula 不支持：" + sf)
		}
		spreadFormula = sf
	}
	commodityJSON := existing.RawCommodityJSON
	if body.CommodityCodes != nil {
		cleaned := make([]string, 0, len(body.CommodityCodes))
		for _, c := range body.CommodityCodes {
			if s := strings.TrimSpace(c); s != "" {
				cleaned = append(cleaned, s)
			}
		}
		raw, _ := json.Marshal(cleaned)
		commodityJSON = string(raw)
	}
	focusPrompt := existing.FocusPrompt
	if body.FocusPrompt != nil {
		focusPrompt = strings.TrimSpace(*body.FocusPrompt)
	}
	enabled := 1
	if !existing.Enabled {
		enabled = 0
	}
	if body.Enabled != nil {
		if *body.Enabled {
			enabled = 1
		} else {
			enabled = 0
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	err = w.store.OLTP.WithTx(r.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(r.Context(), `
			UPDATE research_topic
			   SET enabled = ?, driver_mode = ?, spread_formula = ?,
			       commodity_codes_json = ?, focus_prompt = ?, updated_at = ?
			 WHERE code = ?
		`, enabled, driverMode, spreadFormula, commodityJSON, focusPrompt, now, code); err != nil {
			return err
		}
		if body.Symbols != nil {
			if _, err := tx.ExecContext(r.Context(), `DELETE FROM research_topic_symbol WHERE topic_code = ?`, code); err != nil {
				return err
			}
			for i, sym := range body.Symbols {
				sc := strings.ToUpper(strings.TrimSpace(sym.SymbolCode))
				if sc == "" {
					continue
				}
				name := strings.TrimSpace(sym.SymbolName)
				if name == "" {
					name = sc
				}
				role := strings.TrimSpace(sym.ChainRole)
				if role == "" {
					role = "integrated_leader"
				}
				anchor := strings.TrimSpace(sym.AnchorType)
				if anchor == "" {
					anchor = "none"
				}
				tradable := 1
				if sym.Tradable != nil && !*sym.Tradable {
					tradable = 0
				}
				if _, err := tx.ExecContext(r.Context(), `
					INSERT INTO research_topic_symbol
						(topic_code, symbol_code, symbol_name, industry_code, anchor_type, anchor_note, chain_role, tradable, sort_order)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
				`, code, sc, name, strings.TrimSpace(sym.Industry), anchor, strings.TrimSpace(sym.AnchorNote), role, tradable, (i+1)*10); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "topic_code": code, "updated_at": now}, nil
}

func floatPtrFromNull(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	x := v.Float64
	return &x
}

func defaultJSON(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback
	}
	return s
}

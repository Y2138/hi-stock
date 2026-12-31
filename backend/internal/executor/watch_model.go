package executor

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"hi-stock/backend/internal/llm"
)

const watchSubmit = "submit_watch_research"

type watchOutput struct {
	Filing       *filingWindow `json:"filing,omitempty"`
	Summary      string        `json:"summary"`
	Points       []string      `json:"points"`
	Evidence     []string      `json:"evidence"`
	Counter      []string      `json:"counter_evidence"`
	Invalidation string        `json:"invalidation"`
	Gaps         []string      `json:"gaps"`
}

type watchData struct {
	Rows []map[string]any `json:"rows"`
	Gaps []string         `json:"gaps"`
}

func (w *WatchExecutors) watchTools(day, code string, cutoff time.Time, grants []string) []llm.RegisteredTool {
	var tools []llm.RegisteredTool
	add := func(name, description, source, grant, query string, args ...any) {
		if !slices.Contains(grants, grant) && !(grant == "financial" && slices.Contains(grants, "read_watch_panel")) {
			return
		}
		tools = append(tools, llm.RegisteredTool{Version: name + "@v1", NativeSource: true, Spec: llm.ToolSpec{Name: name, Description: description, Parameters: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}}, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			if string(raw) != "{}" {
				return nil, errors.New("this scoped tool takes no arguments")
			}
			rows, err := w.store.OLAP.DB.QueryContext(ctx, query, args...)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			cols, err := rows.Columns()
			if err != nil {
				return nil, err
			}
			data := watchData{Rows: []map[string]any{}, Gaps: []string{}}
			var maxAsOf, maxAvailable time.Time
			for rows.Next() {
				vals, ptr := make([]any, len(cols)), make([]any, len(cols))
				for i := range vals {
					ptr[i] = &vals[i]
				}
				if err = rows.Scan(ptr...); err != nil {
					return nil, err
				}
				row := map[string]any{}
				for i, k := range cols {
					row[k] = vals[i]
				}
				asof, ok := row["as_of"].(time.Time)
				available, ok2 := row["available_at"].(time.Time)
				if !ok || !ok2 || asof.After(cutoff) || available.After(cutoff) {
					return nil, errors.New("unverified watch evidence timestamp")
				}
				if asof.After(maxAsOf) {
					maxAsOf = asof
				}
				if available.After(maxAvailable) {
					maxAvailable = available
				}
				data.Rows = append(data.Rows, row)
			}
			if err = rows.Err(); err != nil {
				return nil, err
			}
			if len(data.Rows) > 0 {
				if gap := financeAgeGap(grant, data.Rows[0], day, cutoff); gap != "" {
					data.Gaps = append(data.Gaps, gap)
				}
			}
			if len(data.Rows) == 0 {
				data.Gaps = append(data.Gaps, description+"：可信截止前无数据")
				maxAsOf, maxAvailable = cutoff, cutoff
			}
			b, err := json.Marshal(data)
			if err != nil {
				return nil, err
			}
			return llm.EvidenceResult{Payload: data, AsOf: maxAsOf, AvailableAt: maxAvailable, Source: source, DataKind: "historical_bar", DataVersion: fmt.Sprintf("sha256:%x", sha256.Sum256(b)), Gaps: data.Gaps}, nil
		}})
	}
	add("read_instrument_bars", "本标的最近 120 条目标日及以前日线", "market_bar", "market", `SELECT concat('bar:',i.code,':',b.bar_date,':',COALESCE(b.adjustment,'')) AS ref,b.bar_time AS as_of,b.fetched_at AS available_at,CAST(b.bar_date AS VARCHAR) AS trade_date,b.open,b.high,b.low,b.close,b.prev_close,b.volume,b.volume_unit,b.turnover,b.adjustment,b.channel FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id WHERE i.code=? AND b.freq='day' AND b.bar_date<=?::DATE AND b.bar_time<=? AND b.fetched_at<=? AND b.fetched_at>=b.bar_time AND b.close>0 QUALIFY row_number() OVER(PARTITION BY b.bar_date,b.adjustment ORDER BY b.fetched_at DESC,b.bar_time DESC,b.channel)=1 ORDER BY b.bar_date DESC,b.adjustment LIMIT 120`, code, day, cutoff, cutoff)
	add("read_watch_intraday", "本标的目标日 30/60 分钟行情", "market_bar", "market", `SELECT concat('intraday:',i.code,':',b.freq,':',b.bar_time) AS ref,b.bar_time AS as_of,b.fetched_at AS available_at,b.freq,b.open,b.high,b.low,b.close,b.volume,b.volume_unit,b.turnover,b.adjustment,b.channel FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id WHERE i.code=? AND b.freq IN ('30m','60m') AND b.bar_date=?::DATE AND b.bar_time<=? AND b.fetched_at<=? AND b.fetched_at>=b.bar_time AND b.close>0 QUALIFY row_number() OVER(PARTITION BY b.bar_time,b.freq ORDER BY b.fetched_at DESC,b.channel)=1 ORDER BY b.bar_time DESC,b.freq LIMIT 32`, code, day, cutoff, cutoff)
	add("read_watch_valuation", "本标的估值及其独立时点", "valuation_snapshot", "valuation", `SELECT concat('valuation:',v.id) AS ref,(CAST(v.as_of_date AS TIMESTAMP) AT TIME ZONE 'Asia/Shanghai') AS as_of,v.created_at AS available_at,v.pe_ttm,v.pb,v.ps_ttm,v.dividend_yield,v.market_cap,v.source FROM valuation_snapshot v JOIN market_instrument i ON i.id=v.instrument_id WHERE i.code=? AND v.as_of_date<=?::DATE AND v.created_at<=? AND v.created_at>=(CAST(v.as_of_date AS TIMESTAMP) AT TIME ZONE 'Asia/Shanghai') QUALIFY row_number() OVER(PARTITION BY v.as_of_date ORDER BY v.created_at DESC,v.id DESC)=1 ORDER BY v.as_of_date DESC,v.created_at DESC,v.id DESC LIMIT 6`, code, day, cutoff)
	add("read_watch_financials", "本标的财报及其公开/入库时点", "fundamental_snapshot", "financial", `SELECT concat('financial:',v.id) AS ref,(CAST(v.as_of_date AS TIMESTAMP) AT TIME ZONE 'Asia/Shanghai') AS as_of,v.created_at AS available_at,CAST(v.report_period AS VARCHAR) AS report_period,v.revenue,v.net_profit,v.operating_cashflow,v.roe,v.gross_margin,v.debt_ratio,v.source FROM fundamental_snapshot v JOIN market_instrument i ON i.id=v.instrument_id WHERE i.code=? AND v.as_of_date<=?::DATE AND v.report_period<=?::DATE AND v.report_period<=v.as_of_date AND v.created_at<=? AND v.created_at>=(CAST(v.as_of_date AS TIMESTAMP) AT TIME ZONE 'Asia/Shanghai') QUALIFY row_number() OVER(PARTITION BY v.report_period ORDER BY v.as_of_date DESC,v.created_at DESC,v.id DESC)=1 ORDER BY v.report_period DESC LIMIT 8`, code, day, day, cutoff)
	add("read_watch_industry", "本标的目标日有效行业及当日日线", "market_bar+market_board_membership", "board", `SELECT concat('industry:',board.code,':',b.bar_date) AS ref,b.bar_time AS as_of,greatest(b.fetched_at,m.created_at) AS available_at,board.code,board.name,b.close,b.prev_close,b.turnover,b.adjustment,b.channel FROM market_board_membership m JOIN market_instrument i ON i.id=m.member_instrument_id JOIN market_instrument board ON board.id=m.board_instrument_id JOIN market_bar b ON b.instrument_id=board.id WHERE i.code=? AND board.kind='industry' AND b.freq='day' AND b.bar_date=?::DATE AND m.effective_from<=b.bar_date AND (m.effective_to IS NULL OR m.effective_to>b.bar_date) AND b.bar_time<=? AND b.fetched_at<=? AND b.fetched_at>=b.bar_time AND m.created_at<=? QUALIFY row_number() OVER(PARTITION BY board.code ORDER BY b.fetched_at DESC,b.channel)=1 ORDER BY board.code LIMIT 12`, code, day, cutoff, cutoff, cutoff)
	if slices.Contains(grants, "financial") || slices.Contains(grants, "read_watch_panel") {
		tools = append(tools, llm.RegisteredTool{Version: "read_watch_panel@v1", NativeSource: true, Spec: llm.ToolSpec{Name: "read_watch_panel", Description: "本标的多年财务、单季和营运余额同比相对营收增速差（百分点），结合经营事实解释，不作自动判定", Parameters: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}}, Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			if string(raw) != "{}" {
				return nil, errors.New("this scoped tool takes no arguments")
			}
			return stockPanel(ctx, w.store, day, code, cutoff)
		}})
	}
	return append(tools, researchSourceTools(w.store, day, cutoff, cutoff, grants, func(stock string) bool { return stock == code })...)
}

func (w *WatchExecutors) watchBranch(ctx context.Context, id int64, attempt int, day, previousDay, code, key string, cutoff time.Time, replay bool, question *string, v agentTaskVersion) (*watchOutput, string) {
	cfg, err := llm.ResolveActiveModel(ctx, w.store, v.modelID)
	if err != nil || cfg.APIKey == "" {
		return nil, "模型配置不可用"
	}
	tools := w.watchTools(day, code, cutoff, v.tools)
	if slices.Contains(v.tools, "memory") && !replay {
		tools = append(tools, llm.ExperienceSearchTool(w.store))
	}
	var bars llm.RegisteredTool
	names := []string{}
	for _, t := range tools {
		names = append(names, t.Spec.Name)
		if t.Spec.Name == "read_instrument_bars" {
			bars = t
		}
	}
	if bars.Handler == nil {
		return nil, "Agent 缺少行情工具权限"
	}
	scope := llm.EvidenceScope{RunID: id, BranchID: v.id, ScopeKey: key, Attempt: attempt, AnchorAt: cutoff, CutoffAt: cutoff, ReplayOnly: replay}
	hook := llm.EvidenceHook(w.store, scope, watchSubmit)
	// Preload the same audit-tracked local facts on original and retry, without allowing a different target or cutoff.
	result, err := hook(ctx, bars, json.RawMessage(`{}`))
	if err != nil {
		return nil, "可信行情证据不可用"
	}
	raw, ok := result.(json.RawMessage)
	if !ok {
		return nil, "可信行情证据不可用"
	}
	var facts watchData
	if json.Unmarshal(raw, &facts) != nil {
		return nil, "可信行情证据无法解析"
	}
	recent := map[string]bool{}
	refs, pending := map[string]bool{}, map[string]bool{}
	for _, row := range facts.Rows {
		tradeDate, _ := row["trade_date"].(string)
		recent[tradeDate] = true
		if r, ok := row["ref"].(string); ok {
			refs[r] = true
		}
	}
	if !recent[day] || previousDay == "" || !recent[previousDay] {
		return nil, "可信截止前缺少目标日或前一交易日日线"
	}
	standardGaps := []string{"未联网查证外部消息"}
	for _, module := range []struct{ name, label string }{{"read_watch_financials", "财报"}, {"read_watch_valuation", "估值"}, {"read_watch_industry", "行业"}} {
		if !slices.Contains(names, module.name) {
			standardGaps = append(standardGaps, "无"+module.label+"工具权限")
		}
	}
	var accepted *watchOutput
	experience := ""
	if slices.Contains(v.tools, "memory") && !replay {
		experience = experienceBlock(ctx, w.store, llm.ExperienceDomainStock, cutoff)
	}
	text := map[string]any{"type": "string", "minLength": 1, "maxLength": 4000}
	list := map[string]any{"type": "array", "items": text, "maxItems": 20}
	props := map[string]any{"summary": text, "points": list, "evidence": list, "counter_evidence": list, "invalidation": text, "gaps": list}
	allowFiling := !replay && attempt == 1 && slices.Contains(v.tools, "financial") && day == time.Now().In(marketTZ).Format(time.DateOnly)
	if allowFiling {
		props["filing"] = filingSchema()
	}
	tools = append(tools, llm.RegisteredTool{Version: watchSubmit + "@v1", Spec: llm.ToolSpec{Name: watchSubmit, Description: "提交自选研究。evidence 填至少一条已看到的 ref；没有证据则勿提交。", Parameters: map[string]any{"type": "object", "properties": props, "required": []string{"summary", "points", "evidence", "counter_evidence", "invalidation", "gaps"}, "additionalProperties": false}}, Handler: func(_ context.Context, request json.RawMessage) (any, error) {
		var out watchOutput
		d := json.NewDecoder(strings.NewReader(string(request)))
		d.DisallowUnknownFields()
		if d.Decode(&out) != nil || d.Decode(new(any)) != io.EOF || strings.TrimSpace(out.Summary) == "" || strings.TrimSpace(out.Invalidation) == "" || len(out.Points) == 0 || len(out.Evidence) == 0 || out.Counter == nil || out.Gaps == nil {
			return nil, errors.New("watch submission incomplete")
		}
		if err := validateMarketText(nil, marketJSONString(out)); err != nil {
			return nil, err
		}
		if len(out.Summary) > 12000 || len(out.Invalidation) > 12000 {
			return nil, errors.New("watch submission too large")
		}
		for _, ss := range [][]string{out.Points, out.Evidence, out.Counter, out.Gaps} {
			if len(ss) > 20 {
				return nil, errors.New("watch submission too large")
			}
			for _, s := range ss {
				if strings.TrimSpace(s) == "" || len(s) > 12000 || strings.Contains(s, cfg.APIKey) {
					return nil, errors.New("invalid watch submission")
				}
			}
		}
		if strings.Contains(out.Summary, cfg.APIKey) || strings.Contains(out.Invalidation, cfg.APIKey) {
			return nil, errors.New("invalid watch submission")
		}
		for _, ref := range out.Evidence {
			if !refs[ref] {
				return nil, errors.New("unknown watch evidence reference")
			}
		}
		if out.Filing != nil {
			if !allowFiling || !slices.ContainsFunc(out.Evidence, func(ref string) bool {
				return strings.HasPrefix(ref, "financial:") || strings.HasPrefix(ref, "fundamental_snapshot:"+code+":") || strings.HasPrefix(ref, "disclosure:"+code+":")
			}) {
				return nil, errors.New("披露观察需本次同股财务或公告引用，否则 filing 填 null")
			}
			if _, err := out.Filing.claim(code, time.Now()); err != nil {
				return nil, err
			}
		}
		return out, nil
	}})
	prompt := fmt.Sprintf("研究自选标的 %s，目标交易日 %s，可信截止 %s。依据已读本地行情，并按授权查阅日内量价、行业、估值、财报。先回答问题，再根据行情位置、强压力与风险写结论及失效条件，区分判断和已核事实；别将不同复权基准混用。不可补造缺项、新闻、数值或来源。最后调用 %s；evidence 只填写已经看到的精确 ref。\n研究问题：%s\n已知缺项：%s\n本地行情：%s", code, day, cutoff.Format(time.RFC3339Nano), watchSubmit, agentTaskJSON(question), strings.Join(standardGaps, "；"), raw)
	if allowFiling {
		prompt += "\n若有同股财务或公告引用且需跟踪未来定期报告，可选 filing：report_period 为未来93日内季末，for_date 是其后240日内观察截止日，日期用 YYYY-MM-DD。只观察首发目录，不推测预约日。其他情况填 null。"
	}
	if experience != "" {
		prompt += "\n\n" + experience + "\n需要更多历史规则时可调用 search_experiences；经验只作参考，与本轮可信行情冲突时以行情为准并写明失效条件。"
	}
	ctx, err = BranchUsage(ctx, id, fmt.Sprintf("%s_%s", v.id, code), attempt, v.modelID)
	if err != nil {
		return nil, "模型用量计量不可用"
	}
	opts := llm.LoopOptions{RequiredSubmission: watchSubmit, SubmissionComplete: func() bool { return accepted != nil }, BeforeModel: func(ctx context.Context) (func(), error) {
		for r := range pending {
			refs[r] = true
		}
		clear(pending)
		return llm.ModelSlot(ctx, w.store, 2)
	}, Invoke: func(ctx context.Context, t llm.RegisteredTool, args json.RawMessage) (any, error) {
		result, e := hook(ctx, t, args)
		if e != nil {
			return nil, e
		}
		b, ok := result.(json.RawMessage)
		if !ok {
			return nil, errors.New("watch evidence response invalid")
		}
		if t.Spec.Name == watchSubmit {
			var out watchOutput
			if e = json.Unmarshal(b, &out); e != nil {
				return nil, e
			}
			for _, gap := range standardGaps {
				if !slices.Contains(out.Gaps, gap) {
					out.Gaps = append(out.Gaps, gap)
				}
			}
			accepted = &out
			return map[string]bool{"accepted": true}, nil
		}
		var out watchData
		if json.Unmarshal(b, &out) == nil {
			for _, row := range out.Rows {
				if r, ok := row["ref"].(string); ok {
					pending[r] = true
				}
			}
			for _, g := range out.Gaps {
				if !slices.Contains(standardGaps, g) {
					standardGaps = append(standardGaps, g)
				}
			}
		}
		return result, nil
	}}
	if !replay && attempt == 1 && slices.Contains(v.tools, "memory") && slices.Contains(v.tools, "financial") {
		versionID, _ := strconv.ParseInt(v.id, 10, 64)
		if feedback := NativeFeedbackPrompt(WithNativeFeedback(ctx, NativeFeedbackState{Store: w.store, AsOf: cutoff, Scope: "watch", Targets: []string{code}, Subjects: []string{code}, RunID: id, ModelID: v.modelID, AgentVersion: versionID})); feedback != "" {
			prompt += "\n\n" + feedback
		}
	}
	// Bind the original submit through the single research wrapper on new runs.
	if !replay && attempt == 1 {
		before := len(tools)
		tools = withNativeResearch(tools, cutoff, &opts)
		if len(tools) > before {
			prompt += "\n\n" + nativeResearchPrompt
		}
	}
	_, err = llm.RunAgentLoopWithOptions(ctx, llm.NewClient(0), cfg, strings.TrimSpace(v.prompt+"\n\n"+v.workflow), prompt, tools, opts)
	if accepted != nil {
		return accepted, ""
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, "执行已取消或超时"
	}
	return nil, "模型未提交可验证的研究结论"
}

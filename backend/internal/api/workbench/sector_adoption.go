package workbench

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/httpserver"
)

const sectorDailyUsage = `SELECT count(DISTINCT instrument_code), count(CASE WHEN instrument_code = ? THEN 1 END)>0
	FROM workbench_pool_entry WHERE pool='attention' AND agent_id=? AND entry_date=? AND entry_origin IN ('postclose_auto','postclose_confirmed','value_confirmed')`

type sectorAdoptionItem struct {
	Branch         string  `json:"branch_id"`
	Code           string  `json:"instrument_code"`
	Board          string  `json:"board_code"`
	Pooled         bool    `json:"pooled"`
	Eligible       bool    `json:"eligible"`
	Reason         string  `json:"reason"`
	Remaining      int     `json:"remaining"`
	ConsumesQuota  bool    `json:"consumes_quota"`
	LatestPrice    float64 `json:"latest_price,omitempty"`
	QuoteAt        string  `json:"quote_at,omitempty"`
	ZonePosition   string  `json:"zone_position,omitempty"`
	RiskReward     float64 `json:"risk_reward,omitempty"`
	RiskRewardNote string  `json:"risk_reward_note,omitempty"`
	entry          map[string]any
	input          addPoolEntryInput
}

var adoptionZone = regexp.MustCompile(`^\s*([0-9]+(?:\.[0-9]+)?)\s*元?\s*[-–—~～至]\s*([0-9]+(?:\.[0-9]+)?)\s*元?\s*$`)

func (item *sectorAdoptionItem) recheck(bar datasource.BarRecord, now time.Time) {
	if !(bar.Close > 0) || !datasource.FreshStockRecheck(bar.BarTime, now) {
		if item.Reason == "" {
			item.Reason = "缺少有效的最新盘中行情，不能采纳，请重新核价"
		}
		return
	}
	item.LatestPrice, item.QuoteAt = bar.Close, bar.BarTime
	item.ZonePosition = "缺少明确介入区间"
	if m := adoptionZone.FindStringSubmatch(asString(item.entry["price_zone"])); m != nil {
		lo, e1 := strconv.ParseFloat(m[1], 64)
		hi, e2 := strconv.ParseFloat(m[2], 64)
		if e1 == nil && e2 == nil && lo > 0 && lo <= hi {
			switch {
			case bar.Close < lo:
				item.ZonePosition = "低于介入区间"
			case bar.Close > hi:
				item.ZonePosition = "高于介入区间"
			default:
				item.ZonePosition = "介入区间内"
			}
		}
	}
	stop, target := asFloat(item.entry["stop_price"]), asFloat(item.entry["target_price"])
	basis := asString(item.entry["target_basis"])
	switch {
	case stop == nil || target == nil || *stop <= 0 || *target <= *stop || (basis != "前高" && basis != "新高" && basis != "连续放量交易日价格中枢"):
		item.RiskRewardNote = "缺有效止损或强压力目标"
	case bar.Close <= *stop:
		item.RiskRewardNote = "已触及或跌破止损"
	case bar.Close >= *target:
		item.RiskRewardNote = "已达到或超过目标"
	default:
		item.RiskReward = (*target - bar.Close) / (bar.Close - *stop)
	}
}

func (w *Workbench) recheckStocks(ctx context.Context, codes []string, now time.Time) map[string]datasource.BarRecord {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	client, err := datasource.NewHithinkClientFromStore(ctx, w.store)
	if err != nil {
		return nil
	}
	bars, err := client.FetchStockRecheck(ctx, codes, now)
	if err != nil {
		return nil
	}
	return bars
}

func adoptionConflict(message string) error {
	return &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "ADOPTION_UNAVAILABLE", Message: message}
}

func (w *Workbench) sectorAdoption(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	return w.adoptSector(r, w.now, w.recheckStocks)
}

func (w *Workbench) adoptSector(r *http.Request, clock func() time.Time, fetch func(context.Context, []string, time.Time) map[string]datasource.BarRecord) (int, any, error) {
	ctx := r.Context()
	id, err := parseID(r.PathValue("run_id"))
	if err != nil {
		return 0, nil, httpserver.BadRequest("运行编号无效")
	}
	var req struct {
		Branch  string `json:"branch_id"`
		Code    string `json:"instrument_code"`
		Board   string `json:"board_code"`
		Confirm bool   `json:"confirm"`
	}
	write := r.Method == http.MethodPost
	if write {
		if err := w.requireWrite(); err != nil {
			return 0, nil, err
		}
		if err := httpserver.ReadJSON(r, &req); err != nil {
			return 0, nil, err
		}
		if !req.Confirm || req.Branch == "" || !looksLikeStockCode(req.Code) || req.Board == "" {
			return 0, nil, httpserver.BadRequest("请明确确认分支、标的和板块")
		}
	}
	run, err := w.loadRunByID(ctx, id, []string{"workbench_sector_analysis"})
	if err != nil {
		return 0, nil, err
	}
	if run == nil {
		return 0, nil, httpserver.NotFound("未找到板块运行")
	}
	now := clock().In(beijingLocation())
	today := beijingDate(now)
	var simulated bool
	if err := w.store.OLTP.Reader.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM run_timeline_event
		WHERE run_id=? AND stage='start' AND kind='lifecycle' AND CASE WHEN json_valid(payload)
		THEN json_extract(payload,'$.simulation') OR json_extract(payload,'$.shadow_product') END)`, id).Scan(&simulated); err != nil {
		return 0, nil, err
	}
	if run.PipelineProtocol != evidenceSchema || run.ScopeKey != "global" || !validDate(run.TargetDate) || run.TargetDate > today ||
		(run.SessionPhase != "intraday" && run.SessionPhase != "postclose") || (run.Status != "success" && run.Status != "partial") ||
		simulated || asBool(run.RunSnapshot["simulation"]) || asBool(run.RunSnapshot["shadow_product"]) {
		return 0, nil, adoptionConflict("仅支持已发布的非模拟、非影子板块分析")
	}
	historical := run.TargetDate < today
	items, err := w.sectorAdoptionItems(ctx, run, today)
	if err != nil {
		return 0, nil, err
	}
	var codes []string
	seen := make(map[string]bool)
	for _, item := range items {
		if write && (req.Branch != item.Branch || req.Board != item.Board || req.Code != item.Code) {
			continue
		}
		if looksLikeStockCode(item.Code) && !seen[item.Code] {
			codes = append(codes, item.Code)
			seen[item.Code] = true
		}
	}
	instruments, err := w.duckInstrumentsByCodes(ctx, codes)
	if err != nil {
		return 0, nil, err
	}
	verifiedDate := ""
	prices := map[string]bool{}
	if historical {
		// 核对最近已收盘交易日，不以库中最后一根陈旧日线代替。
		through := today
		if now.Hour() < 15 {
			through = beijingDate(now.AddDate(0, 0, -1))
		}
		covered, err := w.duckTradingDayOpen(ctx, through)
		if err != nil {
			return 0, nil, err
		}
		if covered != nil {
			verifiedDate, err = w.duckLatestTradingDate(ctx, "", through)
			if err != nil {
				return 0, nil, err
			}
		}
		if verifiedDate != "" && verifiedDate >= run.TargetDate {
			bars, err := w.duckBars(ctx, codes, []string{"day"}, verifiedDate, verifiedDate)
			if err != nil {
				return 0, nil, err
			}
			for _, bar := range bars {
				if bar.Close != nil && *bar.Close > 0 {
					prices[bar.Code] = true
				}
			}
		}
	}
	live := !historical && run.SessionPhase == "intraday" && now.Hour()*60+now.Minute() >= 570 && now.Hour() < 15
	var quotes map[string]datasource.BarRecord
	if live && len(codes) > 0 {
		quotes = fetch(ctx, codes, clock())
	}
	boards := asMap(asMap(run.RunSnapshot["sector_runtime"])["boards"])
	for i := range items {
		item := &items[i]
		if write && (req.Branch != item.Branch || req.Board != item.Board || req.Code != item.Code) {
			continue
		}
		instrument := instruments[item.Code]
		frozenID := asInt(asMap(asMap(boards[item.Board])["members"])[item.Code])
		switch {
		case !looksLikeStockCode(item.Code) || frozenID < 1 || instrument.ID != frozenID || instrument.Kind != "stock" || instrument.LifecycleStatus != "active":
			item.Reason = "标的身份、状态或冻结板块成分核验未通过"
		case historical && !prices[item.Code]:
			item.Reason = "缺少最近已收盘交易日有效行情，不能采纳历史候选"
		case live:
			item.recheck(quotes[item.Code], clock())
		}
		if write {
			created := false
			err = w.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
				// 写事务内重验批次及额度，避免并发点击、跨派别批量提交穿透上限。
				var current bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM job_run WHERE id=? AND attempt_count=? AND status=?)`, id, run.AttemptCount, run.Status).Scan(&current); err != nil {
					return err
				}
				checked := clock()
				if !current || beijingDate(checked) != today {
					return adoptionConflict("运行或日期已变化，请刷新后重试")
				}
				if err := item.checkPool(ctx, tx); err != nil {
					return err
				}
				if item.Pooled {
					return nil
				}
				if !item.Eligible {
					return adoptionConflict(item.Reason)
				}
				if live && !datasource.FreshStockRecheck(item.QuoteAt, checked) {
					return adoptionConflict("盘中行情已过期，请重新核价")
				}
				result, err := w.addPoolEntryTx(ctx, tx, item.input)
				if err != nil {
					return err
				}
				if result.RejectedReason != nil {
					return adoptionConflict(*result.RejectedReason)
				}
				created = !result.Idempotent
				return nil
			})
			if err != nil {
				return 0, nil, err
			}
			status := http.StatusOK
			if created {
				if w.OnStockAdded != nil {
					w.OnStockAdded(item.Code)
				}
				status = http.StatusCreated
			}
			return status, map[string]any{"created": created, "instrument_code": item.Code, "item": item}, nil
		}
		if err := item.checkPool(ctx, w.store.OLTP.Reader); err != nil {
			return 0, nil, err
		}
	}
	if write {
		return 0, nil, adoptionConflict("候选不属于该运行已完成分支的最终回执")
	}
	return http.StatusOK, map[string]any{"historical": historical, "verified_date": verifiedDate, "items": items}, nil
}

func (w *Workbench) sectorAdoptionItems(ctx context.Context, run *jobRun, today string) ([]sectorAdoptionItem, error) {
	slots := asMap(findArtifact(run.Artifacts, branchArtifactKind)["slots"])
	items := []sectorAdoptionItem{}
	for _, a := range asSlice(run.RunSnapshot["agents"]) {
		agent := asMap(a)
		branch, aid, version := asString(agent["branch_id"]), asString(agent["agent_id"]), asString(agent["agent_version_id"])
		slot := asMap(slots[version])
		if asString(slot["status"]) != "success" || asString(slot["agent_id"]) != aid || asInt(agent["agent_id"]) < 1 || asInt(agent["agent_version_id"]) < 1 {
			continue
		}
		var receipt int64
		var raw string
		err := w.store.OLTP.Reader.QueryRowContext(ctx, `SELECT c.id,c.content FROM task_submission c
			JOIN analysis_run_index i ON i.run_id=c.run_id AND i.domain='sector' AND i.status IN ('complete','partial')
			JOIN task_submission f ON f.run_id=c.run_id AND f.task_code=c.task_code AND f.branch_id=c.branch_id
			 AND f.agent_id=c.agent_id AND f.agent_version_id=c.agent_version_id AND f.model_id=c.model_id
			 AND f.stage='sector_complete' AND f.schema_version='v1' AND f.id>c.id
			WHERE c.run_id=? AND c.task_code=? AND c.branch_id=? AND c.agent_id=? AND c.agent_version_id=? AND c.model_id=?
			 AND c.stage='sector_candidates' AND c.schema_version='v1' ORDER BY c.id DESC LIMIT 1`, run.ID, run.Code, branch, aid, version, asInt(agent["model_id"])).Scan(&receipt, &raw)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, err
		}
		text, err := w.resolveText(raw)
		if err != nil {
			return nil, err
		}
		var payload struct {
			Candidates []map[string]any `json:"candidates"`
		}
		if err := json.Unmarshal([]byte(text), &payload); err != nil {
			return nil, err
		}
		for _, candidate := range payload.Candidates {
			code, board := asString(candidate["code"]), asString(candidate["board_code"])
			entry := asMap(candidate["entry"])
			item := sectorAdoptionItem{Branch: branch, Code: code, Board: board, entry: entry}
			if len(poolEvidenceDetail(candidate)["missing"].([]string)) > 0 || strings.TrimSpace(asString(entry["condition"])) == "" || strings.TrimSpace(asString(entry["invalidation"])) == "" {
				item.Reason = "缺少候选证据、介入条件或失效条件"
			}
			id := strconvFormat(run.ID)
			item.input = addPoolEntryInput{InstrumentCode: code, AgentID: aid, AgentVersionID: version, SourceRunID: id, BoardCode: board, EntryDate: today,
				Evidence: evidenceFromCandidate(candidate, fmt.Sprintf("采纳来源：%s 运行 #%d｜%s｜回执 %d", run.TargetDate, run.ID, branch, receipt)), Invalidation: asString(entry["invalidation"]),
				Origin: run.SessionPhase + "_confirmed", AdoptedFromRunID: id, AdoptedBranchID: branch, AdoptedSubmissionID: strconvFormat(receipt), EnforceDailyLimit: run.SessionPhase == "postclose"}
			items = append(items, item)
		}
	}
	return items, nil
}

func (item *sectorAdoptionItem) checkPool(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) error {
	in := item.input
	var used int
	var already bool
	var err error
	if in.EnforceDailyLimit {
		err = db.QueryRowContext(ctx, sectorDailyUsage, item.Code, in.AgentID, in.EntryDate).Scan(&used, &already)
	} else {
		err = db.QueryRowContext(ctx, `SELECT count(DISTINCT instrument_code),count(CASE WHEN instrument_code=? THEN 1 END)>0 FROM workbench_pool_entry WHERE adopted_from_run_id=? AND entry_origin='intraday_confirmed'`, item.Code, in.SourceRunID).Scan(&used, &already)
	}
	if err != nil {
		return err
	}
	item.Remaining = maxInt(2-used, 0)
	var invalid bool
	if err := db.QueryRowContext(ctx, `SELECT count(CASE WHEN status IN ('active','review_required') THEN 1 END)>0,count(*)>0
		FROM workbench_pool_entry WHERE pool='attention' AND instrument_code=? AND source_run_id=? AND (? OR agent_id=?)`, item.Code, in.SourceRunID, !in.EnforceDailyLimit, in.AgentID).Scan(&item.Pooled, &invalid); err != nil {
		return err
	}
	switch {
	case item.Pooled:
		item.Reason = "已加入关注池"
	case invalid:
		item.Reason = "该来源已失效或已移除"
	case item.Reason != "":
	case item.Remaining == 0 && !already:
		item.Reason = "新增额度已满"
	default:
		item.Eligible = true
		item.ConsumesQuota = !already
	}
	return nil
}

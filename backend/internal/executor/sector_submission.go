package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

type sectorBoardPick struct {
	Focus     []string `json:"focus_codes,omitempty"`
	BoardCode string   `json:"board_code"`
	Reason    string   `json:"reason"`
	Refs      []string `json:"evidence_refs"`
}
type sectorCounter struct {
	Text string `json:"text"`
	Ref  string `json:"evidence_ref"`
}

type sectorCandidate struct {
	Study      *studyNote      `json:"study,omitempty"`
	Counter    []sectorCounter `json:"counter_evidence,omitempty"`
	Impact     *caseImpact     `json:"case_impact,omitempty"`
	Recomputed []string        `json:"recomputed,omitempty"`
	Code       string          `json:"code"`
	BoardCode  string          `json:"board_code"`
	Reason     string          `json:"reason"`
	Refs       []string        `json:"evidence_refs"`
	Indicators []struct {
		Name  string  `json:"name"`
		Value string  `json:"value"`
		Unit  *string `json:"unit"`
		At    string  `json:"observed_at"`
		Ref   string  `json:"evidence_ref"`
	} `json:"indicators"`
	Entry struct {
		Date         string   `json:"target_date"`
		Status       string   `json:"status"`
		Zone         *string  `json:"price_zone"`
		Condition    string   `json:"condition"`
		Invalidation string   `json:"invalidation"`
		Stop         *float64 `json:"stop_price,omitempty"`
		Target       *float64 `json:"target_price,omitempty"`
		Basis        string   `json:"target_basis,omitempty"`
		Evidence     string   `json:"target_evidence,omitempty"`
		RiskReward   *float64 `json:"risk_reward,omitempty"`
	} `json:"entry"`
}
type sectorState struct {
	Opinions    []sectorOpinion `json:"opinions,omitempty"`
	Boards      []sectorBoardPick
	Candidates  []sectorCandidate
	Shortlist   *sectorReview
	Completed   bool
	EmptyReason *string
}
type sectorStageRequest struct {
	Opinions    []sectorOpinion   `json:"opinions,omitempty"`
	Stage       string            `json:"stage"`
	Boards      []sectorBoardPick `json:"boards"`
	Candidates  []sectorCandidate `json:"candidates"`
	EmptyReason *string           `json:"empty_reason"`
}

func loadSectorState(ctx context.Context, store *storage.Store, id int64, branch sectorIdentity) (sectorState, error) {
	return readSectorState(ctx, store.OLTP.Reader, id, branch)
}
func readSectorState(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, id int64, branch sectorIdentity) (sectorState, error) {
	state := sectorState{Candidates: []sectorCandidate{}}
	rows, err := db.QueryContext(ctx, `SELECT stage,content FROM task_submission WHERE run_id=? AND task_code=? AND branch_id=? AND agent_id=? AND agent_version_id=? AND model_id=? AND schema_version='v1' AND stage IN ('sector_boards','sector_candidates','sector_shortlist','sector_complete') ORDER BY id`, id, sectorTask, branch.Branch, branch.Agent, branch.Version, branch.Model)
	if err != nil {
		return state, err
	}
	defer rows.Close()
	for rows.Next() {
		var stage, raw string
		if err := rows.Scan(&stage, &raw); err != nil {
			return state, err
		}
		if stage == "sector_shortlist" {
			var sl sectorReview
			if err := json.Unmarshal([]byte(raw), &sl); err != nil {
				return state, err
			}
			state.Shortlist = &sl
			continue
		}
		var val sectorStageRequest
		if err := json.Unmarshal([]byte(raw), &val); err != nil {
			return state, err
		}
		switch stage {
		case "sector_boards":
			state.Boards = val.Boards
		case "sector_candidates":
			state.Candidates = val.Candidates
			state.Opinions = val.Opinions
		case "sector_complete":
			if val.Opinions != nil {
				state.Opinions = val.Opinions
			}
			state.Completed = true
			state.EmptyReason = val.EmptyReason
		}
		// New receipts store the cumulative picks after each accepted batch.
		// Already published legacy branches remain readable at their original size.
		if branch.BoardLimit != 0 || branch.StockLimit != 0 {
			if err := branch.limits().checkCounts(state); err != nil {
				return sectorState{}, err
			}
		}
	}
	return state, rows.Err()
}

const sectorCandidateRule = "同一标的只选一个板块。先比较全部候选再择优提交；无合适标的跳过 candidates，在 complete 写明 empty_reason。"

const sectorSubmitSchema = `{
 "type":"object","required":["stage"],"additionalProperties":false,"properties":{
 "stage":{"type":"string","enum":["boards","candidates","complete","blocked"]},"empty_reason":{"type":"string"},
 "boards":{"type":"array","items":{"type":"object","required":["board_code","reason","evidence_refs"],"properties":{"board_code":{"type":"string"},"reason":{"type":"string"},"evidence_refs":{"type":"array","items":{"type":"string"}}}}},
 "candidates":{"type":"array","minItems":1,"items":{"type":"object","required":["code","board_code","reason","evidence_refs","indicators","entry"],"properties":{"code":{"type":"string"},"board_code":{"type":"string"},"reason":{"type":"string"},"evidence_refs":{"type":"array","items":{"type":"string"}},"indicators":{"type":"array","items":{"type":"object","required":["name","value","observed_at","evidence_ref"],"properties":{"name":{"type":"string"},"value":{"type":"string"},"unit":{"type":["string","null"]},"observed_at":{"type":"string"},"evidence_ref":{"type":"string"}}}},"entry":{"type":"object","required":["target_date","status","condition","invalidation"],"properties":{"target_date":{"type":"string"},"status":{"type":"string","enum":["到位","待触发"]},"price_zone":{"type":["string","null"]},"condition":{"type":"string"},"invalidation":{"type":"string"},"stop_price":{"type":"number","exclusiveMinimum":0},"target_price":{"type":"number","exclusiveMinimum":0},"target_basis":{"type":"string","enum":["前高"]}}}}}}
 }}`

var sectorSubmitSpec = sectorIdentity{}.submissionSpec(sectorRun{})

func (branch sectorIdentity) submissionSpec(run sectorRun) llm.ToolSpec {
	limits := branch.limits()
	spec := llm.ToolSpec{Name: sectorSubmit, Description: "分阶段提交板块、候选和完成回执。" + limits.rule() + sectorCandidateRule, Parameters: sectorSchema(sectorSubmitSchema)}
	props := spec.Parameters["properties"].(map[string]any)
	boards := props["boards"].(map[string]any)
	boards["maxItems"] = float64(limits.Boards)
	if run.discoveryAllowed() {
		boards["items"].(map[string]any)["properties"].(map[string]any)["focus_codes"] = sectorFocusSpec()
	}
	if run.snapshot() != nil {
		props["opinions"] = sectorOpinionsSpec()
	}
	props["candidates"].(map[string]any)["maxItems"] = float64(limits.Stocks)
	candidate := props["candidates"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)
	candidate["case_impact"] = impactSpec()
	if run.discoveryAllowed() && len(run.Daily.studyBars) > 0 && slices.Contains(branch.Tools, "market") {
		candidate["study"] = studySpec()
	}
	counters := marketArray(marketObject(map[string]any{"text": map[string]any{"type": "string", "maxLength": 180}, "evidence_ref": marketJSONType("string")}, "text", "evidence_ref"))
	counters["maxItems"] = 3
	candidate["counter_evidence"] = counters
	props = candidate["entry"].(map[string]any)["properties"].(map[string]any)
	if run.Live == nil || run.Live.PriceBasis != "" {
		delete(props, "target_price")
		delete(props, "target_basis")
	}
	if run.Live == nil {
		delete(props, "stop_price")
	}
	return spec
}

func onlyReceiptFields(raw json.RawMessage, keys ...string) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) != len(keys) {
		return false
	}
	for _, k := range keys {
		if fields[k] == nil {
			return false
		}
	}
	return true
}

func sectorSubmissionTool(store *storage.Store, run sectorRun, branch sectorIdentity, state *sectorState, visible map[string]bool) llm.RegisteredTool {
	spec := sectorSubmitSpec
	if run.Live != nil || branch.BoardLimit != 0 || branch.StockLimit != 0 {
		spec = branch.submissionSpec(run)
	}
	return llm.RegisteredTool{Spec: spec, Version: "v1", Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
		var req sectorStageRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, errors.New("SECTOR_STAGE_PAYLOAD: " + err.Error())
		}
		if req.Stage == "complete" {
			keys := []string{"stage"}
			if req.Opinions != nil && len(state.Candidates) == 0 {
				keys = append(keys, "opinions")
			}
			if len(state.Candidates) == 0 {
				keys = append(keys, "empty_reason")
			}
			if !onlyReceiptFields(raw, keys...) {
				return nil, errors.New("SECTOR_STAGE_PAYLOAD: complete 不得重交 boards 或 candidates；仅空选时必须另交 empty_reason")
			}
		}
		for i := range req.Candidates {
			c := &req.Candidates[i]
			if err := bindStudy(ctx, c.Code, c.Study); err != nil {
				return nil, err
			}
			if err := bindImpact(ctx, c.Code, c.Impact); err != nil {
				return nil, err
			}
			texts := []string{c.Reason, c.Entry.Condition, c.Entry.Invalidation}
			for _, counter := range c.Counter {
				texts = append(texts, counter.Text)
			}
			c.Recomputed = citedNativeStatements(ctx, texts...)
		}
		if err := validateMarketText(nil, marketJSONString(req)); err != nil {
			return nil, err
		}
		value, next, err := branch.limits().validateStage(run, *state, req, visible)
		if err != nil {
			return nil, err
		}
		tool := llm.SubmissionTool(store, llm.SubmissionScope{RunID: run.ID, TaskCode: sectorTask, BranchID: branch.Branch, Stage: "sector_" + req.Stage, SchemaVersion: "v1", AgentID: branch.Agent, AgentVersionID: branch.Version, ModelID: branch.Model, Attempt: run.Attempt}, spec, func(json.RawMessage) (any, error) { return value, nil })
		out, err := tool.Handler(ctx, raw)
		if err == nil {
			*state = next
		}
		return out, err
	}}
}

func sectorCompanySource(kind string) bool {
	return kind == "fundamental_snapshot" || kind == "valuation_snapshot" || kind == "disclosure" || kind == "research_news"
}

// Candidate refs must already have passed delivery and board checks.
func validateSectorCounters(c sectorCandidate, quote string) error {
	if len(c.Counter) > 3 {
		return errors.New("每股最多三条反证")
	}
	seen := map[string]bool{}
	for i := range c.Counter {
		item := &c.Counter[i]
		item.Text = strings.TrimSpace(item.Text)
		if item.Text == "" || utf8.RuneCountInString(item.Text) > 180 || seen[item.Text] {
			return errors.New("反证须非空、不重复，每条最多180字")
		}
		seen[item.Text] = true
		item.Ref = strings.TrimPrefix(strings.TrimSpace(item.Ref), c.BoardCode+"/")
		parts := strings.Split(item.Ref, ":")
		company := len(parts) == 3 && sectorCompanySource(parts[0]) && parts[1] == c.Code && strings.TrimSpace(parts[2]) != ""
		if item.Ref == "" || !slices.Contains(c.Refs, item.Ref) || (item.Ref != quote && !company) {
			return errors.New("反证须引用本候选 evidence_refs 内的同股行情或公司证据")
		}
	}
	return nil
}

func validateSectorStage(run sectorRun, state sectorState, req sectorStageRequest, visible map[string]bool) (map[string]any, sectorState, error) {
	return sectorIdentity{}.limits().validateStage(run, state, req, visible)
}

func (limits sectorLimits) checkCounts(state sectorState) error {
	if !limits.valid() {
		return errors.New("SECTOR_LIMITS_INVALID")
	}
	if len(state.Boards) > limits.Boards {
		return fmt.Errorf("SECTOR_BOARD_LIMIT: 已接收板块超过上限 %d 个，不能继续提交", limits.Boards)
	}
	if len(state.Candidates) > limits.Stocks {
		return fmt.Errorf("SECTOR_CANDIDATE_LIMIT: 已接收候选超过上限 %d 只，不能继续提交", limits.Stocks)
	}
	return nil
}

func (limits sectorLimits) validateStage(run sectorRun, state sectorState, req sectorStageRequest, visible map[string]bool) (map[string]any, sectorState, error) {
	reject := func(code string) (map[string]any, sectorState, error) { return nil, state, errors.New(code) }
	refsValid := func(refs []string, must string) bool {
		return len(refs) > 0 && slices.Contains(refs, must) && !slices.ContainsFunc(refs, func(ref string) bool { return !visible[ref] })
	}
	day := run.Anchor.Format(time.DateOnly)
	snapshot := run.snapshot()
	if len(req.Opinions) > 0 && req.Stage != "candidates" && !(req.Stage == "complete" && len(state.Candidates) == 0) {
		return reject("仅在提交候选或空选完成时可附未提名意见")
	}
	next := state
	value := map[string]any{"stage": req.Stage}
	if state.Completed {
		return reject("BRANCH_COMPLETED")
	}
	if err := limits.checkCounts(state); err != nil {
		return nil, state, err
	}
	if req.Stage != "boards" && state.Boards == nil {
		return reject("BOARDS_NOT_SUBMITTED")
	}
	switch req.Stage {
	case "boards":
		if state.Boards != nil {
			return reject("SUBMISSION_CONFLICT")
		}
		if req.Boards == nil || len(req.Candidates) > 0 || (req.EmptyReason != nil && strings.TrimSpace(*req.EmptyReason) != "") {
			return reject("SECTOR_STAGE_PAYLOAD: boards 阶段仅提交 boards 数组，无合适板块提交空数组。")
		}
		if len(req.Boards) > limits.Boards {
			return reject(fmt.Sprintf("SECTOR_BOARD_LIMIT: 本批全部拒绝，本派别最多选 %d 个板块，请择优重新提交。", limits.Boards))
		}
		seen := map[string]bool{}
		for _, b := range req.Boards {
			if _, ok := run.Boards[b.BoardCode]; !ok || seen[b.BoardCode] || strings.TrimSpace(b.Reason) == "" || snapshot != nil && !snapshot.Eligible[b.BoardCode] {
				return reject("INVALID_SECTOR_BOARD")
			}
			if !refsValid(b.Refs, "sector:"+b.BoardCode+":"+day) {
				return reject("EVIDENCE_NOT_DELIVERED")
			}
			if len(b.Focus) > 0 {
				if _, err := run.focusedMembers(b.BoardCode, b.Focus); err != nil {
					return reject("focus_codes 仅可列出本板有冻结行情的股票，最多10只且不可重复；不确定时省略")
				}
			}
			seen[b.BoardCode] = true
		}
		next.Boards = req.Boards
		value["boards"] = req.Boards
		value["request"] = map[string]any{"boards": req.Boards}
	case "candidates":
		if len(req.Boards) > 0 || len(req.Candidates) < 1 || (req.EmptyReason != nil && strings.TrimSpace(*req.EmptyReason) != "") {
			return reject("SECTOR_STAGE_PAYLOAD: candidates 阶段只提交非空候选列表，不要附带 boards 或 empty_reason。" + sectorCandidateRule)
		}
		if len(state.Candidates)+len(req.Candidates) > limits.Stocks {
			return reject(fmt.Sprintf("SECTOR_CANDIDATE_LIMIT: 本批全部拒绝，本派别跨板块、跨批次最多 %d 只，已接收 %d 只。请在剩余额度内重新择优提交；已满则直接提交 complete。", limits.Stocks, len(state.Candidates)))
		}
		merged := slices.Clone(state.Candidates)
		for _, c := range req.Candidates {
			if !slices.ContainsFunc(state.Boards, func(b sectorBoardPick) bool { return b.BoardCode == c.BoardCode }) {
				return reject("BOARD_NOT_SELECTED")
			}
			if run.Boards[c.BoardCode].Members[c.Code] <= 0 {
				var matched []string
				for _, b := range state.Boards {
					if run.Boards[b.BoardCode].Members[c.Code] > 0 {
						matched = append(matched, b.BoardCode)
					}
				}
				if len(matched) > 0 {
					return reject(fmt.Sprintf("BOARD_MEMBERSHIP_MISMATCH: 股票 %s 不属于板块 %s，该股属于已选板块 %s", c.Code, c.BoardCode, strings.Join(matched, "/")))
				}
				return reject(fmt.Sprintf("BOARD_MEMBERSHIP_MISMATCH: 股票 %s 不是板块 %s 的成分股，请仅提交该板块已展开成分", c.Code, c.BoardCode))
			}
			if slices.ContainsFunc(merged, func(p sectorCandidate) bool { return p.Code == c.Code }) {
				return reject("CANDIDATE_ALREADY_RECEIVED: 本批全部拒绝，同一标的不可跨板块或跨批次重复提交。")
			}
			if strings.TrimSpace(c.Reason) == "" || len(c.Indicators) == 0 || (c.Entry.Status != "到位" && c.Entry.Status != "待触发") {
				return reject("CANDIDATE_INCOMPLETE")
			}
			ref := "market_bar:" + c.Code + ":" + day
			c.Entry.Evidence, c.Entry.RiskReward = "", nil
			if run.Daily != nil && (!run.Daily.Eligible[c.BoardCode] || run.Daily.Stocks[c.Code].Ref != ref) {
				return reject("SECTOR_QUOTE_MISSING")
			}
			if run.requiresSectorPlan() {
				stock := run.Daily.Stocks[c.Code]
				if c.Study != nil && sectorStreakConflict(strings.ReplaceAll(c.Study.Hypothesis+"；"+c.Study.Counter+"；"+c.Study.Reason, stock.Name, ""), stock.Streak) {
					return reject("研究记录的板数与本股冻结记录冲突")
				}
				if sectorStreakConflict(strings.ReplaceAll(c.Reason+"；"+c.Entry.Condition+"；"+c.Entry.Invalidation, stock.Name, ""), stock.Streak) {
					return reject("板数冲突：请仅按本股当日 streak 填板数，未核则省略。")
				}
			}
			if run.Live != nil {
				stock, ok := run.Live.Stocks[c.Code]
				if !ok || !run.Live.Eligible[c.BoardCode] {
					return reject("SECTOR_QUOTE_MISSING")
				}
				ref = stock.Ref
				if run.Live.PriceBasis != "" {
					c.Entry.Target, c.Entry.Basis = nil, ""
					if c.Entry.Stop != nil && !(*c.Entry.Stop > 0 && *c.Entry.Stop < stock.Price) {
						c.Entry.Stop = nil
					}
					if stock.Resistance > stock.Price && stock.Evidence != "" && stock.Basis != "" {
						c.Entry.Target, c.Entry.Basis, c.Entry.Evidence = &stock.Resistance, stock.Basis, stock.Evidence
						if c.Entry.Stop != nil {
							ratio := (stock.Resistance - stock.Price) / (stock.Price - *c.Entry.Stop)
							c.Entry.RiskReward = &ratio
						}
					}
				} else if c.Entry.Stop != nil || c.Entry.Target != nil || c.Entry.Basis != "" {
					if c.Entry.Stop == nil || c.Entry.Target == nil || c.Entry.Basis != "前高" || stock.PriorHigh == nil || *stock.PriorHigh != *c.Entry.Target || !(*c.Entry.Stop > 0 && *c.Entry.Stop < stock.Price && *c.Entry.Target > stock.Price) {
						return reject("ENTRY_RISK_INVALID: 止损、前高目标无可靠依据时请省略 stop_price、target_price、target_basis")
					}
				}
			} else if c.Entry.Stop != nil || c.Entry.Target != nil || c.Entry.Basis != "" {
				return reject("ENTRY_RISK_INVALID: 请省略盘中专用字段")
			}
			for rIdx, r := range c.Refs {
				c.Refs[rIdx] = strings.TrimPrefix(strings.TrimSpace(r), c.BoardCode+"/")
				parts := strings.Split(c.Refs[rIdx], ":")
				if sectorCompanySource(parts[0]) && (len(parts) != 3 || parts[1] != c.Code) {
					return reject("FINANCE_REFERENCE_OUT_OF_SCOPE")
				}
			}
			if !refsValid(c.Refs, ref) || !visible[c.BoardCode+"/"+ref] {
				return reject("EVIDENCE_NOT_DELIVERED: expected " + ref)
			}
			if err := validateSectorCounters(c, ref); err != nil {
				return reject(err.Error())
			}
			if run.requiresSectorPlan() {
				stock := run.Daily.Stocks[c.Code]
				for _, item := range c.Counter {
					if sectorStreakConflict(strings.ReplaceAll(item.Text, stock.Name, ""), stock.Streak) {
						return reject("反证板数与本股冻结记录冲突")
					}
				}
			}
			priceConfirmed := false
			for idx := range c.Indicators {
				i := &c.Indicators[idx]
				if run.Live != nil && i.Name == "最新价" || run.Daily != nil && (i.Name == "收盘价" || i.Name == "收盘") {
					v, err := strconv.ParseFloat(strings.TrimSpace(i.Value), 64)
					if err != nil || v != snapshot.Stocks[c.Code].Price {
						return reject("CANDIDATE_PRICE_INVALID: 请提交冻结 price 原值")
					}
					priceConfirmed = true
				}
				if strings.TrimSpace(i.At) == "" || strings.TrimSpace(i.At) == day {
					i.At = run.Anchor.Format(time.RFC3339Nano)
				}
				i.Ref = strings.TrimPrefix(strings.TrimSpace(i.Ref), c.BoardCode+"/")
				if i.Ref == "" {
					i.Ref = ref
				}
				stamp, err := time.Parse(time.RFC3339, i.At)
				if strings.TrimSpace(i.Name) == "" || strings.TrimSpace(i.Value) == "" || err != nil || !stamp.Equal(run.Anchor) || i.Ref != ref {
					return reject("CANDIDATE_INDICATOR_INVALID: observed_at must be " + run.Anchor.Format(time.RFC3339Nano) + " and evidence_ref must be " + ref)
				}
			}
			if snapshot != nil && !priceConfirmed {
				return reject("CANDIDATE_PRICE_INVALID: 请提供与冻结 price 相同的盘中最新价或盘后收盘价指标")
			}
			if c.Entry.Date != run.ForDate {
				return reject("TARGET_DATE_MISMATCH")
			}
			if strings.TrimSpace(c.Entry.Condition) == "" || strings.TrimSpace(c.Entry.Invalidation) == "" {
				return reject("ENTRY_INCOMPLETE")
			}
			merged = append(merged, c)
		}
		next.Candidates = merged
		value["candidates"] = merged
		value["request"] = map[string]any{"candidates": req.Candidates}
	case "complete":
		if len(req.Boards) > 0 || len(req.Candidates) > 0 {
			return reject("SECTOR_STAGE_PAYLOAD: complete stage must not include boards or candidates")
		}
		if len(state.Candidates) > 0 && req.EmptyReason != nil && strings.TrimSpace(*req.EmptyReason) == "" {
			req.EmptyReason = nil
		}
		if (req.EmptyReason != nil) != (len(state.Candidates) == 0) || req.EmptyReason != nil && strings.TrimSpace(*req.EmptyReason) == "" {
			return reject("EMPTY_REASON_INVALID")
		}
		if len(state.Candidates) == 0 && req.EmptyReason != nil && emptyReasonDescribesTechnicalBlock(*req.EmptyReason) {
			return reject("EMPTY_COMPLETION_BLOCKED: empty_reason 描述的是工具熔断、上下文压缩、校验失败或步数受阻而非市场无机会；请修正后提交 candidates，受阻无法恢复时不提交空名单完成")
		}
		next.Completed = true
		next.EmptyReason = req.EmptyReason
		value["empty_reason"] = req.EmptyReason
		value["request"] = map[string]any{"empty_reason": req.EmptyReason}
	default:
		return reject("SECTOR_STAGE_PAYLOAD")
	}
	if len(req.Opinions) > 0 || req.Stage == "candidates" && len(state.Opinions) > 0 {
		// Previously accepted opinions were checked against their own delivery
		// context. A resumed branch must not need to fetch those rows again.
		if len(state.Opinions)+len(req.Opinions) > 8 {
			return reject("每派最多记录 8 条未提名意见")
		}
		for _, prior := range state.Opinions {
			if slices.ContainsFunc(req.Opinions, func(o sectorOpinion) bool { return o.Code == prior.Code }) || slices.ContainsFunc(req.Candidates, func(c sectorCandidate) bool { return c.Code == prior.Code }) {
				return reject("本派已记录该股未提名意见，不可重复或另作提名")
			}
		}
		if err := validateSectorOpinions(run, next, visible, req.Opinions); err != nil {
			return reject(err.Error())
		}
		next.Opinions = append(slices.Clone(state.Opinions), req.Opinions...)
		value["opinions"] = next.Opinions
	}
	value["boards_count"] = len(next.Boards)
	value["candidates_count"] = len(next.Candidates)
	return value, next, nil
}

func sectorSchema(raw string) map[string]any {
	var schema map[string]any
	if err := json.Unmarshal([]byte(raw), &schema); err != nil {
		panic(err)
	}
	return schema
}

var sectorTechnicalEmptyMarkers = []string{
	"tool_circuit_open",
	"board_membership_mismatch",
	"submission_rejected",
	"native_followup_required",
	"熔断",
	"已被压缩",
	"上下文压缩",
	"压缩丢失",
	"归属校验不匹配",
	"校验不匹配被拒",
}

func emptyReasonDescribesTechnicalBlock(reason string) bool {
	lower := strings.ToLower(reason)
	for _, marker := range sectorTechnicalEmptyMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isSectorDataGapError(err error, replay bool) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, llm.NoQualifiedData) ||
		errors.Is(err, llm.NoTextMatch) ||
		errors.Is(err, llm.UnverifiedReport) ||
		errors.Is(err, llm.OutsideScope) {
		return true
	}
	return replay && strings.HasPrefix(err.Error(), "EVIDENCE_NOT_FOUND")
}

type sectorBranchGuard struct {
	trippedTools         []string
	techCandidateRejects int
	lastCandidateReject  string
	techEmptyAttempted   bool
}

func (g *sectorBranchGuard) blockEmptyComplete(reason *string) string {
	if reason != nil && emptyReasonDescribesTechnicalBlock(*reason) {
		g.techEmptyAttempted = true
	}
	if len(g.trippedTools) > 0 {
		return fmt.Sprintf("EMPTY_COMPLETION_BLOCKED: 本分支工具已熔断（%s），不能提交空名单充当正常完成；请基于已核证据提交 candidates，若无法恢复请调用 stage=blocked 退出以便重试", strings.Join(g.trippedTools, ", "))
	}
	if g.techCandidateRejects >= 2 {
		return fmt.Sprintf("EMPTY_COMPLETION_BLOCKED: 本分支候选提交已连续多次因校验或技术错误被拒（%s），不能改为提交空名单充当正常完成；请修正后重新提交 candidates，若无法恢复请调用 stage=blocked 退出以便重试", g.lastCandidateReject)
	}
	if g.techEmptyAttempted {
		return "EMPTY_COMPLETION_BLOCKED: empty_reason 描述的是工具熔断、上下文压缩或归属校验受阻而非市场无机会；请修正后提交 candidates，若无法恢复请调用 stage=blocked 退出以便重试"
	}
	return ""
}

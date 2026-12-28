package executor

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/research"
	"hi-stock/backend/internal/storage"
)

type filingWindow struct {
	ReportPeriod string `json:"report_period"`
	ForDate      string `json:"for_date"`
}

func (f filingWindow) claim(code string, published time.Time) (research.DisclosureClaim, error) {
	c := research.DisclosureClaim{Code: code, ReportPeriod: f.ReportPeriod, ForDate: f.ForDate, PublishedAt: published}
	day := published.In(marketTZ)
	if c.Validate() != nil || c.ReportPeriod <= day.Format(time.DateOnly) || c.ReportPeriod > day.AddDate(0, 0, 93).Format(time.DateOnly) || c.ForDate > day.AddDate(0, 0, 240).Format(time.DateOnly) {
		return c, errors.New("filing 只接受未来93日内的季度末与期末之后、240日内的截止日")
	}
	return c, nil
}

func filingSchema() map[string]any {
	str := marketJSONType("string")
	w := marketObject(map[string]any{"report_period": str, "for_date": str}, "report_period", "for_date")
	w["type"] = []string{"object", "null"}
	return w
}

func valueSubmitSpec(stage string, financial bool) llm.ToolSpec {
	str := marketJSONType("string")
	field, schema := stage, str
	switch stage {
	case "shortlist":
		schema = marketArray(marketObject(map[string]any{"code": str, "reason": str, "comparison": str, "gap": str}, "code", "reason", "comparison", "gap"))
		schema["minItems"], schema["maxItems"] = 1, 5
	case "conclusions":
		fields := map[string]any{
			"code": str, "status": marketEnum("opportunity", "pending", "blocked", "no_opportunity"),
			"role": marketEnum("watch", "compare", "exclude"), "watch_reason": str, "review_on": str,
			"reason": str, "hypothesis": str, "counterexample": str, "next_check": str, "gap": str, "evidence_refs": marketArray(str),
		}
		if financial {
			fields["filing"] = filingSchema()
		}
		schema = marketArray(marketObject(fields, "code", "status", "role", "reason", "next_check", "evidence_refs"))
	case "complete":
		field = "summary"
	}
	return llm.ToolSpec{Name: valueSubmit, Description: "仅提交当前阶段 " + stage + "；只传 stage 和 " + field + "。", Parameters: marketObject(map[string]any{"stage": marketEnum(stage), field: schema}, "stage", field)}
}

// Match blanket claims only: a missing period or metric is still a valid gap.
var valueEntirePanelMissing = regexp.MustCompile(`(?:^|[，。；：\s])(?:本股|该股|本公司)?(?:无任何财务数据|财务(?:面板|数据)(?:全部缺失|全缺|全空|无数据|无可用期数|可用期数为0))(?:$|[，。；：\s])`)

func (s *valueBranchState) validate(r *valueReceipt) error {
	seen := map[string]bool{}
	switch {
	case s.Stage == "" && r.Stage == "shortlist" && r.Conclusions == nil && r.Summary == "":
		if len(r.Shortlist) < 1 || len(r.Shortlist) > 5 {
			return errors.New("短名单须有1–5家公司（含对照）")
		}
		for _, p := range r.Shortlist {
			if _, ok := s.names[p.Code]; !ok || seen[p.Code] || strings.TrimSpace(p.Reason) == "" || strings.TrimSpace(p.Comparison) == "" || strings.TrimSpace(p.Gap) == "" {
				return errors.New("限展示范围内不重复的公司，须说明理由、对照和待核事项")
			}
			seen[p.Code] = true
		}
	case s.Stage == "shortlist" && r.Stage == "conclusions" && r.Shortlist == nil && r.Summary == "":
		if len(r.Conclusions) != len(s.selected) {
			return errors.New("请一次提交短名单每家公司的结论，包括受阻对象")
		}
		for i := range r.Conclusions {
			f := &r.Conclusions[i]
			if !s.selected[f.Code] || seen[f.Code] || strings.TrimSpace(f.Reason) == "" || strings.TrimSpace(f.NextCheck) == "" || !slices.Contains([]string{"opportunity", "pending", "blocked", "no_opportunity"}, f.Status) {
				return errors.New("逐股提交，不得重复或越界；须有状态、理由和下一核验节点")
			}
			seen[f.Code] = true
			if f.ReviewOn != "" {
				if _, err := time.Parse(time.DateOnly, f.ReviewOn); err != nil || f.ReviewOn <= s.day || f.Role != "watch" {
					return errors.New("仅跟踪项可指定研究日之后的复核日 YYYY-MM-DD，不确定时留空")
				}
			}
			switch f.Role {
			case "watch":
				if (f.Status != "pending" && f.Status != "opportunity") || strings.TrimSpace(f.WatchReason) == "" {
					return errors.New("watch 仅适用于机会或有改善线索的待验证项，并须填写 watch_reason")
				}
			case "compare", "exclude":
				if f.Status == "opportunity" || f.Status == "blocked" && f.Role != "exclude" {
					return errors.New("opportunity 必须 watch，blocked 必须 exclude")
				}
				f.WatchReason = ""
			default:
				return errors.New("请逐股指定 role：watch、compare 或 exclude")
			}
			if valueEntirePanelMissing.MatchString(f.Gap + "。" + f.Reason) {
				for ref := range s.visible {
					if strings.HasPrefix(ref, "fundamental_snapshot:"+f.Code+":") {
						return errors.New("该股已有财务面板记录，请按报告期、字段说明具体缺口")
					}
				}
			}
			core := false
			for _, ref := range f.Refs {
				parts := strings.SplitN(ref, ":", 3)
				if !s.visible[ref] || len(parts) != 3 || parts[0] != "commodity" && parts[1] != f.Code {
					return errors.New("只能引用上一轮本分支已返回的同股证据或商品辅助引用")
				}
				if parts[0] == "fundamental_snapshot" || parts[0] == "disclosure" && strings.Contains(parts[2], "-p") {
					core = true
				}
			}
			if f.Status == "blocked" {
				if strings.TrimSpace(f.Gap) == "" {
					return errors.New("受阻须说明关键缺口、已尝试路径及下一步")
				}
				continue
			}
			if !core {
				if f.Status == "no_opportunity" && !s.hasCore(f.Code) {
					if s.rejectedEmpty {
						f.Status = "blocked"
						f.Role = "exclude"
						f.Gap = "未取得同股可核财务面板或公告原文"
						f.Reason = "本轮缺少经营核验依据，不能判断有无机会。"
						f.NextCheck = "核对财务权限、披露时间及本地正文后重查"
						f.Hypothesis = ""
						f.Counterexample = ""
						continue
					}
					s.rejectedEmpty = true
				}
				return errors.New("须引用同股财务面板或公告原文，无核心证据请提交 blocked 而非暂无机会")
			}
			if f.Status != "no_opportunity" && (strings.TrimSpace(f.Hypothesis) == "" || strings.TrimSpace(f.Counterexample) == "") {
				return errors.New("机会与待验证结论均需可核假设及反证")
			}
		}
	case s.Stage == "conclusions" && r.Stage == "complete" && r.Shortlist == nil && r.Conclusions == nil && strings.TrimSpace(r.Summary) != "":
		allBlocked := true
		for _, f := range s.Conclusions {
			if f.Status != "blocked" {
				allBlocked = false
			}
		}
		if allBlocked {
			r.Summary = "研究受阻：短名单均未完成核心核验，不能判断有无机会。详见逐股缺口及下一步。"
		}
	default:
		return errors.New("请依序单独提交 shortlist、conclusions、complete（含 summary），不重复提交")
	}
	return nil
}

func (s *valueBranchState) hasCore(code string) bool {
	for ref := range s.visible {
		if strings.HasPrefix(ref, "fundamental_snapshot:"+code+":") || strings.HasPrefix(ref, "disclosure:"+code+":") && strings.Contains(ref, "-p") {
			return true
		}
	}
	return false
}

func (s *valueBranchState) accept(r valueReceipt) {
	s.Stage = r.Stage
	switch r.Stage {
	case "shortlist":
		s.Shortlist = r.Shortlist
		for _, p := range r.Shortlist {
			s.selected[p.Code] = true
		}
	case "conclusions":
		s.Conclusions = r.Conclusions
	case "complete":
		s.Summary = r.Summary
	}
}

func (s *valueBranchState) submission(store *storage.Store, run sectorRun, b sectorIdentity) llm.RegisteredTool {
	stage := "shortlist"
	if s.Stage == "shortlist" {
		stage = "conclusions"
	} else if s.Stage == "conclusions" {
		stage = "complete"
	}
	financial := slices.Contains(b.Tools, "financial")
	spec := valueSubmitSpec(stage, financial)
	return llm.RegisteredTool{Spec: spec, Version: valueReceiptVersion, Handler: func(ctx context.Context, args json.RawMessage) (any, error) {
		var r valueReceipt
		if decodeMarketSubmission(args, &r) != nil {
			return nil, errors.New("请检查价值研究提交字段与类型")
		}
		if r.Stage != stage || !onlyReceiptFields(args, spec.Parameters["required"].([]string)...) {
			return nil, errors.New(spec.Description)
		}
		if err := s.validate(&r); err != nil {
			return nil, err
		}
		for _, f := range r.Conclusions {
			if f.Filing != nil {
				if !financial || f.Role != "watch" {
					return nil, errors.New("仅获财务授权的 watch 可登记报告窗口")
				}
				if _, err := f.Filing.claim(f.Code, run.Cutoff); err != nil {
					return nil, err
				}
			}
		}
		scope := llm.SubmissionScope{RunID: run.ID, TaskCode: valueReceiptTask, BranchID: b.Branch, Stage: "value_" + r.Stage, SchemaVersion: valueReceiptVersion, AgentID: b.Agent, AgentVersionID: b.Version, ModelID: b.Model, Attempt: run.Attempt}
		out, err := llm.SubmissionTool(store, scope, spec, func(json.RawMessage) (any, error) { return r, nil }).Handler(ctx, args)
		if err == nil {
			s.accept(r)
		}
		return out, err
	}}
}

// Restore only receipts belonging to the same frozen identity. A retry must
// re-read evidence via EvidenceHook before submitting a new conclusion.
func (s *valueBranchState) restore(ctx context.Context, store *storage.Store, run sectorRun, b sectorIdentity) error {
	rows, err := store.OLTP.Reader.QueryContext(ctx, `SELECT stage,content,digest,task_code,agent_id,agent_version_id,model_id,schema_version FROM task_submission WHERE run_id=? AND branch_id=? ORDER BY id`, run.ID, b.Branch)
	if err != nil {
		return err
	}
	defer rows.Close()
	var receipts []valueReceipt
	for rows.Next() {
		var stage, raw, digest, task, schema string
		var agent, version, model int64
		var r valueReceipt
		if err := rows.Scan(&stage, &raw, &digest, &task, &agent, &version, &model, &schema); err != nil {
			return err
		}
		if task != valueReceiptTask || agent != b.Agent || version != b.Version || model != b.Model || schema != valueReceiptVersion || digest != fmt.Sprintf("%x", sha256.Sum256([]byte(raw))) || decodeMarketSubmission([]byte(raw), &r) != nil || stage != "value_"+r.Stage {
			return errors.New("VALUE_RECEIPT_INVALID")
		}
		receipts = append(receipts, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range receipts {
		if r.Stage == "conclusions" {
			if err := s.restoreEvidence(ctx, store, run, b); err != nil {
				return err
			}
		}
		if err := s.validate(&r); err != nil {
			return err
		}
		s.accept(r)
	}
	return nil
}

func (s *valueBranchState) restoreEvidence(ctx context.Context, store *storage.Store, run sectorRun, b sectorIdentity) error {
	rows, err := store.OLTP.Reader.QueryContext(ctx, `SELECT tool_name,tool_version,request_json,payload_json FROM agent_tool_evidence WHERE run_id=? AND branch_id=? AND scope_key=? AND algo_version='v1'`, run.ID, b.Branch, run.Scope)
	if err != nil {
		return err
	}
	defer rows.Close()
	tools := s.tools(store, run, b)
	for rows.Next() {
		var tool, version, args, raw string
		if err := rows.Scan(&tool, &version, &args, &raw); err != nil {
			return err
		}
		if !slices.ContainsFunc(tools, func(t llm.RegisteredTool) bool {
			return t.Spec.Name == tool && t.Version == version && tool != valueSubmit
		}) {
			return llm.OutsideScope
		}
		var payload struct {
			Refs []string `json:"refs"`
		}
		if err := sectorDecode(store, raw, &payload); err != nil {
			return err
		}
		s.noteQuery([]byte(args))
		for _, ref := range payload.Refs {
			s.visible[ref] = true
		}
	}
	return rows.Err()
}

func (s *valueBranchState) noteQuery(args json.RawMessage) {
	var q struct {
		Code  string
		Codes []string
	}
	if json.Unmarshal(args, &q) != nil {
		return
	}
	for _, code := range append(q.Codes, q.Code) {
		if s.selected[code] {
			s.checked[code] = true
		}
	}
}

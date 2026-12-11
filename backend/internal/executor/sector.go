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
	"sync"
	"time"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

const sectorTask = "workbench_sector_analysis"
const sectorSubmit = "submit_sector_selection"

type sectorIdentity struct {
	Branch    string   `json:"branch_id"`
	Agent     int64    `json:"agent_id"`
	Version   int64    `json:"agent_version_id"`
	Model     int64    `json:"model_id"`
	VersionNo int64    `json:"version_no"`
	Prompt    string   `json:"prompt_content"`
	Workflow  string   `json:"workflow"`
	Tools     []string `json:"tools"`
}
type sectorFrozen struct {
	ForDate string                 `json:"for_date"`
	Agents  []sectorIdentity       `json:"agents"`
	Boards  map[string]sectorBoard `json:"boards"`
	Gaps    []string               `json:"gaps"`
}
type sectorRun struct {
	ID                                 int64
	Attempt                            int
	Formal, Replay                     bool
	Day, Phase, Policy, Scope, Trigger string
	Anchor, Cutoff                     time.Time
	sectorFrozen
}

func NewSectorAnalysisHandler(store *storage.Store) scheduler.JobHandler {
	return func(ctx context.Context, id int64, input map[string]any) (string, error) {
		run, err := loadSectorRun(ctx, store, id)
		if err != nil {
			return "", err
		}
		if simulation, _ := input["simulation"].(bool); simulation {
			run.Formal = false
		}
		issues := map[string]string{}
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, identity := range run.Agents {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			idCopy := identity
			wg.Add(1)
			go func() {
				defer wg.Done()
				issue := executeSectorBranch(ctx, store, run, idCopy)
				mu.Lock()
				issues[idCopy.Branch] = issue
				mu.Unlock()
			}()
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return publishSectorRun(ctx, store, run, issues)
	}
}

func loadSectorRun(ctx context.Context, store *storage.Store, id int64) (sectorRun, error) {
	run := sectorRun{ID: id}
	var snapshotRaw, config, stamp, anchor, cutoff, status string
	err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT r.target_date,COALESCE(r.session_phase,'postclose'),COALESCE(r.side_effect_policy,'none'),COALESCE(r.scope_key,'global'),COALESCE(r.trigger_kind,''),COALESCE(r.formal,0)<>0,COALESCE(r.evidence_replay_only,0)<>0,r.attempt_count,r.status,COALESCE(r.analysis_at,r.created_at,''),COALESCE(r.evidence_anchor_at,''),COALESCE(r.evidence_cutoff_at,''),COALESCE(r.run_snapshot,'{}'),COALESCE(d.config,'{}') FROM job_run r JOIN job_definition d ON d.id=r.job_id WHERE r.id=? AND d.code=?`, id, sectorTask).Scan(&run.Day, &run.Phase, &run.Policy, &run.Scope, &run.Trigger, &run.Formal, &run.Replay, &run.Attempt, &status, &stamp, &anchor, &cutoff, &snapshotRaw, &config)
	if err != nil {
		return run, err
	}
	if status != "running" && status != "acquiring" {
		return run, errors.New("SECTOR_RUN_NOT_ACTIVE")
	}
	if run.Phase != "postclose" && run.Phase != "intraday" {
		return run, errors.New("SECTOR_PHASE_NOT_SUPPORTED")
	}
	if run.Scope != "global" {
		return run, errors.New("SECTOR_SCOPE_NOT_SUPPORTED")
	}
	var snapshot map[string]json.RawMessage
	if err := sectorDecode(store, snapshotRaw, &snapshot); err != nil {
		return run, err
	}
	if snapshot == nil {
		snapshot = map[string]json.RawMessage{}
	}
	if frozen := snapshot["sector_runtime"]; len(frozen) > 0 {
		if err := json.Unmarshal(frozen, &run.sectorFrozen); err != nil {
			return run, err
		}
		run.Anchor, err = time.Parse(time.RFC3339Nano, anchor)
		if err != nil {
			return run, err
		}
		run.Cutoff, err = time.Parse(time.RFC3339Nano, cutoff)
		run.Replay = run.Replay || run.Attempt > 1
		return run, err
	}
	if run.Replay || run.Attempt > 1 {
		return run, errors.New("SECTOR_FROZEN_SCOPE_MISSING：不能用当前数据重建原运行")
	}
	run.Cutoff, err = time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return run, errors.New("SECTOR_CUTOFF_MISSING")
	}
	run.Anchor, err = time.Parse(time.RFC3339, run.Day+"T15:00:00+08:00")
	if err != nil {
		return run, errors.New("SECTOR_DATE_INVALID")
	}
	if run.Phase == "intraday" {
		// At most the previous open day's close; never mislabel daily bars as live quotes.
		var prev string
		if err := store.OLAP.DB.QueryRowContext(ctx, `SELECT COALESCE(CAST(MAX(trade_date) AS VARCHAR),'') FROM market_trading_day WHERE is_open AND trade_date<CAST(? AS DATE)`, run.Day).Scan(&prev); err != nil {
			return run, err
		}
		run.Anchor, err = time.Parse(time.RFC3339, prev+"T15:00:00+08:00")
		if err != nil {
			return run, errors.New("SECTOR_PREVIOUS_OPEN_DAY_MISSING")
		}
		run.Gaps = append(run.Gaps, "盘中行情未接入；板块和成分仅使用上一开市日收盘证据")
	} else if run.Anchor.After(run.Cutoff) {
		return run, errors.New("SECTOR_CLOSE_NOT_AVAILABLE")
	}
	if run.Phase == "intraday" {
		run.ForDate = run.Day
	} else {
		if err := store.OLAP.DB.QueryRowContext(ctx, `SELECT COALESCE(CAST(MIN(trade_date) AS VARCHAR),'') FROM market_trading_day WHERE is_open AND trade_date>CAST(? AS DATE)`, run.Day).Scan(&run.ForDate); err != nil {
			return run, err
		}
	}
	if run.ForDate == "" {
		return run, errors.New("FOR_DATE_MISSING：交易日历没有适用日")
	}
	var ids []json.RawMessage
	if raw, ok := snapshot["agent_ids"]; ok {
		if json.Unmarshal(raw, &ids) != nil {
			return run, errors.New("SECTOR_AGENT_IDS_INVALID")
		}
	} else {
		var cfg struct {
			Agents []json.RawMessage `json:"agents"`
		}
		if err := sectorDecode(store, config, &cfg); err != nil {
			return run, err
		}
		ids = cfg.Agents
	}
	seen := map[int64]bool{}
	for _, raw := range ids {
		agent, err := strconv.ParseInt(strings.Trim(string(raw), `"`), 10, 64)
		if err != nil || agent < 1 {
			return run, errors.New("SECTOR_AGENT_IDS_INVALID")
		}
		if seen[agent] {
			continue
		}
		seen[agent] = true
		branch := sectorIdentity{Agent: agent, Branch: fmt.Sprintf("agent:%d", agent)}
		var tools string
		err = store.OLTP.Reader.QueryRowContext(ctx, `SELECT v.id,COALESCE(v.model_id,0),COALESCE(v.version_no,0),COALESCE(v.tools,'[]'),COALESCE(p.content,''),COALESCE(w.content,'') FROM agent a JOIN agent_version v ON v.agent_id=a.id LEFT JOIN job_prompt_revision p ON p.id=v.prompt_revision_id LEFT JOIN agent_task_prompt ap ON ap.agent_id=a.id AND ap.task_code=? LEFT JOIN job_definition d ON d.code=? LEFT JOIN job_prompt j ON j.id=COALESCE(ap.prompt_id,d.prompt_id) LEFT JOIN job_prompt_revision w ON w.id=j.current_revision_id WHERE a.id=? AND a.status='enabled' ORDER BY v.version_no DESC,v.id DESC LIMIT 1`, sectorTask, sectorTask, agent).Scan(&branch.Version, &branch.Model, &branch.VersionNo, &tools, &branch.Prompt, &branch.Workflow)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return run, err
		}
		if err == nil {
			if err := sectorDecode(store, tools, &branch.Tools); err != nil {
				return run, err
			}
			branch.Prompt, err = store.Blobs.Resolve(branch.Prompt)
			if err != nil {
				return run, err
			}
			branch.Workflow, err = store.Blobs.Resolve(branch.Workflow)
			if err != nil {
				return run, err
			}
		}
		run.Agents = append(run.Agents, branch)
	}
	if len(run.Agents) == 0 {
		return run, errors.New("AGENT_NOT_BOUND：板块分析任务未绑定 Agent")
	}
	run.Boards, err = freezeSectorBoards(ctx, store, run)
	if err != nil {
		return run, err
	}
	if len(run.Boards) == 0 {
		return run, errors.New("SNAPSHOT_MEMBERSHIP_MISSING：没有可验证的板块成分")
	}
	run.Gaps = append(run.Gaps, "取数范围限于本地板块与成分日线；资金流、资讯、财务与估值未接入板块证据")
	snapshot["sector_runtime"], err = json.Marshal(run.sectorFrozen)
	if err != nil {
		return run, err
	}
	snapshot["agents"], _ = json.Marshal(run.Agents)
	snapshot["for_date"], _ = json.Marshal(run.ForDate)
	snapshot["sector_submission_protocol"] = json.RawMessage(`"staged.v1"`)
	var facts map[string]json.RawMessage
	_ = json.Unmarshal(snapshot["facts"], &facts)
	if facts == nil {
		facts = map[string]json.RawMessage{}
	}
	facts["for_date"] = snapshot["for_date"]
	snapshot["facts"], _ = json.Marshal(facts)
	raw, _ := json.Marshal(snapshot)
	stored, _, err := store.Blobs.MaybeOffload(string(raw), storage.DefaultOffloadThreshold)
	if err != nil {
		return run, err
	}
	res, err := store.OLTP.Exec(ctx, `UPDATE job_run SET run_snapshot=?,session_phase=?,pipeline_protocol='analysis_pipeline.tool_evidence.v1',evidence_scope_key=?,evidence_anchor_at=?,evidence_cutoff_at=? WHERE id=? AND attempt_count=? AND status IN ('running','acquiring')`, stored, run.Phase, run.Scope, run.Anchor.Format(time.RFC3339Nano), run.Cutoff.Format(time.RFC3339Nano), id, run.Attempt)
	if err != nil {
		return run, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return run, errors.New("STALE_ATTEMPT")
	}
	return run, nil
}

func sectorDecode(store *storage.Store, raw string, value any) error {
	text, err := store.Blobs.Resolve(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(text), value)
}

func executeSectorBranch(ctx context.Context, store *storage.Store, run sectorRun, branch sectorIdentity) string {
	state, err := loadSectorState(ctx, store, run.ID, branch)
	if err != nil {
		return "SECTOR_RECEIPT_READ_FAILED"
	}
	if state.Completed {
		return ""
	}
	if !slices.Contains(branch.Tools, "board") || !slices.Contains(branch.Tools, sectorSubmit) {
		return "TOOL_NOT_AUTHORIZED"
	}
	cfg, err := llm.ResolveActiveModel(ctx, store, branch.Model)
	if err != nil {
		return "MODEL_UNAVAILABLE"
	}
	pending, visible := map[string]bool{}, map[string]bool{}
	scope := llm.EvidenceScope{RunID: run.ID, BranchID: branch.Branch, ScopeKey: run.Scope, Attempt: run.Attempt, AnchorAt: run.Anchor, CutoffAt: run.Cutoff, ReplayOnly: run.Replay}
	evidence := llm.EvidenceHook(store, scope, sectorSubmit)
	tools := append(sectorReadTools(store, run), llm.ExperienceSearchTool(store), sectorSubmissionTool(store, run, branch, &state, visible))
	lastError := "SECTOR_COMPLETE_MISSING"
	anchorStr := run.Anchor.Format(time.RFC3339)
	dayStr := run.Anchor.Format(time.DateOnly)
	prompt := fmt.Sprintf("板块分析日 %s；适用日 %s；行情锚点 %s；可信截止 %s。先 read_sector_boards，再 read_board_members。用 submit_sector_selection 分三阶段提交，每次只交当前阶段：\n"+
		"1) boards: {\"stage\":\"boards\",\"boards\":[{\"board_code\":\"881101.TI\",\"reason\":\"...\",\"evidence_refs\":[\"sector:881101.TI:%s\"]}]}\n"+
		"2) candidates(每批1-10只): {\"stage\":\"candidates\",\"candidates\":[{\"code\":\"600519.SH\",\"board_code\":\"881101.TI\",\"reason\":\"...\",\"evidence_refs\":[\"market_bar:600519.SH:%s\"],\"indicators\":[{\"name\":\"收盘价\",\"value\":\"1500\",\"unit\":\"元\",\"observed_at\":\"%s\",\"evidence_ref\":\"market_bar:600519.SH:%s\"}],\"entry\":{\"target_date\":\"%s\",\"status\":\"待触发\",\"price_zone\":null,\"condition\":\"...\",\"invalidation\":\"...\"}}]}\n"+
		"3) complete: 有候选时 {\"stage\":\"complete\"}；无候选时 {\"stage\":\"complete\",\"empty_reason\":\"...\"}\n"+
		"只能引用上一轮已返回且属于相应板块或成分的 ref；不要补造数据。已受理状态：boards=%t，候选=%d。缺项：%s",
		run.Day, run.ForDate, anchorStr, run.Cutoff.Format(time.RFC3339),
		dayStr, dayStr, anchorStr, dayStr, run.ForDate,
		state.Boards != nil, len(state.Candidates), strings.Join(run.Gaps, "；"))
	if state.Boards != nil {
		raw, _ := json.Marshal(state.Boards)
		prompt += "\n已接收入选板块（不要重交）：" + string(raw)
		for _, c := range state.Candidates {
			prompt += "\n已接收候选：" + c.BoardCode + "/" + c.Code
		}
	}
	if block := experienceBlock(ctx, store, llm.ExperienceDomainMarketSector, run.Anchor); block != "" {
		prompt += "\n\n" + block + "\n需要更多历史规则时可调用 search_experiences；经验只作参考，与冻结证据冲突时以本轮锚点数据为准并写明失效条件。"
	}
	_, loopErr := llm.RunAgentLoopWithOptions(ctx, llm.NewClient(0), cfg, strings.TrimSpace(branch.Prompt+"\n\n"+branch.Workflow), prompt, tools, llm.LoopOptions{RequiredSubmission: sectorSubmit, SubmissionComplete: func() bool { return state.Completed }, BeforeModel: func(ctx context.Context) (func(), error) {
		for ref := range pending {
			visible[ref] = true
		}
		clear(pending)
		return llm.ModelSlot(ctx, store, 2)
	}, Invoke: func(ctx context.Context, tool llm.RegisteredTool, args json.RawMessage) (any, error) {
		result, err := evidence(ctx, tool, args)
		if err != nil {
			lastError = err.Error()
			return nil, err
		}
		if tool.Spec.Name != sectorSubmit {
			var out struct {
				Refs      []string `json:"refs"`
				BoardCode string   `json:"board_code"`
			}
			if raw, ok := result.(json.RawMessage); ok && json.Unmarshal(raw, &out) == nil {
				for _, ref := range out.Refs {
					pending[ref] = true
					if out.BoardCode != "" {
						pending[out.BoardCode+"/"+ref] = true
					}
				}
			}
		}
		return result, nil
	}})
	if state.Completed {
		return ""
	}
	if loopErr != nil {
		if lastError == "" {
			return loopErr.Error()
		}
		return lastError + "; " + loopErr.Error()
	}
	return lastError
}

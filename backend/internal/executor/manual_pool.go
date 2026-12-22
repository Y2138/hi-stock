package executor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

// Manual review is read-only. Keep one target per entry, even when several
// agents selected the same stock. The stock adapter supplies phase-specific bars.
func manualPoolTargets(ctx context.Context, s *storage.Store, r manualRequest) ([]manualTarget, error) {
	var id int64
	if r.Subject != "all" {
		var err error
		id, err = strconv.ParseInt(r.Subject, 10, 64)
		if err != nil || id < 1 || strconv.FormatInt(id, 10) != r.Subject {
			return nil, errors.New("POOL_SCOPE_INVALID")
		}
	}
	if r.Cutoff.IsZero() {
		return nil, errors.New("POOL_CUTOFF_MISSING")
	}
	rows, err := s.OLTP.Reader.QueryContext(ctx, `SELECT e.id,e.instrument_code,e.agent_id,e.agent_version_id,
		COALESCE(e.review_baseline_version_id,e.agent_version_id),e.status,COALESCE(e.review_owner,'source_agent'),
		COALESCE(e.evidence,''),COALESCE(e.invalidation,''),COALESCE(e.updated_at,''),COALESCE(e.entry_date,''),
		COALESCE(e.source_run_id,0),COALESCE(e.source_ref,''),COALESCE(e.entry_origin,''),COALESCE((SELECT t.content FROM task_submission t
		 WHERE t.run_id=e.source_run_id AND t.agent_id=e.agent_id AND t.agent_version_id=e.agent_version_id
		 AND t.task_code=? AND t.stage IN ('sector_candidates','sector_selection')
		 AND (e.adopted_submission_id IS NULL OR e.adopted_submission_id=t.id)
		 AND (e.adopted_branch_id IS NULL OR e.adopted_branch_id=t.branch_id)
		 AND julianday(t.received_at)<=julianday(?) ORDER BY t.id DESC LIMIT 1),'')
		FROM workbench_pool_entry e WHERE e.pool='attention' AND e.status IN ('active','review_required')
		AND (?=0 OR e.id=?) AND (e.entry_date IS NULL OR e.entry_date<=?)
		AND (e.updated_at IS NULL OR julianday(e.updated_at)<=julianday(?)) ORDER BY e.id`,
		sectorTask, r.Cutoff.Format(time.RFC3339Nano), id, id, r.Day, r.Cutoff.Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var targets []manualTarget
	var sources []poolSource
	for rows.Next() {
		var src poolSource
		var date, ref, origin, raw string
		var runID int64
		if err := rows.Scan(&src.ID, &src.Code, &src.Agent, &src.Version, &src.Baseline, &src.Status, &src.Owner,
			&src.Evidence, &src.Invalidation, &src.Updated, &date, &runID, &ref, &origin, &raw); err != nil {
			return nil, err
		}
		facts := map[string]any{"entry_id": src.ID, "instrument_code": src.Code, "source_agent_id": src.Agent,
			"source_version_id": src.Version, "review_baseline_version_id": src.Baseline, "review_owner": src.Owner,
			"source_run_id": poolID(runID), "entry_date": date, "status": src.Status, "updated_at": src.Updated,
			"entry_evidence": src.Evidence, "invalidation": src.Invalidation}
		t := manualTarget{ID: strconv.FormatInt(src.ID, 10), Code: src.Code, Label: fmt.Sprintf("%s · 来源 #%d", src.Code, src.ID), Facts: facts,
			Instruction: "仅复核本来源。按行情时点核对原计划适用日、介入条件、风险与失效条件，给出继续关注、更新观察、待核或建议失效及依据。历史计划不自动失效；缺数据或无法判断触发先后时待核，不改写原计划或池状态。"}
		var receipt sectorStageRequest
		if origin == "value_confirmed" {
			facts["entry_origin"], facts["source_ref"] = origin, ref
			t.Instruction = "仅复核该价值来源的经营假设、反证和下一验证点，给出维持、修订、待核或建议失效及依据。缺少经营证据时待核，不以技术止损或价格波动判定经营逻辑失效，不改写池状态。"
		} else if raw != "" && sectorDecode(s, raw, &receipt) == nil {
			for _, c := range receipt.Candidates {
				if c.Code != src.Code || c.BoardCode == "" {
					continue
				}
				if ref == fmt.Sprintf("sector:%d:%d:%d:%s:%s", runID, src.Agent, src.Version, c.BoardCode, c.Code) ||
					ref == fmt.Sprintf("sector:%d:%d:%s:%s", runID, src.Version, c.BoardCode, c.Code) {
					facts["original_plan"] = c
					break
				}
			}
		}
		if origin != "value_confirmed" && facts["original_plan"] == nil {
			t.Gaps = append(t.Gaps, "未取得匹配该来源的原始计划回执，仅核对已记录条件，不推定介入区间")
		}
		sources = append(sources, src)
		targets = append(targets, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if id != 0 && len(targets) == 0 {
		return nil, sql.ErrNoRows
	}
	for i, src := range sources {
		if err := resolvePoolReviewer(ctx, s, &src); err != nil {
			return nil, err
		}
		t := &targets[i]
		if src.ReviewerID == 0 {
			t.Gaps = append(t.Gaps, "无可用责任 Agent，待复核")
			continue
		}
		var tools string
		if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT COALESCE(tools,'[]') FROM agent_version WHERE id=? AND agent_id=?`, src.ReviewerVersion, src.ReviewerID).Scan(&tools); err != nil {
			return nil, err
		}
		if err := sectorDecode(s, tools, &t.Tools); err != nil || !slices.Contains(t.Tools, "market") {
			t.Gaps = append(t.Gaps, "责任 Agent 缺有效行情权限，待复核")
			continue
		}
		t.AgentID, t.VersionID, t.ModelID = src.ReviewerID, src.ReviewerVersion, src.Model
		t.Prompt = src.Prompt
		t.Instruction = strings.TrimSpace(src.Workflow + "\n" + t.Instruction)
		t.Facts.(map[string]any)["reviewer"] = src.Reviewer
	}
	return targets, nil
}

package executor

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"hi-stock/backend/internal/api/workbench"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

type sectorPoolReceipt struct {
	Branch     string  `json:"branch_id"`
	Code       string  `json:"code"`
	Board      string  `json:"board_code"`
	Pooled     bool    `json:"pooled"`
	Idempotent bool    `json:"idempotent"`
	EntryID    string  `json:"entry_id,omitempty"`
	Reason     *string `json:"reason"`
	Dropped    bool    `json:"dropped,omitempty"`
}

type sectorBranchResult struct {
	Branch string `json:"branch_id"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

func publishSectorRun(ctx context.Context, store *storage.Store, run sectorRun, issues map[string]string) (string, error) {
	var report strings.Builder
	fmt.Fprintf(&report, "# 板块分析与筛选\n\n交易日 %s；适用日 %s；事实截至 %s。\n", run.Day, run.ForDate, run.Anchor.Format(time.RFC3339))
	gaps := append([]string{}, run.Gaps...)
	branches := make([]sectorBranchResult, 0, len(run.Agents))
	slots := map[string]any{}
	versions := []string{}
	failed := 0
	err := store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		var status, artifactsRaw, snapshotRaw string
		var attempt int
		var replay, eligible bool
		if err := tx.QueryRowContext(ctx, `SELECT status,attempt_count,COALESCE(artifacts,'[]'),COALESCE(run_snapshot,'{}'),
			COALESCE(evidence_replay_only,0)<>0, COALESCE(formal=1 AND side_effect_policy='full'
			AND session_phase='postclose' AND scope_key='global' AND trigger_kind='cron'
			AND julianday(scheduled_for)>=julianday(?) AND target_date=? AND COALESCE(force_refresh,0)=0,0)
			FROM job_run WHERE id=?`, run.Anchor.Format(time.RFC3339Nano), run.Day, run.ID).Scan(&status, &attempt, &artifactsRaw, &snapshotRaw, &replay, &eligible); err != nil {
			return err
		}
		if attempt != run.Attempt || (status != "running" && status != "acquiring") {
			return errors.New("STALE_ATTEMPT")
		}
		var snapshot struct {
			Simulation bool `json:"simulation"`
			Shadow     bool `json:"shadow_product"`
		}
		if err := sectorDecode(store, snapshotRaw, &snapshot); err != nil {
			return err
		}
		isReplay := replay || run.Replay || attempt != 1
		formal := eligible && run.Formal && run.Policy == "full" && run.Phase == "postclose" &&
			run.Trigger == "cron" && run.Scope == "global" && !isReplay && !snapshot.Simulation && !snapshot.Shadow
		var alreadyFormal bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM analysis_run_index WHERE run_id=? AND formal=1)`, run.ID).Scan(&alreadyFormal); err != nil {
			return err
		}
		formalReason := "本次不是定时正式版"
		if isReplay {
			formalReason = "回放不自动入池"
		} else if run.Phase != "postclose" {
			formalReason = "本次不是盘后运行"
		}
		states := make([]sectorState, 0, len(run.Agents))
		for _, b := range run.Agents {
			state, err := readSectorState(ctx, tx, run.ID, b)
			if err != nil {
				return err
			}
			states = append(states, state)
			branch := sectorBranchResult{Branch: b.Branch, Status: "success"}
			var output map[string]any
			fmt.Fprintf(&report, "\n## %s\n", b.Branch)
			if !state.Completed {
				branch.Status = "failed"
				branch.Error = "该分支没有最终完成回执（sector_complete）"
				if issue := issues[b.Branch]; issue != "" {
					branch.Error += "；执行报告：" + issue
				}
				failed++
				gaps = append(gaps, b.Branch+" 失败："+branch.Error)
			} else {
				picks := []map[string]any{}
				for _, p := range state.Candidates {
					fmt.Fprintf(&report, "\n- %s（%s）：%s。%s：%s；失效：%s。", p.Code, p.BoardCode, p.Reason, p.Entry.Status, p.Entry.Condition, p.Entry.Invalidation)
					picks = append(picks, map[string]any{"code": p.Code, "sector_code": p.BoardCode, "reason": p.Reason, "evidence": p.Refs, "invalidation": p.Entry.Invalidation, "entry": p.Entry, "indicators": p.Indicators})
				}
				if state.EmptyReason != nil {
					fmt.Fprintf(&report, "\n无候选：%s\n", *state.EmptyReason)
				}
				selected := []map[string]any{}
				for _, pick := range state.Boards {
					selected = append(selected, map[string]any{"code": pick.BoardCode, "name": run.Boards[pick.BoardCode].Name, "reason": pick.Reason, "evidence": pick.Refs})
				}
				output = map[string]any{"date": run.Day, "for_date": run.ForDate, "sectors": selected, "instruments": picks, "pool_results": []any{}, "empty_reason": state.EmptyReason}
			}
			branches = append(branches, branch)
			version := strconv.FormatInt(b.Version, 10)
			if b.Version == 0 {
				version = strconv.FormatInt(b.Agent, 10)
			}
			versions = append(versions, version)
			var branchErr any
			if branch.Error != "" {
				branchErr = branch.Error
			}
			slots[version] = map[string]any{"agent_id": strconv.FormatInt(b.Agent, 10), "agent_version_id": version, "version_no": b.VersionNo, "status": branch.Status, "output": output, "error": branchErr, "model": nil, "attempts": run.Attempt, "updated_at": time.Now().UTC().Format(time.RFC3339Nano)}
		}
		if err := appendSectorEvidenceGaps(ctx, tx, run.ID, &gaps); err != nil {
			return err
		}
		if alreadyFormal {
			// Repeated publish/replay cannot overwrite the original receipts or formal result.
			return nil
		}
		var pooled map[string]int
		var poolRejected []sectorPoolReceipt
		var receiptJSON any
		if failed != 0 {
			formal = false
			formalReason = "分支未全部完成：不是完整结论"
		}
		if formal {
			pooled = map[string]int{"added": 0, "idempotent": 0, "rejected": 0, "dropped": 0}
			receipts := []sectorPoolReceipt{}
			for i, state := range states {
				b := run.Agents[i]
				items, err := adoptSectorBranch(ctx, store, tx, run, b, state.Candidates)
				if err != nil {
					return err
				}
				version := strconv.FormatInt(b.Version, 10)
				slots[version].(map[string]any)["output"].(map[string]any)["pool_results"] = items
				receipts = append(receipts, items...)
				for _, item := range items {
					switch {
					case item.Dropped:
						pooled["dropped"]++
					case item.Idempotent:
						pooled["idempotent"]++
					case item.Pooled:
						pooled["added"]++
					default:
						pooled["rejected"]++
						if len(poolRejected) < 20 {
							poolRejected = append(poolRejected, item)
						}
					}
				}
			}
			fmt.Fprintf(&report, "\n\n关注池：新增 %d，复用原来源 %d，额度拒绝 %d，忽略 %d。\n", pooled["added"], pooled["idempotent"], pooled["rejected"], pooled["dropped"])
			raw, _ := json.Marshal(receipts)
			receiptJSON = string(raw)
		}
		gapsJSON, _ := json.Marshal(gaps)
		if _, err := tx.ExecContext(ctx, `UPDATE job_run SET data_gaps=? WHERE id=?`, string(gapsJSON), run.ID); err != nil {
			return err
		}
		if failed == len(branches) {
			return nil
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM task_submission WHERE run_id=?`, run.ID).Scan(&count); err != nil {
			return err
		}
		// Exact legacy result contract; richer presentation goes in headline/artifacts.
		branchJSON, _ := json.Marshal(map[string]any{"branches": branches, "submissions": count})
		_, err := tx.ExecContext(ctx, `INSERT INTO sector_analysis_result(run_id,branches_json,pool_receipts_json,gaps_json,created_at) VALUES(?,?,?,?,?) ON CONFLICT(run_id) DO UPDATE SET branches_json=excluded.branches_json,pool_receipts_json=excluded.pool_receipts_json,gaps_json=excluded.gaps_json`, run.ID, string(branchJSON), receiptJSON, string(gapsJSON), time.Now().UTC().Format(time.RFC3339Nano))
		if err != nil {
			return err
		}
		outcome := "complete"
		if failed > 0 {
			outcome = "partial"
		}
		var reason any = formalReason
		if formal {
			reason = nil
		}
		head := map[string]any{"branches": len(branches), "submissions": count, "formal": formal, "formal_ineligible_reason": reason, "pooled": pooled, "gaps": gaps}
		if len(poolRejected) > 0 {
			head["pool_rejected"] = poolRejected
		}
		headline, _ := json.Marshal(head)
		_, err = tx.ExecContext(ctx, `INSERT INTO analysis_run_index(run_id,domain,sub_kind,target_date,for_date,analysis_at,session_phase,trigger_kind,scope_key,scope_label,formal,status,headline_json,published_at,data_mode) VALUES(?,'sector',?,?,?,?,?,?,?,'全市场',?,?,?,?,'tool_evidence') ON CONFLICT(run_id) DO UPDATE SET formal=excluded.formal,status=excluded.status,headline_json=excluded.headline_json`, run.ID, run.Phase, run.Day, run.ForDate, run.Anchor.Format(time.RFC3339Nano), run.Phase, run.Trigger, run.Scope, formal, outcome, string(headline), time.Now().UTC().Format(time.RFC3339Nano))
		if err != nil {
			return err
		}
		var artifacts []map[string]any
		if err := sectorDecode(store, artifactsRaw, &artifacts); err != nil {
			return err
		}
		slices.Sort(versions)
		digest := sha256.Sum256([]byte(strings.Join(versions, ",")))
		artifact := map[string]any{"kind": "agent_branches", "business_key": fmt.Sprintf("%s:%s:%x", sectorTask, run.Day, digest[:6]), "slots": slots}
		at := slices.IndexFunc(artifacts, func(a map[string]any) bool { return a["kind"] == "agent_branches" })
		if at >= 0 {
			if key, ok := artifacts[at]["business_key"].(string); ok && key != "" {
				artifact["business_key"] = key
			}
			artifacts[at] = artifact
		} else {
			artifacts = append(artifacts, artifact)
		}
		jsonArtifacts, err := json.Marshal(artifacts)
		if err != nil {
			return err
		}
		stored, _, err := store.Blobs.MaybeOffload(string(jsonArtifacts), storage.DefaultOffloadThreshold)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE job_run SET artifacts=? WHERE id=?`, stored, run.ID)
		return err
	})
	if err != nil {
		return "", err
	}
	if failed == len(branches) {
		return "", errors.New("SECTOR_NO_BRANCH_COMPLETED：没有分支拿到最终回执，不发布板块结果")
	}
	if len(gaps) > 0 {
		report.WriteString("\n\n## 数据缺项\n\n- " + strings.Join(gaps, "\n- ") + "\n")
	}
	if failed > 0 {
		return report.String(), scheduler.PartialResult("板块分析部分分支未获得最终回执")
	}
	return report.String(), nil
}

func adoptSectorBranch(ctx context.Context, store *storage.Store, tx *sql.Tx, run sectorRun, b sectorIdentity, candidates []sectorCandidate) ([]sectorPoolReceipt, error) {
	receipts := []sectorPoolReceipt{}
	seen := map[string]bool{}
	for _, p := range candidates {
		item := sectorPoolReceipt{Branch: b.Branch, Code: p.Code, Board: p.BoardCode}
		var reason string
		switch {
		case strings.TrimSpace(p.Code) == "" || strings.TrimSpace(p.BoardCode) == "":
			reason = "候选缺少标的或板块代码"
		case seen[p.Code]:
			reason = "同一分支重复标的，只保留一条"
		}
		if reason != "" {
			item.Dropped, item.Reason = true, &reason
		} else {
			seen[p.Code] = true
			evidence := []string{p.Reason}
			for _, v := range p.Indicators {
				value := v.Name + " " + v.Value
				if v.Unit != nil && *v.Unit != "" {
					value += " " + *v.Unit
				}
				evidence = append(evidence, value)
			}
			evidence = append(evidence, fmt.Sprintf("介入：%s｜条件 %s｜失效 %s", p.Entry.Status, p.Entry.Condition, p.Entry.Invalidation))
			result, err := workbench.AddFormalSectorPoolEntry(ctx, store, tx, run.ID, b.Agent, b.Version,
				run.Day, p.Code, p.BoardCode, strings.Join(evidence, "；"), p.Entry.Invalidation)
			if err != nil {
				return nil, err
			}
			item.Pooled, item.Idempotent, item.EntryID, item.Reason = result.ID != "", result.Idempotent, result.ID, result.RejectedReason
		}
		receipts = append(receipts, item)
	}
	return receipts, nil
}

func appendSectorEvidenceGaps(ctx context.Context, tx *sql.Tx, id int64, gaps *[]string) error {
	rows, err := tx.QueryContext(ctx, `SELECT gaps_json FROM agent_tool_evidence WHERE run_id=? AND gaps_json IS NOT NULL ORDER BY id`, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		var values []string
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &values); err != nil {
			return err
		}
		for _, v := range values {
			if !slices.Contains(*gaps, v) {
				*gaps = append(*gaps, v)
			}
		}
	}
	return rows.Err()
}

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

// Model calls must finish outside the write transaction. Bind the decision to
// exactly the same receipts that the publisher subsequently reads under lock.
func (run *sectorRun) reviewCompleted(ctx context.Context, store *storage.Store) error {
	states := make([]sectorState, 0, len(run.Agents))
	for _, b := range run.Agents {
		state, err := loadSectorState(ctx, store, run.ID, b)
		if err != nil {
			return err
		}
		if !state.Completed {
			return nil
		}
		states = append(states, state)
	}
	run.ReviewHash = sha256.Sum256([]byte(marketJSONString(states)))
	review, err := reviewSectorCandidates(ctx, store, *run, states)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		run.Review = review
	}
	return nil
}

func (run sectorRun) checkedReview(states []sectorState, failed int) (map[string]any, map[string]int) {
	if run.Reviewer == nil {
		return nil, nil
	}
	selected := map[string]int{}
	info := map[string]any{"agent_id": strconv.FormatInt(run.Reviewer.Agent, 10), "version_no": run.Reviewer.VersionNo, "status": "pending", "items": []any{}, "shortfall": ""}
	if failed > 0 {
		return info, selected
	}
	if run.Review == nil || run.ReviewHash != sha256.Sum256([]byte(marketJSONString(states))) || run.validateReview(run.Review, states) != nil {
		info["status"] = "failed"
		info["error"] = "主 Agent 未完成有效的逐股复核，未自动入池。保留已完成分支，可按原号续跑复核。"
		return info, selected
	}
	info["status"], info["items"], info["shortfall"] = "complete", run.Review.Items, run.Review.Shortfall
	for _, item := range run.Review.Items {
		if item.Rank > 0 {
			selected[item.Code] = item.Rank
		}
	}
	return info, selected
}

func publishSectorRun(ctx context.Context, store *storage.Store, run sectorRun, issues map[string]string) (string, error) {
	var report strings.Builder
	fmt.Fprintf(&report, "# 板块分析与筛选\n\n交易日 %s；适用日 %s；事实截至 %s。\n", run.Day, run.ForDate, run.Anchor.Format(time.RFC3339))
	var marketID any
	if run.Market != nil && run.Market.RunID > 0 {
		marketID = run.Market.RunID
		fmt.Fprintf(&report, "\n大盘对照：运行 #%d。\n", marketID)
	}
	gaps := append([]string{}, run.Gaps...)
	branches := make([]sectorBranchResult, 0, len(run.Agents))
	slots := map[string]any{}
	versions := []string{}
	failed := 0
	var added []string
	var reviewFailed bool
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
				shortlistByCode := map[string]sectorReviewItem{}
				shortlistedCount := 0
				if state.Shortlist != nil {
					for _, item := range state.Shortlist.Items {
						shortlistByCode[item.Code] = item
						if item.Rank > 0 {
							shortlistedCount++
						}
					}
					branchTitle := b.Name
					if branchTitle == "" {
						branchTitle = b.Branch
					}
					fmt.Fprintf(&report, "\n### %s · 本派精选 %d 只（初选 %d 只）\n", branchTitle, shortlistedCount, len(state.Candidates))
					for rank := 1; rank <= shortlistedCount; rank++ {
						for _, v := range state.Shortlist.Items {
							if v.Rank == rank {
								fmt.Fprintf(&report, "\n%d. %s · %s\n   关注条件：%s\n   风险：%s\n", rank, v.Code, v.Reason, v.Condition, v.Risk)
							}
						}
					}
					if shortlistedCount < branchShortlistLimit && strings.TrimSpace(state.Shortlist.Shortfall) != "" {
						fmt.Fprintf(&report, "\n未满 %d 只：%s\n", branchShortlistLimit, state.Shortlist.Shortfall)
					}
				}
				for _, p := range state.Candidates {
					if state.Shortlist == nil {
						fmt.Fprintf(&report, "\n- %s（%s）：%s。%s：%s；失效：%s。", p.Code, p.BoardCode, p.Reason, p.Entry.Status, p.Entry.Condition, p.Entry.Invalidation)
					}
					row := map[string]any{"code": p.Code, "sector_code": p.BoardCode, "reason": p.Reason, "evidence": p.Refs, "invalidation": p.Entry.Invalidation, "entry": p.Entry, "indicators": p.Indicators}
					if sl, ok := shortlistByCode[p.Code]; ok {
						row["shortlist_rank"] = sl.Rank
					}
					picks = append(picks, row)
				}
				if state.EmptyReason != nil {
					fmt.Fprintf(&report, "\n无候选：%s\n", *state.EmptyReason)
				}
				selected := []map[string]any{}
				for _, pick := range state.Boards {
					selected = append(selected, map[string]any{"code": pick.BoardCode, "name": run.Boards[pick.BoardCode].Name, "reason": pick.Reason, "evidence": pick.Refs})
				}
				output = map[string]any{"date": run.Day, "for_date": run.ForDate, "sectors": selected, "instruments": picks, "pool_results": []any{}, "empty_reason": state.EmptyReason}
				if state.Shortlist != nil {
					output["shortlist"] = state.Shortlist
				}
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
		review, selected := run.checkedReview(states, failed)
		if review != nil {
			reviewFailed = review["status"] == "failed"
			if reviewFailed {
				formal = false
				formalReason = review["error"].(string)
				gaps = append(gaps, formalReason)
			}
			var summary strings.Builder
			switch review["status"] {
			case "complete":
				fmt.Fprintf(&summary, "## 主 Agent 精选 · %d 只（已复核 %d 只）\n", len(selected), len(run.Review.Items))
				for rank := 1; rank <= len(selected); rank++ {
					for _, v := range run.Review.Items {
						if v.Rank == rank {
							fmt.Fprintf(&summary, "\n%d. %s · %s\n   关注条件：%s\n   风险：%s\n", rank, v.Code, v.Reason, v.Condition, v.Risk)
						}
					}
				}
				if len(selected) < run.reviewLimit() {
					fmt.Fprintf(&summary, "\n未满 %d 只：%s\n", run.reviewLimit(), run.Review.Shortfall)
				}
			case "failed":
				summary.WriteString(formalReason)
			default:
				summary.WriteString("部分派别未完成，主 Agent 暂未精选，未自动入池。")
			}
			body := report.String()
			report.Reset()
			report.WriteString(summary.String() + run.poolPullbackReport() + "\n\n" + body)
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
				picks := state.Candidates
				var branchPlans map[string]sectorReviewItem
				if selected != nil {
					picks = slices.DeleteFunc(slices.Clone(picks), func(p sectorCandidate) bool { return selected[p.Code] == 0 })
					slices.SortStableFunc(picks, func(a, b sectorCandidate) int { return selected[a.Code] - selected[b.Code] })
				} else if state.Shortlist != nil {
					ranks := map[string]int{}
					branchPlans = map[string]sectorReviewItem{}
					for _, item := range state.Shortlist.Items {
						if item.Rank > 0 {
							ranks[item.Code] = item.Rank
							branchPlans[item.Code] = item
						}
					}
					picks = slices.DeleteFunc(slices.Clone(picks), func(p sectorCandidate) bool { return ranks[p.Code] == 0 })
					slices.SortStableFunc(picks, func(a, b sectorCandidate) int { return ranks[a.Code] - ranks[b.Code] })
				}
				items, err := adoptSectorBranch(ctx, store, tx, run, b, picks, branchPlans)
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
						added = append(added, item.Code)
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
		_, err := tx.ExecContext(ctx, `INSERT INTO sector_analysis_result(run_id,market_context_run_id,branches_json,pool_receipts_json,gaps_json,created_at) VALUES(?,?,?,?,?,?) ON CONFLICT(run_id) DO UPDATE SET market_context_run_id=excluded.market_context_run_id,branches_json=excluded.branches_json,pool_receipts_json=excluded.pool_receipts_json,gaps_json=excluded.gaps_json`, run.ID, marketID, string(branchJSON), receiptJSON, string(gapsJSON), time.Now().UTC().Format(time.RFC3339Nano))
		if err != nil {
			return err
		}
		outcome := "complete"
		if failed > 0 || reviewFailed {
			outcome = "partial"
		}
		var reason any = formalReason
		if formal {
			reason = nil
		}
		head := map[string]any{"branches": len(branches), "submissions": count, "formal": formal, "formal_ineligible_reason": reason, "pooled": pooled, "gaps": gaps}
		if review != nil {
			head["review_status"], head["shortlisted"] = review["status"], len(selected)
		} else {
			shortlistedCodes := map[string]bool{}
			hasBranchShortlist := false
			for _, st := range states {
				if st.Shortlist != nil {
					hasBranchShortlist = true
					for _, item := range st.Shortlist.Items {
						if item.Rank > 0 {
							shortlistedCodes[item.Code] = true
						}
					}
				}
			}
			if hasBranchShortlist {
				head["shortlist_mode"] = "branch"
				head["shortlisted"] = len(shortlistedCodes)
			}
		}
		if run.Market != nil {
			head["market_context_run_id"] = marketID
			head["market_summary"] = run.Market.Summary
		}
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
		if review != nil {
			artifact["review"] = review
		}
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
	if len(added) > 0 && run.Day == time.Now().In(marketTZ).Format(time.DateOnly) {
		RefreshAddedStocks(ctx, store, added)
	}
	if len(gaps) > 0 {
		report.WriteString("\n\n## 数据缺项\n\n- " + strings.Join(gaps, "\n- ") + "\n")
	}
	if failed > 0 {
		return report.String(), scheduler.PartialResult("板块分析部分分支未获得最终回执")
	}
	if reviewFailed {
		return report.String(), scheduler.PartialResult("主 Agent 复核未完成，未自动入池。续跑只复核原候选。")
	}
	return report.String(), nil
}

func adoptSectorBranch(ctx context.Context, store *storage.Store, tx *sql.Tx, run sectorRun, b sectorIdentity, candidates []sectorCandidate, branchPlans map[string]sectorReviewItem) ([]sectorPoolReceipt, error) {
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
			if run.Daily != nil && run.Daily.ResearchVersion != "" {
				if sl, ok := branchPlans[p.Code]; ok && sl.Rank > 0 {
					evidence = append(evidence, fmt.Sprintf("本派精选计划（仅%s）：%s｜%s｜风险 %s", run.ForDate, sl.Reason, sl.Condition, sl.Risk))
				} else if run.Review != nil {
					for _, item := range run.Review.Items {
						if item.Code == p.Code && item.Rank > 0 {
							evidence = append(evidence, fmt.Sprintf("主审计划（仅%s）：%s｜%s｜风险 %s", run.ForDate, item.Reason, item.Condition, item.Risk))
						}
					}
				}
			}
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

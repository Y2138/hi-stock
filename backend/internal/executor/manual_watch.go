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

type manualWatchFacts struct {
	ItemID   int64             `json:"item_id"`
	Question string            `json:"question,omitempty"`
	Prior    *manualWatchPrior `json:"prior,omitempty"`
}

type manualWatchPrior struct {
	RunID      int64  `json:"run_id"`
	Day        string `json:"trade_date"`
	FinishedAt string `json:"finished_at"`
	Summary    string `json:"summary"`
}

// Resolve the instrument and the agent version together. The watch daily job's
// readiness check is deliberately not called: intraday uses the shared quote.
func manualWatchTargets(ctx context.Context, s *storage.Store, r manualRequest) ([]manualTarget, error) {
	all := r.Subject == "all"
	item, err := strconv.ParseInt(r.Subject, 10, 64)
	if !all && (err != nil || item <= 0 || strconv.FormatInt(item, 10) != r.Subject) {
		return nil, errors.New("自选标的编号无效")
	}
	tx, err := s.OLTP.Reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var jobID int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM job_definition WHERE code=?`, watchResearchCode).Scan(&jobID); err != nil {
		return nil, fmt.Errorf("自选研究任务配置不可用: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,instrument_code,coalesce(daily_agent_ids,'[]') FROM workbench_watch_item WHERE active=1 AND ((? AND daily_enabled=1) OR (NOT ? AND id=?)) ORDER BY id`, all, all, item)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var targets []manualTarget
	for rows.Next() {
		var id int64
		var code, raw string
		if err := rows.Scan(&id, &code, &raw); err != nil {
			return nil, err
		}
		if strings.TrimSpace(code) == "" {
			return nil, fmt.Errorf("自选项 %d 缺标的代码", id)
		}
		var selected []string
		question := ""
		if !all {
			selected = r.AgentIDs
			question = strings.TrimSpace(r.Question)
		}
		if len(selected) == 0 {
			if err := sectorDecode(s, raw, &selected); err != nil {
				return nil, fmt.Errorf("自选项 %d 的 Agent 配置无效", id)
			}
		}
		ids, err := watchIDs(selected)
		if err != nil {
			return nil, err
		}
		for _, key := range ids {
			agent, _ := strconv.ParseInt(key, 10, 64)
			if key != strconv.FormatInt(agent, 10) {
				return nil, errors.New("Agent 编号须为规范正整数")
			}
			targets = append(targets, manualTarget{ID: fmt.Sprintf("watch:%d:%d", id, agent), Code: code, AgentID: agent, Facts: &manualWatchFacts{ItemID: id, Question: question}})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		if all {
			return nil, errors.New("没有已开启每日复核的自选标的")
		}
		return nil, errors.New("自选标的不存在或已移出")
	}
	helper := AgentTasks{store: s}
	versions := map[int64]agentTaskVersion{}
	for i := range targets {
		t := &targets[i]
		v, ok := versions[t.AgentID]
		if !ok {
			v, err = helper.resolveAgentTaskVersion(ctx, tx, strconv.FormatInt(t.AgentID, 10), jobID)
			if err != nil || !slices.Contains(v.tools, "market") {
				t.Label = fmt.Sprintf("%s · Agent #%d", t.Code, t.AgentID)
				t.Gaps = []string{"自选 Agent 配置不可用或缺少行情工具权限"}
				t.AgentID = 0
				continue
			}
			versions[t.AgentID] = v
		}
		t.VersionID, _ = strconv.ParseInt(v.id, 10, 64)
		t.ModelID, t.Tools, t.Prompt = v.modelID, slices.Clone(v.tools), v.prompt
		t.Label = fmt.Sprintf("%s · Agent #%d v%d", t.Code, t.AgentID, v.number)
		t.Instruction = strings.TrimSpace(v.workflow + "\n仅研究当前自选标的。先回答研究问题，再结合冻结价格、量价结构、基本面与事件给出判断、反证和失效条件。区分盘中观察位、波段压力与止盈目标；入场推荐度用1–100分，缺可核止损或同基准强压力时不估算盈亏比。历史研究只作原时点参考，不作当前行情或指令。仅研究，不自动入池、交易或变更记忆。")
		if !all && strings.TrimSpace(r.Question) != "" {
			t.Instruction += "\n若用户限定只做原文或事实核对，优先遵守该范围，给出原文标题、页码、期间、单位及缺项后结束，不追加行情、交易或评分。"
		}
	}
	if err := manualWatchHistory(ctx, s, tx, r, targets); err != nil {
		return nil, err
	}
	return targets, nil
}

// Only a completed result for this same watch item and agent is a prior.
// Do not pass a sibling branch, a former question or an entire artifact to the model.
func manualWatchHistory(ctx context.Context, s *storage.Store, tx *sql.Tx, r manualRequest, targets []manualTarget) error {
	if r.Cutoff.IsZero() {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT r.id,r.target_date,r.finished_at,r.artifacts FROM job_run r JOIN job_definition d ON d.id=r.job_id
		WHERE d.code IN (?, ?) AND r.status IN ('success','partial') AND r.target_date<=? AND r.artifacts IS NOT NULL
		AND julianday(r.finished_at)<=julianday(?) ORDER BY julianday(r.finished_at) DESC,r.id DESC LIMIT 100`, watchResearchCode, manualJob, r.Day, r.Cutoff.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return err
	}
	defer rows.Close()
	missing := map[string]*manualTarget{}
	for i := range targets {
		if targets[i].AgentID > 0 {
			missing[targets[i].ID] = &targets[i]
		}
	}
	for len(missing) > 0 && rows.Next() {
		var id int64
		var day, finished, raw string
		if err := rows.Scan(&id, &day, &finished, &raw); err != nil {
			return err
		}
		at, err := time.Parse(time.RFC3339Nano, finished)
		if err != nil || at.After(r.Cutoff) {
			continue
		}
		var arts []struct {
			watchArtifact
			Domain  string         `json:"domain"`
			Results []manualResult `json:"results"`
		}
		if sectorDecode(s, raw, &arts) != nil {
			continue
		}
		remember := func(key, code, text string) {
			t := missing[key]
			if t == nil || code != "" && t.Code != code || strings.TrimSpace(text) == "" {
				return
			}
			t.Facts.(*manualWatchFacts).Prior = &manualWatchPrior{id, day, finished, newsShort(text, 500)}
			delete(missing, key)
		}
		for _, a := range arts {
			switch a.Kind {
			case "manual_research":
				if a.Domain != "watch" {
					continue
				}
				for _, out := range a.Results {
					if out.Status == "success" && out.Code != "" {
						remember(out.ID, out.Code, out.Text)
					}
				}
			case agentBranches:
				parts := strings.Split(a.Key, ":")
				if len(parts) < 5 || parts[0] != watchResearchCode || parts[2] != day {
					continue
				}
				for _, slot := range a.Slots {
					if slot.Status == "success" && slot.Output != nil {
						remember("watch:"+parts[3]+":"+slot.AgentID, "", slot.Output.Summary)
					}
				}
			}
		}
	}
	return rows.Err()
}

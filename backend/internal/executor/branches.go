package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"hi-stock/backend/internal/storage"
)

type FrozenJobBranch struct {
	ID             string   `json:"branch_id"`
	AgentID        int64    `json:"agent_id"`
	AgentVersionID int64    `json:"agent_version_id"`
	ModelID        int64    `json:"model_id"`
	Prompt         string   `json:"prompt_content"`
	Workflow       string   `json:"workflow"`
	Tools          []string `json:"tools"`
}

// FreezeJobBranches latches immutable branch configuration once. Retries read
// only the prior snapshot, never the current task bindings or prompt revisions.
func FreezeJobBranches(ctx context.Context, store *storage.Store, runID int64, code string) ([]FrozenJobBranch, error) {
	var out []FrozenJobBranch
	err := store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		var raw, config string
		var attempt int
		var promptID sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(r.run_snapshot,'{}'),COALESCE(d.config,'{}'),d.prompt_id,COALESCE(r.attempt_count,1) FROM job_run r JOIN job_definition d ON d.id=r.job_id WHERE r.id=? AND d.code=? AND r.status='running'`, runID, code).Scan(&raw, &config, &promptID, &attempt)
		if err != nil {
			return err
		}
		raw, err = store.Blobs.Resolve(raw)
		if err != nil {
			return err
		}
		var snapshot map[string]json.RawMessage
		if json.Unmarshal([]byte(raw), &snapshot) != nil {
			return errors.New("invalid run snapshot")
		}
		if snapshot == nil {
			snapshot = map[string]json.RawMessage{}
		}
		if prior, ok := snapshot["agents"]; ok {
			if json.Unmarshal(prior, &out) != nil || len(out) == 0 {
				return errors.New("invalid frozen Agent branches")
			}
			for _, b := range out {
				if b.ID == "" || b.AgentID <= 0 || b.AgentVersionID <= 0 || b.ModelID <= 0 {
					return errors.New("incomplete frozen Agent branch")
				}
			}
			return nil
		}
		if attempt > 1 {
			return errors.New("retry is missing frozen Agent branches")
		}
		idsRaw := snapshot["agent_ids"]
		if len(idsRaw) == 0 {
			config, err = store.Blobs.Resolve(config)
			if err != nil {
				return err
			}
			var cfg struct {
				Agents json.RawMessage `json:"agents"`
			}
			if json.Unmarshal([]byte(config), &cfg) != nil {
				return errors.New("invalid job configuration")
			}
			idsRaw = cfg.Agents
		}
		ids, err := branchIDs(idsRaw)
		if err != nil {
			return err
		}
		if len(ids) == 0 && strings.HasPrefix(code, "market_") {
			var id int64
			if err := tx.QueryRowContext(ctx, `SELECT id FROM agent WHERE is_main=1 AND status='enabled'`).Scan(&id); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			} else if err == nil {
				ids = []int64{id}
			}
		}
		if len(ids) == 0 {
			return errors.New("任务未配置可用 Agent")
		}
		for _, id := range ids {
			b := FrozenJobBranch{ID: strconv.FormatInt(id, 10), AgentID: id}
			var prompt, tools, workflow string
			err := tx.QueryRowContext(ctx, `SELECT v.id,COALESCE(v.model_id,0),COALESCE(p.content,''),COALESCE(v.tools,'[]'),COALESCE(w.content,'')
   FROM agent a JOIN agent_version v ON v.agent_id=a.id
   LEFT JOIN job_prompt_revision p ON p.id=v.prompt_revision_id
   LEFT JOIN agent_task_prompt ap ON ap.agent_id=a.id AND ap.task_code=?
   LEFT JOIN job_prompt jp ON jp.id=COALESCE(ap.prompt_id,?)
   LEFT JOIN job_prompt_revision w ON w.id=jp.current_revision_id
   WHERE a.id=? AND a.status='enabled' ORDER BY v.version_no DESC,v.id DESC LIMIT 1`, code, promptID, id).Scan(&b.AgentVersionID, &b.ModelID, &prompt, &tools, &workflow)
			if err != nil || b.ModelID == 0 {
				return fmt.Errorf("Agent %d 没有可用版本或模型", id)
			}
			if b.Prompt, err = store.Blobs.Resolve(prompt); err != nil {
				return err
			}
			if b.Workflow, err = store.Blobs.Resolve(workflow); err != nil {
				return err
			}
			if tools, err = store.Blobs.Resolve(tools); err != nil {
				return err
			}
			if json.Unmarshal([]byte(tools), &b.Tools) != nil {
				return fmt.Errorf("Agent %d 工具授权格式无效", id)
			}
			out = append(out, b)
		}
		snapshot["agents"], err = json.Marshal(out)
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(snapshot)
		if err != nil {
			return err
		}
		saved, _, err := store.Blobs.MaybeOffload(string(encoded), storage.DefaultOffloadThreshold)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE job_run SET run_snapshot=? WHERE id=?`, saved, runID)
		return err
	})
	return out, err
}

func branchIDs(raw json.RawMessage) ([]int64, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var values []json.RawMessage
	if json.Unmarshal(raw, &values) != nil || len(values) > 32 {
		return nil, errors.New("Agent 列表无效或超过 32 个")
	}
	ids := make([]int64, 0, len(values))
	seen := map[int64]bool{}
	for _, v := range values {
		id, err := strconv.ParseInt(strings.Trim(string(v), `"`), 10, 64)
		if err != nil || id <= 0 {
			return nil, errors.New("Agent 编号无效")
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, nil
}

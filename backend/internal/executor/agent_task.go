package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

const agentBranches = "agent_branches"

// AgentTasks executes generic custom tasks. It does not publish domain conclusions.
type AgentTasks struct {
	store  *storage.Store
	client *llm.Client
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	active sync.WaitGroup
}

func NewAgentTasks(store *storage.Store) *AgentTasks {
	ctx, cancel := context.WithCancel(context.Background())
	return &AgentTasks{store: store, client: llm.NewClient(0), ctx: ctx, cancel: cancel}
}

// Close stops accepting runs and waits for active runs to persist their results.
func (a *AgentTasks) Close() {
	a.mu.Lock()
	a.cancel()
	a.mu.Unlock()
	a.active.Wait()
}

func (a *AgentTasks) enter(request context.Context) (context.Context, func(), error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil {
		return nil, nil, httpserver.ServiceUnavailable("AGENT_TASK_STOPPING", "Agent 任务执行器正在关闭")
	}
	ctx, cancel := context.WithCancel(request)
	stop := context.AfterFunc(a.ctx, cancel)
	a.active.Add(1)
	return ctx, func() { stop(); cancel(); a.active.Done() }, nil
}

type agentTaskRun struct {
	id, taskID               int64
	date, code, name, status string
	attempt                  int
	cutoff                   time.Time
	artifacts                []json.RawMessage
	branchIndex              int
	branch                   map[string]json.RawMessage
	slots                    map[string]json.RawMessage
}

type agentTaskWork struct {
	key     string
	version agentTaskVersion
}

func agentTaskError(status int, code, reason string) error {
	return &httpserver.APIError{HTTPStatus: status, Code: code, Message: reason}
}

// Run starts a business-date run or returns the existing in-flight/usable run.
func (a *AgentTasks) Run(request context.Context, taskID int64, date string, force bool) (any, error) {
	day, err := agentTaskDate(date)
	if err != nil {
		return nil, err
	}
	ctx, leave, err := a.enter(request)
	if err != nil {
		return nil, err
	}
	defer leave()
	run := agentTaskRun{taskID: taskID, date: date, status: "running", attempt: 1}
	var work []agentTaskWork
	reused := false
	err = a.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		var config sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(code,''), COALESCE(name,''), config FROM job_definition WHERE id=?`, taskID).Scan(&run.code, &run.name, &config)
		if errors.Is(err, sql.ErrNoRows) {
			return agentTaskError(http.StatusNotFound, "TASK_NOT_FOUND", "任务不存在")
		}
		if err != nil {
			return err
		}
		ids, err := a.agentTaskIDs(config.String, "TASK_NOT_FOUND", "任务不存在")
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return httpserver.BadRequest("任务没有配置 Agent")
		}
		if err := a.loadAgentTaskArtifacts(&run, ""); err != nil {
			return err
		}
		for _, id := range ids {
			v, err := a.resolveAgentTaskVersion(ctx, tx, id, taskID)
			if err != nil {
				return err
			}
			if _, seen := run.slots[v.id]; seen {
				continue
			}
			run.slots[v.id] = agentTaskJSON(map[string]any{
				"agent_id": v.agent, "agent_version_id": v.id, "version_no": v.number,
				"model": v.snapshot, "status": "queued", "attempts": 0, "output": nil, "error": nil,
				"updated_at": time.Now().UTC(),
			})
			work = append(work, agentTaskWork{key: v.id, version: v})
		}
		if !force {
			var raw string
			err = tx.QueryRowContext(ctx, `SELECT id,status,COALESCE(artifacts,'') FROM job_run WHERE job_id=? AND target_date=? AND status IN ('running','success','partial') ORDER BY id DESC LIMIT 1`, taskID, date).Scan(&run.id, &run.status, &raw)
			if err == nil {
				reused = true
				return a.loadAgentTaskArtifacts(&run, raw)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		now := time.Now().UTC()
		run.cutoff = agentTaskCutoff(day, now)
		artifacts, err := a.encodeAgentTaskArtifacts(&run)
		if err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `INSERT INTO job_run(job_id,target_date,trigger_kind,status,attempt_count,artifacts,data_gaps,log,started_at,created_at,force_refresh,evidence_scope_key,evidence_anchor_at,evidence_cutoff_at)
			VALUES(?,?,'manual','running',1,?,'[]','',?,?,?,?,?,?) RETURNING id`, taskID, date, artifacts, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), force, run.businessKey(), run.cutoff.Format(time.RFC3339Nano), run.cutoff.Format(time.RFC3339Nano)).Scan(&run.id)
	})
	if err != nil {
		return nil, err
	}
	if reused {
		return run.view(true), nil
	}
	return a.execute(ctx, &run, work, false)
}

// Retry claims the original run atomically and touches only its failed slots.
func (a *AgentTasks) Retry(request context.Context, runID int64) (any, error) {
	ctx, leave, err := a.enter(request)
	if err != nil {
		return nil, err
	}
	defer leave()
	run := agentTaskRun{id: runID}
	var work []agentTaskWork
	err = a.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		var config, raw, cutoff, created string
		err := tx.QueryRowContext(ctx, `SELECT r.job_id, COALESCE(d.code,''), COALESCE(d.name,''), COALESCE(d.config,''), COALESCE(r.target_date,''), COALESCE(r.status,''), COALESCE(r.attempt_count,0), COALESCE(r.artifacts,''), COALESCE(r.evidence_cutoff_at,''), COALESCE(r.created_at,'')
			FROM job_run r JOIN job_definition d ON d.id=r.job_id WHERE r.id=?`, runID).Scan(&run.taskID, &run.code, &run.name, &config, &run.date, &run.status, &run.attempt, &raw, &cutoff, &created)
		if errors.Is(err, sql.ErrNoRows) {
			return agentTaskError(http.StatusNotFound, "RUN_NOT_FOUND", "运行不存在")
		}
		if err != nil {
			return err
		}
		if _, err := a.agentTaskIDs(config, "RUN_NOT_FOUND", "运行不存在"); err != nil {
			return err
		}
		if err := a.loadAgentTaskArtifacts(&run, raw); err != nil {
			return err
		}
		if run.status != "success" && run.status != "partial" && run.status != "failed" {
			return nil
		}
		for _, key := range slices.Sorted(maps.Keys(run.slots)) {
			var slot struct {
				AgentID string `json:"agent_id"`
				Status  string `json:"status"`
			}
			if err := json.Unmarshal(run.slots[key], &slot); err != nil {
				return err
			}
			if slot.Status != "failed" {
				continue
			}
			v, err := a.resolveAgentTaskVersion(ctx, tx, slot.AgentID, run.taskID)
			if err != nil {
				return err
			}
			work = append(work, agentTaskWork{key: key, version: v})
		}
		if len(work) == 0 {
			return nil
		}
		if cutoff != "" {
			run.cutoff, err = time.Parse(time.RFC3339Nano, cutoff)
			if err != nil {
				return err
			}
		} else {
			// Migrated legacy runs have no scope columns. Use their original date and, when available, creation time.
			day, err := agentTaskDate(run.date)
			if err != nil {
				return err
			}
			at, err := time.Parse(time.RFC3339Nano, created)
			if err != nil {
				at = time.Now()
			}
			run.cutoff = agentTaskCutoff(day, at)
			cutoff = run.cutoff.Format(time.RFC3339Nano)
		}
		run.status = "running"
		run.attempt++
		_, err = tx.ExecContext(ctx, `UPDATE job_run SET status='running',attempt_count=?,finished_at=NULL,evidence_scope_key=?,evidence_anchor_at=?,evidence_cutoff_at=? WHERE id=?`, run.attempt, run.businessKey(), cutoff, cutoff, run.id)
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(work) == 0 {
		return run.view(true), nil
	}
	return a.execute(ctx, &run, work, true)
}

func (a *AgentTasks) execute(ctx context.Context, run *agentTaskRun, work []agentTaskWork, retry bool) (any, error) {
	ctx, err := WithRunUsage(ctx, a.store, run.id, "", run.attempt, 0)
	if err != nil {
		return nil, err
	}
	for i, branch := range work {
		started := time.Now()
		output, failure := a.runAgentTaskBranch(ctx, run, branch)
		var slot map[string]json.RawMessage
		if err := json.Unmarshal(run.slots[branch.key], &slot); err != nil {
			return nil, err
		}
		var attempts int
		if err := json.Unmarshal(slot["attempts"], &attempts); err != nil && slot["attempts"] != nil {
			return nil, err
		}
		slot["attempts"] = agentTaskJSON(attempts + 1)
		slot["updated_at"] = agentTaskJSON(time.Now().UTC())
		slot["executed_version_id"] = agentTaskJSON(branch.version.id)
		if failure == "" {
			slot["status"], slot["output"], slot["error"], slot["model"] = agentTaskJSON("success"), agentTaskJSON(output), agentTaskJSON(nil), branch.version.snapshot
		} else {
			message := fmt.Sprintf("分支失败：%s（%dms）", failure, time.Since(started).Milliseconds())
			if retry {
				message = "重试失败：" + failure
			}
			slot["status"], slot["output"], slot["error"] = agentTaskJSON("failed"), agentTaskJSON(nil), agentTaskJSON(message)
		}
		if err := a.saveAgentTaskSlot(run, branch.key, agentTaskJSON(slot), i+1 == len(work), retry); err != nil {
			return nil, err
		}
	}
	return run.view(false), nil
}

func (a *AgentTasks) saveAgentTaskSlot(run *agentTaskRun, key string, slot json.RawMessage, last, retry bool) error {
	// Persist terminal branch state even when the initiating request or server cancels.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return a.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		var raw string
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(artifacts,'') FROM job_run WHERE id=? AND status='running' AND attempt_count=?`, run.id, run.attempt).Scan(&raw)
		if err != nil {
			return err
		}
		if err := a.loadAgentTaskArtifacts(run, raw); err != nil {
			return err
		}
		run.slots[key] = slot
		artifacts, err := a.encodeAgentTaskArtifacts(run)
		if err != nil {
			return err
		}
		if !last {
			_, err = tx.ExecContext(ctx, `UPDATE job_run SET artifacts=? WHERE id=?`, artifacts, run.id)
			return err
		}
		summary := run.summary()
		run.status = "failed"
		if summary["all_success"] == true {
			run.status = "success"
		} else if summary["partial"] == true {
			run.status = "partial"
		}
		log := fmt.Sprintf("Agent 任务 %s %s：成功 %d/%d，失败 %d", run.name, run.date, summary["success"], summary["total"], summary["failed"])
		if retry {
			log = fmt.Sprintf("重试失败分支后：成功 %d/%d", summary["success"], summary["total"])
		}
		_, err = tx.ExecContext(ctx, `UPDATE job_run SET artifacts=?,status=?,log=?,finished_at=? WHERE id=?`, artifacts, run.status, log, time.Now().UTC().Format(time.RFC3339Nano), run.id)
		return err
	})
}

func (a *AgentTasks) agentTaskIDs(raw, code, message string) ([]string, error) {
	var cfg struct {
		Pipeline string   `json:"pipeline"`
		Retired  bool     `json:"retired"`
		Agents   []string `json:"agents"`
	}
	if err := a.decodeAgentTaskJSON(raw, &cfg); err != nil {
		return nil, err
	}
	if cfg.Pipeline != agentBranches || cfg.Retired {
		return nil, agentTaskError(http.StatusNotFound, code, message)
	}
	return cfg.Agents, nil
}

func (a *AgentTasks) decodeAgentTaskJSON(value string, out any) error {
	if value == "" {
		return nil
	}
	raw, err := a.store.Blobs.Resolve(value)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(raw), out)
}

func (a *AgentTasks) loadAgentTaskArtifacts(run *agentTaskRun, raw string) error {
	run.artifacts = nil
	if err := a.decodeAgentTaskJSON(raw, &run.artifacts); err != nil {
		return err
	}
	run.branchIndex = -1
	run.branch = map[string]json.RawMessage{"kind": agentTaskJSON(agentBranches), "business_key": agentTaskJSON(run.businessKey())}
	run.slots = map[string]json.RawMessage{}
	for i, item := range run.artifacts {
		var obj map[string]json.RawMessage
		if json.Unmarshal(item, &obj) != nil {
			continue
		}
		if string(obj["kind"]) == string(run.branch["kind"]) && string(obj["business_key"]) == string(run.branch["business_key"]) {
			run.branchIndex, run.branch = i, obj
			if obj["slots"] != nil {
				if err := json.Unmarshal(obj["slots"], &run.slots); err != nil {
					return err
				}
				if run.slots == nil {
					run.slots = map[string]json.RawMessage{}
				}
			}
			break
		}
	}
	return nil
}

func (a *AgentTasks) encodeAgentTaskArtifacts(run *agentTaskRun) (string, error) {
	run.branch["slots"] = agentTaskJSON(run.slots)
	raw := agentTaskJSON(run.branch)
	if run.branchIndex < 0 {
		run.branchIndex = len(run.artifacts)
		run.artifacts = append(run.artifacts, raw)
	} else {
		run.artifacts[run.branchIndex] = raw
	}
	stored, _, err := a.store.Blobs.MaybeOffload(string(agentTaskJSON(run.artifacts)), storage.DefaultOffloadThreshold)
	return stored, err
}

func (r *agentTaskRun) businessKey() string { return r.code + ":" + r.date }

func (r *agentTaskRun) view(reused bool) map[string]any {
	slots := make([]json.RawMessage, 0, len(r.slots))
	for _, key := range slices.Sorted(maps.Keys(r.slots)) {
		slots = append(slots, r.slots[key])
	}
	return map[string]any{"run_id": strconv.FormatInt(r.id, 10), "task_id": strconv.FormatInt(r.taskID, 10), "date": r.date, "status": r.status, "slots": slots, "summary": r.summary(), "reused": reused}
}

func (r *agentTaskRun) summary() map[string]any {
	ok, failed, pending := 0, 0, 0
	for _, raw := range r.slots {
		var slot struct {
			Status string `json:"status"`
		}
		_ = json.Unmarshal(raw, &slot)
		switch slot.Status {
		case "success":
			ok++
		case "failed":
			failed++
		default:
			pending++
		}
	}
	return map[string]any{"total": len(r.slots), "success": ok, "failed": failed, "pending": pending, "partial": ok > 0 && ok < len(r.slots), "all_success": ok > 0 && ok == len(r.slots)}
}

// Values originate from decoded JSON or JSON-safe domain primitives.
func agentTaskJSON(value any) json.RawMessage { raw, _ := json.Marshal(value); return raw }

func agentTaskDate(date string) (time.Time, error) {
	day, err := time.ParseInLocation(time.DateOnly, date, time.FixedZone("CST", 8*60*60))
	if err != nil {
		return day, httpserver.BadRequest("date 必须提供且为 YYYY-MM-DD")
	}
	return day, nil
}

func agentTaskCutoff(day, now time.Time) time.Time {
	end := day.AddDate(0, 0, 1).Add(-time.Nanosecond)
	if now.After(end) {
		return end.UTC()
	}
	return now.UTC()
}

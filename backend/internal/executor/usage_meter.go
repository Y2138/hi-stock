package executor

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"time"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

// RunUsage binds an admitted scheduler job to its immutable attempt. It must
// run before the handler starts asynchronous branches. Manual AgentTask runs
// install the same guard after persisting their run.
func RunUsage(store *storage.Store, h scheduler.JobHandler) scheduler.JobHandler {
	if h == nil {
		return nil
	}
	return func(ctx context.Context, runID int64, input map[string]any) (string, error) {
		// The scheduler admitted a new job, possibly synchronously from a
		// parent job (daily watch). Bind its own lease, retaining cancellation.
		ctx, err := bindAdmittedUsage(ctx, store, runID)
		if err != nil {
			return "", err
		}
		return h(ctx, runID, input)
	}
}

func withRunUsage(ctx context.Context, store *storage.Store, runID int64) (context.Context, error) {
	if store == nil || store.OLTP == nil || store.OLTP.Writer == nil {
		return ctx, errors.New("usage store unavailable")
	}
	if runID <= 0 {
		return ctx, errors.New("model usage missing run")
	}
	if previous, ok := llm.BoundOwner(ctx); ok {
		if previous.RunID != runID {
			return ctx, errors.New("model usage belongs to another run")
		}
		return ctx, nil
	}
	return bindAdmittedUsage(ctx, store, runID)
}

func bindAdmittedUsage(ctx context.Context, store *storage.Store, runID int64) (context.Context, error) {
	if store == nil || store.OLTP == nil || store.OLTP.Writer == nil || runID <= 0 {
		return ctx, errors.New("invalid usage admission")
	}
	var attempt int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT COALESCE(attempt_count,1) FROM job_run WHERE id=?`, runID).Scan(&attempt); err != nil {
		return ctx, fmt.Errorf("load model usage attempt: %w", err)
	}
	owner := llm.CallOwner{RunID: runID, RunKey: formatRoot(runID), Attempt: attempt}
	return llm.WithMeter(ctx, &runMeter{store: store, owner: owner}, owner), nil
}

func formatRoot(runID int64) string { return fmt.Sprintf("job_run:%d", runID) }

func WithRunUsage(ctx context.Context, store *storage.Store, runID int64, branch string, attempt int, modelID int64) (context.Context, error) {
	ctx, err := withRunUsage(ctx, store, runID)
	if err != nil {
		return ctx, err
	}
	return BranchUsage(ctx, runID, branch, attempt, modelID)
}

func BranchUsage(ctx context.Context, runID int64, branch string, attempt int, modelID int64) (context.Context, error) {
	m, ok := ctx.Value(llm.MeterKey{}).(*runMeter)
	if !ok {
		return ctx, nil
	}
	if (runID > 0 && m.owner.RunID != runID) || (attempt > 0 && m.owner.Attempt != attempt) {
		return ctx, errors.New("model usage context does not belong to the current attempt")
	}
	turn, ok := llm.BoundOwner(ctx)
	if !ok {
		return ctx, errors.New("missing run for model turn")
	}
	if err := m.NextTurn(ctx, &turn, branch, modelID); err != nil {
		return ctx, err
	}
	return llm.WithMeter(ctx, m, turn), nil
}

func (m *runMeter) NextTurn(_ context.Context, owner *llm.CallOwner, branch string, modelID int64) error {
	if owner.RunID != m.owner.RunID || owner.Attempt != m.owner.Attempt {
		return errors.New("model usage context does not belong to the current attempt")
	}
	if branch != "" {
		owner.BranchID = branch
		owner.RunKey = formatRoot(owner.RunID) + ":" + branch
	}
	if modelID > 0 {
		owner.ModelID = modelID
	}
	return nil
}

type runMeter struct {
	store *storage.Store
	owner llm.CallOwner
}

// Call is invoked for each network attempt, including transient retries.
// The provider is never called without a reserved usage row; any write error
// aborts the attempt or makes its outcome explicit. Never replace a running
// row from another attempt or claim usage the provider did not report.
func (m *runMeter) Call(ctx context.Context, cfg *llm.ModelConfig, messages []llm.Message, tools []llm.ToolSpec, opts llm.ChatOptions) (*llm.ChatResponse, error) {
	started := time.Now()
	owner, ok := llm.BoundOwner(ctx)
	if !ok || owner.RunID != m.owner.RunID || owner.Attempt != m.owner.Attempt {
		return nil, errors.New("model usage context does not belong to the current attempt")
	}
	// Independent invocations may bind the same branch again, even after restart.
	key := fmt.Sprintf("%s:turn:%s:%d", owner.RunKey, rand.Text(), owner.Attempt)
	model := errOperator(owner.ModelID, cfg)
	res, err := m.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO agent_run_metric(run_key,model_id,status,started_at,created_at)
		SELECT ?,?,'running',?,? FROM job_run WHERE id=? AND attempt_count=? AND status IN ('running','acquiring')`, key, model, started.UTC().Format(time.RFC3339Nano), started.UTC().Format(time.RFC3339Nano), owner.RunID, owner.Attempt)
	if err != nil {
		return nil, fmt.Errorf("打开模型用量账失败: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return nil, errors.New("model call no longer belongs to the active attempt")
	}
	resp, providerErr := llm.BoundModelCall(ctx, cfg, messages, tools, opts)
	usage := llm.Usage{}
	if resp != nil {
		usage = resp.Usage
	}
	status := "complete"
	if ctx.Err() != nil {
		providerErr = ctx.Err()
	}
	if errors.Is(providerErr, context.Canceled) || errors.Is(providerErr, context.DeadlineExceeded) {
		status = "cancelled"
	} else if providerErr != nil {
		status = "failed"
	}
	ended := time.Now()
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	// Close our own row even after cancellation, but never hand a stale result
	// back to an execution that has lost ownership of the run.
	var active bool
	writeErr := m.store.OLTP.Writer.QueryRowContext(finishCtx, `UPDATE agent_run_metric
		SET input_tokens=?, output_tokens=?, status=?, finished_at=?, total_ms=?
		WHERE run_key=? AND status='running'
		RETURNING EXISTS(SELECT 1 FROM job_run WHERE id=? AND attempt_count=? AND status IN ('running','acquiring'))`,
		nullUsage(usage.InputReported(), usage.PromptTokens), nullUsage(usage.OutputReported(), usage.CompletionTokens), status,
		ended.UTC().Format(time.RFC3339Nano), ended.Sub(started).Milliseconds(), key, owner.RunID, owner.Attempt).Scan(&active)
	if writeErr != nil {
		return nil, fmt.Errorf("保存模型用量账失败: %w", writeErr)
	}
	if !active && ctx.Err() == nil {
		return nil, errors.New("model call no longer belongs to the active attempt")
	}
	if providerErr == nil && resp != nil {
		// Bind the physical response, not the latest turn of a concurrent branch.
		resp.RecordTool = func(seq int, name string, start time.Time, args, size int, ok bool) {
			end := time.Now().UTC()
			state := "success"
			if !ok {
				state = "failed"
			}
			write, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer done()
			_, e := m.store.OLTP.Writer.ExecContext(write, `INSERT INTO agent_tool_metric(run_metric_id,tool_call_id,tool_name,sequence_no,duration_ms,status,args_bytes,result_bytes,started_at,finished_at) SELECT id,?,?,?,?,?,?,?,?,? FROM agent_run_metric WHERE run_key=? ON CONFLICT(run_metric_id,tool_call_id) DO NOTHING`, fmt.Sprintf("call-%d", seq), name, seq, end.Sub(start).Milliseconds(), state, args, size, start.UTC().Format(time.RFC3339Nano), end.Format(time.RFC3339Nano), key)
			if e != nil {
				log.Printf("tool metric unavailable run=%d sequence=%d", owner.RunID, seq)
			}
		}
	}
	return resp, providerErr
}

func nullUsage(reported bool, value int) any {
	if reported {
		return value
	}
	return nil
}

// Keep model identity unknown only if it was not persisted or resolved yet.
func errOperator(modelID int64, cfg *llm.ModelConfig) any {
	if cfg != nil && cfg.ModelID > 0 {
		return cfg.ModelID
	}
	if modelID > 0 {
		return modelID
	}
	return nil
}

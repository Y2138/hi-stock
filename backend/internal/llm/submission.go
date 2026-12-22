package llm

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"hi-stock/backend/internal/storage"
)

// SubmissionScope is assigned by the executor, never by the model.
type SubmissionScope struct {
	RunID, AgentID, AgentVersionID, ModelID  int64
	Attempt                                  int
	TaskCode, BranchID, Stage, SchemaVersion string
}

// persister 是「回执成功后还要落领域表」的提交载荷（如主题结论）。
type persister interface {
	Persist(ctx context.Context) (any, error)
}

// submitted 把回执与待落库载荷一起回传：模型读到的 JSON 仍是回执，
// 执行器按类型断言取出 Value 再调用 Persist。
type submitted struct {
	Receipt map[string]any
	Value   persister
}

// MarshalJSON 让模型看到的仍是回执结构。
func (s submitted) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.Receipt)
}

// SubmissionTool records only domain-validated content. The validator returns
// the typed value to persist, so unrecognized or model-supplied metadata never
// controls the receipt identity.
func SubmissionTool(store *storage.Store, scope SubmissionScope, spec ToolSpec, validate func(json.RawMessage) (any, error)) RegisteredTool {
	return RegisteredTool{Spec: spec, Version: scope.SchemaVersion, Handler: func(ctx context.Context, args json.RawMessage) (any, error) {
		if validate == nil || store == nil || store.OLTP == nil || scope.RunID <= 0 || scope.TaskCode == "" || scope.Stage == "" || scope.SchemaVersion == "" {
			return nil, errors.New("submission tool is not configured")
		}
		value, err := validate(args)
		if err != nil {
			return nil, err
		}
		content, err := json.Marshal(value)
		if err != nil || len(content) > 64<<10 || string(content) == "null" {
			return nil, errors.New("invalid validated submission")
		}
		sum := sha256.Sum256(content)
		digest := hex.EncodeToString(sum[:])
		var id, version int64
		err = store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
			if scope.Attempt > 0 {
				var valid int
				if err := tx.QueryRowContext(ctx, `SELECT 1 FROM job_run WHERE id=? AND attempt_count=? AND status='running'`, scope.RunID, scope.Attempt).Scan(&valid); err != nil {
					return err
				}
			}
			err := tx.QueryRowContext(ctx, `SELECT id,version_no FROM task_submission WHERE run_id=? AND branch_id=? AND stage=? AND schema_version=? AND digest=? ORDER BY version_no DESC LIMIT 1`, scope.RunID, scope.BranchID, scope.Stage, scope.SchemaVersion, digest).Scan(&id, &version)
			if err == nil {
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			return tx.QueryRowContext(ctx, `INSERT INTO task_submission (run_id,task_code,branch_id,stage,schema_version,version_no,agent_id,agent_version_id,model_id,content,digest,received_at)
			SELECT ?,?,?,?,?,COALESCE(MAX(version_no),0)+1,NULLIF(?,0),NULLIF(?,0),NULLIF(?,0),?,?,? FROM task_submission WHERE run_id=? AND branch_id=? AND stage=? AND schema_version=? RETURNING id,version_no`, scope.RunID, scope.TaskCode, scope.BranchID, scope.Stage, scope.SchemaVersion, scope.AgentID, scope.AgentVersionID, scope.ModelID, string(content), digest, time.Now().UTC().Format(time.RFC3339Nano), scope.RunID, scope.BranchID, scope.Stage, scope.SchemaVersion).Scan(&id, &version)
		})
		if err != nil {
			return nil, errors.New("could not persist submission receipt")
		}
		receipt := map[string]any{"id": id, "version_no": version, "digest": digest, "schema_version": scope.SchemaVersion}
		// 回执只是「已收到」的凭据；带 Persist 的值（如主题结论）还要在回执成功后落领域表，
		// 调用方按类型断言取出，所以随回执一起透传，不让回执把载荷吞掉。
		if persistable, ok := value.(persister); ok {
			return submitted{Receipt: receipt, Value: persistable}, nil
		}
		return receipt, nil
	}}
}

// SubmittedValue 取出提交工具透传的待落库载荷（主题结论等）。
//
// 返回值与回执分开：回执已经落 task_submission，这里是领域表要写的那份。
func SubmittedValue(out any) (interface {
	Persist(context.Context) (any, error)
}, bool) {
	wrapped, ok := out.(submitted)
	if !ok {
		return nil, false
	}
	return wrapped.Value, true
}

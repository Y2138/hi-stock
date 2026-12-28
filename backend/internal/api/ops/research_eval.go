package ops

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/research"
)

// This tool is a receipt schema, not a dispatcher. Neither the caller nor the
// model can supply a prompt, a provider URL, or an executable tool.
func evaluationTool(s research.EvalSuite) llm.ToolSpec {
	ids := []string{}
	for _, c := range s.Cases {
		ids = append(ids, c.CaseID)
	}
	schema := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"decision", "ref", "value"}, "properties": map[string]any{
		"decision": map[string]any{"type": "string", "enum": []string{"pass", "limited", "insufficient", "reject"}},
		"ref":      map[string]any{"type": "string", "enum": []string{"a", "b"}}, "value": map[string]any{"type": []string{"number", "null"}}}}
	props := map[string]any{}
	for _, id := range ids {
		props[id] = schema
	}
	return llm.ToolSpec{Name: "submit_evaluation", Description: "按题号一次提交全部独立判断，不需要数值时 value 用 null。", Parameters: map[string]any{"type": "object", "additionalProperties": false, "properties": props, "required": ids}}
}

// Match every slot exactly once; never let a duplicate overwrite a failure.
func evaluationOutputs(s research.EvalSuite, resp *llm.ChatResponse) map[string]json.RawMessage {
	if resp == nil || len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "submit_evaluation" {
		return nil
	}
	raw := []byte(resp.ToolCalls[0].Arguments)
	if !json.Valid(raw) {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, _ := d.Token(); token != json.Delim('{') {
		return nil
	}
	out := map[string]json.RawMessage{}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return nil
		}
		id, ok := key.(string)
		if !ok || out[id] != nil {
			return nil
		}
		var answer json.RawMessage
		if d.Decode(&answer) != nil {
			return nil
		}
		out[id] = answer
	}
	if len(out) != len(s.Cases) {
		return nil
	}
	for _, c := range s.Cases {
		if out[c.CaseID] == nil {
			return nil
		}
	}
	return out
}

func (a *API) runEvaluation(_ http.ResponseWriter, r *http.Request) (any, error) {
	var input struct {
		ModelID   int64  `json:"model_id"`
		SuiteHash string `json:"suite_hash"`
		Challenge bool   `json:"challenge"`
	}
	if err := httpserver.ReadJSON(r, &input); err != nil {
		return nil, err
	}
	s := research.EvaluationSuite()
	if input.ModelID <= 0 || input.SuiteHash != s.SuiteHash {
		return nil, badRequest("请指定有效模型编号与当前题集指纹")
	}
	if !a.evalMu.TryLock() {
		return nil, conflict("EVAL_BUSY", "已有评测在执行")
	}
	defer a.evalMu.Unlock()
	ctx := r.Context()
	if input.Challenge && research.ProbeWorker(ctx) != nil {
		return nil, conflict("ISOLATION_UNAVAILABLE", "计算预检未通过，未调用模型")
	}
	cfg, err := llm.ResolveActiveModel(ctx, a.store, input.ModelID)
	if err != nil || cfg.APIKey == "" {
		return nil, badRequest("模型不可用或未配置凭据")
	}
	tool := evaluationTool(s)
	messages := []llm.Message{{Role: "system", Content: s.Instruction + " 只调用 submit_evaluation 一次，非计算题 value 设为 null。"}, {Role: "user", Content: marshalJSON(s.Cases)}}
	run := research.EvalRun{InputHash: s.SuiteHash, Route: cfg.ProviderKey, Model: cfg.ModelKey, Reasoning: strconv.FormatBool(cfg.Reasoning), Protocol: cfg.APIProtocol + "/submit_evaluation.v1"}
	client := llm.NewClient(45 * time.Second)
	checked := time.Now().UTC()
	calls := []map[string]any{}
	for i := 1; i <= s.Repeats; i++ {
		started := time.Now()
		release, slotErr := llm.ModelSlot(ctx, a.store, 2)
		if slotErr != nil {
			return nil, conflict("EVAL_BUSY", "当前没有可用模型槽位")
		}
		resp, callErr := client.ChatWithOptions(ctx, cfg, messages, []llm.ToolSpec{tool}, llm.ChatOptions{NoRetry: true, MaxTokens: 2048, ForceTool: tool.Name, RespectReasoningSetting: true})
		release()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		call := map[string]any{"round": i, "elapsed_ms": time.Since(started).Milliseconds(), "status": "complete"}
		outputs := evaluationOutputs(s, resp)
		timeout := errors.Is(callErr, context.DeadlineExceeded)
		if callErr != nil {
			outputs = nil
			call["status"] = "provider_error"
			if timeout {
				call["status"] = "timeout"
			}
		} else if outputs == nil {
			call["status"] = "invalid_batch"
		}
		if resp != nil {
			if resp.Usage.InputReported() {
				call["input_tokens"] = resp.Usage.PromptTokens
			}
			if resp.Usage.OutputReported() {
				call["output_tokens"] = resp.Usage.CompletionTokens
			}
		}
		calls = append(calls, call)
		for _, c := range s.Cases {
			run.Answers = append(run.Answers, research.EvalAnswer{CaseID: c.CaseID, Repeat: i, Output: outputs[c.CaseID], Timeout: timeout})
		}
		if callErr != nil {
			break
		}
	}
	report, err := research.ScoreEvaluations(research.EvalRequest{SuiteHash: s.SuiteHash, Runs: []research.EvalRun{run}})
	if err != nil {
		return nil, err
	}
	result := map[string]any{"suite": s, "model_id": cfg.ModelID, "provider_id": cfg.ProviderID, "checked_at": checked, "calls": calls, "score": report.Scores[0], "diagnostic_only": true, "input_digest": hashText(marshalJSON([]any{messages, tool})), "expires_at": checked.AddDate(0, 0, 30)}
	if input.Challenge {
		trials := []challengeTrial{}
		if report.Scores[0].Passed {
			for round := 1; round <= 3; round++ {
				trial := a.challenge(ctx, cfg, client, round)
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				trials = append(trials, trial)
				if trial.Failure == "provider_error" || trial.Failure == "timeout" || trial.Failure == "model_busy" {
					break
				}
			}
		}
		result["challenge"] = map[string]any{"protocol": challengeProtocol, "digest": challengeDigest(), "trials": trials, "tier": challengeTier(report.Scores[0].Passed, trials), "production_authorized": false}
	}
	res, err := a.store.OLTP.Exec(ctx, `INSERT INTO research_evaluation(model_id,suite_hash,checked_at,report_json) VALUES(?,?,?,?)`, cfg.ModelID, s.SuiteHash, checked.Format(time.RFC3339Nano), marshalJSON(result))
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	result["id"] = id
	return result, nil
}

func (a *API) readEvaluation(_ http.ResponseWriter, r *http.Request) (any, error) {
	id, err := parsePositiveID(r.PathValue("id"), "id")
	if err != nil {
		return nil, err
	}
	var raw string
	err = a.store.OLTP.Reader.QueryRowContext(r.Context(), `SELECT report_json FROM research_evaluation WHERE id=?`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("EVAL_NOT_FOUND", "评测不存在")
	}
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return nil, err
	}
	result["id"] = id
	return result, nil
}

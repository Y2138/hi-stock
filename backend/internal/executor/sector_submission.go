package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

type sectorBoardPick struct {
	BoardCode string   `json:"board_code"`
	Reason    string   `json:"reason"`
	Refs      []string `json:"evidence_refs"`
}
type sectorCandidate struct {
	Code       string   `json:"code"`
	BoardCode  string   `json:"board_code"`
	Reason     string   `json:"reason"`
	Refs       []string `json:"evidence_refs"`
	Indicators []struct {
		Name  string  `json:"name"`
		Value string  `json:"value"`
		Unit  *string `json:"unit"`
		At    string  `json:"observed_at"`
		Ref   string  `json:"evidence_ref"`
	} `json:"indicators"`
	Entry struct {
		Date         string  `json:"target_date"`
		Status       string  `json:"status"`
		Zone         *string `json:"price_zone"`
		Condition    string  `json:"condition"`
		Invalidation string  `json:"invalidation"`
	} `json:"entry"`
}
type sectorState struct {
	Boards      []sectorBoardPick
	Candidates  []sectorCandidate
	Completed   bool
	EmptyReason *string
}
type sectorStageRequest struct {
	Stage       string            `json:"stage"`
	Boards      []sectorBoardPick `json:"boards"`
	Candidates  []sectorCandidate `json:"candidates"`
	EmptyReason *string           `json:"empty_reason"`
}

func loadSectorState(ctx context.Context, store *storage.Store, id int64, branch sectorIdentity) (sectorState, error) {
	return readSectorState(ctx, store.OLTP.Reader, id, branch)
}
func readSectorState(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, id int64, branch sectorIdentity) (sectorState, error) {
	state := sectorState{Candidates: []sectorCandidate{}}
	rows, err := db.QueryContext(ctx, `SELECT stage,content FROM task_submission WHERE run_id=? AND task_code=? AND branch_id=? AND agent_id=? AND agent_version_id=? AND model_id=? AND schema_version='v1' AND stage IN ('sector_boards','sector_candidates','sector_complete') ORDER BY id`, id, sectorTask, branch.Branch, branch.Agent, branch.Version, branch.Model)
	if err != nil {
		return state, err
	}
	defer rows.Close()
	for rows.Next() {
		var stage, raw string
		var val sectorStageRequest
		if err := rows.Scan(&stage, &raw); err != nil {
			return state, err
		}
		if err := json.Unmarshal([]byte(raw), &val); err != nil {
			return state, err
		}
		switch stage {
		case "sector_boards":
			state.Boards = val.Boards
		case "sector_candidates":
			state.Candidates = val.Candidates
		case "sector_complete":
			state.Completed = true
			state.EmptyReason = val.EmptyReason
		}
	}
	return state, rows.Err()
}

var sectorSubmitSpec = llm.ToolSpec{Name: sectorSubmit, Description: "分阶段提交板块、候选和完成回执。", Parameters: sectorSchema(`{
 "type":"object","required":["stage"],"additionalProperties":false,"properties":{
 "stage":{"type":"string","enum":["boards","candidates","complete"]},"empty_reason":{"type":"string"},
 "boards":{"type":"array","items":{"type":"object","required":["board_code","reason","evidence_refs"],"properties":{"board_code":{"type":"string"},"reason":{"type":"string"},"evidence_refs":{"type":"array","items":{"type":"string"}}}}},
 "candidates":{"type":"array","items":{"type":"object","required":["code","board_code","reason","evidence_refs","indicators","entry"],"properties":{"code":{"type":"string"},"board_code":{"type":"string"},"reason":{"type":"string"},"evidence_refs":{"type":"array","items":{"type":"string"}},"indicators":{"type":"array","items":{"type":"object","required":["name","value","observed_at","evidence_ref"],"properties":{"name":{"type":"string"},"value":{"type":"string"},"unit":{"type":["string","null"]},"observed_at":{"type":"string"},"evidence_ref":{"type":"string"}}}},"entry":{"type":"object","required":["target_date","status","condition","invalidation"],"properties":{"target_date":{"type":"string"},"status":{"type":"string","enum":["到位","待触发"]},"price_zone":{"type":["string","null"]},"condition":{"type":"string"},"invalidation":{"type":"string"}}}}}}
 }}`)}

func sectorSubmissionTool(store *storage.Store, run sectorRun, branch sectorIdentity, state *sectorState, visible map[string]bool) llm.RegisteredTool {
	return llm.RegisteredTool{Spec: sectorSubmitSpec, Version: "v1", Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
		var req sectorStageRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, errors.New("SECTOR_STAGE_PAYLOAD: " + err.Error())
		}
		value, next, err := validateSectorStage(run, *state, req, visible)
		if err != nil {
			return nil, err
		}
		tool := llm.SubmissionTool(store, llm.SubmissionScope{RunID: run.ID, TaskCode: sectorTask, BranchID: branch.Branch, Stage: "sector_" + req.Stage, SchemaVersion: "v1", AgentID: branch.Agent, AgentVersionID: branch.Version, ModelID: branch.Model, Attempt: run.Attempt}, sectorSubmitSpec, func(json.RawMessage) (any, error) { return value, nil })
		out, err := tool.Handler(ctx, raw)
		if err == nil {
			*state = next
		}
		return out, err
	}}
}

func validateSectorStage(run sectorRun, state sectorState, req sectorStageRequest, visible map[string]bool) (map[string]any, sectorState, error) {
	reject := func(code string) (map[string]any, sectorState, error) { return nil, state, errors.New(code) }
	refsValid := func(refs []string, must string) bool {
		return len(refs) > 0 && slices.Contains(refs, must) && !slices.ContainsFunc(refs, func(ref string) bool { return !visible[ref] })
	}
	day := run.Anchor.Format(time.DateOnly)
	next := state
	value := map[string]any{"stage": req.Stage}
	if state.Completed {
		return reject("BRANCH_COMPLETED")
	}
	if req.Stage != "boards" && state.Boards == nil {
		return reject("BOARDS_NOT_SUBMITTED")
	}
	switch req.Stage {
	case "boards":
		if state.Boards != nil {
			return reject("SUBMISSION_CONFLICT")
		}
		if req.Boards == nil || len(req.Candidates) > 0 || (req.EmptyReason != nil && strings.TrimSpace(*req.EmptyReason) != "") || len(req.Boards) > 30 {
			return reject("SECTOR_STAGE_PAYLOAD: boards stage requires boards array (0-30 items) and no candidates/empty_reason")
		}
		seen := map[string]bool{}
		for _, b := range req.Boards {
			if _, ok := run.Boards[b.BoardCode]; !ok || seen[b.BoardCode] || strings.TrimSpace(b.Reason) == "" {
				return reject("INVALID_SECTOR_BOARD")
			}
			if !refsValid(b.Refs, "sector:"+b.BoardCode+":"+day) {
				return reject("EVIDENCE_NOT_DELIVERED")
			}
			seen[b.BoardCode] = true
		}
		next.Boards = req.Boards
		value["boards"] = req.Boards
		value["request"] = map[string]any{"boards": req.Boards}
	case "candidates":
		if len(req.Boards) > 0 || len(req.Candidates) < 1 || len(req.Candidates) > 10 || (req.EmptyReason != nil && strings.TrimSpace(*req.EmptyReason) != "") {
			return reject("SECTOR_STAGE_PAYLOAD: candidates stage requires 1-10 candidates and no boards/empty_reason")
		}
		merged := slices.Clone(state.Candidates)
		for _, c := range req.Candidates {
			if !slices.ContainsFunc(state.Boards, func(b sectorBoardPick) bool { return b.BoardCode == c.BoardCode }) {
				return reject("BOARD_NOT_SELECTED")
			}
			if run.Boards[c.BoardCode].Members[c.Code] <= 0 {
				return reject("BOARD_MEMBERSHIP_MISMATCH")
			}
			if slices.ContainsFunc(merged, func(p sectorCandidate) bool { return p.Code == c.Code && p.BoardCode == c.BoardCode }) {
				return reject("CANDIDATE_ALREADY_RECEIVED")
			}
			if strings.TrimSpace(c.Reason) == "" || len(c.Indicators) == 0 || (c.Entry.Status != "到位" && c.Entry.Status != "待触发") {
				return reject("CANDIDATE_INCOMPLETE")
			}
			ref := "market_bar:" + c.Code + ":" + day
			for rIdx, r := range c.Refs {
				c.Refs[rIdx] = strings.TrimPrefix(strings.TrimSpace(r), c.BoardCode+"/")
			}
			if !refsValid(c.Refs, ref) || !visible[c.BoardCode+"/"+ref] {
				return reject("EVIDENCE_NOT_DELIVERED: expected " + ref)
			}
			for idx := range c.Indicators {
				i := &c.Indicators[idx]
				if strings.TrimSpace(i.At) == "" || strings.TrimSpace(i.At) == day {
					i.At = run.Anchor.Format(time.RFC3339)
				}
				i.Ref = strings.TrimPrefix(strings.TrimSpace(i.Ref), c.BoardCode+"/")
				if i.Ref == "" {
					i.Ref = ref
				}
				stamp, err := time.Parse(time.RFC3339, i.At)
				if strings.TrimSpace(i.Name) == "" || strings.TrimSpace(i.Value) == "" || err != nil || !stamp.Equal(run.Anchor) || i.Ref != ref {
					return reject("CANDIDATE_INDICATOR_INVALID: observed_at must be " + run.Anchor.Format(time.RFC3339) + " and evidence_ref must be " + ref)
				}
			}
			if c.Entry.Date != run.ForDate {
				return reject("TARGET_DATE_MISMATCH")
			}
			if strings.TrimSpace(c.Entry.Condition) == "" || strings.TrimSpace(c.Entry.Invalidation) == "" {
				return reject("ENTRY_INCOMPLETE")
			}
			merged = append(merged, c)
		}
		next.Candidates = merged
		value["candidates"] = merged
		value["request"] = map[string]any{"candidates": req.Candidates}
	case "complete":
		if len(req.Boards) > 0 || len(req.Candidates) > 0 {
			return reject("SECTOR_STAGE_PAYLOAD: complete stage must not include boards or candidates")
		}
		if len(state.Candidates) > 0 && req.EmptyReason != nil && strings.TrimSpace(*req.EmptyReason) == "" {
			req.EmptyReason = nil
		}
		if (req.EmptyReason != nil) != (len(state.Candidates) == 0) || req.EmptyReason != nil && strings.TrimSpace(*req.EmptyReason) == "" {
			return reject("EMPTY_REASON_INVALID")
		}
		next.Completed = true
		next.EmptyReason = req.EmptyReason
		value["empty_reason"] = req.EmptyReason
		value["request"] = map[string]any{"empty_reason": req.EmptyReason}
	default:
		return reject("SECTOR_STAGE_PAYLOAD")
	}
	value["boards_count"] = len(next.Boards)
	value["candidates_count"] = len(next.Candidates)
	return value, next, nil
}

func sectorSchema(raw string) map[string]any {
	var schema map[string]any
	if err := json.Unmarshal([]byte(raw), &schema); err != nil {
		panic(err)
	}
	return schema
}

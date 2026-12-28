package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

type watchArtifact struct {
	Kind        string               `json:"kind"`
	Key         string               `json:"business_key"`
	Question    *string              `json:"question"`
	PreviousDay string               `json:"previous_day"`
	Slots       map[string]watchSlot `json:"slots"`
}
type watchSlot struct {
	RefreshGaps []string        `json:"refresh_gaps,omitempty"`
	AgentID     string          `json:"agent_id"`
	VersionID   string          `json:"agent_version_id"`
	Version     int             `json:"version_no"`
	Status      string          `json:"status"`
	Attempts    int             `json:"attempts"`
	Updated     time.Time       `json:"updated_at"`
	Output      *watchOutput    `json:"output"`
	Error       *string         `json:"error"`
	Model       json.RawMessage `json:"model"`
	Workflow    string          `json:"workflow,omitempty"`
}

func (w *WatchExecutors) findWatch(ctx context.Context, day, key string) (int64, error) {
	var id int64
	err := w.store.OLTP.Reader.QueryRowContext(ctx, `SELECT r.id FROM job_run r JOIN job_definition d ON d.id=r.job_id WHERE d.code=? AND r.target_date=? AND r.scope_key=? ORDER BY r.id DESC LIMIT 1`, watchResearchCode, day, key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

func watchView(id int64, day string, item int64, code, trigger, status string, reused bool, a watchArtifact, gaps []string) map[string]any {
	runID := ""
	if id > 0 {
		runID = strconv.FormatInt(id, 10)
	}
	ok, failed := 0, 0
	branches := []map[string]any{}
	for _, k := range slices.Sorted(maps.Keys(a.Slots)) {
		s := a.Slots[k]
		switch s.Status {
		case "success":
			ok++
		case "failed":
			failed++
		}
		branches = append(branches, map[string]any{"agent_id": s.AgentID, "version_no": s.Version, "status": s.Status, "output": s.Output, "error": s.Error, "web_evidence": nil})
	}
	return map[string]any{"run_id": runID, "date": day, "item_id": strconv.FormatInt(item, 10), "instrument_code": code, "trigger": trigger, "status": status, "reused": reused, "summary": map[string]int{"total": len(branches), "success": ok, "failed": failed}, "branches": branches, "gaps": append([]string{}, gaps...)}
}

func (w *WatchExecutors) runView(ctx context.Context, id int64, reused bool) (map[string]any, error) {
	var status, day, raw, snapshot, gapRaw string
	if err := w.store.OLTP.Reader.QueryRowContext(ctx, `SELECT status,target_date,COALESCE(artifacts,'[]'),COALESCE(run_snapshot,'{}'),COALESCE(data_gaps,'[]') FROM job_run WHERE id=?`, id).Scan(&status, &day, &raw, &snapshot, &gapRaw); err != nil {
		return nil, err
	}
	var a []watchArtifact
	var params map[string]any
	var gaps []string
	for _, x := range []struct {
		raw  string
		dest any
	}{{raw, &a}, {snapshot, &params}, {gapRaw, &gaps}} {
		if err := sectorDecode(w.store, x.raw, x.dest); err != nil {
			return nil, err
		}
	}
	item, _ := strconv.ParseInt(watchString(params, "item_id"), 10, 64)
	var artifact watchArtifact
	if len(a) > 0 {
		artifact = a[0]
	} else {
		artifact.Slots = map[string]watchSlot{}
		ids, _ := watchIDs(params["agent_ids"])
		if status == "running" || status == "queued" {
			for _, aid := range ids {
				artifact.Slots[aid] = watchSlot{AgentID: aid, Status: "queued"}
			}
		}
	}
	return watchView(id, day, item, watchString(params, "instrument_code"), watchString(params, "trigger"), status, reused, artifact, gaps), nil
}

func (w *WatchExecutors) ready(ctx context.Context, day, code string) ([]string, error) {
	var prev sql.NullString
	if err := w.store.OLAP.DB.QueryRowContext(ctx, `SELECT CAST(MAX(trade_date) AS VARCHAR) FROM market_trading_day WHERE trade_date < ?::DATE AND is_open`, day).Scan(&prev); err != nil {
		return nil, err
	}
	gaps := []string{}
	for _, d := range []string{day, prev.String} {
		if d == "" {
			gaps = append(gaps, "找不到上一开市日")
			continue
		}
		var has bool
		if err := w.store.OLAP.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id WHERE i.code=? AND b.freq='day' AND b.bar_date=?::DATE AND b.close>0)`, code, d).Scan(&has); err != nil {
			return nil, err
		}
		if !has {
			gaps = append(gaps, fmt.Sprintf("%s 缺少 %s 日线", code, d))
		}
	}
	return gaps, nil
}

func (w *WatchExecutors) saveWatch(ctx context.Context, id int64, artifacts []any, gaps []string, attempt int, code string, slot watchSlot) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	raw, _, err := w.store.Blobs.MaybeOffload(string(agentTaskJSON(artifacts)), storage.DefaultOffloadThreshold)
	if err != nil {
		return err
	}
	return w.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE job_run SET artifacts=?,data_gaps=? WHERE id=? AND status='running' AND attempt_count=?`, raw, string(agentTaskJSON(append([]string{}, gaps...))), id, attempt)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errors.New("STALE_ATTEMPT")
		}
		if attempt != 1 || slot.Status != "success" || slot.Output == nil || slot.Output.Filing == nil {
			return nil
		}
		claim, err := slot.Output.Filing.claim(code, slot.Updated)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO research_claim(claim_id,run_id,domain,for_date,published_at,body) VALUES(?,?,'disclosure_shadow',?,?,?)`, fmt.Sprintf("watch-filing:%d:%s:%s:%s", id, slot.AgentID, code, claim.ReportPeriod), id, claim.ForDate, slot.Updated.Format(time.RFC3339Nano), string(agentTaskJSON(claim)))
		return err
	})
}

func (w *WatchExecutors) Research(ctx context.Context, runID int64, input map[string]any) (string, error) {
	day := watchString(input, "target_date")
	date, err := agentTaskDate(day)
	if err != nil {
		return "", err
	}
	itemID, err := strconv.ParseInt(watchString(input, "item_id"), 10, 64)
	if err != nil || itemID <= 0 {
		return "", errors.New("自选研究需要有效标的编号")
	}
	ids, err := watchIDs(input["agent_ids"])
	if err != nil {
		return "", err
	}
	trigger := watchString(input, "trigger")
	if trigger != "scheduled" {
		trigger = "manual"
	}
	rerun := watchString(input, "rerun_token")
	if trigger == "manual" && rerun != "" && !watchRerun.MatchString(rerun) {
		return "", errors.New("rerun_token 无效")
	}
	key := watchKey(day, itemID, trigger, ids, rerun)
	if simulation, _ := input["simulation"].(bool); simulation {
		return "", errors.New("自选研究不执行模拟写入")
	}
	replay, _ := input["replay_only"].(bool)
	code := watchString(input, "instrument_code")
	var expected string
	if err = w.store.OLTP.Reader.QueryRowContext(ctx, `SELECT instrument_code FROM workbench_watch_item WHERE id=? AND (active=1 OR ?)`, itemID, replay).Scan(&expected); err != nil {
		return "", errors.New("自选标的不存在或已移出")
	}
	if code == "" || code != expected {
		return "", errors.New("自选研究标的与运行输入不匹配")
	}
	var jobID int64
	var attempt int
	var raw, created string
	if err = w.store.OLTP.Reader.QueryRowContext(ctx, `SELECT job_id,attempt_count,COALESCE(artifacts,'[]'),created_at FROM job_run WHERE id=? AND status='running'`, runID).Scan(&jobID, &attempt, &raw, &created); err != nil {
		return "", err
	}
	var artifacts []watchArtifact
	if err = sectorDecode(w.store, raw, &artifacts); err != nil {
		return "", err
	}
	createdAt, err := time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return "", err
	}
	cutoff := agentTaskCutoff(date, createdAt)
	a := watchArtifact{Kind: agentBranches, Key: key, Slots: map[string]watchSlot{}}
	if q := watchString(input, "question"); q != "" {
		a.Question = &q
	}
	versions := map[string]agentTaskVersion{}
	helper := AgentTasks{store: w.store}
	if replay {
		// The scheduler intentionally removes token fields from snapshots. The original
		// scope already carries the validated rerun suffix and must not be regenerated.
		key = watchString(input, "scope_key")
		base := watchKey(day, itemID, trigger, ids, "")
		if (key != base && (trigger != "manual" || !strings.HasPrefix(key, base+":") || !watchRerun.MatchString(strings.TrimPrefix(key, base+":")))) ||
			len(artifacts) != 1 || artifacts[0].Key != key || artifacts[0].Kind != agentBranches {
			return "", errors.New("原运行缺少自选分支工件")
		}
		a = artifacts[0]
	} else {
		if len(artifacts) > 0 {
			return "", errors.New("运行已经包含自选分支工件")
		}
		var prev sql.NullString
		if err := w.store.OLAP.DB.QueryRowContext(ctx, `SELECT CAST(MAX(trade_date) AS VARCHAR) FROM market_trading_day WHERE trade_date < ?::DATE AND is_open AND fetched_at<=?`, day, cutoff).Scan(&prev); err != nil {
			return "", errors.New("可信交易日历不可用")
		}
		a.PreviousDay = prev.String
		var refreshGaps []ResearchDataGap
		if input["refresh_gaps"] != nil {
			if err := json.Unmarshal(agentTaskJSON(input["refresh_gaps"]), &refreshGaps); err != nil {
				return "", err
			}
		}
		err = w.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
			for _, id := range ids {
				v, e := helper.resolveAgentTaskVersion(ctx, tx, id, jobID)
				s := watchSlot{AgentID: id, VersionID: v.id, Version: v.number, Model: v.snapshot, Workflow: v.workflow, Status: "queued", Updated: time.Now().UTC()}
				if e != nil {
					msg := "Agent 配置不可用"
					s.Status = "failed"
					s.Error = &msg
				} else {
					versions[id] = v
					s.RefreshGaps = researchGapReasons(code, v.tools, refreshGaps)
				}
				a.Slots[id] = s
			}
			return nil
		})
		if err != nil {
			return "", err
		}
	}
	baseGaps := []string{}
	if !replay {
		baseGaps, err = w.ready(ctx, day, code)
		if err != nil {
			return "", err
		}
		if len(baseGaps) > 0 {
			for k, s := range a.Slots {
				msg := "目标日数据尚未就绪"
				s.Status = "failed"
				s.Error = &msg
				a.Slots[k] = s
			}
		}
	}
	gaps := func() []string {
		out := append([]string{}, baseGaps...)
		for _, k := range slices.Sorted(maps.Keys(a.Slots)) {
			s := a.Slots[k]
			for _, g := range s.RefreshGaps {
				if !slices.Contains(out, g) {
					out = append(out, g)
				}
			}
			if s.Output != nil {
				for _, g := range s.Output.Gaps {
					if !slices.Contains(out, g) {
						out = append(out, g)
					}
				}
			}
			if s.Error != nil {
				out = append(out, "Agent "+s.AgentID+"："+*s.Error)
			}
		}
		return out
	}
	if err = w.saveWatch(ctx, runID, []any{a}, gaps(), attempt, code, watchSlot{}); err != nil {
		return "", err
	}
	for _, k := range slices.Sorted(maps.Keys(a.Slots)) {
		s := a.Slots[k]
		if (!replay && s.Status != "queued") || (replay && s.Status != "failed") {
			continue
		}
		v := versions[k]
		fail := ""
		if replay {
			v, err = w.watchVersion(ctx, s)
			if err != nil {
				fail = "原 Agent 版本不可用"
			}
		}
		if fail == "" {
			s.Output, fail = w.watchBranch(ctx, runID, attempt, day, a.PreviousDay, code, key, cutoff, replay, a.Question, v)
		}
		s.Attempts++
		s.Updated = time.Now().UTC()
		s.Status = "success"
		s.Error = nil
		if fail != "" {
			s.Status = "failed"
			s.Error = &fail
			s.Output = nil
		}
		a.Slots[k] = s
		if err = w.saveWatch(ctx, runID, []any{a}, gaps(), attempt, code, s); err != nil {
			return "", err
		}
	}
	ok := 0
	var lines []string
	for _, k := range slices.Sorted(maps.Keys(a.Slots)) {
		s := a.Slots[k]
		if s.Status == "success" && s.Output != nil {
			ok++
			lines = append(lines, "- Agent "+s.AgentID+"："+s.Output.Summary)
		}
	}
	summary := fmt.Sprintf("%s %s 自选研究：成功 %d/%d", day, code, ok, len(a.Slots))
	if ok == 0 {
		return "", errors.New(summary)
	}
	md := summary + "\n\n" + strings.Join(lines, "\n")
	if ok < len(a.Slots) {
		return md, scheduler.PartialResult(summary)
	}
	return md, nil
}

func (w *WatchExecutors) watchVersion(ctx context.Context, s watchSlot) (agentTaskVersion, error) {
	v := agentTaskVersion{agent: s.AgentID, id: s.VersionID, number: s.Version, workflow: s.Workflow, snapshot: s.Model}
	var raw string
	err := w.store.OLTP.Reader.QueryRowContext(ctx, `SELECT COALESCE(v.model_id,0),COALESCE(r.content,''),COALESCE(v.tools,'[]') FROM agent_version v LEFT JOIN job_prompt_revision r ON r.id=v.prompt_revision_id WHERE v.id=? AND v.agent_id=?`, s.VersionID, s.AgentID).Scan(&v.modelID, &v.prompt, &raw)
	if err != nil {
		return v, err
	}
	if v.prompt, err = w.store.Blobs.Resolve(v.prompt); err != nil {
		return v, err
	}
	return v, sectorDecode(w.store, raw, &v.tools)
}

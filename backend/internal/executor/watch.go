package executor

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

const watchResearchCode = "workbench_watch_research"
const watchDailyCode = "workbench_watch_daily"

var watchRerun = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

type WatchExecutors struct {
	store     *storage.Store
	scheduler *scheduler.Scheduler
	// Serialize the check-and-enqueue window. Scheduler already serializes execution by scope.
	mu sync.Mutex
}

func NewWatchExecutors(store *storage.Store, s *scheduler.Scheduler) *WatchExecutors {
	return &WatchExecutors{store: store, scheduler: s}
}

func watchString(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return strings.TrimSpace(v)
}

func watchIDs(input any) ([]string, error) {
	var values []string
	switch ids := input.(type) {
	case []string:
		values = ids
	case []any:
		for _, v := range ids {
			id, ok := v.(string)
			if !ok {
				return nil, httpserver.BadRequest("Agent 编号无效")
			}
			values = append(values, id)
		}
	}
	out := []string{}
	for _, v := range values {
		v = strings.TrimSpace(v)
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id <= 0 {
			return nil, httpserver.BadRequest("Agent 编号无效")
		}
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	if len(out) < 1 || len(out) > 6 {
		return nil, httpserver.BadRequest("请选择 1–6 个 Agent")
	}
	slices.Sort(out)
	return out, nil
}

func watchKey(date string, item int64, trigger string, ids []string, rerun string) string {
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	digest := sha256.Sum256([]byte(strings.Join(sorted, ",")))
	key := fmt.Sprintf("%s:%s:%s:%d:%x", watchResearchCode, trigger, date, item, digest[:6])
	if trigger == "manual" && rerun != "" {
		key += ":" + rerun
	}
	return key
}

func (w *WatchExecutors) ensureResearch(ctx context.Context) error {
	_, err := w.store.OLTP.Exec(ctx, `INSERT INTO job_definition(code,name,job_type,enabled) VALUES(?, '自选标的研究','analysis',0) ON CONFLICT(code) DO NOTHING`, watchResearchCode)
	return err
}

func (w *WatchExecutors) Trigger(ctx context.Context, s *scheduler.Scheduler, params map[string]any) (any, error) {
	return w.trigger(ctx, s, params, true)
}

func (w *WatchExecutors) trigger(ctx context.Context, s *scheduler.Scheduler, params map[string]any, async bool) (map[string]any, error) {
	day := watchString(params, "date")
	if _, err := agentTaskDate(day); err != nil {
		return nil, err
	}
	item, err := strconv.ParseInt(watchString(params, "item_id"), 10, 64)
	if err != nil || item <= 0 {
		return nil, httpserver.BadRequest("自选标的编号无效")
	}
	ids, err := watchIDs(params["agent_ids"])
	if err != nil {
		return nil, err
	}
	trigger := watchString(params, "trigger")
	if trigger != "scheduled" {
		trigger = "manual"
	}
	kind := "manual"
	if trigger == "scheduled" {
		kind = "cron"
	}
	rerun := watchString(params, "rerun_token")
	if trigger == "manual" && rerun != "" && !watchRerun.MatchString(rerun) {
		return nil, httpserver.BadRequest("rerun_token 无效")
	}
	key := watchKey(day, item, trigger, ids, rerun)
	var code string
	if err = w.store.OLTP.Reader.QueryRowContext(ctx, `SELECT instrument_code FROM workbench_watch_item WHERE id=? AND active=1 AND (?='manual' OR daily_enabled=1)`, item, trigger).Scan(&code); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, agentTaskError(http.StatusNotFound, "WATCH_ITEM_NOT_FOUND", "自选标的已移出或未开启每日复核")
		}
		return nil, err
	}
	view := watchView(0, day, item, code, trigger, "waiting", false, watchArtifact{}, nil)
	gaps, err := w.ready(ctx, day, code)
	if err != nil {
		return nil, err
	}
	if len(gaps) > 0 {
		view["gaps"] = gaps
		return view, nil
	}
	if err = w.ensureResearch(ctx); err != nil {
		return nil, err
	}
	// Manual enqueues need a check-and-create lock; daily runs already share
	// one scheduler scope and use different child keys than manual runs.
	if async {
		w.mu.Lock()
		defer w.mu.Unlock()
	}
	prior, err := w.findWatch(ctx, day, key)
	if err == nil && prior > 0 {
		return w.runView(ctx, prior, true)
	}
	if err != nil {
		return nil, err
	}
	// Acquire before the scheduler records the immutable creation cutoff. A
	// replay goes through Retry and must not access live sources.
	var refreshGaps []ResearchDataGap
	if day == time.Now().In(marketTZ).Format(time.DateOnly) && params["simulation"] != true && params["replay_only"] != true {
		if ts, e := manualWatchTargets(ctx, w.store, manualRequest{Subject: strconv.FormatInt(item, 10), AgentIDs: ids, Day: day}); e == nil && len(ts) > 0 && ts[0].Code == code {
			targets := researchTargets(ts)
			refreshGaps = prepareResearchSources(ctx, w.store, day, ts)
			refreshGaps = append(refreshGaps, ensurePanelHistory(ctx, w.store, day, targets)...)
			refreshGaps = append(refreshGaps, prepareOperatingText(ctx, w.store, day, targets)...)
			refreshGaps = append(refreshGaps, EnsureResearchData(ctx, w.store, day, targets)...)
		}
	}
	input := map[string]any{"target_date": day, "item_id": strconv.FormatInt(item, 10), "instrument_code": code, "agent_ids": ids, "trigger": trigger, "trigger_kind": kind, "question": watchString(params, "question"), "rerun_token": rerun, "scope_key": key, "formal": false, "pipeline_protocol": EvidenceProtocol, "side_effect_policy": "none", "async": async}
	if len(refreshGaps) > 0 {
		input["refresh_gaps"] = refreshGaps
	}
	result, runErr := s.Trigger(ctx, watchResearchCode, input)
	runID, _ := result["run_id"].(int64)
	if runID <= 0 {
		return nil, runErr
	}
	reused, _ := result["reused"].(bool)
	return w.runView(ctx, runID, reused)
}

func (w *WatchExecutors) Retry(ctx context.Context, s *scheduler.Scheduler, params map[string]any) (any, error) {
	id, err := strconv.ParseInt(watchString(params, "run_id"), 10, 64)
	if err != nil || id <= 0 {
		return nil, httpserver.BadRequest("运行编号无效")
	}
	result, err := s.Retry(ctx, watchResearchCode, id)
	if errors.Is(err, scheduler.ErrRunNotRetryable) || errors.Is(err, sql.ErrNoRows) {
		return nil, agentTaskError(http.StatusConflict, "RUN_NOT_RETRYABLE", "原运行状态或协议不支持证据回放")
	}
	if err != nil {
		return nil, err
	}
	reused, _ := result["reused"].(bool)
	return w.runView(ctx, id, reused)
}

func (w *WatchExecutors) Due(ctx context.Context, s *scheduler.Scheduler, params map[string]any) (any, error) {
	day := watchString(params, "date")
	if _, err := agentTaskDate(day); err != nil {
		return nil, err
	}
	result, err := s.Trigger(ctx, watchDailyCode, map[string]any{"target_date": day, "scope_key": watchDailyCode, "formal": false, "side_effect_policy": "none"})
	id, _ := result["run_id"].(int64)
	if id <= 0 {
		return nil, err
	}
	var raw string
	if e := w.store.OLTP.Reader.QueryRowContext(ctx, `SELECT COALESCE(artifacts,'[]') FROM job_run WHERE id=?`, id).Scan(&raw); e != nil {
		return nil, e
	}
	var artifacts []map[string]any
	if e := sectorDecode(w.store, raw, &artifacts); e != nil {
		return nil, e
	}
	if len(artifacts) > 0 {
		return artifacts[0], nil
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"run_id": strconv.FormatInt(id, 10), "date": day, "status": "running", "ran": []any{}, "waiting": []any{}, "skipped": nil}, nil
}

func (w *WatchExecutors) Daily(ctx context.Context, runID int64, input map[string]any) (string, error) {
	day := watchString(input, "target_date")
	if _, err := agentTaskDate(day); err != nil {
		return "", err
	}
	if simulate, _ := input["simulation"].(bool); simulate {
		return "", errors.New("自选复核不执行模拟写入")
	}
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT id,instrument_code,daily_enabled,COALESCE(daily_agent_ids,'[]') FROM workbench_watch_item WHERE active=1 ORDER BY id`)
	if err != nil {
		return "", err
	}
	type item struct {
		id        int64
		code, raw string
		enabled   bool
	}
	var items []item
	for rows.Next() {
		var i item
		if err = rows.Scan(&i.id, &i.code, &i.enabled, &i.raw); err != nil {
			rows.Close()
			return "", err
		}
		items = append(items, i)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return "", err
	}
	ran, waiting := []map[string]any{}, []map[string]any{}
	gaps := []string{}
	skipped, failed, partial := 0, 0, 0
	for _, i := range items {
		if !i.enabled {
			skipped++
			continue
		}
		var ids []string
		var view map[string]any
		err = sectorDecode(w.store, i.raw, &ids)
		if err == nil {
			view, err = w.trigger(ctx, w.scheduler, map[string]any{"date": day, "item_id": strconv.FormatInt(i.id, 10), "agent_ids": ids, "trigger": "scheduled"}, false)
		}
		if err != nil {
			failed++
			gap := i.code + "：复核未完成（检查标的、Agent 配置及执行记录）"
			gaps = append(gaps, gap)
			ran = append(ran, map[string]any{"item_id": strconv.FormatInt(i.id, 10), "instrument_code": i.code, "status": "failed", "gaps": []string{gap}})
			continue
		}
		switch view["status"] {
		case "waiting", "running", "queued", "acquiring":
			itemGaps, _ := view["gaps"].([]string)
			if len(itemGaps) == 0 {
				itemGaps = []string{i.code + " 的研究仍在执行"}
			}
			gaps = append(gaps, itemGaps...)
			waiting = append(waiting, map[string]any{"item_id": view["item_id"], "instrument_code": view["instrument_code"], "gaps": itemGaps})
		default:
			if view["status"] != "success" {
				if view["status"] == "partial" {
					partial++
				} else {
					failed++
				}
				gaps = append(gaps, i.code+"：存在未完成的研究分支")
			}
			ran = append(ran, view)
		}
	}
	summary := fmt.Sprintf("%s 自选每日复核：成功 %d，部分完成 %d，失败 %d，等待 %d，未开启 %d", day, len(ran)-failed-partial, partial, failed, len(waiting), skipped)
	artifact := map[string]any{"kind": "watch_daily", "date": day, "ran": ran, "waiting": waiting, "skipped": skipped}
	attempt, _ := input["attempt"].(int)
	if err = w.saveWatch(ctx, runID, []any{artifact}, gaps, max(1, attempt), "", watchSlot{}); err != nil {
		return "", err
	}
	if failed > 0 && failed == len(ran) && len(waiting) == 0 {
		return "", errors.New(summary)
	}
	if failed+partial+len(waiting) > 0 {
		return summary, scheduler.PartialResult(summary)
	}
	return summary, nil
}

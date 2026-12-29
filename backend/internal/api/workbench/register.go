package workbench

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/research"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

// TriggerFunc is the optional hook used by cmd/server to execute a real
// analysis run. When it is nil, the API still records a queued run so the
// frontend contract remains usable before the execution loop is wired.
type TriggerFunc func(ctx context.Context, kind string, params map[string]any) (any, error)

// Workbench implements the /api/workbench surface.
type Workbench struct {
	CronEnabled  *bool // Effective server flag, including explicit -cron overrides.
	store        *storage.Store
	trigger      TriggerFunc
	OnStockAdded func(string)
}

// Register mounts every workbench route on mux.
func Register(mux *http.ServeMux, store *storage.Store, triggerFn TriggerFunc) *Workbench {
	w := &Workbench{store: store, trigger: triggerFn}
	mux.HandleFunc("POST /api/workbench/manual-research", httpserver.WrapStatus(w.manualStart))
	mux.HandleFunc("GET /api/workbench/manual-research", httpserver.Wrap(w.manualReports))
	mux.HandleFunc("GET /api/workbench/manual-research/{id}", httpserver.Wrap(w.manualReports))
	mux.HandleFunc("GET /api/workbench/manual-research/{id}/prices", httpserver.Wrap(w.manualPrices))
	mux.HandleFunc("POST /api/workbench/manual-research/{id}/retry", httpserver.WrapStatus(w.manualRetry))

	mux.HandleFunc("GET /api/workbench/instance", httpserver.Wrap(w.instance))
	mux.HandleFunc("GET /api/workbench/home/briefing", httpserver.Wrap(w.homeBriefing))
	mux.HandleFunc("GET /api/workbench/home/indices", httpserver.Wrap(w.homeIndices))
	mux.HandleFunc("GET /api/workbench/home/pulse", httpserver.Wrap(w.homePulse))
	mux.HandleFunc("GET /api/workbench/home/quotes", httpserver.Wrap(w.homeQuotes))
	mux.HandleFunc("GET /api/workbench/readiness", httpserver.Wrap(w.readiness))
	mux.HandleFunc("GET /api/workbench/index-board", httpserver.Wrap(w.indexBoard))
	mux.HandleFunc("GET /api/workbench/coverage", httpserver.Wrap(w.coverage))

	mux.HandleFunc("GET /api/workbench/expectations", httpserver.Wrap(w.expectationList))
	mux.HandleFunc("GET /api/workbench/analysis/market/runs/{runId}/forecast", httpserver.Wrap(w.marketForecast))
	mux.HandleFunc("GET /api/workbench/analysis/market/runs/{runId}/intraday-review", httpserver.Wrap(func(_ http.ResponseWriter, r *http.Request) (any, error) {
		id, err := parseID(r.PathValue("runId"))
		if err != nil || id <= 0 {
			return nil, httpserver.BadRequest("无效盘中运行号")
		}
		v, err := research.IntradayReview(r.Context(), store, id, w.now())
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, research.ErrIntradayFreeze) {
			return nil, httpserver.NotFound("该版本未保存可核验的盘中判断")
		}
		if errors.Is(err, research.ErrIntradayCutoff) {
			return nil, httpserver.BadRequest("尚未到原判断发布时间")
		}
		if err != nil {
			return nil, err
		}
		child, status, err := scheduler.ExistingReassessment(r.Context(), store, id, v.Day)
		if err != nil {
			return nil, err
		}
		return struct {
			research.IntradayReport
			Child   int64  `json:"shadow_run,omitempty"`
			Status  string `json:"shadow_status,omitempty"`
			Enabled bool   `json:"shadow_enabled"`
		}{v, child, status, research.ShadowModes()["market_shadow"]}, nil
	}))
	mux.HandleFunc("GET /api/workbench/expectations/next-open", httpserver.Wrap(w.expectationNextOpen))
	mux.HandleFunc("POST /api/workbench/expectations/postclose", httpserver.WrapStatus(w.expectationPostclose))
	mux.HandleFunc("POST /api/workbench/expectations/preopen", httpserver.WrapStatus(w.expectationPreopen))
	mux.HandleFunc("POST /api/workbench/expectations/recap", httpserver.WrapStatus(w.expectationRecap))

	mux.HandleFunc("POST /api/workbench/analysis/{domain}/trigger", httpserver.WrapStatus(w.analysisTrigger))
	mux.HandleFunc("POST /api/workbench/analysis/{domain}/runs/{runId}/retry", httpserver.WrapStatus(w.analysisRetry))
	for _, domain := range []string{"market", "sector", "pool_review", "watch_research"} {
		mux.HandleFunc("GET /api/workbench/analysis/"+domain+"/timeline", httpserver.Wrap(w.analysisTimelineRoute))
		mux.HandleFunc("GET /api/workbench/analysis/"+domain+"/runs/{runId}", httpserver.Wrap(w.analysisRun))
	}
	mux.HandleFunc("GET /api/workbench/analysis/", httpserver.Wrap(func(_ http.ResponseWriter, _ *http.Request) (any, error) {
		return nil, httpserver.BadRequest("domain 必须是 market / sector / pool_review / watch_research")
	}))
	mux.HandleFunc("POST /api/workbench/analysis/runs/{runId}/adopt", httpserver.WrapStatus(w.analysisAdopt))
	mux.HandleFunc("GET /api/workbench/analysis/runs/{runId}/adopt", httpserver.Wrap(w.analysisAdoptQuota))
	mux.HandleFunc("GET /api/workbench/analysis/snapshots/{snapshotId}", httpserver.Wrap(w.analysisSnapshot))

	mux.HandleFunc("GET /api/workbench/watch", httpserver.Wrap(w.watchList))
	mux.HandleFunc("POST /api/workbench/watch/items", httpserver.WrapStatus(w.watchAdd))
	mux.HandleFunc("POST /api/workbench/watch/items/{id}/remove", httpserver.Wrap(w.watchRemove))
	mux.HandleFunc("POST /api/workbench/watch/items/{id}/daily", httpserver.Wrap(w.watchDaily))
	mux.HandleFunc("POST /api/workbench/watch/items/{id}/run", httpserver.WrapStatus(w.watchRun))
	mux.HandleFunc("GET /api/workbench/watch/items/{id}/history", httpserver.Wrap(w.watchHistoryRoute))
	mux.HandleFunc("POST /api/workbench/watch/runs/{runId}/retry", httpserver.WrapStatus(w.watchRetry))
	mux.HandleFunc("POST /api/workbench/watch/due", httpserver.WrapStatus(w.watchDue))

	mux.HandleFunc("GET /api/workbench/value/plan", httpserver.Wrap(func(_ http.ResponseWriter, r *http.Request) (any, error) {
		return scheduler.ValuePlanAt(r.Context(), store, w.now())
	}))
	mux.HandleFunc("GET /api/workbench/entry/plans", httpserver.Wrap(w.entryPlans))
	mux.HandleFunc("GET /api/workbench/topic-review/{topic}", httpserver.Wrap(func(_ http.ResponseWriter, r *http.Request) (any, error) {
		v, err := research.VerifyTopic(r.Context(), store, r.PathValue("topic"), r.URL.Query().Get("day"), w.now())
		if errors.Is(err, research.ErrTopicWindow) {
			return nil, httpserver.BadRequest("主题核验日期无效")
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil, httpserver.NotFound("所选日期暂无已发布主题结论")
		}
		if err != nil {
			return nil, err
		}
		return v, nil
	}))
	mux.HandleFunc("GET /api/workbench/value/sources", httpserver.Wrap(w.valueSourcesList))
	mux.HandleFunc("POST /api/workbench/value/adopt", httpserver.WrapStatus(w.valueAdoption))
	mux.HandleFunc("GET /api/workbench/pool", httpserver.Wrap(w.pool))
	mux.HandleFunc("POST /api/workbench/pool/entries", httpserver.WrapStatus(w.poolAdd))
	mux.HandleFunc("POST /api/workbench/pool/entries/{id}/invalidate", httpserver.Wrap(w.poolInvalidate))
	mux.HandleFunc("POST /api/workbench/pool/instruments/{code}/remove", httpserver.Wrap(w.poolInstrumentRemove))
	mux.HandleFunc("POST /api/workbench/pool/entries/{id}/handover", httpserver.Wrap(w.poolHandover))
	mux.HandleFunc("POST /api/workbench/pool/entries/{id}/review", httpserver.WrapStatus(w.poolEntryReview))
	mux.HandleFunc("GET /api/workbench/pool/entries/{id}/reviews", httpserver.Wrap(w.poolEntryReviewRead))
	mux.HandleFunc("POST /api/workbench/pool/entries/{id}/reviews/{runId}/confirm-invalidation", httpserver.Wrap(w.poolEntryConfirmInvalidation))
	mux.HandleFunc("POST /api/workbench/pool/review", httpserver.WrapStatus(w.poolReview))
	mux.HandleFunc("POST /api/workbench/pool/review/retry", httpserver.WrapStatus(w.poolRetry))

	mux.HandleFunc("GET /api/workbench/sectors", httpserver.Wrap(w.sectors))
	mux.HandleFunc("GET /api/workbench/sectors/limits", httpserver.Wrap(w.sectorLimits))
	mux.HandleFunc("PUT /api/workbench/sectors/limits", httpserver.Wrap(w.sectorLimits))
	mux.HandleFunc("GET /api/workbench/sectors/formal-rerun", httpserver.WrapStatus(w.sectorFormalRerun))
	mux.HandleFunc("POST /api/workbench/sectors/formal-rerun", httpserver.WrapStatus(w.sectorFormalRerun))
	mux.HandleFunc("GET /api/workbench/sectors/{run_id}/adoption", httpserver.WrapStatus(w.sectorAdoption))
	mux.HandleFunc("POST /api/workbench/sectors/{run_id}/adoption", httpserver.WrapStatus(w.sectorAdoption))
	mux.HandleFunc("POST /api/workbench/sectors/analyze", httpserver.WrapStatus(w.sectorsAnalyze))
	mux.HandleFunc("GET /api/workbench/sectors/runs", httpserver.Wrap(w.sectorsRuns))
	mux.HandleFunc("POST /api/workbench/sectors/runs/{runId}/resume-pool", httpserver.Wrap(w.sectorsResumePool))
	mux.HandleFunc("GET /api/workbench/sector-radar", httpserver.Wrap(w.sectorRadar))
	mux.HandleFunc("GET /api/workbench/sector-members", httpserver.Wrap(w.sectorMembers))

	mux.HandleFunc("GET /api/workbench/research", httpserver.Wrap(w.researchList))
	mux.HandleFunc("POST /api/workbench/research/save", httpserver.WrapStatus(w.researchSave))
	mux.HandleFunc("GET /api/workbench/research/{runId}/{versionId}", httpserver.Wrap(w.researchVersion))
	mux.HandleFunc("GET /api/workbench/research/{runId}/{versionId}/verify", httpserver.Wrap(w.researchVerify))
	mux.HandleFunc("GET /api/workbench/research/{objectType}/{code}/history", httpserver.Wrap(w.researchHistoryRoute))
	mux.HandleFunc("GET /api/workbench/attention", httpserver.Wrap(w.attentionList))
	mux.HandleFunc("POST /api/workbench/attention/change", httpserver.WrapStatus(w.attentionChange))
	mux.HandleFunc("GET /api/workbench/attention/{objectType}/{code}", httpserver.Wrap(w.attentionDetail))
	mux.HandleFunc("GET /api/workbench/attention/{objectType}/{code}/history", httpserver.Wrap(w.attentionHistoryRoute))

	// 主题研究：列表、单主题详情、手动触发与当日汇总简报。
	// digest 是静态段，Go 1.22 的 ServeMux 优先匹配更具体的模式。
	mux.HandleFunc("GET /api/workbench/topics", httpserver.Wrap(w.topicsList))
	mux.HandleFunc("GET /api/workbench/topics/digest", httpserver.Wrap(w.topicsDigest))
	mux.HandleFunc("GET /api/workbench/topics/{code}", httpserver.Wrap(w.topicsDetail))
	mux.HandleFunc("POST /api/workbench/topics/{code}/run", httpserver.WrapStatus(w.topicsRun))
	return w
}

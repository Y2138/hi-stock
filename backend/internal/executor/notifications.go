package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

// NotifyPublishedConclusion sends only the bounded summary of a published,
// formal model result, never the full run log or inputs. Unpublished outputs
// and runs whose formal status was downgraded after validation are excluded.
func NotifyPublishedConclusion(ctx context.Context, store *storage.Store, code string, runID int64, day, status string) {
	switch code {
	case "market_postclose_expectation", "market_preopen_adjust", "market_postclose_review":
		if status != "success" && status != "partial" {
			return
		}
		var raw string
		if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT i.headline_json FROM analysis_run_index i JOIN job_run r ON r.id=i.run_id JOIN job_definition d ON d.id=r.job_id WHERE i.run_id=? AND i.domain='market' AND i.formal=1 AND r.formal=1 AND COALESCE(r.evidence_replay_only,0)=0 AND r.target_date=? AND d.code=? AND r.status=?`, runID, day, code, status).Scan(&raw); err != nil {
			return
		}
		var headline struct {
			Title   string `json:"title"`
			Summary string `json:"summary"`
		}
		if err := json.Unmarshal([]byte(raw), &headline); err != nil || strings.TrimSpace(headline.Summary) == "" || strings.TrimSpace(headline.Title) == "" {
			return
		}
		if title, body, err := marketDigest(ctx, store, runID, code); err == nil && body != "" {
			headline.Title, headline.Summary = title, body
		}
		scheduler.EnqueueTaskNotification(ctx, store, code, day, fmt.Sprintf("run:%d:%s", runID, code), headline.Title, headline.Summary)
	case "workbench_sector_analysis":
		if status != "success" {
			return
		}
		var raw string
		if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT i.headline_json FROM analysis_run_index i JOIN job_run r ON r.id=i.run_id JOIN job_definition d ON d.id=r.job_id WHERE i.run_id=? AND i.domain='sector' AND i.status='complete' AND i.formal=1 AND r.formal=1 AND COALESCE(r.evidence_replay_only,0)=0 AND r.target_date=? AND d.code=? AND r.status='success'`, runID, day, code).Scan(&raw); err != nil {
			return
		}
		var headline struct {
			Branches    int `json:"branches"`
			Submissions int `json:"submissions"`
			// sector_publish 写的是入池回执计数（added / idempotent / rejected / dropped），不是单个整数
			Pooled map[string]int `json:"pooled"`
			Formal bool           `json:"formal"`
		}
		if err := json.Unmarshal([]byte(raw), &headline); err != nil || !headline.Formal || headline.Branches <= 0 {
			return
		}
		summary, err := sectorDigest(ctx, store, runID)
		if err != nil || summary == "" {
			return
		}
		scheduler.EnqueueTaskNotification(ctx, store, code, day, fmt.Sprintf("run:%d:%s", runID, code), "板块分析与筛选", summary)
	default:
		return
	}
}

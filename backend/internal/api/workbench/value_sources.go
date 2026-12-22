package workbench

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

type valueReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type valueSource struct {
	SourceRef         string   `json:"source_ref"`
	Code              string   `json:"code"`
	Name              string   `json:"name"`
	Preset            string   `json:"preset"`
	RunID             string   `json:"run_id"`
	Day               string   `json:"day"`
	Status            string   `json:"status"`
	Role              string   `json:"role"`
	Reason            string   `json:"reason"`
	Hypothesis        string   `json:"hypothesis"`
	Counterexample    string   `json:"counterexample"`
	NextCheck         string   `json:"next_check"`
	ReviewOn          string   `json:"review_on"`
	ReviewRequired    bool     `json:"review_required"`
	ReviewReasons     []string `json:"review_reasons"`
	ReviewGap         string   `json:"review_gap,omitempty"`
	cutoff            time.Time
	WatchReason       string        `json:"watch_reason"`
	Gap               string        `json:"gap"`
	QuoteAt           string        `json:"quote_at"`
	FinishedAt        string        `json:"finished_at"`
	ProfitComparison  string        `json:"profit_comparison"`
	AgentID           int64         `json:"agent_id"`
	AgentVersionID    int64         `json:"agent_version_id"`
	Formal            bool          `json:"formal"`
	Active            bool          `json:"active"`
	PreviousRevision  string        `json:"previous_revision,omitempty"`
	History           []valueSource `json:"history,omitempty"`
	Eligible          bool          `json:"eligible"`
	Pooled            bool          `json:"pooled"`
	Remaining         int           `json:"remaining"`
	UnavailableReason string        `json:"unavailable_reason"`
}

func (w *Workbench) valueSourcesList(_ http.ResponseWriter, r *http.Request) (any, error) {
	ctx := r.Context()
	sources, err := w.valueSources(ctx, w.store.OLTP.Reader)
	if err != nil {
		return nil, err
	}
	for i := range sources {
		s := &sources[i]
		if !s.Formal {
			s.UnavailableReason = "非正式试跑，仅供回看"
			continue
		}
		s.Eligible, s.Pooled, s.Remaining, s.UnavailableReason, err = w.valueEligibility(ctx, *s)
		if err != nil {
			return nil, err
		}
	}
	return map[string]any{"sources": sources}, nil
}

func (w *Workbench) valueSources(ctx context.Context, db valueReader) ([]valueSource, error) {
	return w.valueSourcesAt(ctx, db, time.Time{})
}

// ValueSourcesAt reads the same revision ledger and event checks as the UI,
// without adoption checks, writes or access to the user's portfolio.
func ValueSourcesAt(ctx context.Context, store *storage.Store, at time.Time) ([]valueSource, error) {
	return (&Workbench{store: store}).valueSourcesAt(ctx, store.OLTP.Reader, at)
}

// The immutable run receipts are the ledger. Rebuild from oldest to newest so
// unrelated runs and missing branches never move a source's first revision.
func (w *Workbench) valueSourcesAt(ctx context.Context, db valueReader, asOf time.Time) ([]valueSource, error) {
	now := cmp.Or(asOf, w.now())
	closed := map[string]time.Time{}
	entries, err := db.QueryContext(ctx, `SELECT source_ref,updated_at FROM workbench_pool_entry WHERE pool='attention' AND entry_origin='value_confirmed' AND status='invalidated'`)
	if err != nil {
		return nil, err
	}
	defer entries.Close()
	for entries.Next() {
		var ref, stamp string
		if err := entries.Scan(&ref, &stamp); err != nil {
			return nil, err
		}
		at, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			return nil, err
		}
		if asOf.IsZero() || !at.After(now) {
			closed[ref] = at
		}
	}
	if err := entries.Err(); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, jobRunSelect+` WHERE d.code='workbench_value_research'
	 AND r.scope_key='global' AND r.pipeline_protocol=? AND COALESCE(r.evidence_replay_only,0)=0
	 AND r.status IN ('success','partial') AND r.target_date<=?
	 AND NOT EXISTS (SELECT 1 FROM run_timeline_event e WHERE e.run_id=r.id AND e.stage='start' AND e.kind='lifecycle'
	   AND CASE WHEN json_valid(e.payload) THEN json_extract(e.payload,'$.simulation') OR json_extract(e.payload,'$.shadow_product') END)
	 ORDER BY r.id`, evidenceSchema, beijingDate(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	latest := make(map[string]int)
	out := []valueSource{}
	for rows.Next() {
		run, err := w.scanRun(rows)
		if err != nil {
			return nil, err
		}
		if !validDate(run.TargetDate) || run.RunSnapshot["value_protocol"] != "value.v2" || asBool(run.RunSnapshot["simulation"]) || asBool(run.RunSnapshot["shadow_product"]) {
			continue
		}
		if stamp := cmp.Or(run.FinishedAt, run.StartedAt); !asOf.IsZero() && stamp != "" {
			if at, err := time.Parse(time.RFC3339Nano, stamp); err != nil || at.After(now) {
				continue
			}
		}
		mode := "trial"
		if run.Formal {
			if run.TriggerKind != "cron" {
				continue
			}
			mode = "formal"
		}
		for _, raw := range run.Artifacts {
			b := asMap(raw)
			if b["kind"] != "value_branch" || b["status"] != "completed" {
				continue
			}
			agent, version, preset := asInt(b["agent_id"]), asInt(b["agent_version_id"]), asString(b["preset"])
			if agent <= 0 || version <= 0 || preset == "" {
				continue
			}
			cutoff, _ := time.Parse(time.RFC3339Nano, asString(b["cutoff_at"]))
			finished, _ := time.Parse(time.RFC3339Nano, asString(b["finished_at"]))
			if !asOf.IsZero() && (cutoff.After(now) || finished.After(now)) {
				continue
			}
			for _, item := range asSlice(b["conclusions"]) {
				f := asMap(item)
				role, code, status := asString(f["role"]), asString(f["code"]), asString(f["status"])
				if !looksLikeStockCode(code) || role != "watch" && role != "exclude" && role != "compare" {
					continue
				}
				key := fmt.Sprintf("value:%s:%d:%s", mode, agent, code)
				idx, exists := latest[key]
				if exists && out[idx].RunID == strconvFormat(run.ID) {
					continue
				}
				if exists {
					if at, ok := closed[out[idx].SourceRef]; ok {
						started, e := time.Parse(time.RFC3339Nano, run.StartedAt)
						if e != nil || !started.After(at) {
							continue
						}
						exists = false
					}
				}
				s := valueSource{
					Code: code, Name: asString(f["name"]), Preset: preset, RunID: strconvFormat(run.ID), Day: run.TargetDate,
					Status: status, Role: role, Reason: asString(f["reason"]), Hypothesis: asString(f["hypothesis"]),
					Counterexample: asString(f["counterexample"]), NextCheck: asString(f["next_check"]), WatchReason: asString(f["watch_reason"]),
					ReviewOn: asString(f["review_on"]), ReviewReasons: []string{}, cutoff: cutoff,
					Gap: asString(f["gap"]), QuoteAt: asString(f["quote_at"]), FinishedAt: asString(b["finished_at"]),
					ProfitComparison: asString(f["profit_comparison"]), AgentID: agent, AgentVersionID: version, Formal: run.Formal, Active: role == "watch",
				}
				if s.Active && ((status != "opportunity" && status != "pending") || strings.TrimSpace(s.WatchReason) == "" || strings.TrimSpace(s.NextCheck) == "" || strings.TrimSpace(s.Hypothesis) == "" || strings.TrimSpace(s.Counterexample) == "") {
					continue
				}
				if !exists {
					if !s.Active {
						continue
					}
					idx = len(out)
					latest[key] = idx
					out = append(out, valueSource{SourceRef: key + ":" + s.RunID})
				}
				s.SourceRef = out[idx].SourceRef
				s.PreviousRevision = out[idx].RunID
				history := append(out[idx].History, s)
				s.History = history
				out[idx] = s
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		slices.Reverse(out[i].History)
		if _, ok := closed[out[i].SourceRef]; ok {
			out[i].Active = false
		}
	}
	if err := w.valueEvents(ctx, db, out, now); err != nil {
		return nil, err
	}
	slices.SortStableFunc(out, func(a, b valueSource) int { return strings.Compare(b.FinishedAt, a.FinishedAt) })
	return out, nil
}

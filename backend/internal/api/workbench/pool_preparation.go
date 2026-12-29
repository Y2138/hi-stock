package workbench

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

// PoolSectorPlans reads only the completed shortlist from the original run.
// Neither a newer run for the stock nor a branch's zone can replace this plan.
func PoolSectorPlans(ctx context.Context, s *storage.Store, runIDs []int64) (map[int64]map[string]map[string]any, error) {
	out := map[int64]map[string]map[string]any{}
	var args []any
	for _, id := range uniqueInt64s(runIDs) {
		args = append(args, id)
	}
	if len(args) == 0 {
		return out, nil
	}
	rows, err := s.OLTP.Reader.QueryContext(ctx, `SELECT r.id, coalesce(a.for_date,''), coalesce(r.artifacts,'[]')
 FROM job_run r JOIN analysis_run_index a ON a.run_id=r.id
 WHERE a.domain='sector' AND r.status IN ('success','partial') AND r.id IN (`+placeholderList(len(args))+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var day, raw string
		if err := rows.Scan(&id, &day, &raw); err != nil {
			return nil, err
		}
		if !validDate(day) {
			continue
		}
		text, err := s.Blobs.Resolve(raw)
		if err != nil {
			return nil, err
		}
		var artifacts []any
		if err := json.Unmarshal([]byte(text), &artifacts); err != nil {
			return nil, err
		}
		artifact := findArtifact(artifacts, branchArtifactKind)
		review := asMap(artifact["review"])
		out[id] = map[string]map[string]any{}
		type rankedPlan struct {
			rank  int64
			score int64
			plan  map[string]any
		}
		picked := map[string]rankedPlan{}
		collect := func(items []any) {
			for _, v := range items {
				item := asMap(v)
				p := asMap(item["plan"])
				code := asString(item["code"])
				rank := asInt(item["rank"])
				lo, hi := asFloat(p["low"]), asFloat(p["high"])
				if code == "" || rank <= 0 || lo == nil || hi == nil || *lo <= 0 || *hi < *lo || strings.TrimSpace(asString(item["condition"])) == "" || strings.TrimSpace(asString(item["risk"])) == "" {
					continue
				}
				switch p["window"] {
				case "早盘", "午后", "盘中":
				default:
					continue
				}
				plan := map[string]any{"kind": "sector_plan", "run_id": strconvFormat(id), "for_date": day, "window": p["window"], "price_zone": fmt.Sprintf("%.2f-%.2f", *lo, *hi), "condition": item["condition"], "invalidation": item["risk"], "reason": item["reason"]}
				if p["setup"] == "pullback" || p["setup"] == "breakout" {
					plan["setup"] = p["setup"]
				}
				if stop := asFloat(p["stop"]); stop != nil && *stop > 0 && *stop < *lo {
					plan["stop_price"] = *stop
				}
				score := asInt(p["entry_score"])
				if prev, ok := picked[code]; !ok || rank < prev.rank || (rank == prev.rank && score > prev.score) {
					picked[code] = rankedPlan{rank: rank, score: score, plan: plan}
				}
			}
		}
		if len(review) > 0 {
			if review["status"] != "complete" {
				delete(out, id)
				continue
			}
			collect(asSlice(review["items"]))
		} else {
			slots := asMap(artifact["slots"])
			keys := make([]string, 0, len(slots))
			for k := range slots {
				keys = append(keys, k)
			}
			for i := 0; i < len(keys); i++ {
				for j := i + 1; j < len(keys); j++ {
					if keys[j] < keys[i] {
						keys[i], keys[j] = keys[j], keys[i]
					}
				}
			}
			for _, k := range keys {
				slot := asMap(slots[k])
				if asString(slot["status"]) != "success" {
					continue
				}
				sl := asMap(asMap(slot["output"])["shortlist"])
				collect(asSlice(sl["items"]))
			}
		}
		for code, entry := range picked {
			out[id][code] = entry.plan
		}
	}
	return out, rows.Err()
}

// A later incomplete check masks an earlier good quote. Never borrow a check
// from a different source, including a different plan revision of the same stock.
func (w *Workbench) poolChecks(ctx context.Context, at time.Time, entries map[string]poolEntryRow) (map[string]map[string]any, error) {
	day := beijingDate(at)
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT r.id, r.started_at, r.artifacts FROM job_run r JOIN job_definition d ON r.job_id=d.id
 WHERE d.code=? AND r.target_date=? AND r.status IN ('success','partial') AND r.session_phase='intraday' AND r.side_effect_policy='none'
 AND julianday(r.finished_at)<=julianday(?) ORDER BY r.id DESC`, scheduler.EntryCheckJobCode, day, at.Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]any{}
	for rows.Next() {
		var run int64
		var raw, started string
		if err := rows.Scan(&run, &started, &raw); err != nil {
			return nil, err
		}
		start, err := time.Parse(time.RFC3339Nano, started)
		if err != nil {
			continue
		}
		text, err := w.resolveText(raw)
		if err != nil {
			return nil, err
		}
		var artifacts []map[string]any
		if err := json.Unmarshal([]byte(text), &artifacts); err != nil {
			return nil, err
		}
		for _, row := range artifacts {
			if row["kind"] != "entry_check" || row["day"] != day || row["phase"] != "intraday" {
				continue
			}
			for _, v := range asSlice(row["sources"]) {
				src := asMap(v)
				id := asString(src["entry_id"])
				e, ok := entries[id]
				if !ok || out[id] != nil || e.SourceRef == "" || e.SourceRef != src["source_ref"] || e.InstrumentCode != row["code"] {
					continue
				}
				updated, err := time.Parse(time.RFC3339Nano, e.UpdatedAt)
				if err != nil || updated.After(start) {
					continue
				}
				out[id] = map[string]any{"run_id": strconvFormat(run), "kind": "entry_check", "phase": "intraday", "day": day, "quote_at": row["quote_at"], "price": row["price"], "decision": row["decision"], "eligible": src["eligible"], "plan_run_id": src["plan_run_id"]}
			}
		}
	}
	return out, rows.Err()
}

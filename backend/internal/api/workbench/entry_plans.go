package workbench

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

// Each entry has its own revision history. Never match merely on stock code.
type EntryPlanState struct {
	Day     string                    `json:"day"`
	NextDay string                    `json:"next_day"`
	Pending int                       `json:"pending"`
	Expired int                       `json:"expired"`
	Plans   []map[string]any          `json:"plans"`
	Due     map[string]map[string]any `json:"-"`
	Current map[string]map[string]any `json:"-"`
	Latest  map[string]map[string]any `json:"-"`
}

func (w *Workbench) entryPlans(_ http.ResponseWriter, r *http.Request) (any, error) {
	return EntryPlansAt(r.Context(), w.store, w.now())
}

func EntryPlansAt(ctx context.Context, s *storage.Store, at time.Time) (EntryPlanState, error) {
	day := beijingDate(at)
	out := EntryPlanState{Day: day, Plans: []map[string]any{}, Due: map[string]map[string]any{}, Current: map[string]map[string]any{}}
	out.Latest = map[string]map[string]any{}
	// Do not skip a missing calendar day to manufacture a next trading date.
	d := at.In(beijingLocation())
	for i := 0; i < 31; i++ {
		d = d.AddDate(0, 0, 1)
		date := d.Format(time.DateOnly)
		var open bool
		if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT is_open FROM market_trading_day WHERE trade_date=? AND is_open IN (0,1)`, date).Scan(&open); err != nil {
			break
		}
		if open {
			out.NextDay = date
			break
		}
	}
	type source struct {
		code, ref string
		updated   time.Time
	}
	active := map[string]source{}
	entries, err := s.OLTP.Reader.QueryContext(ctx, `SELECT CAST(id AS TEXT),instrument_code,coalesce(source_ref,''),coalesce(updated_at,'') FROM workbench_pool_entry WHERE pool='attention' AND status='active' AND entry_origin IS NOT 'value_confirmed' ORDER BY id`)
	if err != nil {
		return out, err
	}
	defer entries.Close()
	for entries.Next() {
		var id, stamp string
		var src source
		if err = entries.Scan(&id, &src.code, &src.ref, &stamp); err != nil {
			return out, err
		}
		src.updated, err = time.Parse(time.RFC3339Nano, stamp)
		if err == nil && src.ref != "" && !src.updated.After(at) {
			active[id] = src
		}
	}
	if err = entries.Err(); err != nil {
		return out, err
	}
	rows, err := s.OLTP.Reader.QueryContext(ctx, `SELECT CAST(r.id AS TEXT),r.target_date,r.started_at,r.artifacts FROM job_run r JOIN job_definition d ON r.job_id=d.id WHERE d.code=? AND r.trigger_kind='manual' AND r.status IN ('success','partial') AND r.formal=0 AND r.side_effect_policy='none' AND r.session_phase='postclose' AND (r.scope_key='pool-review' OR r.scope_key LIKE 'pool-review:%' OR r.scope_key='pool-renew') AND julianday(r.finished_at)<=julianday(?) ORDER BY r.id DESC`, scheduler.EntryCheckJobCode, at.Format(time.RFC3339Nano))
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, date, started, raw string
		if err = rows.Scan(&id, &date, &started, &raw); err != nil {
			return out, err
		}
		start, e := time.Parse(time.RFC3339Nano, started)
		if e != nil {
			continue
		}
		text, e := s.Blobs.Resolve(raw)
		if e != nil {
			return out, e
		}
		var items []map[string]any
		if e = json.Unmarshal([]byte(text), &items); e != nil {
			return out, e
		}
		for _, item := range items {
			key := asString(item["entry_id"])
			src, ok := active[key]
			if !ok || out.Latest[key] != nil || src.code != item["code"] || src.ref != item["source_ref"] || start.Before(src.updated) || item["day"] != date {
				continue
			}
			switch item["kind"] {
			case "entry_review":
				item["run_id"] = id
				if item["decision"] == "renew" && date == day {
					out.Due[key] = item
				}
			case "entry_plan":
				target := asString(item["for_date"])
				if !validDate(target) || target <= date {
					continue
				}
				item["run_id"] = id
				expired := target < day || target == day && at.In(beijingLocation()).Hour() >= 15
				item["expired"] = expired
				if expired {
					out.Expired++
				} else if item["decision"] == "ready" && target == day && asString(item["condition"]) != "" && asString(item["invalidation"]) != "" {
					out.Current[key] = item
				}
				// An older same-day plan may be revised once using the new per-style protocol.
				if date == day && (item["model_failed"] == true || item["plan_version"] == nil && asString(item["review_id"]) != "") {
					out.Due[key] = map[string]any{"run_id": item["review_id"], "code": src.code, "source_ref": src.ref, "reason": item["review_reason"], "next_check": item["review_next_check"]}
				}
				out.Plans = append(out.Plans, item)
			default:
				continue
			}
			out.Latest[key] = item
		}
	}
	out.Pending = len(out.Due)
	return out, rows.Err()
}

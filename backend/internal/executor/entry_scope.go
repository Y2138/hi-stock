package executor

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"hi-stock/backend/internal/api/workbench"
	"hi-stock/backend/internal/storage"
)

// Aggregate public research only. Never merge reviewer permissions, even if
// several branches independently selected the same stock.
func entryTargets(ctx context.Context, s *storage.Store, day string, cutoff time.Time) (map[string]manualTarget, error) {
	pool, err := manualPoolTargets(ctx, s, manualRequest{Subject: "all", Day: day, Cutoff: cutoff})
	if err != nil {
		return nil, err
	}
	values, err := workbench.ValueSourcesAt(ctx, s, cutoff)
	if err != nil {
		return nil, err
	}
	out := map[string]manualTarget{}
	add := func(code, name string, owner manualTarget, src map[string]any, priority bool) {
		if !manualShareCode.MatchString(code) {
			return
		}
		t, ok := out[code]
		if !ok {
			t = manualTarget{ID: code, Code: code, Facts: map[string]any{"name": "", "eligible": false, "priority": false, "sources": []map[string]any{}}}
		}
		f := t.Facts.(map[string]any)
		if name != "" {
			f["name"] = name
		}
		t.Label = strings.TrimSpace(code + " " + f["name"].(string))
		if src["eligible"] == true {
			if f["eligible"] != true {
				t.AgentID, t.VersionID, t.ModelID, t.Tools, t.Prompt = owner.AgentID, owner.VersionID, owner.ModelID, owner.Tools, owner.Prompt
			}
			f["eligible"] = true
			if priority {
				f["priority"] = true
			}
		}
		f["sources"] = append(f["sources"].([]map[string]any), src)
		out[code] = t
	}
	plans, err := workbench.EntryPlansAt(ctx, s, cutoff)
	if err != nil {
		return nil, err
	}
	adopted := map[string]manualTarget{}
	var sectorIDs []int64
	for _, t := range pool {
		if id, _ := strconv.ParseInt(fmt.Sprint(t.Facts.(map[string]any)["source_run_id"]), 10, 64); id > 0 {
			sectorIDs = append(sectorIDs, id)
		}
	}
	shortlists, err := workbench.PoolSectorPlans(ctx, s, sectorIDs)
	if err != nil {
		return nil, err
	}
	for _, t := range pool {
		f := t.Facts.(map[string]any)
		if ref, ok := f["source_ref"].(string); ok && f["entry_origin"] == "value_confirmed" {
			adopted[ref] = t
			continue
		}
		var name, label, ref string
		err = s.OLTP.Reader.QueryRowContext(ctx, `SELECT COALESCE(i.name,''),COALESCE(p.preset_key,a.name,''),COALESCE(e.source_ref,'')
		 FROM workbench_pool_entry e LEFT JOIN market_instrument i ON i.code=e.instrument_code AND i.kind='stock'
		 LEFT JOIN agent a ON a.id=e.agent_id LEFT JOIN agent_preset p ON p.agent_id=e.agent_id WHERE e.id=?`, t.ID).Scan(&name, &label, &ref)
		if err != nil {
			return nil, err
		}
		src := map[string]any{"kind": "pool", "source_ref": cmp.Or(ref, "pool:"+t.ID), "label": cmp.Or(label, "关注池 #"+t.ID), "entry_id": t.ID, "agent_id": f["source_agent_id"], "agent_version_id": f["source_version_id"], "run_id": f["source_run_id"], "day": f["entry_date"], "status": f["status"], "eligible": false, "reason": "来源需复核"}
		if f["status"] == "active" {
			plan, ok := f["original_plan"].(sectorCandidate)
			renewal := plans.Current[t.ID]
			id, _ := strconv.ParseInt(fmt.Sprint(f["source_run_id"]), 10, 64)
			approved := shortlists[id][t.Code]
			apply := func(p map[string]any) {
				for _, key := range []string{"reason", "condition", "invalidation", "price_zone", "setup", "stop_price", "window"} {
					if v, ok := p[key]; ok {
						src[key] = v
					}
				}
				src["eligible"], src["plan_run_id"], src["for_date"] = true, p["run_id"], day
			}
			switch {
			case renewal != nil && renewal["source_ref"] == ref && renewal["code"] == t.Code && renewal["reviewer_version"] == float64(t.VersionID):
				apply(renewal)
			case ok && plan.Entry.Date == day && approved["for_date"] == day:
				apply(approved)
			case !ok:
				src["reason"] = "缺匹配的当日计划回执，待复核"
			case plan.Entry.Date != day:
				src["reason"] = "原计划非当日适用：" + plan.Entry.Date
			default:
				src["reason"], src["condition"], src["invalidation"] = plan.Reason, plan.Entry.Condition, plan.Entry.Invalidation
				if plan.Entry.Zone != nil {
					src["price_zone"] = *plan.Entry.Zone
				}
				src["eligible"] = strings.TrimSpace(plan.Reason+plan.Entry.Condition) != ""
			}
		}
		add(t.Code, name, t, src, false)
	}
	// A trial may fill an uncovered branch, never supersede a formal revision
	// (including one since closed, excluded or awaiting review).
	formal := map[string]bool{}
	for _, v := range values {
		if v.Formal {
			formal[fmt.Sprint(v.AgentID, ":", v.Code)] = true
		}
	}
	for _, v := range values {
		if !v.Active || !v.Formal && formal[fmt.Sprint(v.AgentID, ":", v.Code)] {
			continue
		}
		owner, pooled := adopted[v.SourceRef]
		eligible := !v.ReviewRequired && v.ReviewGap == ""
		src := map[string]any{"kind": "value", "source_ref": v.SourceRef, "label": v.Preset, "agent_id": v.AgentID, "agent_version_id": v.AgentVersionID, "day": v.Day, "run_id": v.RunID, "status": v.Status, "formal": v.Formal, "pooled": pooled}
		if pooled {
			delete(adopted, v.SourceRef)
			src["entry_id"] = owner.ID
			eligible = eligible && owner.Facts.(map[string]any)["status"] == "active"
		} else if eligible {
			r := poolSource{Agent: v.AgentID, Baseline: v.AgentVersionID}
			if err := resolvePoolReviewer(ctx, s, &r); err != nil {
				return nil, err
			}
			if r.ReviewerID != 0 {
				var raw string
				if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT COALESCE(tools,'[]') FROM agent_version WHERE id=? AND agent_id=?`, r.ReviewerVersion, r.ReviewerID).Scan(&raw); err != nil {
					return nil, err
				}
				if sectorDecode(s, raw, &owner.Tools) == nil && slices.Contains(owner.Tools, "market") {
					owner.AgentID, owner.VersionID, owner.ModelID, owner.Prompt = r.ReviewerID, r.ReviewerVersion, r.Model, r.Prompt
				}
			}
		}
		src["eligible"] = eligible
		if eligible {
			src["reason"], src["hypothesis"], src["invalidation"], src["next_check"], src["gap"] = cmp.Or(v.WatchReason, v.Reason), v.Hypothesis, v.Counterexample, v.NextCheck, v.Gap
		} else {
			src["reason"] = cmp.Or(v.ReviewGap, strings.Join(v.ReviewReasons, "；"), "来源需复核")
		}
		add(v.Code, v.Name, owner, src, pooled || v.Status == "opportunity")
	}
	for _, t := range pool {
		ref, _ := t.Facts.(map[string]any)["source_ref"].(string)
		if _, ok := adopted[ref]; ok && ref != "" {
			add(t.Code, "", t, map[string]any{"kind": "value", "source_ref": ref, "label": "已采纳价值来源", "eligible": false, "reason": "未找到有效研究版本，需复核"}, false)
		}
	}
	return out, nil
}

// Scores allocate the model budget only. Neither direction of a move implies
// a trade. Pending-only research normally stays on observation.
func entryFocus(targets map[string]manualTarget, stocks map[string]manualStock, limit int) []string {
	if limit <= 0 {
		return nil
	}
	var codes []string
	scores := map[string]float64{}
	opportunities := map[string]bool{}
	for code, t := range targets {
		f, _ := t.Facts.(map[string]any)
		stock := stocks[code]
		q, _ := stock.Facts.(manualStockFacts)
		if f["eligible"] != true || stock.AsOf.IsZero() || !(stock.Price > 0) || q.Price == nil || q.Volume == nil || !(*q.Volume > 0) {
			continue
		}
		p := q.Price
		move := 0.0
		if p.Return != nil {
			move = math.Abs(*p.Return)
		}
		if p.High != nil && p.Low != nil && p.PrevClose != nil && *p.PrevClose > 0 {
			move = max(move, 100*(*p.High-*p.Low) / *p.PrevClose)
		}
		score := move
		if f["priority"] == true {
			score += 3
		}
		pendingOnly := true
		near := 0.0
		sources, _ := f["sources"].([]map[string]any)
		for _, src := range sources {
			if src["eligible"] != true {
				continue
			}
			if src["status"] != "pending" {
				pendingOnly = false
			}
			if src["status"] == "opportunity" {
				opportunities[code] = true
			}
			zone, _ := src["price_zone"].(string)
			lo, hi, ok := strings.Cut(zone, "-")
			if !ok {
				continue
			}
			a, e1 := strconv.ParseFloat(strings.TrimSpace(lo), 64)
			b, e2 := strconv.ParseFloat(strings.TrimSpace(hi), 64)
			if e1 == nil && e2 == nil && a > 0 && b >= a && !math.IsInf(b, 0) {
				distance := max(0, a-stock.Price, stock.Price-b) / stock.Price
				near = max(near, 4/(1+100*distance))
			}
		}
		if pendingOnly && move < 3 {
			continue
		}
		scores[code] = score + near
		codes = append(codes, code)
	}
	slices.SortFunc(codes, func(a, b string) int { return cmp.Or(cmp.Compare(scores[b], scores[a]), strings.Compare(a, b)) })
	// Reserve the last slot only when the top group missed every opportunity.
	if i := slices.IndexFunc(codes, func(code string) bool { return opportunities[code] }); i >= limit {
		codes[limit-1] = codes[i]
	}
	return codes[:min(limit, len(codes))]
}

package research

import (
	"math"
	"time"
)

// Only published market forecasts are in scope. A missing first forecast
// cannot be replaced with a better documented or better performing rerun.
type MarketQuality struct {
	AsOf       time.Time        `json:"as_of"`
	FormalRuns int              `json:"formal_runs"`
	Slots      int              `json:"slots"`
	Repeated   int              `json:"repeated"`
	Unverified int              `json:"unverified"`
	Pending    int              `json:"pending"`
	Scored     int              `json:"scored"`
	Dates      int              `json:"distinct_scored_dates"`
	Unexpected int              `json:"unexpected_claims"`
	Groups     []QualityGroup   `json:"groups"`
	Changes    []ForecastChange `json:"changes"`
}

// Keep point error, calibration and width separate: a wider interval can
// cover the close even while the revised point forecast gets worse.
type ForecastChange struct {
	Run          int64    `json:"run_id"`
	Parent       int64    `json:"parent_run_id"`
	Code         string   `json:"code"`
	Day          string   `json:"day"`
	State        string   `json:"state"`
	ErrorGain    *float64 `json:"error_gain_pp"`
	BrierGain    *float64 `json:"brier_gain"`
	WidthChange  *float64 `json:"width_change_pp"`
	PriorCovered *bool    `json:"prior_covered"`
	Covered      *bool    `json:"covered"`
}

func compareForecasts(prior, current HandoverItem) ForecastChange {
	a, b := prior.claim, current.claim
	out := ForecastChange{Run: current.RunID, Parent: b.ParentRunID, Day: current.ForDate, Code: current.Code, State: "unverified"}
	if a == nil || b.ParentRunID <= 0 || prior.RunID != b.ParentRunID || prior.Code != current.Code || prior.ForDate != current.ForDate || prior.Kind != "postclose" || current.Kind != "preopen" || a.FinishedAt.After(b.CutoffAt) || a.BaseDate != b.BaseDate || a.PrevClose != b.PrevClose || prior.State != "mapped" || current.State != "mapped" {
		return out
	}
	if a.ModelID != b.ModelID || a.AgentVersionID != b.AgentVersionID {
		out.State = "version_changed"
		return out
	}
	p, c := prior.result, current.result
	if p == nil || c == nil {
		return out
	}
	if p.Status == "pending" && c.Status == "pending" {
		out.State = "pending"
		return out
	}
	if p.FactVersion == "" || p.FactVersion != c.FactVersion || p.ActualPct == nil || c.ActualPct == nil || *p.ActualPct != *c.ActualPct || p.IntervalHit == nil || c.IntervalHit == nil {
		return out
	}
	actual := *c.ActualPct
	up := hit(actual > 0)
	pa, pb := a.UpProbabilityPct/100-up, b.UpProbabilityPct/100-up
	out.State = "compared"
	out.ErrorGain = new(math.Abs(a.PointPct-actual) - math.Abs(b.PointPct-actual))
	out.BrierGain = new(pa*pa - pb*pb)
	out.WidthChange = new((b.HighPct - b.LowPct) - (a.HighPct - a.LowPct))
	out.PriorCovered = p.IntervalHit
	out.Covered = c.IntervalHit
	return out
}

type QualityGroup struct {
	Kind       string   `json:"kind"`
	Code       string   `json:"code"`
	Agent      int64    `json:"agent_version"`
	Model      int64    `json:"model_id"`
	Scored     int      `json:"scored"`
	Pending    int      `json:"pending"`
	Unverified int      `json:"unverified"`
	Direction  *float64 `json:"direction_accuracy"`
	Brier      *float64 `json:"brier"`
	MAE        *float64 `json:"mean_absolute_error_pp"`
	Coverage   *float64 `json:"interval_coverage"`
	Width      *float64 `json:"mean_width_pp"`
	Runs       []int64  `json:"scored_runs"`
}

func meanUpdate(m **float64, x float64, n int) {
	if *m == nil {
		*m = new(float64)
	}
	**m += (x - **m) / float64(n)
}
func hit(v bool) float64 {
	if v {
		return 1
	}
	return 0
}
func (r HandoverReport) Quality() MarketQuality {
	q := MarketQuality{AsOf: r.AsOf, FormalRuns: r.FormalRuns, Groups: []QualityGroup{}, Changes: []ForecastChange{}}
	parents := map[[2]string]HandoverItem{}
	type key struct {
		kind, code   string
		agent, model int64
	}
	groups := map[key]int{}
	days := map[string]bool{}
	seen := map[[3]string]bool{}
	// Handover returns publications in ascending original run order. Dedup
	// before grouping by model: a version change does not create a new day.
	for _, x := range r.Items {
		if x.Reason == "unexpected_claim" {
			q.Unexpected++
			continue
		}
		q.Slots++
		pair := [3]string{x.ForDate, x.Kind, x.Code}
		if x.ForDate != "" && seen[pair] {
			q.Repeated++
			continue
		}
		seen[pair] = true
		keyDay := [2]string{x.ForDate, x.Code}
		if x.Kind == "postclose" {
			parents[keyDay] = x
		} else if x.Kind == "preopen" && x.claim != nil {
			q.Changes = append(q.Changes, compareForecasts(parents[keyDay], x))
		}
		c, v := x.claim, x.result
		if c == nil {
			q.Unverified++
			continue
		}
		k := key{x.Kind, x.Code, c.AgentVersionID, c.ModelID}
		i, ok := groups[k]
		if !ok {
			i = len(q.Groups)
			groups[k] = i
			q.Groups = append(q.Groups, QualityGroup{Kind: k.kind, Code: k.code, Agent: k.agent, Model: k.model, Runs: []int64{}})
		}
		g := &q.Groups[i]
		if x.State != "mapped" || v == nil {
			q.Unverified++
			g.Unverified++
			continue
		}
		if v.Status == "pending" {
			q.Pending++
			g.Pending++
			continue
		}
		if v.ActualPct == nil || v.DirectionHit == nil || v.IntervalHit == nil {
			q.Unverified++
			g.Unverified++
			continue
		}
		actual := *v.ActualPct
		g.Scored++
		q.Scored++
		days[x.ForDate] = true
		g.Runs = append(g.Runs, x.RunID)
		d := c.UpProbabilityPct/100 - hit(actual > 0)
		meanUpdate(&g.Brier, d*d, g.Scored)
		meanUpdate(&g.MAE, math.Abs(actual-c.PointPct), g.Scored)
		meanUpdate(&g.Direction, hit(*v.DirectionHit), g.Scored)
		meanUpdate(&g.Coverage, hit(*v.IntervalHit), g.Scored)
		meanUpdate(&g.Width, c.HighPct-c.LowPct, g.Scored)
	}
	q.Dates = len(days)
	return q
}

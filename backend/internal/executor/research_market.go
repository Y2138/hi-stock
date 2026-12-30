package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

// Yesterday's backfills are revisions of the same observation, not overnight events.
type marketDelta struct {
	Since          time.Time `json:"since,omitzero"`
	Events         []string  `json:"new_event_refs"`
	Overseas       []string  `json:"overseas_refs,omitempty"`
	Funds          []string  `json:"new_fund_refs,omitempty"`
	Comparable     bool      `json:"prior_snapshot_comparable"`
	RevisedIndices []string  `json:"revised_index_refs,omitempty"`
	Added          int       `json:"samples_added"`
	Removed        int       `json:"samples_removed"`
	Revised        int       `json:"samples_revised"`
	Common         int       `json:"common_comparable"`
}

func freezeMarketDelta(ctx context.Context, s *storage.Store, f *marketFacts) error {
	d := &marketDelta{Events: []string{}}
	f.Delta = d
	if len(f.Previous) == 0 {
		return nil
	}
	base := f.Previous[0]
	d.Since = base.PublishedAt
	var id int64
	err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT a.id FROM analysis_snapshot a JOIN analysis_snapshot_part p ON p.snapshot_id=a.id AND p.part_key=? WHERE a.run_id=?`, researchPartKey, base.RunID).Scan(&id)
	if err == nil {
		c, b, bars, err := readResearchPart(ctx, s, id)
		if err != nil {
			return err
		}
		if c.Phase != "postclose" || c.TradeDate != f.TradeDate || c.ForDate != f.ForDate || c.Cutoff.After(base.PublishedAt) {
			return errors.New("盘后基线与盘前比较日期或截止不符")
		}
		d.Since = c.Cutoff
		d.compare(b, bars, *f)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for _, m := range f.Messages {
		at, err := time.Parse(time.RFC3339Nano, m.PublishedAt)
		if err == nil && at.After(d.Since) {
			d.Events = append(d.Events, m.Ref)
		}
	}
	for i := range f.Overseas {
		q := &f.Overseas[i]
		q.Ref = "overseas:" + q.Code + ":" + q.TradeDate
		if q.AsOf.After(d.Since) && !q.AsOf.After(f.Cutoff) {
			d.Overseas = append(d.Overseas, q.Ref)
		}
	}
	if !slices.ContainsFunc(f.Funds, func(row map[string]any) bool { return row["trade_date"] == f.TradeDate }) {
		f.Gaps = append(f.Gaps, "缺上一交易日资金数据，历史观测只作背景")
		return nil
	}
	prior, err := llm.ReadMarketFunds(ctx, s, f.TradeDate, d.Since, "", "", 12)
	if err != nil {
		return err
	}
	d.compareFunds(prior, *f)
	return nil
}

func (d *marketDelta) compareFunds(prior []map[string]any, f marketFacts) {
	for _, row := range f.Funds {
		ref, _ := row["ref"].(string)
		at, _ := row["available_at"].(time.Time)
		if row["trade_date"] != f.TradeDate || ref == "" || row["value"] == nil || !at.After(d.Since) || at.After(f.Cutoff) {
			continue
		}
		if !slices.ContainsFunc(prior, func(old map[string]any) bool {
			return old["ref"] == ref && old["value"] == row["value"] && old["unit"] == row["unit"]
		}) {
			d.Funds = append(d.Funds, ref)
		}
	}
}

func (d *marketDelta) compare(b breadthEvidence, bars []marketBar, f marketFacts) {
	d.Comparable = true
	prior := map[int64]breadthSample{}
	for _, s := range b.Samples {
		prior[s.ID] = s
	}
	for _, s := range f.samples.Samples {
		old, ok := prior[s.ID]
		if ok && old.Previous > 0 && s.Previous > 0 && old.Adjustment == s.Adjustment {
			d.Common++
		}
		if !ok {
			d.Added++
		} else if old.Close != s.Close || old.Previous != s.Previous || old.Adjustment != s.Adjustment {
			d.Revised++
		}
		delete(prior, s.ID)
	}
	d.Removed = len(prior)
	for _, now := range f.Indices {
		for _, old := range bars {
			if old.Code != now.Code {
				continue
			}
			values := func(b marketBar) []any { return []any{b.Open, b.High, b.Low, b.Close, b.PrevClose, b.Turnover} }
			if !reflect.DeepEqual(values(old), values(now)) {
				d.RevisedIndices = append(d.RevisedIndices, now.Ref)
			}
		}
	}
}

func validateMarketDelta(c marketConclusion, f marketFacts) error {
	if f.Delta == nil { // Legacy snapshots retain their original validation.
		return nil
	}
	if c.Decision == "adjust" && !slices.ContainsFunc(c.EvidenceRefs, func(ref string) bool {
		return slices.Contains(f.Delta.Events, ref) || slices.Contains(f.Delta.Overseas, ref) || slices.Contains(f.Delta.Funds, ref)
	}) {
		return errors.New("调整须引用盘后基线以来新增的消息、海外行情或资金事实，昨日行情样本修订不算新事件")
	}
	if len(f.Previous) == 0 {
		return nil
	}
	base := f.Previous[0]
	if !slices.Contains(c.EvidenceRefs, base.Ref) {
		return errors.New("盘前决定须在 evidence_refs 引用正式盘后版本：" + base.Ref)
	}
	if c.Decision == "maintain" {
		probs := forecastProbabilities(base.Indices, c.IndexCode)
		for _, s := range c.Scenarios {
			if p, ok := probs[s.Key]; ok && p != *s.Probability {
				return errors.New("维持须沿用正式盘后版三情景概率，复核路径与失效条件")
			}
		}
	}
	return nil
}

// Each submission is rebuilt from the frozen snapshot, never from a prior prompt.
func marketStageFacts(f marketFacts, kind, index string) marketFacts {
	f.StudyDays = nil   // Only the requested sample enters the conversation.
	f.Hypothesis = nil  // Only a successful validate_hypothesis call exposes these refs.
	f.BoardQuotes = nil // Grant individual board citations only after lookup.
	f.Intraday = slices.Clone(f.Intraday)
	slices.SortStableFunc(f.Intraday, func(a, b marketBar) int {
		if a.Code != b.Code {
			return strings.Compare(a.Code, b.Code)
		}
		return a.At.Compare(b.At)
	})
	if kind == "recap" {
		return f
	}
	f.Previous = slices.Clone(f.Previous)
	for i, p := range f.Previous {
		var rows []marketConclusion
		if json.Unmarshal(p.Indices, &rows) == nil {
			rows = slices.DeleteFunc(rows, func(c marketConclusion) bool { return index != "" && c.IndexCode != index })
			for j := range rows {
				rows[j].FactsRefs, rows[j].EvidenceRefs = nil, nil
				if kind == "intraday" && rows[j].Judgement != nil {
					// Previous arguments may cite stale news. Keep decisions and invalidation, not the old evidence bundle.
					rows[j].Judgement.Drivers = nil
					if index == "" {
						rows[j].Judgement.Levels = nil
					}
				}
				if index == "" {
					rows[j].Scenarios = nil
				}
			}
			f.Previous[i].Indices = json.RawMessage(marketJSONString(rows))
		}
	}
	if index == "" {
		f.History = slices.DeleteFunc(slices.Clone(f.History), func(b marketBar) bool { return !slices.Contains(marketCore, b.Code) })
		f.Intraday = slices.DeleteFunc(f.Intraday, func(b marketBar) bool { return b.Freq != "30m" || !slices.Contains(marketCore, b.Code) })
		if kind == "postclose" {
			// Commentary summarizes today's cross-index structure; per-index 20d/similar_days
			// stats and constituent tables belong to the individual index stages.
			f.PostcloseStats = nil
			f.IndexMembers = nil
		}
	} else {
		if kind != "preopen" {
			f.Rotation = nil
			f.Structure = nil
			f.Funds = nil
		}
		f.History = slices.DeleteFunc(slices.Clone(f.History), func(b marketBar) bool { return b.Code != index })
		f.PostcloseStats = slices.DeleteFunc(slices.Clone(f.PostcloseStats), func(s postcloseStat) bool { return s.Code != index })
		f.Remaining = slices.DeleteFunc(slices.Clone(f.Remaining), func(s remainingStat) bool { return s.Code != index })
		f.IndexMembers = slices.DeleteFunc(slices.Clone(f.IndexMembers), func(g marketIndexMembers) bool { return g.IndexCode != index })
		f.Intraday = slices.DeleteFunc(f.Intraday, func(b marketBar) bool { return b.Code != index })
		f.IntradayIndicators = maps.Clone(f.IntradayIndicators)
		f.DailyIndicators = maps.Clone(f.DailyIndicators)
		maps.DeleteFunc(f.DailyIndicators, func(code string, _ marketDailyIndicators) bool { return code != index })
		for code := range f.IntradayIndicators {
			if code != index {
				delete(f.IntradayIndicators, code)
			}
		}
	}
	return f
}

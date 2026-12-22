package executor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
)

type marketResult struct {
	Commentary *marketCommentary           `json:"commentary,omitempty"`
	Indices    map[string]marketConclusion `json:"indices"`
	Recap      *marketRecap                `json:"recap,omitempty"`
	News       *marketNewsSubmission       `json:"news,omitempty"`
}

type marketCommentary struct {
	Summary      string          `json:"summary"`
	Findings     []marketFinding `json:"findings"`
	Invalidation string          `json:"invalidation"`
	Gaps         []string        `json:"gaps"`
}
type marketFinding struct {
	Title   string   `json:"title"`
	Detail  string   `json:"detail"`
	Counter string   `json:"counter"`
	Refs    []string `json:"evidence_refs"`
}
type closeForecast struct {
	Point *float64 `json:"point_pct"`
	Low   *float64 `json:"low_pct"`
	High  *float64 `json:"high_pct"`
	Up    *float64 `json:"up_probability_pct"`
}

type marketConclusion struct {
	Forecast     *closeForecast   `json:"close_forecast,omitempty"`
	IndexCode    string           `json:"index_code"`
	TrendSummary string           `json:"trend_summary"`
	Judgement    *marketJudgement `json:"judgement,omitempty"`
	Scenarios    []marketScenario `json:"scenarios"`
	FactsRefs    []string         `json:"facts_refs"`
	EvidenceRefs []string         `json:"evidence_refs"`
	Decision     string           `json:"decision,omitempty"`
	Opening      string           `json:"opening_outlook,omitempty"`
	AdjustReason string           `json:"adjust_reason,omitempty"`
}
type marketJudgement struct {
	Outlook string        `json:"outlook"`
	Action  string        `json:"action"`
	Risk    string        `json:"risk"`
	Drivers []string      `json:"drivers"`
	Levels  []marketLevel `json:"levels"`
}
type marketLevel struct {
	Kind  string  `json:"kind"`
	Low   float64 `json:"low"`
	High  float64 `json:"high"`
	Basis string  `json:"basis"`
}
type marketScenario struct {
	Key          string   `json:"key"`
	Label        string   `json:"label"`
	Title        string   `json:"title,omitempty"`
	Probability  *float64 `json:"probability"`
	PathHint     string   `json:"path_hint"`
	Invalidation string   `json:"invalidation"`
	BPoint       struct {
		State   string  `json:"state"`
		Trigger *string `json:"trigger"`
		Missing *string `json:"missing"`
	} `json:"b_point"`
}
type marketRecap struct {
	MemoryReview     []memoryReview          `json:"memory_review,omitempty"`
	Rationale        string                  `json:"rationale"`
	Deviations       []string                `json:"deviations"`
	Gaps             []string                `json:"gaps"`
	Refs             []string                `json:"evidence_refs"`
	MemoryCandidates []marketMemoryCandidate `json:"memory_candidates,omitempty"`
}

type memoryReview struct {
	Ref      string `json:"ref"`
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

func validateMemoryReview(rows []memoryReview, memories []marketMemory) error {
	available := map[string]bool{}
	for _, m := range memories {
		if m.Ref != "" {
			available[m.Ref] = true
		}
	}
	for _, row := range rows {
		if !available[row.Ref] || strings.TrimSpace(row.Reason) == "" {
			return errors.New("经验复核必须引用本次提供的唯一经验版本并说明理由")
		}
		delete(available, row.Ref)
		switch row.Decision {
		case "采用", "不适用", "反例", "待修订":
		default:
			return errors.New("经验复核结论无效")
		}
	}
	return nil
}

// marketMemoryCandidate is one experience proposal the recap hands to the
// human review queue. It never mutates the active library by itself: publish
// writes it to experience_proposal as status='pending'.
type marketMemoryCandidate struct {
	Action         string `json:"action"`
	TargetMemoryID int64  `json:"target_memory_id,omitempty"`
	Domain         string `json:"domain"`
	Title          string `json:"title"`
	Summary        string `json:"summary"`
	Content        string `json:"content"`
	Invalidation   string `json:"invalidation"`
	Rationale      string `json:"rationale"`
	Verdict        string `json:"verdict,omitempty"`
}

func decodeMarketSubmission(raw json.RawMessage, target any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("提交必须为单个 JSON 对象")
	}
	return nil
}

func (c *marketConclusion) validate(kind string, f marketFacts, check func([]string) error) error {
	if !slices.Contains(marketCore, c.IndexCode) || strings.TrimSpace(c.TrendSummary) == "" || len(c.Scenarios) != 3 {
		return errors.New("须提交四个重点指数之一、走势摘要及三种情景")
	}
	if err := check(c.FactsRefs); err != nil {
		return err
	}
	if err := check(c.EvidenceRefs); err != nil {
		return err
	}
	found := false
	for _, fact := range f.Indices {
		if fact.Code == c.IndexCode && slices.Contains(c.FactsRefs, fact.Ref) {
			found = true
		}
	}
	if !found {
		return errors.New("须引用本指数冻结行情")
	}
	keys := map[string]string{"bull": "偏强", "base": "基准", "bear": "偏弱"}
	sum := 0.0
	for i := range c.Scenarios {
		s := &c.Scenarios[i]
		label, ok := keys[s.Key]
		if !ok || s.Probability == nil || *s.Probability < 0 || *s.Probability > 100 || strings.TrimSpace(s.PathHint) == "" || strings.TrimSpace(s.Invalidation) == "" {
			return errors.New("情景重复或缺有效概率、路径、失效条件")
		}
		delete(keys, s.Key)
		sum += *s.Probability
		s.Label = label
		s.Title = strings.TrimSpace(s.Title)
		if s.Title == label || len([]rune(s.Title)) > 32 {
			s.Title = ""
		}
		switch s.BPoint.State {
		case "有条件":
			if !marketHasText(s.BPoint.Trigger) {
				return errors.New("有条件的 B 点缺触发依据")
			}
		case "暂无", "待核":
			if !marketHasText(s.BPoint.Missing) && !marketHasText(s.BPoint.Trigger) {
				return errors.New("暂无或待核的 B 点须注明原因")
			}
		default:
			return errors.New("B 点状态须为有条件、暂无或待核")
		}
	}
	if math.Abs(sum-100) > 1e-6 {
		return fmt.Errorf("三种情景概率须合计 100，得到 %g", sum)
	}
	if kind == "preopen" {
		if c.Decision != "maintain" && c.Decision != "adjust" {
			return errors.New("盘前须说明维持或调整")
		}
		for _, text := range []string{c.Opening, c.AdjustReason} {
			switch strings.ToLower(strings.TrimSpace(text)) {
			case "", "placeholder", "null", "n/a", "...", "待填", "占位", "同上":
				return errors.New("opening_outlook 须写本指数开盘倾向及主因，adjust_reason 须写维持或调整的具体依据，不能用占位词")
			}
		}
		if f.Delta == nil && c.Decision == "adjust" && !slices.ContainsFunc(f.Messages, func(message marketMessage) bool { return slices.Contains(c.EvidenceRefs, message.Ref) }) {
			return errors.New("调整须引用本次冻结的已核盘前消息")
		}
		if err := validateMarketDelta(*c, f); err != nil {
			return err
		}
	} else if c.Decision != "" || c.AdjustReason != "" || c.Opening != "" {
		return errors.New("仅盘前可提交调整决定")
	}
	c.cleanJudgement(f)
	return nil
}

// Optional display fields must never force a retry of a valid scenario. Match
// both ends of each range to this index's cited, frozen bars at display precision.
func (c *marketConclusion) cleanJudgement(f marketFacts) {
	j := c.Judgement
	if j == nil {
		return
	}
	j.Outlook, j.Action, j.Risk = strings.TrimSpace(j.Outlook), strings.TrimSpace(j.Action), strings.TrimSpace(j.Risk)
	drivers := []string{}
	for _, d := range j.Drivers {
		if d = strings.TrimSpace(d); d != "" && !slices.Contains(drivers, d) {
			drivers = append(drivers, d)
		}
	}
	j.Drivers = drivers
	prices := map[float64]bool{}
	for _, bars := range [][]marketBar{f.Indices, f.History, f.Intraday} {
		for _, b := range bars {
			if b.Code != c.IndexCode || b.Ref == "" || !slices.Contains(c.FactsRefs, b.Ref) || (!f.Cutoff.IsZero() && (b.At.After(f.Cutoff) || b.AvailableAt != nil && b.AvailableAt.After(f.Cutoff))) {
				continue
			}
			for _, v := range []*float64{b.Open, b.High, b.Low, &b.Close, b.PrevClose} {
				if v != nil && *v > 0 && !math.IsInf(*v, 0) {
					prices[math.Round(*v*100)/100] = true
				}
			}
		}
	}
	levels := []marketLevel{}
	seen := map[marketLevel]bool{}
	for _, l := range j.Levels {
		l.Kind, l.Basis = strings.TrimSpace(l.Kind), strings.TrimSpace(l.Basis)
		if !slices.Contains(marketLevelKinds, l.Kind) || l.Basis == "" || l.Low <= 0 || l.High < l.Low || !prices[l.Low] || !prices[l.High] {
			continue
		}
		key := l
		key.Basis = ""
		if !seen[key] {
			levels = append(levels, l)
			seen[key] = true
		}
	}
	j.Levels = levels
	if j.Outlook == "" && j.Action == "" && j.Risk == "" && len(j.Drivers) == 0 && len(j.Levels) == 0 {
		c.Judgement = nil
	}
}

var marketLevelKinds = []string{"支撑", "压力", "确认", "失效"}

func marketHasText(s *string) bool           { return s != nil && strings.TrimSpace(*s) != "" }
func marketJSONType(t string) map[string]any { return map[string]any{"type": t} }
func marketArray(items any) map[string]any   { return map[string]any{"type": "array", "items": items} }
func marketObject(properties map[string]any, required ...string) map[string]any {
	return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
}
func marketEnum(values ...string) map[string]any {
	return map[string]any{"type": "string", "enum": values}
}

func commentarySpec() map[string]any {
	s := marketJSONType("string")
	ss := marketArray(s)
	finding := marketObject(map[string]any{"title": s, "detail": s, "counter": s, "evidence_refs": ss}, "title", "detail", "evidence_refs")
	return marketObject(map[string]any{"summary": s, "invalidation": s, "gaps": ss, "findings": marketArray(finding)}, "summary", "invalidation", "findings")
}
func conclusionSpec(kind string) map[string]any {
	s := marketJSONType("string")
	ss := marketArray(s)
	b := marketObject(map[string]any{"state": marketEnum("有条件", "暂无", "待核"), "trigger": s, "missing": s}, "state")
	scenario := marketObject(map[string]any{"key": marketEnum("base", "bull", "bear"), "title": s, "probability": marketJSONType("number"), "path_hint": s, "invalidation": s, "b_point": b}, "key", "probability", "path_hint", "invalidation", "b_point")
	level := marketObject(map[string]any{"kind": marketEnum(marketLevelKinds...), "low": marketJSONType("number"), "high": marketJSONType("number"), "basis": s}, "kind", "low", "high", "basis")
	judgement := marketObject(map[string]any{"outlook": s, "action": s, "risk": s, "drivers": ss, "levels": marketArray(level)}, "outlook", "action", "risk", "drivers", "levels")
	fields := map[string]any{"index_code": marketEnum(marketCore...), "trend_summary": s, "judgement": judgement, "facts_refs": ss, "evidence_refs": ss, "scenarios": marketArray(scenario)}
	required := []string{"index_code", "trend_summary", "facts_refs", "scenarios"}
	num := marketJSONType("number")
	fields["close_forecast"] = marketObject(map[string]any{"point_pct": num, "low_pct": num, "high_pct": num, "up_probability_pct": num}, "point_pct", "low_pct", "high_pct", "up_probability_pct")
	if kind == "preopen" {
		fields["decision"] = marketEnum("adjust", "maintain")
		fields["adjust_reason"] = s
		fields["opening_outlook"] = s
		required = append(required, "decision", "opening_outlook", "adjust_reason", "evidence_refs")
	}
	return marketObject(fields, required...)
}
func recapSpec() map[string]any {
	s := marketJSONType("string")
	ss := marketArray(s)
	fields := map[string]any{"rationale": s, "deviations": ss, "gaps": ss, "evidence_refs": ss, "memory_candidates": marketArray(marketMemoryCandidateSpec(s, ss))}
	fields["memory_review"] = marketArray(marketObject(map[string]any{"ref": s, "decision": marketEnum("采用", "不适用", "反例", "待修订"), "reason": s}, "ref", "decision", "reason"))
	return marketObject(fields, "rationale", "deviations", "evidence_refs")
}

// marketMemoryCandidateSpec declares one optional recap memory candidate:
// create/merge/conflict carry the rule text, verify carries the verdict.
func marketMemoryCandidateSpec(s, ss map[string]any) map[string]any {
	return marketObject(map[string]any{
		"action":           marketEnum("create", "merge", "conflict", "verify"),
		"target_memory_id": marketJSONType("integer"),
		"title":            s,
		"summary":          s,
		"content":          s,
		"invalidation":     s,
		"rationale":        s,
		"verdict":          marketEnum("confirmed", "refuted"),
	}, "action", "title", "content", "invalidation", "rationale")
}

// validateMemoryCandidates keeps only the candidates that can enter the human
// review queue; an unusable entry is dropped rather than failing the recap.
func validateMemoryCandidates(list []marketMemoryCandidate) ([]marketMemoryCandidate, error) {
	out := make([]marketMemoryCandidate, 0, len(list))
	for _, c := range list {
		c.Action = strings.TrimSpace(c.Action)
		c.Domain = "general"
		c.Verdict = strings.ToLower(strings.TrimSpace(c.Verdict))
		c.Title, c.Summary = strings.TrimSpace(c.Title), strings.TrimSpace(c.Summary)
		c.Content, c.Invalidation = strings.TrimSpace(c.Content), strings.TrimSpace(c.Invalidation)
		c.Rationale = strings.TrimSpace(c.Rationale)
		if !slices.Contains(marketMemoryActions, c.Action) ||
			c.Title == "" || c.Content == "" || c.Invalidation == "" || c.Rationale == "" {
			continue
		}
		switch c.Action {
		case "merge", "conflict", "verify":
			if c.TargetMemoryID <= 0 {
				continue
			}
		}
		if c.Action == "verify" && !slices.Contains([]string{"confirmed", "refuted"}, c.Verdict) {
			continue
		}
		out = append(out, c)
	}
	if len(out) > 20 {
		out = out[:20]
	}
	return out, nil
}

var (
	marketMemoryActions = []string{"create", "merge", "conflict", "verify"}
	marketMemoryDomains = []string{"market", "sector", "pool", "watch", "general"}
)

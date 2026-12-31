package executor

import (
	"encoding/json"
	"math"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/llm"
)

func marketProjection(f marketFacts) llm.RegisteredTool {
	t := marketResearchTool(f, "query_market", "history 比较此前最多五个日线样本首尾；intervals 比较当日已完成半小时与上一交易日同期成交额。两者可选指数 code。breadth 和 rotation 分别查市场广度和板块轮动摘要。board 必填 code（板块完整代码或中文关键词），查本次冻结行业和概念涨跌、组内排名及成交额（元），最多12条。", []string{"history", "intervals", "breadth", "rotation", "board"}, func(kind, code string) researchAnswer {
		return projectMarket(f, kind, code)
	})
	t.NativeSource = true
	return t
}

func projectMarket(f marketFacts, kind, code string) researchAnswer {
	a := researchAnswer{Refs: []string{}}
	rows := []map[string]any{}
	switch kind {
	case "breadth":
		if ref, _ := f.Breadth["ref"].(string); ref != "" {
			rows = append(rows, f.Breadth)
			a.Refs = append(a.Refs, ref)
		} else {
			a.Gaps = append(a.Gaps, "缺可引用的市场广度")
		}
	case "board":
		rank := map[string]int{}
		for _, b := range f.BoardQuotes {
			rank[b.Kind]++
			if b.Ref == "" || !(strings.EqualFold(b.Code, code) || strings.Contains(b.Name, code)) {
				continue
			}
			if len(rows) == 12 {
				a.Gaps = append(a.Gaps, "匹配超过12条，请改用更精确的名称或板块代码")
				break
			}
			rows = append(rows, map[string]any{"code": b.Code, "name": b.Name, "kind": b.Kind, "rank": rank[b.Kind], "close": b.Close, "return_pct": b.Change, "turnover": b.Turnover, "ref": b.Ref})
			a.Refs = append(a.Refs, b.Ref)
		}
		if len(rows) == 0 {
			a.Gaps = append(a.Gaps, "冻结可比板块中未匹配到该名称或代码")
		}
	case "rotation":
		for _, g := range f.Rotation {
			if g.Comparable <= 0 || g.Ref == "" {
				a.Gaps = append(a.Gaps, "缺可比板块："+g.Kind)
				continue
			}
			rows = append(rows, map[string]any{"group": g, "rising_pct": 100 * float64(g.Rising) / float64(g.Comparable)})
			a.Refs = append(a.Refs, g.Ref)
			for _, boards := range [][]marketBoardFact{g.Leaders, g.Laggards} {
				for _, b := range boards {
					if b.Ref != "" && !slices.Contains(a.Refs, b.Ref) {
						a.Refs = append(a.Refs, b.Ref)
					}
				}
			}
		}
		if len(f.Rotation) == 0 {
			a.Gaps = append(a.Gaps, "缺冻结板块轮动")
		}
	default:
		for _, idx := range f.Indices {
			if code != "" && idx.Code != code {
				continue
			}
			if kind == "history" {
				var bars []marketBar
				for _, b := range f.History {
					if b.Code == idx.Code && b.Freq == "day" && b.Ref != "" && b.Date != "" && b.Date < f.TradeDate && !b.At.After(f.AsOf) && validIntervalAmount(&b.Close) {
						bars = append(bars, b)
					}
				}
				slices.SortFunc(bars, func(a, b marketBar) int { return strings.Compare(a.Date, b.Date) })
				bars = bars[max(0, len(bars)-5):]
				if len(bars) < 2 {
					a.Gaps = append(a.Gaps, idx.Code+" 此前日线不足两个样本")
					continue
				}
				first, last := bars[0], bars[len(bars)-1]
				rows = append(rows, map[string]any{"code": idx.Code, "from": first.Date, "to": last.Date, "samples": len(bars), "from_close": first.Close, "to_close": last.Close, "change_pct": 100 * (last.Close/first.Close - 1)})
				for _, b := range bars {
					a.Refs = append(a.Refs, b.Ref)
				}
				continue
			}
			slots := map[string]marketBar{}
			for _, b := range f.Intraday {
				at := b.At.In(marketTZ)
				if b.Code == idx.Code && b.Freq == "30m" && b.Ref != "" && b.Date == f.TradeDate && at.Format(time.DateOnly) == f.TradeDate && !at.After(f.AsOf) && dailySlot(at) != 0 {
					slots[at.Format("15:04")] = b
				}
			}
			var missing []string
			for _, slot := range dailySlots {
				if slot > f.AsOf.In(marketTZ).Format("15:04") {
					break
				}
				b := slots[slot]
				if !validIntervalAmount(b.Turnover) || !validIntervalAmount(b.PriorTurnover) {
					missing = append(missing, slot)
					continue
				}
				rows = append(rows, map[string]any{"code": idx.Code, "end_shanghai": slot, "today_yuan": *b.Turnover, "previous_yuan": *b.PriorTurnover, "change_pct": 100 * (*b.Turnover / *b.PriorTurnover - 1), "ref": b.Ref})
				a.Refs = append(a.Refs, b.Ref)
			}
			if len(missing) > 0 {
				a.Gaps = append(a.Gaps, idx.Code+" 缺可比半小时成交额："+strings.Join(missing, ","))
			}
		}
	}
	if len(rows) == 0 && len(a.Gaps) == 0 {
		a.Gaps = append(a.Gaps, "无已完成的可比样本")
	}
	a.Rows = rows
	return a
}

func projectResearch(f marketFacts, kind, code string) researchAnswer {
	a := researchAnswer{Refs: []string{}}
	rows := []map[string]any{}
	switch kind {
	case "recaps":
		for _, r := range f.Recaps {
			if r.Ref != "" && r.Summary != "" {
				rows = append(rows, map[string]any{"ref": r.Ref, "version_id": r.Version, "summary": r.Summary})
				a.Refs = append(a.Refs, r.Ref)
			}
		}
		if len(rows) == 0 {
			a.Gaps = append(a.Gaps, "无可引用的近期复盘")
		}
	case "memory":
		for _, m := range f.Memory {
			if m.Ref != "" && m.Content != "" {
				rows = append(rows, map[string]any{"ref": m.Ref, "title": m.Title, "content": m.Content, "invalidation": m.Invalidation})
				a.Refs = append(a.Refs, m.Ref)
			}
		}
		if len(rows) == 0 {
			a.Gaps = append(a.Gaps, "无可引用的有效经验")
		}
	case "forecasts":
		for _, bar := range f.Indices {
			idx := bar.Code
			if !slices.Contains(marketCore, idx) || code != "" && code != idx {
				continue
			}
			row := map[string]any{"code": idx}
			versions := map[string]map[string]float64{}
			for _, phase := range []string{"postclose", "preopen"} {
				i := slices.IndexFunc(f.Previous, func(p marketPrior) bool { return p.Kind == phase && p.Ref != "" })
				if i < 0 {
					a.Gaps = append(a.Gaps, idx+" 缺正式预测："+phase)
					continue
				}
				p := f.Previous[i]
				probs, conclusion := forecastRecord(p.Indices, idx)
				if probs == nil {
					a.Gaps = append(a.Gaps, idx+" 情景概率缺失或无效："+phase)
					continue
				}
				versions[phase] = probs
				row[phase] = map[string]any{"ref": p.Ref, "version_id": p.Version, "probability_pct": probs}
				if phase == "preopen" {
					if change := forecastRevision(conclusion); change != nil {
						row["preopen_change"] = change
					}
				}
				if !slices.Contains(a.Refs, p.Ref) {
					a.Refs = append(a.Refs, p.Ref)
				}
			}
			if len(versions) == 2 {
				diff := map[string]float64{}
				for k, v := range versions["preopen"] {
					diff[k] = v - versions["postclose"][k]
				}
				row["preopen_minus_postclose_pp"] = diff
			}
			var live []any
			for _, p := range f.Previous {
				if p.Kind != "intraday" || p.Ref == "" {
					continue
				}
				if probs := forecastProbabilities(p.Indices, idx); probs != nil {
					live = append(live, map[string]any{"ref": p.Ref, "as_of": p.AnalysisAt, "probability_pct": probs})
					if !slices.Contains(a.Refs, p.Ref) {
						a.Refs = append(a.Refs, p.Ref)
					}
				}
			}
			if len(live) > 0 {
				row["intraday"] = live
			}
			if len(versions) > 0 || len(live) > 0 {
				rows = append(rows, row)
			}
		}
		if len(rows) == 0 && len(a.Gaps) == 0 {
			a.Gaps = append(a.Gaps, "该指数不在正式预测范围")
		}
	}
	a.Rows = rows
	return a
}

// Use only the three scenario keys, never nested evidence from another run.
func forecastProbabilities(raw json.RawMessage, code string) map[string]float64 {
	probs, _ := forecastRecord(raw, code)
	return probs
}

func forecastRecord(raw json.RawMessage, code string) (map[string]float64, marketConclusion) {
	var conclusions []marketConclusion
	if json.Unmarshal(raw, &conclusions) != nil {
		return nil, marketConclusion{}
	}
	for _, c := range conclusions {
		if c.IndexCode != code {
			continue
		}
		probs := map[string]float64{}
		sum := 0.0
		for _, s := range c.Scenarios {
			if !slices.Contains([]string{"bull", "base", "bear"}, s.Key) || s.Probability == nil || *s.Probability < 0 || *s.Probability > 100 {
				return nil, marketConclusion{}
			}
			probs[s.Key] = *s.Probability
			sum += *s.Probability
		}
		if len(c.Scenarios) == 3 && len(probs) == 3 && math.Abs(sum-100) <= 1e-6 {
			return probs, c
		}
	}
	return nil, marketConclusion{}
}

// Only explicitly recorded preopen revisions, no inference from changes in probability.
func forecastRevision(c marketConclusion) map[string]string {
	change := map[string]string{}
	switch strings.TrimSpace(c.Decision) {
	case "maintain":
		change["decision"] = "maintain"
	case "adjust":
		change["decision"] = "adjust"
	}
	if s := []rune(strings.Join(strings.Fields(c.AdjustReason), " ")); len(s) > 240 {
		change["adjust_reason"] = string(s[:239]) + "…"
	} else if len(s) > 0 {
		change["adjust_reason"] = string(s)
	}
	if len(change) > 0 {
		return change
	}
	return nil
}

package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/storage"
)

// 周期研究 → 价值研究（workbench_value_research）上下游协同。
// 口径见 specs/周期研究升级/评审说明.md 第 6 节：
//   - 线索注入：仅对「A股-价值派」与「价值一-便宜与预期派」在 20 家发现名额中最多预留 4 槽；
//     不对「价值二-企业质量派」强塞强周期股；
//   - 只读背景：短名单标的属于启用周期时，按 cutoff 提供截止前最新的硬算面板与周期档案摘要；
//   - 回退开关：设置 HISTOCK_DISABLE_CYCLICAL_HANDOFF=1 即刻退回纯 881 轮换。

const maxCyclicalValueSlots = 4

type cyclicalValueCue struct {
	Code      string
	TopicCode string
	TopicName string
	Reason    string
	Priority  int // 数值越小优先级越高（1=周期档案明确推荐，2=高优先级硬算异动）
}

// cyclicalValueCues 读取截止时间前最新的周期高优先级线索，供 valueDiscovery 预留槽位。
func cyclicalValueCues(ctx context.Context, store *storage.Store, day, preset, cutoffRFC3339 string) []cyclicalValueCue {
	if os.Getenv("HISTOCK_DISABLE_CYCLICAL_HANDOFF") == "1" {
		return nil
	}
	if preset != "A股-价值派" && preset != "价值一-便宜与预期派" {
		return nil
	}
	if store == nil || store.OLTP == nil || store.OLTP.Reader == nil {
		return nil
	}

	cues := []cyclicalValueCue{}
	seen := map[string]bool{}

	// 1. 来自最新周期档案中处于 bottoming/recovery 且明确推荐推送价值研究的重点标的。
	rows, err := store.OLTP.Reader.QueryContext(ctx, `
		SELECT r.topic_code, t.name, r.trade_date, r.cycle_stage, COALESCE(r.value_handoff_json, '{}')
		  FROM cyclical_cycle_report r
		  JOIN research_topic t ON t.code = r.topic_code AND t.enabled = 1
		 WHERE r.trade_date <= ?
		   AND julianday(r.created_at) <= julianday(?)
		   AND r.id = (
		     SELECT r2.id FROM cyclical_cycle_report r2
		      WHERE r2.topic_code = r.topic_code AND r2.trade_date <= ?
		        AND julianday(r2.created_at) <= julianday(?)
		      ORDER BY r2.trade_date DESC, r2.revision_no DESC, r2.id DESC LIMIT 1
		   )
		 ORDER BY r.trade_date DESC, t.sort_order ASC
	`, day, cutoffRFC3339, day, cutoffRFC3339)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var topicCode, topicName, tradeDate, stage, handoffRaw string
			if err := rows.Scan(&topicCode, &topicName, &tradeDate, &stage, &handoffRaw); err != nil {
				continue
			}
			if stage != "bottoming" && stage != "recovery" {
				continue
			}
			var handoff CyclicalValueHandoff
			if json.Unmarshal([]byte(handoffRaw), &handoff) != nil || !handoff.Recommended {
				continue
			}
			stageLabel := "左侧筑底"
			if stage == "recovery" {
				stageLabel = "右侧复苏"
			}
			for _, code := range handoff.PriorityCodes {
				c := strings.ToUpper(strings.TrimSpace(code))
				if c == "" || seen[c] {
					continue
				}
				seen[c] = true
				reason := fmt.Sprintf("周期线索：%s（%s，%s 档案推荐）", topicName, stageLabel, tradeDate)
				if strings.TrimSpace(handoff.Reason) != "" {
					reason += " — " + strings.TrimSpace(handoff.Reason)
				}
				cues = append(cues, cyclicalValueCue{
					Code: c, TopicCode: topicCode, TopicName: topicName, Reason: reason, Priority: 1,
				})
			}
		}
	}

	// 2. 来自最新零 Token 硬算面板中触发 high 异动信号（如期限结构翻向、剪刀差极值、底部抗跌背离）的周期龙头。
	mRows, err := store.OLTP.Reader.QueryContext(ctx, `
		SELECT m.topic_code, t.name, m.trade_date, COALESCE(m.signals_json, '[]')
		  FROM cyclical_daily_metrics m
		  JOIN research_topic t ON t.code = m.topic_code AND t.enabled = 1
		 WHERE m.trade_date <= ?
		   AND julianday(m.computed_at) <= julianday(?)
		   AND m.trade_date = (
		     SELECT MAX(m2.trade_date) FROM cyclical_daily_metrics m2
		      WHERE m2.topic_code = m.topic_code AND m2.trade_date <= ?
		        AND julianday(m2.computed_at) <= julianday(?)
		   )
		 ORDER BY m.trade_date DESC, t.sort_order ASC
	`, day, cutoffRFC3339, day, cutoffRFC3339)
	if err == nil {
		defer mRows.Close()
		for mRows.Next() {
			var topicCode, topicName, tradeDate, sigRaw string
			if err := mRows.Scan(&topicCode, &topicName, &tradeDate, &sigRaw); err != nil {
				continue
			}
			var sigs []indicators.CyclicalSignal
			if json.Unmarshal([]byte(sigRaw), &sigs) != nil {
				continue
			}
			var highLabels []string
			for _, s := range sigs {
				if s.Severity == "high" {
					highLabels = append(highLabels, s.Label)
				}
			}
			if len(highLabels) == 0 {
				continue
			}
			syms, err := loadCyclicalSymbols(ctx, store, topicCode)
			if err != nil {
				continue
			}
			// 每个触发异动的周期最多推前 2 只代表性可交易龙头，避免单一周期占满 4 个槽位。
			picked := 0
			for _, sym := range syms {
				if !sym.Tradable {
					continue
				}
				c := strings.ToUpper(strings.TrimSpace(sym.Code))
				if seen[c] {
					continue
				}
				seen[c] = true
				cues = append(cues, cyclicalValueCue{
					Code: c, TopicCode: topicCode, TopicName: topicName,
					Reason:   fmt.Sprintf("周期线索：%s（%s 异动：%s）", topicName, tradeDate, strings.Join(highLabels, " / ")),
					Priority: 2,
				})
				picked++
				if picked >= 2 {
					break
				}
			}
		}
	}
	return cues
}

// cyclicalContextForValueCodes 为价值研究短名单内属于周期行业的公司生成只读周期背景（严格受 cutoff 限制）。
func cyclicalContextForValueCodes(ctx context.Context, store *storage.Store, codes []string, day string, cutoff time.Time) string {
	if os.Getenv("HISTOCK_DISABLE_CYCLICAL_HANDOFF") == "1" || len(codes) == 0 || store == nil || store.OLTP == nil {
		return ""
	}
	cutoffStr := cutoff.UTC().Format(time.RFC3339Nano)
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(codes)), ",")
	args := make([]any, 0, len(codes))
	for _, c := range codes {
		args = append(args, c)
	}
	rows, err := store.OLTP.Reader.QueryContext(ctx, fmt.Sprintf(`
		SELECT DISTINCT t.code, t.name, t.driver_mode, s.symbol_code, s.chain_role
		  FROM research_topic_symbol s
		  JOIN research_topic t ON t.code = s.topic_code AND t.enabled = 1
		 WHERE s.symbol_code IN (%s)
		 ORDER BY t.sort_order, s.symbol_code
	`, placeholders), args...)
	if err != nil {
		return ""
	}
	defer rows.Close()

	type match struct {
		topicCode, topicName, driverMode string
		symbols                          []string
	}
	byTopic := map[string]*match{}
	order := []string{}
	for rows.Next() {
		var tc, tn, dm, sc, role string
		if err := rows.Scan(&tc, &tn, &dm, &sc, &role); err != nil {
			continue
		}
		if _, ok := byTopic[tc]; !ok {
			byTopic[tc] = &match{topicCode: tc, topicName: tn, driverMode: dm}
			order = append(order, tc)
		}
		entry := fmt.Sprintf("%s(%s)", sc, role)
		if !slices.Contains(byTopic[tc].symbols, entry) {
			byTopic[tc].symbols = append(byTopic[tc].symbols, entry)
		}
	}
	if len(order) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("## 行业周期只读背景（截止时间前已冻结，供产业链传导参考，不替代财报与公告核验）\n")
	added := 0
	for _, tc := range order {
		m := byTopic[tc]
		var lineParts []string

		// 最新硬算面板
		var mDate, commCode, termStruct, spreadLabel, spreadTrend, divState string
		var commClose, commRet20, pctRank, rollYield, spreadVal sql.NullFloat64
		if err := store.OLTP.Reader.QueryRowContext(ctx, `
			SELECT trade_date, COALESCE(commodity_code,''), commodity_close, commodity_ret_20d,
			       commodity_pct_rank, COALESCE(term_structure,'unknown'), roll_yield_annual,
			       COALESCE(spread_label,''), spread_value, COALESCE(spread_trend,''), COALESCE(divergence_state,'unknown')
			  FROM cyclical_daily_metrics
			 WHERE topic_code = ? AND trade_date <= ? AND julianday(computed_at) <= julianday(?)
			 ORDER BY trade_date DESC LIMIT 1
		`, tc, day, cutoffStr).Scan(&mDate, &commCode, &commClose, &commRet20, &pctRank, &termStruct, &rollYield, &spreadLabel, &spreadVal, &spreadTrend, &divState); err == nil {
			seg := fmt.Sprintf("硬算面板(%s)", mDate)
			if commCode != "" && commClose.Valid {
				seg += fmt.Sprintf("：%s 收 %.2f", commCode, commClose.Float64)
				if commRet20.Valid {
					seg += fmt.Sprintf("(20日%+.1f%%)", commRet20.Float64)
				}
				if pctRank.Valid {
					seg += fmt.Sprintf("/分位%.0f%%", pctRank.Float64)
				}
			}
			if termStruct != "" && termStruct != "unknown" {
				seg += fmt.Sprintf("，期限结构 %s", termStruct)
				if rollYield.Valid {
					seg += fmt.Sprintf("(年化%+.1f%%)", rollYield.Float64)
				}
			}
			if spreadLabel != "" && spreadVal.Valid {
				seg += fmt.Sprintf("，%s=%.1f(%s)", spreadLabel, spreadVal.Float64, spreadTrend)
			}
			if divState != "" && divState != "unknown" && divState != "aligned" {
				seg += fmt.Sprintf("，股商状态 %s", divState)
			}
			lineParts = append(lineParts, seg)
		}

		// 最新周期档案摘要
		var rDate, stage, profitMD, hyp string
		if err := store.OLTP.Reader.QueryRowContext(ctx, `
			SELECT trade_date, cycle_stage, profit_transmission_md, core_hypothesis
			  FROM cyclical_cycle_report
			 WHERE topic_code = ? AND trade_date <= ? AND julianday(created_at) <= julianday(?)
			 ORDER BY trade_date DESC, revision_no DESC LIMIT 1
		`, tc, day, cutoffStr).Scan(&rDate, &stage, &profitMD, &hyp); err == nil {
			lineParts = append(lineParts, fmt.Sprintf("周期档案(%s)：象限 %s；传导：%s；核心假设：%s",
				rDate, stage, truncateRunes(profitMD, 120), truncateRunes(hyp, 100)))
		}

		if len(lineParts) > 0 {
			fmt.Fprintf(&b, "- %s（关联短名单：%s）：%s\n", m.topicName, strings.Join(m.symbols, "、"), strings.Join(lineParts, "｜"))
			added++
		}
	}
	if added == 0 {
		return ""
	}
	return b.String()
}

func truncateRunes(s string, max int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

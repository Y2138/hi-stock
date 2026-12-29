package executor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

type discoveryCompany struct {
	code, name, industry, industryName string
	period, valuation, disclosure      string
}

// Current catalog rows are not a historical universe. Replay reads the run snapshot instead.
func valueDiscovery(ctx context.Context, store *storage.Store, day string, preset string) (map[string]any, error) {
	cutoff := time.Now().UTC()
	if day != cutoff.In(marketTZ).Format(time.DateOnly) {
		return nil, errors.New("仅可发现上海当日公司，历史研究请回读冻结名单")
	}
	stamp := cutoff.Format(time.RFC3339Nano)
	rows, err := store.OLTP.Reader.QueryContext(ctx, `WITH notices AS (
 SELECT code,max(disclosure_day) day FROM company_disclosure WHERE disclosure_day<=? AND julianday(fetched_at)<=julianday(?) GROUP BY code)
 SELECT i.id,i.code,coalesce(i.name,''),i.kind,coalesce(n.day,'') FROM market_instrument i
 LEFT JOIN market_board b ON b.instrument_id=i.id LEFT JOIN notices n ON n.code=i.code
 WHERE (i.created_at IS NULL OR julianday(i.created_at)<=julianday(?)) AND (i.updated_at IS NULL OR julianday(i.updated_at)<=julianday(?)) AND
 ((i.kind='stock' AND i.lifecycle_status='active' AND coalesce(nullif(i.source_asset_type,''),'a-share')='a-share') OR
 (i.kind IN ('board','industry') AND b.active=1 AND b.board_type='industry' AND b.source='hithink' AND i.code GLOB '881[0-9][0-9][0-9].TI'
 AND (b.created_at IS NULL OR julianday(b.created_at)<=julianday(?)) AND (b.updated_at IS NULL OR julianday(b.updated_at)<=julianday(?)))) ORDER BY i.code`, day, stamp, stamp, stamp, stamp, stamp)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	catalog := map[int64]*discoveryCompany{}
	boards := map[int64]*discoveryCompany{}
	boardIDs := []int64{}
	for rows.Next() {
		var id int64
		var kind string
		var c discoveryCompany
		if err := rows.Scan(&id, &c.code, &c.name, &kind, &c.disclosure); err != nil {
			return nil, err
		}
		if kind != "stock" {
			boards[id] = &c
			boardIDs = append(boardIDs, id)
		} else if manualShareCode.MatchString(c.code) && !strings.HasPrefix(c.code, "900") && !strings.HasPrefix(c.code, "200") {
			catalog[id] = &c
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Match the financial panel's latest revision per period before checking its disclosure date.
	facts, err := store.OLAP.DB.QueryContext(ctx, `WITH reports AS (
 SELECT instrument_id,report_period,as_of_date,try_cast(raw_summary AS JSON) raw,
 coalesce(revenue,net_profit,operating_cashflow,roe,gross_margin,debt_ratio) metric
 FROM fundamental_snapshot WHERE source='hithink' AND as_of_date<=?::DATE AND report_period<=as_of_date
 AND created_at BETWEEN (as_of_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai') AND ?
 AND strftime(report_period,'%m-%d') IN ('03-31','06-30','09-30','12-31')
 QUALIFY row_number() OVER(PARTITION BY instrument_id,report_period ORDER BY as_of_date DESC,created_at DESC,id DESC)=1),
 fin AS (SELECT instrument_id,max(report_period) period FROM reports WHERE isfinite(metric)
 AND json_extract_string(raw,'disclosure_date_basis')='reported'
 AND (epoch_ms(try_cast(json_extract_string(raw,'report_date_ms') AS BIGINT))+INTERVAL 8 HOUR)::DATE=as_of_date GROUP BY instrument_id),
 val AS (SELECT instrument_id,max(as_of_date) dt FROM valuation_snapshot WHERE as_of_date<=?::DATE
 AND created_at BETWEEN (as_of_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai') AND ? AND nullif(trim(source),'') IS NOT NULL
 AND isfinite(coalesce(pe_ttm,pb,ps_ttm,dividend_yield,market_cap)) GROUP BY instrument_id),
 industry AS (SELECT member_instrument_id,first(board_instrument_id ORDER BY pos) board FROM market_board_membership
 JOIN unnest(?::BIGINT[]) WITH ORDINALITY AS active(board_id,pos) ON board_id=board_instrument_id
 WHERE effective_from<=?::DATE AND (effective_to IS NULL OR effective_to>?::DATE)
 AND created_at<=? GROUP BY member_instrument_id)
 SELECT i.id,i.code,coalesce(industry.board,0),coalesce(fin.period::VARCHAR,''),coalesce(val.dt::VARCHAR,'') FROM market_instrument i
 LEFT JOIN industry ON industry.member_instrument_id=i.id LEFT JOIN fin ON fin.instrument_id=i.id LEFT JOIN val ON val.instrument_id=i.id WHERE i.kind='stock'`, day, cutoff, day, cutoff, boardIDs, day, day, cutoff)
	if err != nil {
		return nil, err
	}
	defer facts.Close()
	for facts.Next() {
		var id, board int64
		var code, period, valuation string
		if err := facts.Scan(&id, &code, &board, &period, &valuation); err != nil {
			return nil, err
		}
		if c := catalog[id]; c != nil && c.code == code {
			c.period, c.valuation = period, valuation
			if b := boards[board]; b != nil {
				c.industry, c.industryName = b.code, b.name
			}
		}
	}
	if err := facts.Err(); err != nil {
		return nil, err
	}
	seen, groups, err := discoveryHistory(ctx, store, day, preset, stamp)
	if err != nil {
		return nil, err
	}
	var financial, valued, disclosed, mapped int
	for _, c := range catalog {
		if c.period != "" {
			financial++
		}
		if c.valuation != "" {
			valued++
		}
		if c.disclosure != "" {
			disclosed++
		}
		if c.industry != "" {
			mapped++
		}
	}
	count := len(catalog)
	companies := make([]map[string]any, 0, 20)
	used := map[string]int{}

	// C4 周期研究 → 价值研究高优先级线索注入（仅限 A 股价值派与便宜与预期派，最多预留 4 槽，不挤占 881 轮换主体）。
	codeToID := make(map[string]int64, len(catalog))
	for id, c := range catalog {
		codeToID[strings.ToUpper(c.code)] = id
	}
	cyclicalAdded := 0
	for _, cue := range cyclicalValueCues(ctx, store, day, preset, stamp) {
		if cyclicalAdded >= maxCyclicalValueSlots || len(companies) >= 20 {
			break
		}
		id, ok := codeToID[strings.ToUpper(cue.Code)]
		if !ok {
			continue
		}
		c, exists := catalog[id]
		if !exists {
			continue
		}
		delete(catalog, id)
		used[c.industry]++
		reasons := []string{cue.Reason}
		if c.industry == "" {
			c.industryName = "未分类"
		}
		if c.period != "" {
			reasons = append(reasons, "有披露日期可核的财报，需逐字段核验")
		} else {
			reasons = append(reasons, "缺可核财报，不代表经营差")
		}
		if c.valuation != "" {
			reasons = append(reasons, "有估值快照，非实时定价")
		}
		if c.disclosure != "" {
			reasons = append(reasons, "有公告索引，正文待核")
		}
		companies = append(companies, map[string]any{
			"code": c.code, "name": c.name, "industry_code": c.industry, "industry_name": c.industryName,
			"financial_period": c.period, "valuation_date": c.valuation, "disclosure_day": c.disclosure, "reasons": reasons,
		})
		cyclicalAdded++
	}
	// Three evidence slots then one gap slot; either side can fill unused slots.
	for len(companies) < 20 && len(catalog) > 0 {
		wantReport := len(companies)%4 != 3
		var best int64
		for id, c := range catalog {
			b := catalog[best]
			if b == nil || cmp.Or(cmp.Compare(c.matchReport(wantReport), b.matchReport(wantReport)),
				cmp.Compare(seen[c.code], seen[b.code]), cmp.Compare(used[c.industry], used[b.industry]),
				cmp.Compare(groups[c.industry], groups[b.industry]), cmp.Compare(b.signal(preset), c.signal(preset)), cmp.Compare(c.code, b.code)) < 0 {
				best = id
			}
		}
		c := catalog[best]
		delete(catalog, best)
		used[c.industry]++
		reasons := []string{"881 行业轮换"}
		if c.industry == "" {
			c.industryName = "未分类"
			reasons[0] = "未分类轮换"
		}
		if c.period != "" {
			reasons = append(reasons, "有披露日期可核的财报，需逐字段核验")
		} else {
			reasons = append(reasons, "缺可核财报，不代表经营差")
		}
		if c.valuation != "" {
			reasons = append(reasons, "有估值快照，非实时定价")
		}
		if c.disclosure != "" {
			reasons = append(reasons, "有公告索引，正文待核")
		}
		companies = append(companies, map[string]any{
			"code": c.code, "name": c.name, "industry_code": c.industry, "industry_name": c.industryName,
			"financial_period": c.period, "valuation_date": c.valuation, "disclosure_day": c.disclosure, "reasons": reasons,
		})
	}
	gaps := []string{}
	if count == 0 {
		gaps = append(gaps, "当前无可用 A 股目录")
	}
	if count > len(companies) {
		gaps = append(gaps, "每派最多展示20家，未展示不代表排除")
	}
	if financial < count {
		gaps = append(gaps, fmt.Sprintf("%d家缺可核财务数据或披露日期", count-financial))
	}
	if mapped < count {
		gaps = append(gaps, fmt.Sprintf("%d家无有效881行业映射，保留未分类", count-mapped))
	}
	coverage := map[string]any{
		"catalog_count": count, "financial_count": financial, "valuation_count": valued, "disclosure_count": disclosed,
		"mapped_count": mapped, "displayed_count": len(companies), "queried_count": 0, "verified_count": 0,
		"truncated": len(companies) < count, "gaps": gaps,
	}
	return map[string]any{"preset": preset, "trade_date": day, "discovered_at": stamp, "coverage": coverage, "companies": companies}, nil
}

func (c discoveryCompany) matchReport(want bool) int {
	if (c.period != "") == want {
		return 0
	}
	return 1
}

func (c discoveryCompany) signal(preset string) string {
	switch preset {
	case "价值一-便宜与预期派":
		return c.valuation
	case "A股-价值派":
		return c.disclosure
	default:
		return c.period
	}
}

func discoveryHistory(ctx context.Context, store *storage.Store, day, preset, stamp string) (map[string]int64, map[string]int64, error) {
	rows, err := store.OLTP.Reader.QueryContext(ctx, `SELECT r.id,r.run_snapshot FROM job_run r JOIN job_definition j ON j.id=r.job_id
 WHERE j.code=? AND r.target_date<=? AND coalesce(r.evidence_replay_only,0)=0 AND nullif(r.run_snapshot,'') IS NOT NULL
 AND julianday(r.created_at)<=julianday(?) ORDER BY r.id`, scheduler.ValueResearchJobCode, day, stamp)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	seen, groups := map[string]int64{}, map[string]int64{}
	for rows.Next() {
		var id int64
		var raw string
		var snapshot struct {
			Discovery map[string]struct {
				Companies []struct {
					Code     string
					Industry string `json:"industry_code"`
				}
			} `json:"value_discovery"`
		}
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, nil, err
		}
		if err := sectorDecode(store, raw, &snapshot); err != nil {
			return nil, nil, err
		}
		for _, c := range snapshot.Discovery[preset].Companies {
			seen[c.Code] = id
			groups[c.Industry] = id
		}
	}
	return seen, groups, rows.Err()
}

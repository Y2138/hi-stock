package workbench

import (
	"context"
	"regexp"
	"strings"
	"time"
)

// The catalogue also carries routine notices under "other". Match specific
// corporate events only, not news, industry peers or a bare mention of 重大.
var valueMajorNotice = regexp.MustCompile(`业绩预告|业绩快报|重大(合同|订单|项目|投资|事项|风险|诉讼|仲裁|违法|资产重组|资产出售|资产购买)|控制权(变更|发生变化|拟发生变更)|立案调查|行政处罚决定|退市风险警示|终止上市|破产重整|停产停业`)

func valueNoticeLabel(kind, title string) string {
	if strings.Contains(title, "摘要") || strings.Contains(title, "说明会") || strings.Contains(title, "预约披露") {
		return ""
	}
	switch kind {
	case "report":
		return "新财报"
	case "correction":
		return "更正公告"
	case "operating":
		return "经营公告"
	case "major":
		return "重大公告"
	case "other":
		if valueMajorNotice.MatchString(title) {
			return "重大公告"
		}
	}
	return ""
}

// Recompute only the current revision, using the caller's SQLite transaction
// during adoption. Different branches on one stock can have different cutoffs.
func (w *Workbench) valueEvents(ctx context.Context, db valueReader, sources []valueSource, now time.Time) error {
	today := beijingDate(now)
	byCode := map[string][]*valueSource{}
	var codes []string
	first := today
	for i := range sources {
		s := &sources[i]
		if !s.Active {
			continue
		}
		if s.ReviewOn != "" {
			if !validDate(s.ReviewOn) {
				s.ReviewGap = "复核日期无效，请先核对研究记录"
			} else if s.ReviewOn <= today {
				s.ReviewReasons = append(s.ReviewReasons, "已到复核日 "+s.ReviewOn)
				s.ReviewRequired = true
			}
		}
		if s.cutoff.IsZero() || s.cutoff.After(now) {
			s.ReviewGap = "研究截止时点缺失或异常，无法核对后续事件"
			continue
		}
		first = min(first, beijingDate(s.cutoff))
		if byCode[s.Code] == nil {
			codes = append(codes, s.Code)
		}
		byCode[s.Code] = append(byCode[s.Code], s)
	}
	if len(codes) == 0 {
		return nil
	}
	check := func(label string, err error) {
		if err != nil {
			for _, group := range byCode {
				for _, s := range group {
					s.ReviewGap += label + "核对失败，请重试。"
				}
			}
		}
	}
	check("公告", valueDisclosureEvents(ctx, db, codes, byCode, first, now))
	check("财务版本", valueFinancialEvents(ctx, w.store.OLAP.DB, codes, byCode, now))
	return ctx.Err()
}

func valueDisclosureEvents(ctx context.Context, db valueReader, codes []string, byCode map[string][]*valueSource, first string, now time.Time) error {
	rows, err := db.QueryContext(ctx, `SELECT code,notice_id,disclosure_day,kind,title,fetched_at FROM company_disclosure
		WHERE code IN (`+placeholderList(len(codes))+`) AND disclosure_day BETWEEN ? AND ?
		ORDER BY disclosure_day DESC,julianday(fetched_at),id`, append(anyArgs(codes), first, beijingDate(now))...)
	if err != nil {
		return err
	}
	defer rows.Close()
	seen := map[[2]string]bool{}
	for rows.Next() {
		var code, id, day, kind, title, stamp string
		if err := rows.Scan(&code, &id, &day, &kind, &title, &stamp); err != nil {
			return err
		}
		key := [2]string{code, id}
		label := valueNoticeLabel(kind, title)
		at, err := time.Parse(time.RFC3339Nano, stamp)
		if seen[key] || label == "" || err != nil || at.After(now) || !validDate(day) || id == "" {
			continue
		}
		seen[key] = true
		for _, s := range byCode[code] {
			// Disclosure has day precision. A later fetch on the same day
			// is new evidence; a backfill of an older day is not a new notice.
			cutoffDay := beijingDate(s.cutoff)
			if day > cutoffDay || day == cutoffDay && at.After(s.cutoff) {
				s.ReviewRequired = true
				s.ReviewReasons = append(s.ReviewReasons, label+" "+day+"："+title)
			}
		}
	}
	return rows.Err()
}

func valueFinancialEvents(ctx context.Context, db valueReader, codes []string, byCode map[string][]*valueSource, now time.Time) error {
	// Match the panel's disclosure verification and the writer's version key.
	// Re-fetching unchanged numbers or backdating a superseded filing isn't a revision.
	rows, err := db.QueryContext(ctx, `WITH history AS (
	 SELECT i.code,report_period,as_of_date,v.created_at,v.id,try_cast(raw_summary AS JSON) raw,
	 (as_of_date,raw_summary,revenue,net_profit,operating_cashflow,roe,gross_margin,debt_ratio) AS facts,
	 coalesce(revenue,net_profit,operating_cashflow,roe,gross_margin,debt_ratio) metric
	 FROM fundamental_snapshot v JOIN market_instrument i ON i.id=v.instrument_id
	 WHERE i.kind='stock' AND i.code IN (SELECT unnest(?::VARCHAR[])) AND v.source='hithink'
	 AND as_of_date<=?::DATE AND report_period<=as_of_date AND strftime(report_period,'%m-%d') IN ('03-31','06-30','09-30','12-31')
	 AND v.created_at BETWEEN (as_of_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai') AND ?
	 QUALIFY as_of_date=max(as_of_date) OVER(PARTITION BY i.code,report_period ORDER BY v.created_at,v.id)),
	 changes AS (SELECT *,lag(facts) OVER(PARTITION BY code,report_period ORDER BY created_at,id) AS prior FROM history)
	 SELECT code,report_period::VARCHAR,created_at,prior IS NOT NULL FROM changes
	 WHERE facts IS DISTINCT FROM prior AND isfinite(metric) AND json_extract_string(raw,'disclosure_date_basis')='reported'
	 AND (epoch_ms(try_cast(json_extract_string(raw,'report_date_ms') AS BIGINT))+INTERVAL 8 HOUR)::DATE=as_of_date
	 QUALIFY row_number() OVER(PARTITION BY code,report_period ORDER BY created_at DESC,id DESC)=1
	 ORDER BY report_period DESC`, codes, beijingDate(now), now)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var code, period string
		var at time.Time
		var revised bool
		if err := rows.Scan(&code, &period, &at, &revised); err != nil {
			return err
		}
		label := "已核财务新增 "
		if revised {
			label = "已核财务修订 "
		}
		for _, s := range byCode[code] {
			if at.After(s.cutoff) {
				s.ReviewRequired = true
				s.ReviewReasons = append(s.ReviewReasons, label+period)
			}
		}
	}
	return rows.Err()
}

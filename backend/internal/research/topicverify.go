package research

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"time"

	"hi-stock/backend/internal/storage"
)

var ErrTopicWindow = errors.New("主题研究日或可见截止无效")

type TopicReview struct {
	TopicCode string            `json:"topic_code"`
	Day       string            `json:"day"`
	AsOf      time.Time         `json:"as_of"`
	Scored    bool              `json:"scored"`
	Items     []TopicComparison `json:"items"`
	Gaps      []string          `json:"gaps"`
}
type TopicComparison struct {
	Code        string         `json:"code"`
	Current     TopicDecision  `json:"current"`
	Previous    *TopicDecision `json:"previous"`
	Changed     *bool          `json:"changed"`
	ScoreDelta  *int           `json:"score_delta"`
	SameVersion *bool          `json:"same_version"`
	Gaps        []string       `json:"gaps"`
}
type TopicDecision struct {
	RunID          int64     `json:"run_id"`
	Day            string    `json:"day"`
	Revision       int       `json:"revision"`
	PublishedAt    time.Time `json:"published_at"`
	CutoffAt       time.Time `json:"cutoff_at"`
	Trigger        string    `json:"trigger_kind"`
	AgentVersionID int64     `json:"agent_version_id"`
	ModelID        int64     `json:"model_id"`
	Verdict        string    `json:"verdict"`
	Score          int       `json:"score"`
	ReportedClose  *float64  `json:"reported_close"`
	VerifiedClose  *float64  `json:"verified_close"`
	PriceStatus    string    `json:"price_status"`
}

// Match the structured receipt to its persisted verdict. Never infer an
// entry, numeric score, price or future horizon from prose or current symbols.
type topicReceipt struct {
	Topic   string   `json:"topic_code"`
	Code    string   `json:"symbol_code"`
	Day     string   `json:"trade_date"`
	Score   int      `json:"recommend_score"`
	Verdict string   `json:"verdict"`
	Close   *float64 `json:"close_price"`
}

// The timestamps of completed runs are authoritative for publication. A
// rerun cannot replace a previous-day version after the next decision's cutoff.
func readTopicDay(ctx context.Context, tx *sql.Tx, topic, day, before string, asOf time.Time) (string, map[string]TopicDecision, []string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT v.trade_date,v.symbol_code,v.run_id,v.revision_no,v.close_price,coalesce(v.recommend_score,0),v.verdict,
 r.trigger_kind,coalesce(r.evidence_cutoff_at,r.evidence_anchor_at,r.analysis_at,r.created_at,''),r.finished_at,
 coalesce(s.agent_version_id,0),coalesce(s.model_id,0),coalesce(s.content,''),coalesce(s.digest,''),coalesce(s.received_at,''),v.created_at
 FROM research_daily_verdict v JOIN research_topic t ON t.code=v.topic_code
 JOIN job_run r ON r.id=v.run_id AND r.target_date=v.trade_date AND r.scope_key=t.job_code
 JOIN job_definition d ON d.id=r.job_id AND d.code=t.job_code
 LEFT JOIN task_submission s ON s.run_id=r.id AND s.task_code=t.job_code AND s.branch_id=t.branch_id AND s.stage='topic_verdict' AND s.schema_version='v1'
 AND CASE WHEN json_valid(s.content) THEN json_extract(s.content,'$.symbol_code') END=v.symbol_code
 WHERE v.topic_code=?1 AND (?2='' OR v.trade_date=?2) AND (?3='' OR v.trade_date<?3)
 AND r.formal=1 AND r.status='success' AND r.attempt_count=1 AND coalesce(r.evidence_replay_only,0)=0 AND r.trigger_kind IN ('cron','manual') AND r.finished_at IS NOT NULL
 ORDER BY v.trade_date DESC,v.symbol_code,v.revision_no DESC,v.id DESC,s.version_no DESC`, topic, day, before)
	if err != nil {
		return "", nil, nil, err
	}
	defer rows.Close()
	found := ""
	out := map[string]TopicDecision{}
	seen := map[string]int{}
	gaps := []string{}
	for rows.Next() {
		var code, cut, finished, raw, hash, received, created string
		var x TopicDecision
		if err := rows.Scan(&x.Day, &code, &x.RunID, &x.Revision, &x.ReportedClose, &x.Score, &x.Verdict, &x.Trigger, &cut, &finished, &x.AgentVersionID, &x.ModelID, &raw, &hash, &received, &created); err != nil {
			return "", nil, nil, err
		}
		if found != "" && x.Day != found {
			break
		}
		x.PublishedAt, _ = time.Parse(time.RFC3339Nano, finished)
		if x.PublishedAt.IsZero() || x.PublishedAt.After(asOf) || marketDay(x.Day).IsZero() {
			continue
		}
		found = x.Day
		if rev, exists := seen[code]; exists {
			if rev == x.Revision {
				if _, ok := out[code]; ok {
					gaps = append(gaps, code+" 同版本回执冲突")
					delete(out, code)
				}
			}
			continue
		}
		seen[code] = x.Revision
		x.CutoffAt, _ = time.Parse(time.RFC3339Nano, cut)
		at, _ := time.Parse(time.RFC3339Nano, received)
		persisted, err := time.Parse("2006-01-02 15:04:05", created)
		if err != nil {
			persisted, _ = time.Parse(time.RFC3339Nano, created)
		}
		var rec topicReceipt
		timely := !x.CutoffAt.Before(marketDay(x.Day).Add(15*time.Hour)) && x.CutoffAt.In(barZone).Format(time.DateOnly) == x.Day &&
			!at.Before(x.CutoffAt) && !at.After(x.PublishedAt) && !persisted.Before(at.Truncate(time.Second)) && !persisted.After(x.PublishedAt)
		valid := x.Revision > 0 && x.AgentVersionID > 0 && x.ModelID > 0 && barCode.MatchString(code) &&
			x.Score >= 1 && x.Score <= 100 && slices.Contains([]string{"watch", "avoid", "small_try", "worth_entry"}, x.Verdict)
		if !timely || !valid || digest([]byte(raw)) != hash || json.Unmarshal([]byte(raw), &rec) != nil ||
			rec.Code != code || rec.Topic != topic || rec.Day != x.Day || rec.Score != x.Score || rec.Verdict != x.Verdict || !sameTopicPrice(rec.Close, x.ReportedClose) {
			gaps = append(gaps, code+" 缺少可核的同版主题回执或发布时间")
			continue
		}
		x.PriceStatus = "unknown"
		out[code] = x
	}
	if err := rows.Err(); err != nil {
		return "", nil, nil, err
	}
	return found, out, gaps, nil
}
func sameTopicPrice(a, b *float64) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// Compare only to the retained forward daily bar available at the original
// cutoff. No raw-price fallback, imputation, return calculation or scoring.
func checkTopicPrice(ctx context.Context, tx *sql.Tx, code string, x *TopicDecision) error {
	rows, err := tx.QueryContext(ctx, projectBarSQL, "stock", x.CutoffAt, false, []string{code}, []string{x.Day}, "day", "hithink", "forward")
	if err != nil {
		return err
	}
	defer rows.Close()
	var price float64
	count := 0
	for rows.Next() {
		var skip any
		if err := rows.Scan(&skip, &skip, &skip, &skip, &skip, &skip, &price, &skip, &skip, &skip, &skip, &skip, &skip); err != nil {
			return err
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count == 1 {
		x.VerifiedClose = &price
		if x.ReportedClose != nil && *x.ReportedClose > 0 {
			x.PriceStatus = "mismatch"
			if math.Abs(price-*x.ReportedClose) < 1e-8 {
				x.PriceStatus = "matched"
			}
		}
	}
	return nil
}

func VerifyTopic(ctx context.Context, store *storage.Store, topic, day string, asOf time.Time) (TopicReview, error) {
	r := TopicReview{TopicCode: topic, AsOf: asOf.UTC(), Items: []TopicComparison{}, Gaps: []string{}}
	if store == nil || asOf.IsZero() || asOf.After(time.Now()) || day != "" && (marketDay(day).IsZero() || day > asOf.In(barZone).Format(time.DateOnly)) {
		return r, ErrTopicWindow
	}
	tx, err := store.OLTP.Reader.BeginTx(ctx, nil)
	if err != nil {
		return r, err
	}
	defer tx.Rollback()
	found, now, gaps, err := readTopicDay(ctx, tx, topic, day, "", asOf)
	if err != nil {
		return r, err
	}
	if found == "" {
		return r, sql.ErrNoRows
	}
	r.Day = found
	r.Gaps = gaps
	var codes []string
	for code := range now {
		codes = append(codes, code)
	}
	slices.Sort(codes)
	// A branch may cover multiple stocks at the same original cutoff.
	previousByCut := map[time.Time]map[string]TopicDecision{}
	issuesByCut := map[time.Time][]string{}
	for _, code := range codes {
		current := now[code]
		item := TopicComparison{Code: code, Current: current, Gaps: []string{}}
		cut := current.CutoffAt.UTC()
		if _, seen := previousByCut[cut]; !seen {
			_, previousByCut[cut], issuesByCut[cut], err = readTopicDay(ctx, tx, topic, "", found, cut)
			if err != nil {
				return r, err
			}
		}
		if previous, ok := previousByCut[cut][code]; ok {
			item.Previous = &previous
			item.ScoreDelta = new(current.Score - previous.Score)
			item.Changed = new(previous.Verdict != current.Verdict)
			item.SameVersion = new(previous.AgentVersionID == current.AgentVersionID && previous.ModelID == current.ModelID)
			if !*item.SameVersion {
				item.Gaps = append(item.Gaps, "角色或模型版本发生变化，不据此推断策略效果")
			}
		} else {
			item.Gaps = append(item.Gaps, "没有上一研究日可见的同标的结论")
			item.Gaps = append(item.Gaps, issuesByCut[cut]...)
		}
		r.Items = append(r.Items, item)
	}
	if len(r.Items) == 0 {
		return r, nil
	}
	bars, err := store.OLAP.DB.BeginTx(ctx, nil)
	if err != nil {
		return r, err
	}
	defer bars.Rollback()
	for i := range r.Items {
		item := &r.Items[i]
		for _, x := range []*TopicDecision{&item.Current, item.Previous} {
			if x == nil {
				continue
			}
			if err := checkTopicPrice(ctx, bars, item.Code, x); err != nil {
				return r, err
			}
			switch x.PriceStatus {
			case "unknown":
				item.Gaps = append(item.Gaps, x.Day+" 原时点可比收盘或报告价格缺失")
			case "mismatch":
				item.Gaps = append(item.Gaps, x.Day+" 报告价格与可核日线不一致")
			}
		}
	}
	return r, nil
}

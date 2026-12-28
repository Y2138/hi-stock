package research

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
)

const DisclosureEvaluatorVersion = "disclosure.report.v1"

// This checks a filing event, not the content, financial readiness or truth of
// a report. A CNINFO directory only timestamps the day, not the release hour.
type DisclosureClaim struct {
	Code         string    `json:"code"`
	ReportPeriod string    `json:"report_period"`
	ForDate      string    `json:"for_date"`
	PublishedAt  time.Time `json:"published_at"`
}

var disclosureStock = regexp.MustCompile(`^((600|601|603|605|688)\d{3}\.SH|(000|001|002|003|300|301|302)\d{3}\.SZ|(920\d{3}|[48]\d{5})\.BJ)$`)
var disclosureID = regexp.MustCompile(`^[0-9]+$`)

func (c DisclosureClaim) Validate() error {
	_, err := time.Parse(time.DateOnly, c.ReportPeriod)
	_, err2 := time.Parse(time.DateOnly, c.ForDate)
	if err != nil || err2 != nil || !disclosureStock.MatchString(c.Code) || !slices.Contains([]string{"03-31", "06-30", "09-30", "12-31"}, c.ReportPeriod[5:]) || c.PublishedAt.IsZero() || c.ForDate <= c.PublishedAt.In(barZone).Format(time.DateOnly) || c.ForDate <= c.ReportPeriod {
		return errors.New("INVALID_DISCLOSURE_CLAIM")
	}
	return nil
}

type DisclosureEvent struct {
	ID          int64     `json:"disclosure_id"`
	NoticeID    string    `json:"notice_id"`
	Day         string    `json:"disclosure_day"`
	Kind        string    `json:"kind"`
	AvailableAt time.Time `json:"available_at"`
	// An index of a cached text is NOT verification of its blob or contents.
	TextIndexed   bool       `json:"text_indexed"`
	TextIndexedAt *time.Time `json:"text_indexed_at,omitempty"`
}
type DisclosureOutcome struct {
	Status    string            `json:"status"`
	Reason    string            `json:"reason"`
	Version   string            `json:"version"`
	Evaluator string            `json:"evaluator"`
	Events    []DisclosureEvent `json:"events"`
}

// Include all versions of a matching notice to detect conflicting report
// periods. Entries with a future fetched_at never contribute to a verdict.
const disclosureQuery = `SELECT d.id,d.notice_id,d.disclosure_day,d.kind,d.report_period,d.fetched_at,d.title,d.source_url,
 coalesce(f.channel,''),coalesce(f.scope,''),coalesce(f.finished_at,''),
 t.fetched_at,t.page_count,t.text_ref,t.pdf_ref
 FROM company_disclosure d LEFT JOIN market_fetch_run f ON f.id=d.fetch_run_id
 LEFT JOIN disclosure_text t ON t.disclosure_id=d.id
 WHERE d.code=?1 AND d.disclosure_day<?2
 ORDER BY d.disclosure_day,d.notice_id,d.id`

func EvaluateDisclosure(ctx context.Context, db *sql.DB, c DisclosureClaim, asOf time.Time) (DisclosureOutcome, error) {
	if err := c.Validate(); err != nil {
		return DisclosureOutcome{}, err
	}
	if db == nil || asOf.Before(c.PublishedAt) {
		return DisclosureOutcome{}, errors.New("INVALID_DISCLOSURE_CUTOFF")
	}
	c.PublishedAt = c.PublishedAt.UTC()
	today := asOf.In(barZone).Format(time.DateOnly)
	rows, err := db.QueryContext(ctx, disclosureQuery, c.Code, today)
	if err != nil {
		return DisclosureOutcome{}, err
	}
	defer rows.Close()
	o := DisclosureOutcome{Evaluator: DisclosureEvaluatorVersion, Events: []DisclosureEvent{}}
	var reportDay string
	var invalid, conflict bool
	var versions []string
	seen := map[string]bool{}
	other := map[string]bool{}
	for rows.Next() {
		var e DisclosureEvent
		var period, stamp, title, url, channel, scope, finished string
		var textStamp, textRef, pdfRef sql.NullString
		var pages sql.NullInt64
		if err := rows.Scan(&e.ID, &e.NoticeID, &e.Day, &e.Kind, &period, &stamp, &title, &url, &channel, &scope, &finished, &textStamp, &pages, &textRef, &pdfRef); err != nil {
			return DisclosureOutcome{}, err
		}
		day, err := time.ParseInLocation(time.DateOnly, e.Day, barZone)
		if err != nil {
			continue
		}
		fetched, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || !VisibleAt(day, fetched, asOf, asOf, true) {
			continue
		}
		if period != c.ReportPeriod || e.Kind != "report" && e.Kind != "correction" {
			other[e.NoticeID] = true
			if seen[e.NoticeID] {
				conflict = true
			}
			continue
		}
		var receipt struct{ Date, Status string }
		if e.Day <= period || !disclosureID.MatchString(e.NoticeID) || !strings.EqualFold(url, "https://static.cninfo.com.cn/finalpage/"+e.Day+"/"+e.NoticeID+".pdf") ||
			title == "" || strings.Contains(title, "摘要") || !slices.Contains([]string{"cninfo", "cninfo_reports", "cninfo_stock"}, channel) ||
			finished != stamp || json.Unmarshal([]byte(scope), &receipt) != nil || receipt.Status != "success" || receipt.Date != e.Day {
			invalid = true
			continue
		}
		e.AvailableAt = fetched.UTC()
		if indexed, err := time.Parse(time.RFC3339Nano, textStamp.String); err == nil && !indexed.Before(fetched) && !indexed.After(asOf) && pages.Int64 > 0 && textRef.String != "" && pdfRef.String != "" {
			e.TextIndexed = true
			e.TextIndexedAt = new(indexed.UTC())
			versions = append(versions, digest([]byte(textRef.String+"|"+pdfRef.String)))
		}
		if seen[e.NoticeID] || other[e.NoticeID] {
			conflict = true
		}
		seen[e.NoticeID] = true
		if e.Kind == "report" {
			if reportDay != "" {
				conflict = true
			}
			reportDay = e.Day
		}
		o.Events = append(o.Events, e)
		versions = append(versions, digest([]byte(title)))
	}
	if err := rows.Err(); err != nil {
		return DisclosureOutcome{}, err
	}
	start := c.PublishedAt.In(barZone).Format(time.DateOnly)
	o.Status = "unknown"
	switch {
	case conflict:
		o.Reason = "conflicting_directory"
	case invalid:
		o.Reason = "unverified_directory"
	case reportDay != "" && reportDay <= start:
		o.Reason = "not_provably_after_registration"
	case reportDay != "" && reportDay <= c.ForDate:
		o.Status, o.Reason = "supported", "report_listed"
	case today <= c.ForDate:
		o.Status, o.Reason = "pending", "awaiting_deadline"
	case reportDay != "":
		o.Reason = "only_later_report_visible"
	case len(o.Events) > 0:
		o.Reason = "correction_without_original"
	default:
		o.Reason = "no_verified_directory_evidence"
	}
	raw, err := json.Marshal([]any{c, o, versions})
	if err != nil {
		return DisclosureOutcome{}, err
	}
	o.Version = digest(raw)
	return o, nil
}

package market

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"time"

	"hi-stock/backend/internal/httpserver"
)

type newsDateRow struct {
	TargetDate string `json:"target_date"`
	Items      int64  `json:"items"`
	CapturedAt string `json:"captured_at"`
}

type newsItemRow struct {
	ID           string   `json:"id"`
	Title        string   `json:"title"`
	Summary      string   `json:"summary"`
	Category     string   `json:"category"`
	Scope        string   `json:"scope"`
	Direction    string   `json:"direction"`
	ImpactLevel  string   `json:"impact_level"`
	RelationType *string  `json:"relation_type"`
	SourceLevel  string   `json:"source_level"`
	SourceName   string   `json:"source_name"`
	SourceURL    string   `json:"source_url"`
	PublishedAt  *string  `json:"published_at"`
	FetchedAt    string   `json:"fetched_at"`
	Facts        string   `json:"facts"`
	ImpactNote   string   `json:"impact_note"`
	ExpiresAt    *string  `json:"expires_at"`
	Codes        []string `json:"codes"`
}

func (a *API) marketNewsDates(r *http.Request) (any, error) {
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(r.Context(), `
		SELECT snapshot.target_date, count(item.id), max(snapshot.captured_at)
		  FROM market_news_snapshot snapshot
		  LEFT JOIN market_news_item item ON item.snapshot_id = snapshot.id
		 GROUP BY snapshot.target_date ORDER BY snapshot.target_date DESC LIMIT 30`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]newsDateRow, 0)
	for rows.Next() {
		var item newsDateRow
		var captured sql.NullString
		if err := rows.Scan(&item.TargetDate, &item.Items, &captured); err != nil {
			return nil, err
		}
		if iso := asISOTime(captured.String); iso != nil {
			item.CapturedAt = *iso
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (a *API) marketNews(r *http.Request) (any, error) {
	q := queryMap(r)
	dateParam := ""
	datePresent := false
	if _, exists := q["date"]; exists {
		datePresent = true
		dateParam = firstQuery(q, "date")
	}
	exactDate := ""
	if datePresent {
		parsed, err := parseDate(dateParam, "date", true)
		if err != nil {
			return nil, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
		}
		exactDate = parsed
	}
	upperDate := nowShanghaiDate()
	if exactDate != "" {
		upperDate = exactDate
	}
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	row := db.QueryRowContext(r.Context(), `
		SELECT CAST(id AS TEXT), target_date, captured_at, status, market_bias, summary,
		       checked_codes, gaps
		  FROM market_news_snapshot
		 WHERE target_date <= ? AND status IN ('success','partial')
		 ORDER BY target_date DESC, captured_at DESC, id DESC LIMIT 1`, upperDate)
	var snapshotID, targetDate, capturedAt, status, bias string
	var summary, checkedCodes, gaps sql.NullString
	if err := row.Scan(
		&snapshotID, &targetDate, &capturedAt, &status, &bias, &summary, &checkedCodes, &gaps,
	); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	if exactDate != "" && targetDate != exactDate {
		return nil, nil
	}
	summaryText, err := a.resolveText(summary)
	if err != nil {
		return nil, err
	}
	checked, err := a.stringArray(r.Context(), checkedCodes)
	if err != nil {
		return nil, err
	}
	gapValues, err := a.jsonValue(r.Context(), gaps, []any{})
	if err != nil {
		return nil, err
	}
	items, err := a.newsItems(r.Context(), snapshotID)
	if err != nil {
		return nil, err
	}
	capturedISO := ""
	if iso := asISOTime(capturedAt); iso != nil {
		capturedISO = *iso
	}
	capturedTime, parsed := parseStoredTime(capturedAt)
	stale := targetDate != nowShanghaiDate() ||
		!parsed || time.Since(capturedTime) > 4*time.Hour
	return map[string]any{
		"id": snapshotID, "target_date": targetDate, "captured_at": capturedISO,
		"status": status, "market_bias": bias, "summary": summaryText,
		"checked_codes": checked, "gaps": gapValues, "items": items, "stale": stale,
	}, nil
}

func (a *API) newsItems(ctx context.Context, snapshotID string) ([]newsItemRow, error) {
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `
		SELECT CAST(id AS TEXT), title, summary, category, scope, direction, impact_level,
		       relation_type, source_level, source_name, source_url, published_at, fetched_at,
		       facts, impact_note, expires_at
		  FROM market_news_item
		 WHERE snapshot_id = ?
		 ORDER BY CASE impact_level WHEN 'high' THEN 0 WHEN 'medium' THEN 1 ELSE 2 END, id`, snapshotID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]newsItemRow, 0)
	ids := make([]string, 0)
	byID := map[string]int{}
	for rows.Next() {
		var item newsItemRow
		var title, summary, category, scope, direction, impact, relation, sourceLevel, sourceName, sourceURL sql.NullString
		var published, fetched, facts, impactNote, expires sql.NullString
		if err := rows.Scan(
			&item.ID, &title, &summary, &category, &scope, &direction, &impact,
			&relation, &sourceLevel, &sourceName, &sourceURL, &published, &fetched,
			&facts, &impactNote, &expires,
		); err != nil {
			return nil, err
		}
		item.Title, err = a.resolveText(title)
		if err != nil {
			return nil, err
		}
		item.Summary, err = a.resolveText(summary)
		if err != nil {
			return nil, err
		}
		item.Category = category.String
		item.Scope = scope.String
		item.Direction = direction.String
		item.ImpactLevel = impact.String
		item.RelationType = nullStringPointer(relation)
		item.SourceLevel = sourceLevel.String
		item.SourceName = sourceName.String
		item.SourceURL = sourceURL.String
		item.PublishedAt = asISOTime(published.String)
		if iso := asISOTime(fetched.String); iso != nil {
			item.FetchedAt = *iso
		}
		item.Facts, err = a.resolveText(facts)
		if err != nil {
			return nil, err
		}
		item.ImpactNote, err = a.resolveText(impactNote)
		if err != nil {
			return nil, err
		}
		item.ExpiresAt = asISOTime(expires.String)
		item.Codes = []string{}
		items = append(items, item)
		ids = append(ids, item.ID)
		byID[item.ID] = len(items) - 1
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return items, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	linkRows, err := db.QueryContext(ctx, `
		SELECT CAST(link.item_id AS TEXT), instrument.code
		  FROM market_news_item_instrument link
		  JOIN market_instrument instrument ON instrument.id = link.instrument_id
		 WHERE link.item_id IN (`+placeholders+`)
		 ORDER BY link.item_id, instrument.code`, stringArgs(ids)...)
	if err != nil {
		return nil, err
	}
	defer linkRows.Close()
	for linkRows.Next() {
		var itemID string
		var code string
		if err := linkRows.Scan(&itemID, &code); err != nil {
			return nil, err
		}
		if index, ok := byID[itemID]; ok {
			items[index].Codes = append(items[index].Codes, code)
		}
	}
	return items, linkRows.Err()
}

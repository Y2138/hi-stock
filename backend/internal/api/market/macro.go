package market

import (
	"database/sql"
	"net/http"
	"regexp"
	"strings"

	"hi-stock/backend/internal/httpserver"
)

var macroSeriesPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{2,119}$`)

type macroSeries struct {
	ID             int64   `json:"-"`
	SeriesCode     string  `json:"series_code"`
	Market         *string `json:"market"`
	MetricCode     string  `json:"metric_code"`
	Frequency      string  `json:"frequency"`
	Unit           string  `json:"unit"`
	Source         string  `json:"source"`
	RevisionPolicy string  `json:"revision_policy"`
}

type macroObservation struct {
	PeriodEnd   string  `json:"period_end"`
	Value       float64 `json:"value"`
	PublishedAt string  `json:"published_at"`
	RevisionNo  int64   `json:"revision_no"`
	Synthetic   bool    `json:"synthetic_initial_published_at"`
}

func (a *API) macroFactors(r *http.Request) (any, error) {
	q := queryMap(r)
	var rawSeries string
	if _, exists := q["series"]; exists {
		rawSeries = strings.TrimSpace(firstQuery(q, "series"))
	} else {
		rawSeries = strings.TrimSpace(firstQuery(q, "series_codes"))
	}
	seriesCodes := make([]string, 0)
	seen := map[string]bool{}
	if rawSeries != "" {
		for _, raw := range strings.Split(rawSeries, ",") {
			code := strings.TrimSpace(raw)
			if code == "" {
				continue
			}
			if !macroSeriesPattern.MatchString(code) {
				return nil, httpserver.BadRequest("series 代码非法：" + code)
			}
			if !seen[code] {
				seen[code] = true
				seriesCodes = append(seriesCodes, code)
			}
		}
	}
	if len(seriesCodes) > 20 {
		return nil, httpserver.BadRequest("series 最多 20 个")
	}
	asOf, err := macroDateParam(q, "as_of")
	if err != nil {
		return nil, err
	}
	if asOf == "" {
		asOf = nowShanghaiDate()
	}
	start, err := macroDateParam(q, "start_date")
	if err != nil {
		return nil, err
	}
	end, err := macroDateParam(q, "end_date")
	if err != nil {
		return nil, err
	}
	if start != "" && end != "" && end < start {
		return nil, httpserver.BadRequest("end_date 不得早于 start_date")
	}

	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	query := `
		SELECT id, series_code, market, metric_code, frequency, unit, source, revision_policy
		  FROM market_factor_series WHERE active = 1`
	args := []any{}
	if len(seriesCodes) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(seriesCodes)), ",")
		query += " AND series_code IN (" + placeholders + ")"
		for _, code := range seriesCodes {
			args = append(args, code)
		}
	}
	query += " ORDER BY series_code"
	rows, err := db.QueryContext(r.Context(), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	series := make([]macroSeries, 0)
	ids := make([]int64, 0)
	for rows.Next() {
		var item macroSeries
		var market, unit, source, policy sql.NullString
		if err := rows.Scan(
			&item.ID, &item.SeriesCode, &market, &item.MetricCode, &item.Frequency,
			&unit, &source, &policy,
		); err != nil {
			return nil, err
		}
		item.Market = nullStringPointer(market)
		item.Unit = unit.String
		item.Source = source.String
		item.RevisionPolicy = policy.String
		series = append(series, item)
		ids = append(ids, item.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	bySeries := map[int64][]macroObservation{}
	if len(ids) > 0 {
		olap, err := a.olap()
		if err != nil {
			return nil, err
		}
		idPlaceholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
		obsArgs := make([]any, 0, len(ids)+3)
		obsArgs = append(obsArgs, asOf)
		for _, id := range ids {
			obsArgs = append(obsArgs, id)
		}
		filter := ""
		if start != "" {
			filter += " AND period_end >= ?::DATE"
			obsArgs = append(obsArgs, start)
		}
		if end != "" {
			filter += " AND period_end <= ?::DATE"
			obsArgs = append(obsArgs, end)
		}
		obsRows, err := olap.QueryContext(r.Context(), `
			WITH ranked AS (
				SELECT series_id, CAST(period_end AS VARCHAR) AS period_end, value, published_at,
				       revision_no, raw_summary,
				       row_number() OVER (PARTITION BY series_id, period_end
				                          ORDER BY published_at DESC, revision_no DESC) AS rn
				  FROM market_factor_observation
				 WHERE published_at < ?::DATE + INTERVAL 1 DAY
				   AND series_id IN (`+idPlaceholders+`)`+filter+`
			)
			SELECT series_id, period_end, value, published_at, revision_no, raw_summary
			  FROM ranked WHERE rn = 1 ORDER BY series_id, period_end`, obsArgs...)
		if err != nil {
			return nil, err
		}
		defer obsRows.Close()
		for obsRows.Next() {
			var seriesID int64
			var item macroObservation
			var value, published, revision, raw any
			if err := obsRows.Scan(&seriesID, &item.PeriodEnd, &value, &published, &revision, &raw); err != nil {
				return nil, err
			}
			if value == nil {
				continue
			}
			item.Value = asFloat64(value)
			if formatted := asShanghaiSecond(published); formatted != nil {
				item.PublishedAt = *formatted
			}
			item.RevisionNo = asInt64(revision)
			item.Synthetic = rawSummaryBool(raw, "synthetic_initial_published_at")
			bySeries[seriesID] = append(bySeries[seriesID], item)
		}
		if err := obsRows.Err(); err != nil {
			return nil, err
		}
	}

	payload := make([]map[string]any, 0, len(series))
	for _, item := range series {
		observations := bySeries[item.ID]
		if observations == nil {
			observations = []macroObservation{}
		}
		var latestPeriod, latestValue, latestPublished any
		if len(observations) > 0 {
			last := observations[len(observations)-1]
			latestPeriod = last.PeriodEnd
			latestValue = last.Value
			latestPublished = last.PublishedAt
		}
		payload = append(payload, map[string]any{
			"series_code": item.SeriesCode, "market": item.Market,
			"metric_code": item.MetricCode, "frequency": item.Frequency,
			"unit": item.Unit, "source": item.Source, "revision_policy": item.RevisionPolicy,
			"observations": observations, "latest_period": latestPeriod,
			"latest_value": latestValue, "latest_published_at": latestPublished,
		})
	}
	return map[string]any{"as_of": asOf, "series": payload}, nil
}

func macroDateParam(q map[string][]string, key string) (string, error) {
	raw := strings.TrimSpace(firstQuery(q, key))
	if raw == "" {
		return "", nil
	}
	date, err := parseDate(raw, key, true)
	if err != nil {
		return "", httpserver.BadRequest(key + " 必须为 YYYY-MM-DD：" + raw)
	}
	return date, nil
}

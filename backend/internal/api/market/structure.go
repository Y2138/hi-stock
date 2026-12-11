package market

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"hi-stock/backend/internal/httpserver"
)

var structureDatasets = []string{
	"limit_up", "limit_down", "limit_break", "limit_ladder",
	"dragon_tiger_all", "dragon_tiger_org", "dragon_tiger_hot_money",
}

var ladderTierLabels = map[string]string{
	"two_board":   "2板",
	"three_board": "3板",
	"four_board":  "4板",
	"five_board":  "5板",
	"six_board":   "6板",
	"seven_over":  "7板及以上",
}

type limitEventItem struct {
	Code           *string  `json:"code"`
	Name           *string  `json:"name"`
	EventPrice     *float64 `json:"event_price"`
	StreakCount    *int64   `json:"streak_count"`
	OpenCount      *int64   `json:"open_count"`
	FirstEventTime *string  `json:"first_event_time"`
	LastEventTime  *string  `json:"last_event_time"`
	IsST           bool     `json:"is_st"`
	IsNew          bool     `json:"is_new"`
	SealMoney      *float64 `json:"seal_money"`
	MaxSealMoney   *float64 `json:"max_seal_money"`
	Turnover       *float64 `json:"turnover"`
	IndustryName   *string  `json:"industry_name"`
	IndustryCode   *string  `json:"industry_code"`
	Reason         *string  `json:"reason"`
	FetchedAt      *string  `json:"fetched_at"`

	memberID int64
}

type dragonTigerItem struct {
	ID           string   `json:"id"`
	Code         *string  `json:"code"`
	Name         *string  `json:"name"`
	RangeDays    *int64   `json:"range_days"`
	IndustryName *string  `json:"industry_name"`
	IndustryCode *string  `json:"industry_code"`
	Reason       *string  `json:"reason"`
	BuyAmount    *float64 `json:"buy_amount"`
	SellAmount   *float64 `json:"sell_amount"`
	NetAmount    *float64 `json:"net_amount"`
	FetchedAt    *string  `json:"fetched_at"`

	memberID int64
}

type structureCoverage struct {
	Status         string  `json:"status"`
	CompletedPages int64   `json:"completed_pages"`
	TotalPages     *int64  `json:"total_pages"`
	RowCount       int64   `json:"row_count"`
	Gaps           any     `json:"gaps"`
	SourceTime     *string `json:"source_time"`
	FinishedAt     *string `json:"finished_at"`
}

type industryInfo struct {
	code *string
	name *string
}

func (a *API) marketStructure(r *http.Request) (any, error) {
	q := queryMap(r)
	dateRaw := strings.TrimSpace(firstQuery(q, "date"))
	var date string
	var err error
	if dateRaw == "" {
		date = a.resolveLatestStructureDate(r.Context())
	} else {
		date, err = parseDate(dateRaw, "date", true)
		if err != nil {
			return nil, err
		}
	}
	dataset := strings.TrimSpace(firstQuery(q, "dataset"))
	if dataset == "" || !containsString(structureDatasets, dataset) {
		return nil, httpserver.BadRequest("dataset 必须是 limit_up/limit_down/limit_break/limit_ladder/dragon_tiger_all/dragon_tiger_org/dragon_tiger_hot_money")
	}
	page, err := parseQueryInt(firstQuery(q, "page"), 1, 1, 1<<30, "page")
	if err != nil {
		return nil, httpserver.BadRequest("page 必须是正整数")
	}
	size, err := parseQueryInt(firstQuery(q, "size"), 50, 1, 200, "size")
	if err != nil {
		return nil, httpserver.BadRequest("size 必须为 1..200")
	}

	coverage, err := a.structureSyncCoverage(r.Context(), date, dataset)
	if err != nil {
		return nil, err
	}
	counts, err := a.structureCounts(r.Context(), date)
	if err != nil {
		return nil, err
	}
	ladderItems, err := a.limitLadderItems(r.Context(), date)
	if err != nil {
		return nil, err
	}
	counts["limit_ladder"] = int64(len(ladderItems))

	var items any
	rowCount := coverage.RowCount
	switch {
	case dataset == "limit_ladder":
		rowCount = int64(len(ladderItems))
		items = paginateMaps(ladderItems, page, size)
	case strings.HasPrefix(dataset, "limit_"):
		eventType := "break"
		if dataset == "limit_up" {
			eventType = "up"
		} else if dataset == "limit_down" {
			eventType = "down"
		}
		events, err := a.limitEvents(r.Context(), date, eventType, page, size)
		if err != nil {
			return nil, err
		}
		items = events
	default:
		datasetType := strings.TrimPrefix(dataset, "dragon_tiger_")
		entries, err := a.dragonTigerEntries(r.Context(), date, datasetType, page, size)
		if err != nil {
			return nil, err
		}
		items = entries
	}
	counts[dataset] = rowCount

	return map[string]any{
		"date":    date,
		"dataset": dataset,
		"status":  coverage.Status,
		"coverage": map[string]any{
			"completed_pages": coverage.CompletedPages,
			"total_pages":     coverage.TotalPages,
			"row_count":       rowCount,
			"source_time":     coverage.SourceTime,
			"finished_at":     coverage.FinishedAt,
		},
		"gaps":   coverage.Gaps,
		"page":   page,
		"size":   size,
		"items":  items,
		"counts": counts,
	}, nil
}

func (a *API) resolveLatestStructureDate(ctx context.Context) string {
	if db, err := a.oltp(); err == nil {
		var latest sql.NullString
		if err := db.QueryRowContext(ctx, `SELECT MAX(target_date) FROM market_special_sync_run WHERE target_date <> ''`).Scan(&latest); err == nil {
			if value := strings.TrimSpace(latest.String); latest.Valid && value != "" {
				return value
			}
		}
	}
	if db, err := a.olap(); err == nil {
		var latest sql.NullString
		if err := db.QueryRowContext(ctx, `SELECT CAST(MAX(trade_date) AS VARCHAR) FROM market_limit_event`).Scan(&latest); err == nil {
			if value := strings.TrimSpace(latest.String); latest.Valid && value != "" {
				return value
			}
		}
	}
	return nowShanghaiDate()
}

func (a *API) structureSyncCoverage(ctx context.Context, date, dataset string) (structureCoverage, error) {
	db, err := a.oltp()
	if err != nil {
		return structureCoverage{}, err
	}
	row := db.QueryRowContext(ctx, `
		SELECT status, completed_pages, total_pages, row_count, gaps, source_time, finished_at
		  FROM market_special_sync_run
		 WHERE target_date = ? AND dataset = ?
		 ORDER BY id DESC LIMIT 1`, date, dataset)
	var coverage structureCoverage
	var gaps sql.NullString
	var completed sql.NullInt64
	var total, rowCount sql.NullInt64
	var sourceTime, finished sql.NullString
	err = row.Scan(&coverage.Status, &completed, &total, &rowCount, &gaps, &sourceTime, &finished)
	if err == sql.ErrNoRows {
		return structureCoverage{
			Status: "missing", CompletedPages: 0, TotalPages: nil, RowCount: 0,
			Gaps: []any{}, SourceTime: nil, FinishedAt: nil,
		}, nil
	}
	if err != nil {
		return structureCoverage{}, err
	}
	if completed.Valid {
		coverage.CompletedPages = completed.Int64
	}
	if total.Valid {
		coverage.TotalPages = &total.Int64
	}
	if rowCount.Valid {
		coverage.RowCount = rowCount.Int64
	}
	coverage.SourceTime = asISOTime(sourceTime.String)
	coverage.FinishedAt = asISOTime(finished.String)
	coverage.Gaps, err = a.jsonValue(ctx, gaps, []any{})
	if err != nil {
		return structureCoverage{}, err
	}
	return coverage, nil
}

func (a *API) structureCounts(ctx context.Context, date string) (map[string]any, error) {
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `
		SELECT dataset, row_count FROM market_special_sync_run run
		 WHERE target_date = ?
		   AND id = (SELECT max(id) FROM market_special_sync_run latest
		              WHERE latest.target_date = run.target_date AND latest.dataset = run.dataset)`,
		date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]any{}
	for rows.Next() {
		var dataset string
		var rowCount sql.NullInt64
		if err := rows.Scan(&dataset, &rowCount); err != nil {
			return nil, err
		}
		if rowCount.Valid {
			result[dataset] = rowCount.Int64
		} else {
			result[dataset] = 0
		}
	}
	return result, rows.Err()
}

func (a *API) limitLadderItems(ctx context.Context, date string) ([]map[string]any, error) {
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	row := db.QueryRowContext(ctx, `
		SELECT ladder FROM market_limit_ladder_snapshot
		 WHERE target_date = ? ORDER BY id DESC LIMIT 1`, date)
	var raw sql.NullString
	if err := row.Scan(&raw); err != nil {
		if err == sql.ErrNoRows {
			return []map[string]any{}, nil
		}
		return nil, err
	}
	resolved, err := a.resolveText(raw)
	if err != nil || strings.TrimSpace(resolved) == "" {
		return []map[string]any{}, err
	}
	var root map[string]any
	if err := jsonUnmarshal([]byte(resolved), &root); err != nil {
		return []map[string]any{}, nil
	}
	ladder := root
	if nested, ok := root["ladder"].(map[string]any); ok {
		ladder = nested
	}
	days, _ := ladder["item"].([]any)
	var selected map[string]any
	for _, rawDay := range days {
		day, ok := rawDay.(map[string]any)
		if !ok {
			continue
		}
		dayDate := asString(day["date"])
		if normalizeCompactDate(dayDate) == date {
			selected = day
			break
		}
	}
	if selected == nil {
		return []map[string]any{}, nil
	}
	boards, _ := selected["boards"].(map[string]any)
	keys := make([]string, 0, len(boards))
	for key := range boards {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]map[string]any, 0)
	seenCodes := map[string]bool{}
	upEvents, _ := a.limitEvents(ctx, date, "up", 1, 500)
	upByCode := make(map[string]limitEventItem, len(upEvents))
	for _, ev := range upEvents {
		if ev.Code != nil && *ev.Code != "" {
			upByCode[*ev.Code] = ev
		}
	}
	for _, key := range keys {
		rawItems, _ := boards[key].([]any)
		for _, rawItem := range rawItems {
			item, ok := rawItem.(map[string]any)
			if !ok {
				continue
			}
			clone := make(map[string]any, len(item)+6)
			for field, value := range item {
				clone[field] = value
			}
			boardNumber := asInt64(item["board_num"])
			if boardNumber > 0 {
				clone["tier"] = fmt.Sprintf("%d板", boardNumber)
			} else if label, ok := ladderTierLabels[key]; ok {
				clone["tier"] = label
			} else {
				clone["tier"] = key
			}
			code := asString(item["thscode"])
			if code != "" {
				seenCodes[code] = true
				if ev, ok := upByCode[code]; ok {
					clone["event_price"] = ev.EventPrice
					clone["first_event_time"] = ev.FirstEventTime
					clone["reason"] = ev.Reason
					clone["industry_name"] = ev.IndustryName
				}
			}
			result = append(result, clone)
		}
	}
	// 补充当日一板涨停标的，使连板梯队覆盖 1板 到最高板
	for _, ev := range upEvents {
		if ev.Code == nil || *ev.Code == "" || seenCodes[*ev.Code] {
			continue
		}
		if ev.StreakCount != nil && *ev.StreakCount > 1 {
			continue
		}
		seenCodes[*ev.Code] = true
		ticker := strings.SplitN(*ev.Code, ".", 2)[0]
		result = append(result, map[string]any{
			"board_num":        int64(1),
			"tier":             "1板",
			"thscode":          *ev.Code,
			"ticker":           ticker,
			"name":             ev.Name,
			"event_price":      ev.EventPrice,
			"first_event_time": ev.FirstEventTime,
			"reason":           ev.Reason,
			"industry_name":    ev.IndustryName,
		})
	}
	return result, nil
}

func normalizeCompactDate(value string) string {
	value = strings.TrimSpace(value)
	if len(value) == 8 && digitsOnly(value) {
		return value[:4] + "-" + value[4:6] + "-" + value[6:]
	}
	return value
}

func paginateMaps(items []map[string]any, page, size int) []map[string]any {
	start := (page - 1) * size
	if start >= len(items) {
		return []map[string]any{}
	}
	end := start + size
	if end > len(items) {
		end = len(items)
	}
	return items[start:end]
}

func (a *API) limitEvents(ctx context.Context, date, eventType string, page, size int) ([]limitEventItem, error) {
	db, err := a.olap()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `
		SELECT event.instrument_id, instrument.code, instrument.name, event.event_price,
		       event.streak_count, event.open_count, event.first_event_time, event.last_event_time,
		       event.is_st, event.is_new, event.seal_money, event.max_seal_money,
		       COALESCE(event.turnover,
		         (SELECT bar.turnover FROM market_bar bar
		           WHERE bar.instrument_id = event.instrument_id AND bar.freq = 'day'
		             AND bar.bar_date = event.trade_date LIMIT 1)) AS turnover,
		       event.industry_name, event.reason, event.fetched_at
		  FROM market_limit_event event
		  LEFT JOIN market_instrument instrument ON instrument.id = event.instrument_id
		 WHERE event.trade_date = ?::DATE AND event.event_type = ?
		 ORDER BY event.streak_count DESC NULLS LAST, instrument.code
		 LIMIT ? OFFSET ?`, date, eventType, size, (page-1)*size)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]limitEventItem, 0, size)
	for rows.Next() {
		var item limitEventItem
		var instrumentID, code, name, eventPrice, streak, openCount, firstTime, lastTime any
		var isST, isNew any
		var seal, maxSeal, turnover, industryName, reason, fetchedAt any
		if err := rows.Scan(
			&instrumentID, &code, &name, &eventPrice, &streak, &openCount, &firstTime, &lastTime,
			&isST, &isNew, &seal, &maxSeal, &turnover, &industryName, &reason, &fetchedAt,
		); err != nil {
			return nil, err
		}
		item.memberID = asInt64(instrumentID)
		item.Code = asStringPtr(code)
		item.Name = asStringPtr(name)
		item.EventPrice = asFloatPtr(eventPrice)
		item.StreakCount = asIntPtr(streak)
		item.OpenCount = asIntPtr(openCount)
		item.FirstEventTime = asISOTime(firstTime)
		item.LastEventTime = asISOTime(lastTime)
		item.IsST = asBool(isST)
		item.IsNew = asBool(isNew)
		item.SealMoney = asFloatPtr(seal)
		item.MaxSealMoney = asFloatPtr(maxSeal)
		item.Turnover = asFloatPtr(turnover)
		item.IndustryName = asStringPtr(industryName)
		item.Reason = asStringPtr(reason)
		item.FetchedAt = asISOTime(fetchedAt)
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sqlite, err := a.oltp()
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(result))
	for _, item := range result {
		ids = append(ids, item.memberID)
	}
	briefs, err := sqliteInstrumentBriefs(ctx, sqlite, ids)
	if err != nil {
		return nil, err
	}
	for index := range result {
		if brief, ok := briefs[result[index].memberID]; ok {
			if result[index].Code == nil {
				code := brief.Code
				result[index].Code = &code
			}
			if result[index].Name == nil {
				name := brief.Name
				result[index].Name = &name
			}
		}
	}
	industry, err := a.industryByInstrument(ctx, sqlite, db, ids, date)
	if err != nil {
		return nil, err
	}
	for index := range result {
		if info := industry[result[index].memberID]; info != nil {
			result[index].IndustryCode = info.code
			if result[index].IndustryName == nil {
				result[index].IndustryName = info.name
			}
		}
	}
	return result, nil
}

func (a *API) dragonTigerEntries(ctx context.Context, date, datasetType string, page, size int) ([]dragonTigerItem, error) {
	db, err := a.olap()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `
		SELECT CAST(entry.id AS VARCHAR), entry.instrument_id, instrument.code, instrument.name,
		       entry.range_days, entry.reason, entry.buy_amount, entry.sell_amount,
		       entry.net_amount, entry.fetched_at
		  FROM market_dragon_tiger_entry entry
		  LEFT JOIN market_instrument instrument ON instrument.id = entry.instrument_id
		 WHERE entry.trade_date = ?::DATE AND entry.dataset_type = ?
		 ORDER BY abs(entry.net_amount) DESC NULLS LAST, entry.id
		 LIMIT ? OFFSET ?`, date, datasetType, size, (page-1)*size)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]dragonTigerItem, 0, size)
	for rows.Next() {
		var item dragonTigerItem
		var instrumentID, code, name, rangeDays, reason, buy, sell, net, fetched any
		if err := rows.Scan(
			&item.ID, &instrumentID, &code, &name, &rangeDays, &reason, &buy, &sell, &net, &fetched,
		); err != nil {
			return nil, err
		}
		item.memberID = asInt64(instrumentID)
		item.Code = asStringPtr(code)
		item.Name = asStringPtr(name)
		item.RangeDays = asIntPtr(rangeDays)
		item.Reason = asStringPtr(reason)
		item.BuyAmount = asFloatPtr(buy)
		item.SellAmount = asFloatPtr(sell)
		item.NetAmount = asFloatPtr(net)
		item.FetchedAt = asISOTime(fetched)
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sqlite, err := a.oltp()
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(result))
	for _, item := range result {
		ids = append(ids, item.memberID)
	}
	briefs, err := sqliteInstrumentBriefs(ctx, sqlite, ids)
	if err != nil {
		return nil, err
	}
	for index := range result {
		if brief, ok := briefs[result[index].memberID]; ok {
			if result[index].Code == nil {
				code := brief.Code
				result[index].Code = &code
			}
			if result[index].Name == nil {
				name := brief.Name
				result[index].Name = &name
			}
		}
	}
	industry, err := a.industryByInstrument(ctx, sqlite, db, ids, date)
	if err != nil {
		return nil, err
	}
	for index := range result {
		if info := industry[result[index].memberID]; info != nil {
			result[index].IndustryCode = info.code
			result[index].IndustryName = info.name
		}
	}
	return result, nil
}

func (a *API) industryByInstrument(
	ctx context.Context,
	sqlite, olap *sql.DB,
	instrumentIDs []int64,
	date string,
) (map[int64]*industryInfo, error) {
	result := map[int64]*industryInfo{}
	if len(instrumentIDs) == 0 {
		return result, nil
	}
	boardRows, err := sqlite.QueryContext(ctx, `
		SELECT instrument_id FROM market_board
		 WHERE board_type = 'industry'`)
	if err != nil {
		return nil, err
	}
	industryBoards := map[int64]bool{}
	for boardRows.Next() {
		var id int64
		if err := boardRows.Scan(&id); err != nil {
			_ = boardRows.Close()
			return nil, err
		}
		industryBoards[id] = true
	}
	err = boardRows.Err()
	_ = boardRows.Close()
	if err != nil {
		return nil, err
	}
	if len(industryBoards) == 0 {
		return result, nil
	}

	memberPlaceholders := strings.TrimSuffix(strings.Repeat("?,", len(instrumentIDs)), ",")
	args := make([]any, 0, len(instrumentIDs)+4)
	for _, id := range instrumentIDs {
		args = append(args, id)
	}
	args = append(args, date, date)
	rows, err := olap.QueryContext(ctx, `
		SELECT membership.member_instrument_id, membership.board_instrument_id,
		       CAST(membership.effective_from AS VARCHAR)
		  FROM market_board_membership membership
		 WHERE membership.member_instrument_id IN (`+memberPlaceholders+`)
		   AND membership.effective_from <= ?::DATE
		   AND (membership.effective_to IS NULL OR membership.effective_to > ?::DATE)
		 ORDER BY membership.member_instrument_id, membership.effective_from DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	selectedBoard := map[int64]int64{}
	for rows.Next() {
		var memberID, boardID int64
		var effectiveFrom any
		if err := rows.Scan(&memberID, &boardID, &effectiveFrom); err != nil {
			return nil, err
		}
		if !industryBoards[boardID] || result[memberID] != nil {
			continue
		}
		selectedBoard[memberID] = boardID
		result[memberID] = &industryInfo{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(selectedBoard) == 0 {
		return result, nil
	}
	boardIDs := make([]int64, 0, len(selectedBoard))
	seen := map[int64]bool{}
	for _, boardID := range selectedBoard {
		if !seen[boardID] {
			seen[boardID] = true
			boardIDs = append(boardIDs, boardID)
		}
	}
	boards, err := sqliteInstrumentBriefs(ctx, sqlite, boardIDs)
	if err != nil {
		return nil, err
	}
	for memberID, boardID := range selectedBoard {
		if board, ok := boards[boardID]; ok {
			code := board.Code
			name := board.Name
			result[memberID] = &industryInfo{code: &code, name: &name}
		} else {
			delete(result, memberID)
		}
	}
	return result, nil
}

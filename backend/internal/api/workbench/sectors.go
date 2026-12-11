package workbench

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"hi-stock/backend/internal/httpserver"
)

type sectorRow struct {
	BoardCode     string   `json:"board_code"`
	BoardName     string   `json:"board_name"`
	BoardType     string   `json:"board_type"`
	Members       int      `json:"members"`
	ActiveMembers int      `json:"active_members"`
	WithBar       int      `json:"with_bar"`
	WithTurnover  int      `json:"with_turnover"`
	PriceRatio    float64  `json:"price_ratio"`
	TurnoverRatio float64  `json:"turnover_ratio"`
	LimitUp       int      `json:"limit_up"`
	LimitDown     int      `json:"limit_down"`
	DragonTiger   int      `json:"dragon_tiger"`
	Gaps          []string `json:"gaps"`
}

type sectorRadarView struct {
	Date            *string     `json:"date"`
	PrevOpen        *string     `json:"prev_open"`
	Catalog         any         `json:"catalog"`
	Industries      []sectorRow `json:"industries"`
	IndustrySummary any         `json:"industry_summary"`
	Concepts        any         `json:"concepts"`
	ConceptBoards   []sectorRow `json:"concept_boards"`
	Proxies         any         `json:"proxies"`
	Gaps            []string    `json:"gaps"`
	Notes           []string    `json:"notes"`
}

type sectorCell struct {
	BoardCode  string   `json:"board_code"`
	BoardName  string   `json:"board_name"`
	BoardType  string   `json:"board_type"`
	Members    int      `json:"members"`
	WithBar    int      `json:"with_bar"`
	PriceRatio float64  `json:"price_ratio"`
	Status     string   `json:"status"`
	Gaps       []string `json:"gaps"`
}

type sectorCoverageView struct {
	Date     *string        `json:"date"`
	PrevOpen *string        `json:"prev_open"`
	Cells    []sectorCell   `json:"cells"`
	Summary  map[string]int `json:"summary"`
	Gaps     []string       `json:"gaps"`
	Excluded []string       `json:"excluded"`
}

func (w *Workbench) sectorRadar(_ http.ResponseWriter, r *http.Request) (any, error) {
	date := strings.TrimSpace(r.URL.Query().Get("date"))
	if date != "" && !validDate(date) {
		return nil, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
	}
	return w.buildSectorRadar(r.Context(), date)
}

func (w *Workbench) buildSectorRadar(ctx context.Context, requested string) (sectorRadarView, error) {
	notes := []string{
		"统计口径：按目标日有效的板块成分与当日日线计算，分子分母都随页面可查。",
		"龙虎榜与涨跌停只作交易活跃度代理，不等于资金净流入。",
		"分母为当前目录的成分，未核目标日历史成分；成分有效期有限，早期日期只能作近似。",
	}
	date, err := w.resolveSectorDate(ctx, requested)
	if err != nil {
		return sectorRadarView{}, err
	}
	if date == "" {
		return sectorRadarView{
			Catalog:    map[string]any{"total": 0, "by_type": []any{}},
			Industries: []sectorRow{}, ConceptBoards: []sectorRow{},
			Concepts: map[string]any{
				"catalog_count": 0, "boards_with_members": 0, "member_rows": 0,
				"catalog_only": true, "with_snapshot": 0, "snapshot_cutoff": nil,
			},
			IndustrySummary: nil, Proxies: nil,
			Gaps: []string{"本地没有可用日线，无法确定目标日"}, Notes: notes,
		}, nil
	}
	prev, err := w.duckPrevOpenDay(ctx, date)
	if err != nil {
		return sectorRadarView{}, err
	}
	catalogRows, err := w.store.OLTP.Reader.QueryContext(ctx,
		"SELECT board_type, COUNT(*) FROM market_board WHERE active = 1 GROUP BY board_type ORDER BY board_type")
	if err != nil {
		return sectorRadarView{}, err
	}
	catalogTotal := 0
	catalogByType := []map[string]any{}
	for catalogRows.Next() {
		var boardType sql.NullString
		var count int
		if err := catalogRows.Scan(&boardType, &count); err != nil {
			catalogRows.Close()
			return sectorRadarView{}, err
		}
		catalogTotal += count
		catalogByType = append(catalogByType, map[string]any{"board_type": boardType.String, "count": count})
	}
	catalogRows.Close()

	industries, err := w.sectorIndustryRows(ctx, date)
	if err != nil {
		return sectorRadarView{}, err
	}
	industrySummary := map[string]any{
		"boards": len(industries), "boards_with_members": 0, "boards_price_ge95": 0,
		"member_rows": 0, "with_bar": 0, "price_ratio": 0,
		"with_turnover": 0, "turnover_ratio": 0,
	}
	memberRows, withBar, withTurnover, boardsWithMembers, boards95 := 0, 0, 0, 0, 0
	for _, row := range industries {
		memberRows += row.Members
		withBar += row.WithBar
		withTurnover += row.WithTurnover
		if row.Members > 0 {
			boardsWithMembers++
		}
		if row.Members > 0 && row.PriceRatio >= 0.95 {
			boards95++
		}
	}
	industrySummary["boards_with_members"] = boardsWithMembers
	industrySummary["boards_price_ge95"] = boards95
	industrySummary["member_rows"] = memberRows
	industrySummary["with_bar"] = withBar
	industrySummary["price_ratio"] = ratio4(withBar, memberRows)
	industrySummary["with_turnover"] = withTurnover
	industrySummary["turnover_ratio"] = ratio4(withTurnover, memberRows)
	gaps := []string{}
	if boards95 < len(industries) {
		gaps = append(gaps, fmt.Sprintf("%d 个行业板块价格覆盖低于阈值", len(industries)-boards95))
	}

	conceptBoards, conceptData, conceptGaps, err := w.sectorConceptRows(ctx, date)
	if err != nil {
		return sectorRadarView{}, err
	}
	gaps = append(gaps, conceptGaps...)
	if data, ok := conceptData.(map[string]any); ok {
		if asBool(data["catalog_only"]) {
			gaps = append(gaps, fmt.Sprintf("概念板块 %d 个在 %s 截止前没有可用成分快照，缺成分与板块日线，暂不可做普查", asInt(data["catalog_count"]), date))
		} else if asInt(data["with_snapshot"]) < asInt(data["catalog_count"]) {
			gaps = append(gaps, fmt.Sprintf("概念板块 %d 个中 %d 个有 %s 可用的成分快照，其余按缺成分处理",
				asInt(data["catalog_count"]), asInt(data["with_snapshot"]), date))
		}
	}
	proxies, err := w.sectorProxies(ctx, date)
	if err != nil {
		return sectorRadarView{}, err
	}
	return sectorRadarView{
		Date: &date, PrevOpen: nilIfEmptyPtr(prev),
		Catalog:    map[string]any{"total": catalogTotal, "by_type": catalogByType},
		Industries: industries, IndustrySummary: industrySummary,
		Concepts: conceptData, ConceptBoards: conceptBoards,
		Proxies: proxies, Gaps: gaps, Notes: notes,
	}, nil
}

func (w *Workbench) resolveSectorDate(ctx context.Context, requested string) (string, error) {
	if requested != "" {
		return requested, nil
	}
	var value sql.NullString
	err := w.store.OLAP.DB.QueryRowContext(ctx, `SELECT CAST(MAX(b.bar_date) AS VARCHAR)
		FROM market_bar b JOIN market_trading_day d ON d.trade_date = b.bar_date AND d.is_open
		WHERE b.freq = 'day' AND b.close > 0`).Scan(&value)
	return value.String, err
}

func (w *Workbench) sectorIndustryRows(ctx context.Context, date string) ([]sectorRow, error) {
	boards, err := w.sqliteBoards(ctx, "industry")
	if err != nil {
		return nil, err
	}
	if len(boards) == 0 {
		return []sectorRow{}, nil
	}
	boardIDs := make([]int64, 0, len(boards))
	for _, board := range boards {
		boardIDs = append(boardIDs, board.ID)
	}
	boardInstruments, err := w.duckInstrumentsByIDs(ctx, boardIDs)
	if err != nil {
		return nil, err
	}
	memberships, err := w.sectorMemberships(ctx, date)
	if err != nil {
		return nil, err
	}
	return w.aggregateSectorRows(ctx, date, "industry", boards, boardInstruments, memberships)
}

type sectorBoardMeta struct {
	ID     int64
	Code   string
	Name   string
	Type   string
	Active bool
}

func (w *Workbench) sqliteBoards(ctx context.Context, boardType string) ([]sectorBoardMeta, error) {
	query := "SELECT instrument_id, COALESCE(board_type, ''), COALESCE(active, 0) FROM market_board WHERE active = 1"
	args := []any{}
	if boardType != "" {
		query += " AND board_type = ?"
		args = append(args, boardType)
	}
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var out []sectorBoardMeta
	var ids []int64
	for rows.Next() {
		var board sectorBoardMeta
		var active sql.NullInt64
		if err := rows.Scan(&board.ID, &board.Type, &active); err != nil {
			rows.Close()
			return nil, err
		}
		board.Active = active.Int64 == 1
		out = append(out, board)
		ids = append(ids, board.ID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	instruments, err := w.duckInstrumentsByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	filtered := make([]sectorBoardMeta, 0, len(out))
	for _, board := range out {
		if instrument, ok := instruments[board.ID]; ok {
			board.Code, board.Name = instrument.Code, instrument.Name
			filtered = append(filtered, board)
		}
	}
	return filtered, nil
}

type sectorMembership struct {
	BoardID       int64
	MemberID      int64
	EffectiveFrom string
	EffectiveTo   string
}

func (w *Workbench) sectorMemberships(ctx context.Context, date string) ([]sectorMembership, error) {
	rows, err := w.store.OLAP.DB.QueryContext(ctx, `SELECT CAST(board_instrument_id AS BIGINT),
		CAST(member_instrument_id AS BIGINT), CAST(effective_from AS VARCHAR),
		CAST(effective_to AS VARCHAR)
		FROM market_board_membership
		WHERE effective_from <= CAST(? AS DATE)
		  AND (effective_to IS NULL OR effective_to > CAST(? AS DATE))
		ORDER BY board_instrument_id, member_instrument_id`, date, date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []sectorMembership{}
	for rows.Next() {
		var item sectorMembership
		var effectiveTo sql.NullString
		if err := rows.Scan(&item.BoardID, &item.MemberID, &item.EffectiveFrom, &effectiveTo); err != nil {
			return nil, err
		}
		item.EffectiveTo = effectiveTo.String
		out = append(out, item)
	}
	return out, rows.Err()
}

func (w *Workbench) aggregateSectorRows(
	ctx context.Context, date, boardType string, boards []sectorBoardMeta,
	boardInstruments map[int64]marketInstrument, memberships []sectorMembership,
) ([]sectorRow, error) {
	membersByBoard := map[int64][]int64{}
	var memberIDs []int64
	for _, membership := range memberships {
		membersByBoard[membership.BoardID] = append(membersByBoard[membership.BoardID], membership.MemberID)
		memberIDs = append(memberIDs, membership.MemberID)
	}
	memberIDs = uniqueInt64s(memberIDs)
	if len(memberIDs) == 0 {
		return []sectorRow{}, nil
	}
	instruments, err := w.duckInstrumentsByIDs(ctx, memberIDs)
	if err != nil {
		return nil, err
	}
	bars, err := w.sectorBarsByIDs(ctx, date, memberIDs)
	if err != nil {
		return nil, err
	}
	limitUp, limitDown, err := w.sectorLimitSets(ctx, date)
	if err != nil {
		return nil, err
	}
	dragon, err := w.sectorDragonSet(ctx, date)
	if err != nil {
		return nil, err
	}
	out := []sectorRow{}
	for _, board := range boards {
		members := membersByBoard[board.ID]
		if len(members) == 0 {
			continue
		}
		row := sectorRow{
			BoardCode: board.Code, BoardName: board.Name, BoardType: boardType,
			Members: len(members), Gaps: []string{},
		}
		for _, memberID := range members {
			if instrument, ok := instruments[memberID]; ok && instrument.LifecycleStatus == "active" {
				row.ActiveMembers++
			}
			if bar, ok := bars[memberID]; ok && bar.Close != nil && *bar.Close > 0 {
				row.WithBar++
			}
			if bar, ok := bars[memberID]; ok && bar.Turnover != nil {
				row.WithTurnover++
			}
			if limitUp[memberID] {
				row.LimitUp++
			}
			if limitDown[memberID] {
				row.LimitDown++
			}
			if dragon[memberID] {
				row.DragonTiger++
			}
		}
		row.PriceRatio = ratio4(row.WithBar, row.Members)
		row.TurnoverRatio = ratio4(row.WithTurnover, row.Members)
		if row.Members == 0 {
			row.Gaps = append(row.Gaps, "无在效成分")
		}
		if row.Members > 0 && row.PriceRatio < 0.95 {
			row.Gaps = append(row.Gaps, fmt.Sprintf("价格覆盖 %.2f%% 低于阈值", row.PriceRatio*100))
		}
		if row.Members > 0 && row.TurnoverRatio < 0.95 {
			row.Gaps = append(row.Gaps, fmt.Sprintf("成交额覆盖 %.2f%% 低于阈值", row.TurnoverRatio*100))
		}
		out = append(out, row)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Members != out[j].Members {
			return out[i].Members > out[j].Members
		}
		return out[i].BoardCode < out[j].BoardCode
	})
	return out, nil
}

func (w *Workbench) sectorBarsByIDs(ctx context.Context, date string, ids []int64) (map[int64]marketBarRow, error) {
	out := map[int64]marketBarRow{}
	ids = uniqueInt64s(ids)
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(ids)+1)
	for _, id := range ids {
		args = append(args, id)
	}
	args = append(args, date)
	rows, err := w.store.OLAP.DB.QueryContext(ctx, `SELECT CAST(instrument_id AS BIGINT), close,
		turnover, COALESCE(channel, ''), fetched_at
		FROM market_bar WHERE instrument_id IN (`+placeholderList(len(ids))+`)
		  AND freq = 'day' AND bar_date = CAST(? AS DATE)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var closeValue, turnover sql.NullFloat64
		var channel sql.NullString
		var fetched sql.NullTime
		if err := rows.Scan(&id, &closeValue, &turnover, &channel, &fetched); err != nil {
			return nil, err
		}
		bar := marketBarRow{InstrumentID: id, Date: date, Channel: channel.String}
		if closeValue.Valid {
			v := closeValue.Float64
			bar.Close = &v
		}
		if turnover.Valid {
			v := turnover.Float64
			bar.Turnover = &v
		}
		if fetched.Valid {
			bar.FetchedAt = nowISO(fetched.Time)
		}
		out[id] = bar
	}
	return out, rows.Err()
}

func (w *Workbench) sectorLimitSets(ctx context.Context, date string) (map[int64]bool, map[int64]bool, error) {
	rows, err := w.store.OLAP.DB.QueryContext(ctx, `SELECT CAST(instrument_id AS BIGINT), event_type
		FROM market_limit_event WHERE trade_date = CAST(? AS DATE)`, date)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	up, down := map[int64]bool{}, map[int64]bool{}
	for rows.Next() {
		var id int64
		var eventType string
		if err := rows.Scan(&id, &eventType); err != nil {
			return nil, nil, err
		}
		if eventType == "up" {
			up[id] = true
		}
		if eventType == "down" {
			down[id] = true
		}
	}
	return up, down, rows.Err()
}

func (w *Workbench) sectorDragonSet(ctx context.Context, date string) (map[int64]bool, error) {
	rows, err := w.store.OLAP.DB.QueryContext(ctx, `SELECT DISTINCT CAST(instrument_id AS BIGINT)
		FROM market_dragon_tiger_entry WHERE trade_date = CAST(? AS DATE) AND instrument_id IS NOT NULL`, date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func (w *Workbench) sectorConceptRows(ctx context.Context, date string) ([]sectorRow, any, []string, error) {
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT id, instrument_id, COALESCE(name, '')
		FROM market_concept WHERE status = 'active' AND source = 'hithink'`)
	if err != nil {
		return nil, nil, nil, err
	}
	type concept struct {
		ID           int64
		InstrumentID int64
		Name         string
	}
	var concepts []concept
	var boardIDs []int64
	for rows.Next() {
		var item concept
		if err := rows.Scan(&item.ID, &item.InstrumentID, &item.Name); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		concepts = append(concepts, item)
		boardIDs = append(boardIDs, item.InstrumentID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, nil, err
	}
	boardInstruments, err := w.duckInstrumentsByIDs(ctx, boardIDs)
	if err != nil {
		return nil, nil, nil, err
	}
	snapshotByConcept, cutoff, err := w.latestConceptSnapshots(ctx, date)
	if err != nil {
		return nil, nil, nil, err
	}
	activeConcepts := map[int64]bool{}
	for _, item := range concepts {
		activeConcepts[item.ID] = true
	}
	for conceptID := range snapshotByConcept {
		if !activeConcepts[conceptID] {
			delete(snapshotByConcept, conceptID)
		}
	}
	var snapshotIDs []int64
	for _, snapshotID := range snapshotByConcept {
		snapshotIDs = append(snapshotIDs, snapshotID)
	}
	membersBySnapshot, err := w.conceptSnapshotMembers(ctx, snapshotIDs)
	if err != nil {
		return nil, nil, nil, err
	}
	var allMemberIDs []int64
	for _, ids := range membersBySnapshot {
		allMemberIDs = append(allMemberIDs, ids...)
	}
	allMemberIDs = uniqueInt64s(allMemberIDs)
	memberInstruments, err := w.duckInstrumentsByIDs(ctx, allMemberIDs)
	if err != nil {
		return nil, nil, nil, err
	}
	bars, err := w.sectorBarsByIDs(ctx, date, allMemberIDs)
	if err != nil {
		return nil, nil, nil, err
	}
	up, down, err := w.sectorLimitSets(ctx, date)
	if err != nil {
		return nil, nil, nil, err
	}
	dragon, err := w.sectorDragonSet(ctx, date)
	if err != nil {
		return nil, nil, nil, err
	}
	boards := make([]sectorBoardMeta, 0, len(concepts))
	for _, item := range concepts {
		board := sectorBoardMeta{ID: item.InstrumentID, Type: "concept"}
		if instrument, ok := boardInstruments[item.InstrumentID]; ok {
			board.Code, board.Name = instrument.Code, instrument.Name
		} else {
			board.Name = item.Name
		}
		boards = append(boards, board)
	}
	memberships := []sectorMembership{}
	for conceptIndex, item := range concepts {
		snapshotID := snapshotByConcept[item.ID]
		if snapshotID == 0 {
			continue
		}
		boardID := boards[conceptIndex].ID
		for _, memberID := range membersBySnapshot[snapshotID] {
			memberships = append(memberships, sectorMembership{BoardID: boardID, MemberID: memberID})
		}
	}
	// Concept aggregation uses the same facts; boardInstrument metadata is already loaded.
	_ = memberInstruments
	rowsOut := []sectorRow{}
	for _, board := range boards {
		var memberIDs []int64
		for _, membership := range memberships {
			if membership.BoardID == board.ID {
				memberIDs = append(memberIDs, membership.MemberID)
			}
		}
		if len(memberIDs) == 0 {
			continue
		}
		row := sectorRow{
			BoardCode: board.Code, BoardName: board.Name, BoardType: "concept",
			Members: len(memberIDs), Gaps: []string{},
		}
		for _, memberID := range memberIDs {
			if instrument, ok := memberInstruments[memberID]; ok && instrument.LifecycleStatus == "active" {
				row.ActiveMembers++
			}
			if bar, ok := bars[memberID]; ok && bar.Close != nil && *bar.Close > 0 {
				row.WithBar++
			}
			if bar, ok := bars[memberID]; ok && bar.Turnover != nil {
				row.WithTurnover++
			}
			if up[memberID] {
				row.LimitUp++
			}
			if down[memberID] {
				row.LimitDown++
			}
			if dragon[memberID] {
				row.DragonTiger++
			}
		}
		row.PriceRatio = ratio4(row.WithBar, row.Members)
		row.TurnoverRatio = ratio4(row.WithTurnover, row.Members)
		if row.PriceRatio < 0.95 {
			row.Gaps = append(row.Gaps, fmt.Sprintf("价格覆盖 %.2f%% 低于阈值", row.PriceRatio*100))
		}
		if row.TurnoverRatio < 0.95 {
			row.Gaps = append(row.Gaps, fmt.Sprintf("成交额覆盖 %.2f%% 低于阈值", row.TurnoverRatio*100))
		}
		rowsOut = append(rowsOut, row)
	}
	sort.SliceStable(rowsOut, func(i, j int) bool {
		if rowsOut[i].Members != rowsOut[j].Members {
			return rowsOut[i].Members > rowsOut[j].Members
		}
		return rowsOut[i].BoardCode < rowsOut[j].BoardCode
	})
	withSnapshot := len(snapshotByConcept)
	memberRows := 0
	for _, row := range rowsOut {
		memberRows += row.Members
	}
	conceptData := map[string]any{
		"catalog_count": len(concepts), "boards_with_members": len(rowsOut),
		"member_rows": memberRows, "catalog_only": len(rowsOut) == 0,
		"with_snapshot": withSnapshot, "snapshot_cutoff": cutoff,
	}
	gaps := []string{}
	return rowsOut, conceptData, gaps, nil
}

func (w *Workbench) latestConceptSnapshots(ctx context.Context, date string) (map[int64]int64, string, error) {
	cutoff := date + "T23:59:59+08:00"
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT concept_id, id, available_at,
		COALESCE(effective_date, '') FROM market_concept_snapshot
		ORDER BY available_at DESC, id DESC`)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := map[int64]int64{}
	cutoffTime, _ := time.Parse(time.RFC3339, cutoff)
	for rows.Next() {
		var conceptID, snapshotID sql.NullInt64
		var available, effective sql.NullString
		if err := rows.Scan(&conceptID, &snapshotID, &available, &effective); err != nil {
			return nil, "", err
		}
		if _, ok := out[conceptID.Int64]; ok {
			continue
		}
		availableTime, err := time.Parse(time.RFC3339Nano, isoOrEmpty(available.String))
		if err != nil || (!cutoffTime.IsZero() && availableTime.After(cutoffTime)) {
			continue
		}
		if effective.String != "" && effective.String > date {
			continue
		}
		out[conceptID.Int64] = snapshotID.Int64
	}
	return out, cutoff, rows.Err()
}

func (w *Workbench) conceptSnapshotMembers(ctx context.Context, snapshotIDs []int64) (map[int64][]int64, error) {
	out := map[int64][]int64{}
	snapshotIDs = uniqueInt64s(snapshotIDs)
	if len(snapshotIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(snapshotIDs))
	for index, id := range snapshotIDs {
		args[index] = id
	}
	rows, err := w.store.OLAP.DB.QueryContext(ctx, `SELECT CAST(snapshot_id AS BIGINT),
		CAST(member_instrument_id AS BIGINT) FROM market_concept_snapshot_member
		WHERE snapshot_id IN (`+placeholderList(len(snapshotIDs))+`)
		ORDER BY snapshot_id, member_instrument_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var snapshotID, memberID int64
		if err := rows.Scan(&snapshotID, &memberID); err != nil {
			return nil, err
		}
		out[snapshotID] = append(out[snapshotID], memberID)
	}
	return out, rows.Err()
}

func (w *Workbench) sectorProxies(ctx context.Context, date string) (map[string]any, error) {
	var up, down, dragon int
	err := w.store.OLAP.DB.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM market_limit_event WHERE trade_date = CAST(? AS DATE) AND event_type = 'up'),
		(SELECT COUNT(*) FROM market_limit_event WHERE trade_date = CAST(? AS DATE) AND event_type = 'down'),
		(SELECT COUNT(*) FROM market_dragon_tiger_entry WHERE trade_date = CAST(? AS DATE))`,
		date, date, date).Scan(&up, &down, &dragon)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"date": date, "limit_up": up, "limit_down": down, "dragon_tiger": dragon,
		"note": "交易活跃度代理，不代表资金净流入",
	}, nil
}

func (w *Workbench) sectors(_ http.ResponseWriter, r *http.Request) (any, error) {
	date := strings.TrimSpace(r.URL.Query().Get("date"))
	if date != "" && !validDate(date) {
		return nil, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
	}
	radar, err := w.buildSectorRadar(r.Context(), date)
	if err != nil {
		return nil, err
	}
	cells := []sectorCell{}
	for _, row := range append(append([]sectorRow{}, radar.Industries...), radar.ConceptBoards...) {
		gaps := append([]string{}, row.Gaps...)
		status := "evaluable"
		if row.Members == 0 {
			status = "unevaluable"
			gaps = append(gaps, "目录有板块但没有成分")
		} else if row.WithBar == 0 {
			status = "unevaluable"
			gaps = append(gaps, "成分没有当日日线")
		} else if row.PriceRatio < 0.95 {
			status = "partial"
			gaps = append(gaps, fmt.Sprintf("成分日线覆盖 %.2f%%，低于 95%%", row.PriceRatio*100))
		}
		cells = append(cells, sectorCell{
			BoardCode: row.BoardCode, BoardName: row.BoardName, BoardType: row.BoardType,
			Members: row.Members, WithBar: row.WithBar, PriceRatio: row.PriceRatio,
			Status: status, Gaps: gaps,
		})
	}
	summary := map[string]int{"total": len(cells)}
	for _, cell := range cells {
		summary[cell.Status]++
	}
	gaps := append([]string{}, radar.Gaps...)
	if data, ok := radar.Concepts.(map[string]any); ok && asBool(data["catalog_only"]) {
		gaps = append(gaps, "概念板块没有目标日可用的成分快照，本期只有行业参与评估")
	}
	return sectorCoverageView{
		Date: radar.Date, PrevOpen: radar.PrevOpen, Cells: cells, Summary: summary, Gaps: gaps,
		Excluded: []string{"资金流：首期不取数、不展示，也不作为筛选或入池条件"},
	}, nil
}

func (w *Workbench) sectorMembers(_ http.ResponseWriter, r *http.Request) (any, error) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" {
		return nil, httpserver.BadRequest("code 必须提供")
	}
	date := strings.TrimSpace(r.URL.Query().Get("date"))
	if date != "" && !validDate(date) {
		return nil, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
	}
	return w.buildSectorMembers(r.Context(), code, date)
}

func (w *Workbench) buildSectorMembers(ctx context.Context, boardCode, requested string) (map[string]any, error) {
	date, err := w.resolveSectorDate(ctx, requested)
	if err != nil {
		return nil, err
	}
	if date == "" {
		return nil, httpserver.Conflict("没有可用日线，无法确定目标日")
	}
	conceptRows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT id, instrument_id
		FROM market_concept WHERE status = 'active' AND source = 'hithink'`)
	if err != nil {
		return nil, err
	}
	type concept struct {
		id, instrumentID int64
	}
	var concepts []concept
	var conceptInstruments []int64
	for conceptRows.Next() {
		var item concept
		if err := conceptRows.Scan(&item.id, &item.instrumentID); err != nil {
			conceptRows.Close()
			return nil, err
		}
		concepts = append(concepts, item)
		conceptInstruments = append(conceptInstruments, item.instrumentID)
	}
	conceptRows.Close()
	instrumentMap, err := w.duckInstrumentsByIDs(ctx, conceptInstruments)
	if err != nil {
		return nil, err
	}
	for _, item := range concepts {
		if instrument, ok := instrumentMap[item.instrumentID]; ok && instrument.Code == boardCode {
			return w.buildConceptMembers(ctx, boardCode, instrument.Name, item.id, date)
		}
	}
	boards, err := w.sqliteBoards(ctx, "")
	if err != nil {
		return nil, err
	}
	var board *sectorBoardMeta
	for index := range boards {
		if boards[index].Code == boardCode {
			board = &boards[index]
			break
		}
	}
	if board == nil {
		return map[string]any{
			"board_code": boardCode, "board_name": boardCode, "board_type": "unknown",
			"date": date, "status": "unknown", "members": []any{},
			"summary": map[string]int{"total": 0, "with_bar": 0, "with_turnover": 0, "missing": 0},
			"gaps":    []string{"未知板块或未启用"}, "notes": []string{},
		}, nil
	}
	memberships, err := w.sectorMemberships(ctx, date)
	if err != nil {
		return nil, err
	}
	var memberIDs []int64
	memberMeta := map[int64]sectorMembership{}
	for _, membership := range memberships {
		if membership.BoardID == board.ID {
			memberIDs = append(memberIDs, membership.MemberID)
			memberMeta[membership.MemberID] = membership
		}
	}
	if len(memberIDs) == 0 {
		return map[string]any{
			"board_code": boardCode, "board_name": board.Name, "board_type": board.Type,
			"date": date, "status": "catalog_only", "members": []any{},
			"summary": map[string]int{"total": 0, "with_bar": 0, "with_turnover": 0, "missing": 0},
			"gaps":    []string{"目录可见，但目标日没有在效成分"},
			"notes":   []string{"不复用其它日期的成分，避免把当前目录当成历史成分"},
		}, nil
	}
	instruments, err := w.duckInstrumentsByIDs(ctx, memberIDs)
	if err != nil {
		return nil, err
	}
	bars, err := w.sectorBarsByIDs(ctx, date, memberIDs)
	if err != nil {
		return nil, err
	}
	industryBoards := map[int64]sectorBoardMeta{}
	for _, item := range boards {
		if item.Type == "industry" {
			industryBoards[item.ID] = item
		}
	}
	sharedBoards := map[int64][]map[string]any{}
	for _, membership := range memberships {
		if membership.BoardID == board.ID || !containsInt64(mapKeysInt64(industryBoards), membership.BoardID) {
			continue
		}
		other := industryBoards[membership.BoardID]
		sharedBoards[membership.MemberID] = append(sharedBoards[membership.MemberID],
			map[string]any{"code": other.Code, "name": other.Name})
	}
	list := make([]map[string]any, 0, len(memberIDs))
	withBar, withTurnover := 0, 0
	for _, id := range memberIDs {
		instrument := instruments[id]
		bar := bars[id]
		hasBar := bar.Close != nil && *bar.Close > 0
		if hasBar {
			withBar++
		}
		if bar.Turnover != nil {
			withTurnover++
		}
		shared := sharedBoards[id]
		if shared == nil {
			shared = []map[string]any{}
		}
		list = append(list, map[string]any{
			"code": instrument.Code, "name": instrument.Name, "kind": instrument.Kind,
			"effective_from": memberMeta[id].EffectiveFrom,
			"effective_to":   nilIfEmpty(memberMeta[id].EffectiveTo),
			"has_bar":        hasBar, "close": bar.Close, "turnover": bar.Turnover,
			"channel": nilIfEmpty(bar.Channel), "fetched_at": nilIfEmpty(bar.FetchedAt),
			"shared_with_boards": len(shared), "shared_boards": shared,
		})
	}
	gaps := []string{}
	if len(list)-withBar > 0 {
		gaps = append(gaps, fmt.Sprintf("%d 只成分缺少 %s 日线", len(list)-withBar, date))
	}
	if len(list) > 0 && ratio4(withBar, len(list)) < 0.95 {
		gaps = append(gaps, fmt.Sprintf("价格覆盖 %.2f%% 低于阈值", float64(withBar)/float64(len(list))*100))
	}
	return map[string]any{
		"board_code": boardCode, "board_name": board.Name, "board_type": board.Type,
		"date": date, "status": "ok", "members": list,
		"summary": map[string]int{
			"total": len(list), "with_bar": withBar, "with_turnover": withTurnover,
			"missing": len(list) - withBar,
		},
		"gaps": gaps,
		"notes": []string{
			"成分按目标日有效期筛选；分母是当前目录下的有效成分，不是目标日历史成分快照。",
			"来源通道与抓取时点是本地入库证据，不能证明厂商首次可得时点。",
			"shared_with_boards 表示同一目标日还属于其它行业板块的数量；展示时按板块分别统计，不合并加总。",
		},
	}, nil
}

func (w *Workbench) buildConceptMembers(ctx context.Context, code, boardName string, conceptID int64, date string) (map[string]any, error) {
	snapshotID, available, observed, err := w.conceptSnapshotAsOf(ctx, conceptID, date)
	if err != nil {
		return nil, err
	}
	if snapshotID == 0 {
		return map[string]any{
			"board_code": code, "board_name": boardName, "board_type": "concept",
			"date": date, "status": "catalog_only", "members": []any{},
			"summary": map[string]int{"total": 0, "with_bar": 0, "with_turnover": 0, "missing": 0},
			"gaps":    []string{fmt.Sprintf("%s 截止前没有该概念的成分快照，按缺成分处理", date)},
			"notes":   []string{"概念成分按入库可得时点选快照；没有快照就报缺，不回退当前成分。"},
		}, nil
	}
	members, err := w.conceptSnapshotMembers(ctx, []int64{snapshotID})
	if err != nil {
		return nil, err
	}
	memberIDs := members[snapshotID]
	instruments, err := w.duckInstrumentsByIDs(ctx, memberIDs)
	if err != nil {
		return nil, err
	}
	bars, err := w.sectorBarsByIDs(ctx, date, memberIDs)
	if err != nil {
		return nil, err
	}
	industryBoards, err := w.sqliteBoards(ctx, "industry")
	if err != nil {
		return nil, err
	}
	industryByID := map[int64]sectorBoardMeta{}
	for _, item := range industryBoards {
		industryByID[item.ID] = item
	}
	allMemberships, err := w.sectorMemberships(ctx, date)
	if err != nil {
		return nil, err
	}
	shared := map[int64][]map[string]any{}
	for _, membership := range allMemberships {
		if _, ok := industryByID[membership.BoardID]; !ok {
			continue
		}
		board := industryByID[membership.BoardID]
		shared[membership.MemberID] = append(shared[membership.MemberID],
			map[string]any{"code": board.Code, "name": board.Name})
	}
	list := make([]map[string]any, 0, len(memberIDs))
	withBar, withTurnover := 0, 0
	for _, id := range memberIDs {
		instrument := instruments[id]
		bar := bars[id]
		hasBar := bar.Close != nil && *bar.Close > 0
		if hasBar {
			withBar++
		}
		if bar.Turnover != nil {
			withTurnover++
		}
		sharedBoards := shared[id]
		if sharedBoards == nil {
			sharedBoards = []map[string]any{}
		}
		list = append(list, map[string]any{
			"code": instrument.Code, "name": instrument.Name, "kind": instrument.Kind,
			"effective_from": dateOfTimestamp(available), "effective_to": nil,
			"has_bar": hasBar, "close": bar.Close, "turnover": bar.Turnover,
			"channel": nilIfEmpty(bar.Channel), "fetched_at": nilIfEmpty(bar.FetchedAt),
			"shared_with_boards": len(sharedBoards), "shared_boards": sharedBoards,
		})
	}
	gaps := []string{}
	if len(list)-withBar > 0 {
		gaps = append(gaps, fmt.Sprintf("%d 只成分缺少 %s 日线", len(list)-withBar, date))
	}
	return map[string]any{
		"board_code": code, "board_name": boardName, "board_type": "concept",
		"date": date, "status": "ok", "members": list,
		"summary": map[string]int{
			"total": len(list), "with_bar": withBar, "with_turnover": withTurnover,
			"missing": len(list) - withBar,
		},
		"gaps": gaps,
		"notes": []string{
			fmt.Sprintf("成分来自 %s 入库的不可变快照（观测时点 %s），不是当前名单。", available, observed),
			"来源通道与抓取时点是本地入库证据，不能证明厂商首次可得时点。",
		},
	}, nil
}

func (w *Workbench) conceptSnapshotAsOf(ctx context.Context, conceptID int64, date string) (int64, string, string, error) {
	cutoff, _ := time.Parse(time.RFC3339, date+"T23:59:59+08:00")
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT id, available_at, observed_at,
		COALESCE(effective_date, '') FROM market_concept_snapshot
		WHERE concept_id = ? ORDER BY available_at DESC, id DESC`, conceptID)
	if err != nil {
		return 0, "", "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id sql.NullInt64
		var available, observed, effective sql.NullString
		if err := rows.Scan(&id, &available, &observed, &effective); err != nil {
			return 0, "", "", err
		}
		if effective.String != "" && effective.String > date {
			continue
		}
		availableTime, err := time.Parse(time.RFC3339Nano, isoOrEmpty(available.String))
		if err != nil || (!cutoff.IsZero() && availableTime.After(cutoff)) {
			continue
		}
		return id.Int64, available.String, observed.String, nil
	}
	return 0, "", "", rows.Err()
}

func (w *Workbench) sectorsAnalyze(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	var body map[string]any
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return 0, nil, err
	}
	date := asString(body["date"])
	if !validDate(date) {
		return 0, nil, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
	}
	if _, ok := body["agent_ids"]; ok {
		return 0, nil, httpserver.BadRequest("AGENT_BINDING_MOVED：板块分析由哪个 Agent 执行已在任务页配置，业务页不再接受 agent_ids")
	}
	agentIDs, err := w.readSectorTaskAgents(r.Context())
	if err != nil {
		return 0, nil, err
	}
	if len(agentIDs) == 0 {
		return 0, nil, httpserver.BadRequest("AGENT_NOT_BOUND：板块分析任务还没有绑定 Agent，请到任务页配置后再运行")
	}
	versions, err := w.latestAgentVersions(r.Context(), agentIDs)
	if err != nil {
		return 0, nil, err
	}
	versionIDs := make([]string, 0, len(versions))
	for _, version := range versions {
		versionIDs = append(versionIDs, version.VersionID)
	}
	key := sectorBusinessKey(date, versionIDs)
	existing, err := w.findSectorRun(r.Context(), date, key)
	if err != nil {
		return 0, nil, err
	}
	if existing != nil {
		view := sectorRunViewFromArtifact(existing, date, true)
		return http.StatusCreated, view, nil
	}
	if result, called, err := w.callTrigger(r.Context(), "sectors.analyze", map[string]any{
		"date": date, "agent_ids": agentIDs,
	}); err != nil {
		return 0, nil, err
	} else if called {
		if value := triggerMap(result); value != nil {
			return http.StatusCreated, value, nil
		}
	}
	slots := map[string]any{}
	branches := []map[string]any{}
	for _, version := range versions {
		slots[version.VersionID] = map[string]any{
			"agent_id": version.AgentID, "agent_version_id": version.VersionID,
			"version_no": version.VersionNo, "status": "queued", "attempts": 0,
			"output": nil, "error": nil, "model": nil, "updated_at": nowISO(w.now()),
		}
		branches = append(branches, map[string]any{
			"agent_id": version.AgentID, "version_no": version.VersionNo,
			"status": "queued", "output": nil, "error": nil,
		})
	}
	artifact := map[string]any{"kind": branchArtifactKind, "business_key": key, "slots": slots}
	forDate, err := w.duckNextOpenDay(r.Context(), date)
	if err != nil {
		return 0, nil, err
	}
	runID, _, err := w.insertRun(r.Context(), insertRunInput{
		JobCode: "workbench_sector_analysis", JobName: "板块分析与筛选", JobType: "analysis",
		TargetDate: date, TriggerKind: "manual", Status: "queued",
		ScopeKey: "global", PipelineProtocol: pipelineSchema, SideEffectPolicy: "none",
		Artifacts: []any{artifact},
		RunSnapshot: map[string]any{
			"facts": map[string]any{"target_date": date, "for_date": nilIfEmpty(forDate)},
		},
		Gaps: []string{},
	})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, map[string]any{
		"run_id": strconvFormat(runID), "date": date, "status": "queued",
		"summary":  map[string]int{"total": len(branches), "success": 0, "failed": 0},
		"branches": branches, "gaps": []string{}, "reused": false,
	}, nil
}

type agentVersionInfo struct {
	AgentID   string
	VersionID string
	VersionNo int64
}

func (w *Workbench) readSectorTaskAgents(ctx context.Context) ([]string, error) {
	var raw string
	err := w.store.OLTP.Reader.QueryRowContext(ctx,
		"SELECT COALESCE(config, '{}') FROM job_definition WHERE code = 'workbench_sector_analysis'").Scan(&raw)
	if err == sql.ErrNoRows {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	text, err := w.resolveText(raw)
	if err != nil {
		return nil, err
	}
	var config map[string]any
	_ = json.Unmarshal([]byte(text), &config)
	return stringSlice(config["agents"]), nil
}

func (w *Workbench) latestAgentVersions(ctx context.Context, agentIDs []string) ([]agentVersionInfo, error) {
	out := make([]agentVersionInfo, 0, len(agentIDs))
	for _, agentID := range agentIDs {
		var versionID, versionNo sql.NullInt64
		err := w.store.OLTP.Reader.QueryRowContext(ctx, `SELECT id, COALESCE(version_no, 0)
			FROM agent_version WHERE agent_id = ? ORDER BY version_no DESC, id DESC LIMIT 1`, agentID,
		).Scan(&versionID, &versionNo)
		if err == sql.ErrNoRows {
			out = append(out, agentVersionInfo{AgentID: agentID, VersionID: agentID, VersionNo: 0})
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, agentVersionInfo{
			AgentID: agentID, VersionID: strconvFormat(versionID.Int64), VersionNo: versionNo.Int64,
		})
	}
	return out, nil
}

func sectorBusinessKey(date string, versionIDs []string) string {
	sorted := append([]string{}, versionIDs...)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, ",")))
	return "workbench_sector_analysis:" + date + ":" + hex.EncodeToString(sum[:])[:12]
}

func (w *Workbench) findSectorRun(ctx context.Context, date, key string) (*jobRun, error) {
	runs, err := w.loadRuns(ctx, "d.code = ? AND r.target_date = ?", "workbench_sector_analysis", date)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		artifact := findArtifact(run.Artifacts, branchArtifactKind)
		if artifact != nil && asString(artifact["business_key"]) == key {
			return run, nil
		}
	}
	return nil, nil
}

func sectorRunViewFromArtifact(run *jobRun, date string, reused bool) map[string]any {
	artifact := findArtifact(run.Artifacts, branchArtifactKind)
	slots := asMap(artifact["slots"])
	branches := []map[string]any{}
	success, failed := 0, 0
	for _, key := range sortedMapKeys(slots) {
		slot := asMap(slots[key])
		status := asString(slot["status"])
		if status == "success" {
			success++
		}
		if status == "failed" {
			failed++
		}
		branches = append(branches, map[string]any{
			"agent_id": asString(slot["agent_id"]), "version_no": asInt(slot["version_no"]),
			"status": status, "output": slot["output"], "error": nilIfEmpty(asString(slot["error"])),
			"model": slot["model"],
		})
	}
	status := run.Status
	if status == "" {
		status = "queued"
	}
	return map[string]any{
		"run_id": strconvFormat(run.ID), "date": date, "status": status,
		"summary":  map[string]int{"total": len(branches), "success": success, "failed": failed},
		"branches": branches, "gaps": ensureNonNilStrings(run.Gaps), "reused": reused,
	}
}

func (w *Workbench) sectorsRuns(_ http.ResponseWriter, r *http.Request) (any, error) {
	date := strings.TrimSpace(r.URL.Query().Get("date"))
	forDate := strings.TrimSpace(r.URL.Query().Get("for_date"))
	for _, value := range []string{date, forDate} {
		if value != "" && !validDate(value) {
			return nil, httpserver.BadRequest("date/for_date 必须是 YYYY-MM-DD")
		}
	}
	limit := 10
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if parsed, err := strconvAtoi(raw); err == nil {
			limit = minInt(maxInt(parsed, 1), 50)
		}
	}
	query := jobRunSelect + " WHERE d.code = 'workbench_sector_analysis'"
	args := []any{}
	if date != "" {
		query += " AND r.target_date = ?"
		args = append(args, date)
	}
	query += " ORDER BY r.id DESC LIMIT ?"
	args = append(args, 200)
	runs, err := w.loadRunsQuery(r.Context(), query, args...)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, run := range runs {
		if forDate != "" && runSnapshotForDate(run.RunSnapshot) != forDate {
			continue
		}
		artifact := findArtifact(run.Artifacts, branchArtifactKind)
		branches := []map[string]any{}
		for _, key := range sortedMapKeys(asMap(artifact["slots"])) {
			slot := asMap(asMap(artifact["slots"])[key])
			branches = append(branches, map[string]any{
				"agent_id": asString(slot["agent_id"]), "version_no": asInt(slot["version_no"]),
				"status": asString(slot["status"]), "output": slot["output"],
				"error": nilIfEmpty(asString(slot["error"])), "model": slot["model"],
			})
		}
		out = append(out, map[string]any{
			"run_id": strconvFormat(run.ID), "date": run.TargetDate,
			"for_date": nilIfEmpty(runSnapshotForDate(run.RunSnapshot)),
			"status":   run.Status, "created_at": isoOrEmpty(run.CreatedAt),
			"branches": branches,
		})
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (w *Workbench) sectorsResumePool(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := w.requireWrite(); err != nil {
		return nil, err
	}
	runID, err := parseID(r.PathValue("runId"))
	if err != nil {
		return nil, httpserver.BadRequest("runId 必须是数字")
	}
	if result, called, err := w.callTrigger(r.Context(), "sectors.resume_pool", map[string]any{
		"run_id": strconvFormat(runID),
	}); err != nil {
		return nil, err
	} else if called {
		if value := triggerMap(result); value != nil {
			return value, nil
		}
	}
	return w.backfillSectorPool(r.Context(), runID)
}

func (w *Workbench) backfillSectorPool(ctx context.Context, runID int64) (map[string]any, error) {
	run, err := w.loadRunByID(ctx, runID, []string{"workbench_sector_analysis"})
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "RUN_NOT_FOUND", Message: "板块运行不存在"}
	}
	// Staged runs publish receipts and entries atomically; the legacy artifact
	// backfill must never turn a staged replay or partial result into new entries.
	if run.PipelineProtocol == evidenceSchema || run.SideEffectPolicy == "none" ||
		asBool(run.RunSnapshot["simulation"]) || asBool(run.RunSnapshot["shadow_product"]) || run.SessionPhase == "intraday" {
		return map[string]any{"patched_slots": 0, "entries": []any{}}, nil
	}
	artifact := findArtifact(run.Artifacts, branchArtifactKind)
	if artifact == nil {
		return map[string]any{"patched_slots": 0, "entries": []any{}}, nil
	}
	slots := asMap(artifact["slots"])
	entries := []map[string]any{}
	patched := 0
	for _, key := range sortedMapKeys(slots) {
		slot := asMap(slots[key])
		output := asMap(slot["output"])
		picks := asSlice(output["instruments"])
		if len(picks) == 0 {
			continue
		}
		known := map[string]bool{}
		for _, item := range asSlice(output["pool_results"]) {
			known[asString(asMap(item)["code"])] = true
		}
		var added []any
		for _, item := range picks {
			pick := asMap(item)
			code := asString(pick["code"])
			if code == "" || known[code] {
				continue
			}
			result, err := w.addPoolEntry(ctx, addPoolEntryInput{
				InstrumentCode: code, AgentID: asString(slot["agent_id"]),
				AgentVersionID: asString(slot["agent_version_id"]),
				SourceRunID:    strconvFormat(run.ID), BoardCode: asString(pick["sector_code"]),
				EntryDate: run.TargetDate, Evidence: strings.Join(stringSlice(pick["evidence"]), " · "),
				Invalidation:      asString(pick["invalidation"]),
				RequireInArtifact: false, EnforceDailyLimit: true,
			})
			if err != nil {
				return nil, err
			}
			value := map[string]any{
				"code": code, "pooled": result.ID != "", "idempotent": result.Idempotent,
				"reason": result.RejectedReason,
			}
			added = append(added, value)
			entries = append(entries, map[string]any{
				"agent_version_id": asString(slot["agent_version_id"]),
				"code":             code, "pooled": result.ID != "", "idempotent": result.Idempotent,
				"reason": result.RejectedReason,
			})
		}
		if len(added) > 0 {
			output["pool_results"] = append(asSlice(output["pool_results"]), added...)
			slot["output"] = output
			slot["status"] = "success"
			slots[key] = slot
			patched++
		}
	}
	artifact["slots"] = slots
	if patched > 0 {
		if err := w.updateRunArtifacts(ctx, run.ID, run.Artifacts); err != nil {
			return nil, err
		}
	}
	return map[string]any{"patched_slots": patched, "entries": entries}, nil
}

func mapKeysInt64(values map[int64]sectorBoardMeta) []int64 {
	keys := make([]int64, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

func containsInt64(values []int64, target int64) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

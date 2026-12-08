package market

import (
	"context"
	"database/sql"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"hi-stock/backend/internal/httpserver"
)

var boardTypes = []string{"industry", "concept", "region", "special"}

type boardBase struct {
	ID        int64
	Code      string
	Name      string
	BoardType string
	UpdatedAt *string
}

type boardListRow struct {
	Code             string   `json:"code"`
	Name             string   `json:"name"`
	BoardType        string   `json:"board_type"`
	SourceUpdatedAt  *string  `json:"source_updated_at"`
	Last             *float64 `json:"last"`
	QuoteTime        *string  `json:"quote_time"`
	ConstituentCount int64    `json:"constituent_count"`
	PoolIntersection int64    `json:"pool_intersection"`
}

func (a *API) boards(r *http.Request) (any, error) {
	q := queryMap(r)
	boardType := strings.TrimSpace(firstQuery(q, "type"))
	if boardType != "" && !containsString(boardTypes, boardType) {
		return nil, httpserver.BadRequest("type 必须是 " + strings.Join(boardTypes, "/"))
	}
	limit, err := parseQueryInt(firstQuery(q, "limit"), 200, 1, 500, "limit")
	if err != nil {
		return nil, httpserver.BadRequest("limit 必须为 1..500")
	}
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	query := `
		SELECT CAST(instrument.id AS TEXT), instrument.code, instrument.name,
		       board.board_type, board.source_updated_at
		  FROM market_board board
		  JOIN market_instrument instrument ON instrument.id = board.instrument_id
		 WHERE board.active = 1`
	args := make([]any, 0, 4)
	if boardType != "" {
		query += " AND board.board_type = ?"
		args = append(args, boardType)
	}
	if search := strings.TrimSpace(firstQuery(q, "q")); search != "" {
		query += " AND (instrument.code LIKE ? OR instrument.name LIKE ?)"
		pattern := "%" + search + "%"
		args = append(args, pattern, pattern)
	}
	query += " ORDER BY board.board_type, instrument.code LIMIT ?"
	args = append(args, limit)
	rows, err := db.QueryContext(r.Context(), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	boards := make([]boardBase, 0)
	for rows.Next() {
		var item boardBase
		var updated sql.NullString
		if err := rows.Scan(&item.ID, &item.Code, &item.Name, &item.BoardType, &updated); err != nil {
			return nil, err
		}
		item.UpdatedAt = asISOTime(updated.String)
		boards = append(boards, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(boards) == 0 {
		return []boardListRow{}, nil
	}
	latest, err := a.latestBoardBars(r.Context(), boards)
	if err != nil {
		return nil, err
	}
	members, err := a.activeBoardMembers(r.Context(), boards)
	if err != nil {
		return nil, err
	}
	poolMembers, err := a.currentPoolMembers(r.Context(), db)
	if err != nil {
		return nil, err
	}
	result := make([]boardListRow, 0, len(boards))
	for _, board := range boards {
		item := boardListRow{
			Code: board.Code, Name: board.Name, BoardType: board.BoardType,
			SourceUpdatedAt: board.UpdatedAt,
		}
		if quote := latest[board.ID]; quote != nil {
			item.Last = quote.close
			item.QuoteTime = quote.date
		}
		seen := map[int64]bool{}
		for _, memberID := range members[board.ID] {
			if seen[memberID] {
				continue
			}
			seen[memberID] = true
			item.ConstituentCount++
			if poolMembers[memberID] {
				item.PoolIntersection++
			}
		}
		result = append(result, item)
	}
	return result, nil
}

type boardQuote struct {
	close *float64
	date  *string
}

func (a *API) latestBoardBars(ctx context.Context, boards []boardBase) (map[int64]*boardQuote, error) {
	result := map[int64]*boardQuote{}
	db, err := a.olap()
	if err != nil {
		return result, err
	}
	ids := make([]any, 0, len(boards))
	for _, board := range boards {
		ids = append(ids, board.ID)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	rows, err := db.QueryContext(ctx, `
		SELECT instrument_id, close, bar_date FROM (
			SELECT instrument_id, close, CAST(bar_date AS VARCHAR) AS bar_date,
			       row_number() OVER (PARTITION BY instrument_id ORDER BY bar_date DESC, bar_time DESC) AS row_no
			  FROM market_bar
			 WHERE freq = 'day' AND instrument_id IN (`+placeholders+`)
		) latest WHERE row_no = 1`, ids...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var closeValue, barDate any
		if err := rows.Scan(&id, &closeValue, &barDate); err != nil {
			return nil, err
		}
		result[id] = &boardQuote{close: asFloatPtr(closeValue), date: asDateString(barDate)}
	}
	return result, rows.Err()
}

func (a *API) activeBoardMembers(ctx context.Context, boards []boardBase) (map[int64][]int64, error) {
	result := map[int64][]int64{}
	db, err := a.olap()
	if err != nil {
		return result, err
	}
	ids := make([]any, 0, len(boards))
	for _, board := range boards {
		ids = append(ids, board.ID)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	rows, err := db.QueryContext(ctx, `
		SELECT board_instrument_id, member_instrument_id
		  FROM market_board_membership
		 WHERE effective_to IS NULL AND board_instrument_id IN (`+placeholders+`)`, ids...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var boardID, memberID int64
		if err := rows.Scan(&boardID, &memberID); err != nil {
			return nil, err
		}
		result[boardID] = append(result[boardID], memberID)
	}
	return result, rows.Err()
}

func (a *API) currentPoolMembers(ctx context.Context, db *sql.DB) (map[int64]bool, error) {
	result := map[int64]bool{}
	rows, err := db.QueryContext(ctx, `
		SELECT instrument_id FROM pool_membership WHERE effective_to IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		result[id] = true
	}
	return result, rows.Err()
}

type constituentRow struct {
	Code          string  `json:"code"`
	Name          string  `json:"name"`
	Kind          string  `json:"kind"`
	EffectiveFrom *string `json:"effective_from"`
	EffectiveTo   *string `json:"effective_to"`
	Pool          *string `json:"pool"`
	Role          *string `json:"role"`
}

func (a *API) boardConstituents(r *http.Request) (any, error) {
	code := strings.TrimSpace(r.PathValue("code"))
	q := queryMap(r)
	asOf := ""
	if _, exists := q["as_of"]; !exists {
		asOf = nowShanghaiDate()
	} else {
		asOf = firstQuery(q, "as_of")
	}
	if _, err := parseDate(asOf, "as_of", true); err != nil {
		return nil, httpserver.BadRequest("as_of 必须是 YYYY-MM-DD")
	}
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	var boardID int64
	err = db.QueryRowContext(r.Context(), `
		SELECT board.instrument_id FROM market_board board
		  JOIN market_instrument instrument ON instrument.id = board.instrument_id
		 WHERE instrument.code = ? AND board.active = 1`, code).Scan(&boardID)
	if err == sql.ErrNoRows {
		return nil, httpserver.NotFound("未知板块：" + code)
	}
	if err != nil {
		return nil, err
	}
	olap, err := a.olap()
	if err != nil {
		return nil, err
	}
	var firstDate sql.NullString
	if err := olap.QueryRowContext(r.Context(), `
		SELECT CAST(min(effective_from) AS VARCHAR)
		  FROM market_board_membership WHERE board_instrument_id = ?`, boardID).Scan(&firstDate); err != nil {
		return nil, err
	}
	if firstDate.Valid && asOf < firstDate.String {
		return map[string]any{
			"code": code, "as_of": asOf, "status": "unavailable",
			"first_available_date": firstDate.String, "constituents": []any{},
		}, nil
	}
	rows, err := olap.QueryContext(r.Context(), `
		SELECT membership.member_instrument_id,
		       CAST(membership.effective_from AS VARCHAR), CAST(membership.effective_to AS VARCHAR)
		  FROM market_board_membership membership
		 WHERE membership.board_instrument_id = ?
		   AND membership.effective_from <= ?::DATE
		   AND (membership.effective_to IS NULL OR membership.effective_to > ?::DATE)
		 ORDER BY membership.member_instrument_id`, boardID, asOf, asOf)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type membershipRow struct {
		memberID      int64
		effectiveFrom *string
		effectiveTo   *string
	}
	memberships := make([]membershipRow, 0)
	ids := make([]int64, 0)
	for rows.Next() {
		var memberID int64
		var effectiveFrom, effectiveTo any
		if err := rows.Scan(&memberID, &effectiveFrom, &effectiveTo); err != nil {
			return nil, err
		}
		memberships = append(memberships, membershipRow{
			memberID: memberID, effectiveFrom: asDateString(effectiveFrom), effectiveTo: asDateString(effectiveTo),
		})
		ids = append(ids, memberID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	instruments, err := sqliteInstrumentBriefs(r.Context(), db, ids)
	if err != nil {
		return nil, err
	}
	type orderedConstituent struct {
		row constituentRow
		id  int64
	}
	ordered := make([]orderedConstituent, 0, len(memberships))
	for _, membership := range memberships {
		instrument, ok := instruments[membership.memberID]
		if !ok {
			continue
		}
		ordered = append(ordered, orderedConstituent{
			row: constituentRow{
				Code: instrument.Code, Name: instrument.Name, Kind: instrument.Kind,
				EffectiveFrom: membership.effectiveFrom, EffectiveTo: membership.effectiveTo,
			},
			id: membership.memberID,
		})
	}
	sort.SliceStable(ordered, func(left, right int) bool {
		return ordered[left].row.Code < ordered[right].row.Code
	})
	constituents := make([]constituentRow, 0, len(ordered))
	ids = ids[:0]
	for _, item := range ordered {
		constituents = append(constituents, item.row)
		ids = append(ids, item.id)
	}
	poolRoles, err := a.poolRoles(r.Context(), db, ids)
	if err != nil {
		return nil, err
	}
	for index := range constituents {
		if role := poolRoles[ids[index]]; role != nil {
			constituents[index].Pool = role.pool
			constituents[index].Role = role.role
		}
	}
	syncedAt, gaps, err := a.boardSyncState(r.Context(), db, code)
	if err != nil {
		return nil, err
	}
	status := "complete"
	if len(gaps) > 0 {
		status = "partial"
	}
	return map[string]any{
		"code": code, "as_of": asOf, "status": status,
		"synced_at": syncedAt, "gaps": gaps, "constituents": constituents,
	}, nil
}

type instrumentBrief struct {
	Code string
	Name string
	Kind string
}

func sqliteInstrumentBriefs(ctx context.Context, db *sql.DB, ids []int64) (map[int64]instrumentBrief, error) {
	result := map[int64]instrumentBrief{}
	if len(ids) == 0 {
		return result, nil
	}
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	rows, err := db.QueryContext(ctx, `
		SELECT id, code, name, kind
		  FROM market_instrument WHERE id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var item instrumentBrief
		if err := rows.Scan(&id, &item.Code, &item.Name, &item.Kind); err != nil {
			return nil, err
		}
		result[id] = item
	}
	return result, rows.Err()
}

type poolRole struct {
	pool *string
	role *string
}

func (a *API) poolRoles(ctx context.Context, db *sql.DB, ids []int64) (map[int64]*poolRole, error) {
	result := map[int64]*poolRole{}
	if len(ids) == 0 {
		return result, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := db.QueryContext(ctx, `
		SELECT instrument_id, pool, role FROM pool_membership
		 WHERE effective_to IS NULL AND instrument_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var pool, role sql.NullString
		if err := rows.Scan(&id, &pool, &role); err != nil {
			return nil, err
		}
		if result[id] == nil {
			result[id] = &poolRole{pool: nullStringPointer(pool), role: nullStringPointer(role)}
		}
	}
	return result, rows.Err()
}

func (a *API) boardSyncState(ctx context.Context, db *sql.DB, code string) (*string, []any, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT scope, gaps, finished_at FROM market_fetch_run ORDER BY id DESC LIMIT 500`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var scope, gaps, finished sql.NullString
		if err := rows.Scan(&scope, &gaps, &finished); err != nil {
			return nil, nil, err
		}
		scopeRaw, err := a.resolveText(scope)
		if err != nil {
			continue
		}
		var value map[string]any
		if err := jsonUnmarshal([]byte(scopeRaw), &value); err != nil {
			continue
		}
		pipeline, _ := value["pipeline"].(string)
		boardCode, _ := value["board_code"].(string)
		if pipeline != "board_membership_sync" || boardCode != code {
			continue
		}
		parsed, err := a.jsonValue(ctx, gaps, []any{})
		if err != nil {
			return nil, nil, err
		}
		gapList, ok := parsed.([]any)
		if !ok {
			gapList = []any{}
		}
		return asISOTime(finished.String), gapList, nil
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return nil, []any{}, nil
}

type conceptSnapshotSummary struct {
	SnapshotID  string `json:"snapshot_id"`
	AvailableAt string `json:"available_at"`
	MemberCount int64  `json:"member_count"`
}

type conceptRow struct {
	ID               string                  `json:"id"`
	Source           string                  `json:"source"`
	SourceCode       string                  `json:"source_code"`
	InstrumentID     string                  `json:"instrument_id"`
	Code             string                  `json:"code"`
	Name             string                  `json:"name"`
	Status           string                  `json:"status"`
	SourceUpdatedAt  *string                 `json:"source_updated_at"`
	LastCatalogBatch *string                 `json:"last_catalog_batch"`
	LatestSnapshot   *conceptSnapshotSummary `json:"latest_snapshot"`
}

type conceptSnapshotRow struct {
	ID            string  `json:"id"`
	ConceptID     string  `json:"concept_id"`
	ObservedAt    *string `json:"observed_at"`
	AvailableAt   *string `json:"available_at"`
	EffectiveDate *string `json:"effective_date"`
	ContentSHA256 string  `json:"content_sha256"`
	MemberCount   int64   `json:"member_count"`
	RevisionNo    int64   `json:"revision_no"`
}

type conceptMemberRow struct {
	InstrumentID string  `json:"instrument_id"`
	Code         string  `json:"code"`
	Name         string  `json:"name"`
	Weight       *string `json:"weight"`
}

func (a *API) concepts(r *http.Request) (any, error) {
	q := queryMap(r)
	cutoff := strings.TrimSpace(firstQuery(q, "cutoff"))
	if cutoff == "" {
		cutoff = nowISO()
	}
	limit := 500
	if rawLimit := strings.TrimSpace(firstQuery(q, "limit")); rawLimit != "" {
		if parsed, parseErr := strconv.Atoi(rawLimit); parseErr == nil {
			limit = parsed
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 2000 {
		limit = 2000
	}
	merged, err := a.mergedConcepts(r.Context(), cutoff)
	if err != nil {
		return nil, err
	}
	catalog, err := a.listConcepts(r.Context(), cutoff, "hithink", limit)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"cutoff":        cutoff,
		"counts":        merged.counts,
		"concepts":      catalog,
		"legacy_merged": len(merged.items),
	}, nil
}

func (a *API) conceptDetail(r *http.Request) (any, error) {
	return a.conceptByCode(r, false)
}

func (a *API) conceptMembers(r *http.Request) (any, error) {
	return a.conceptByCode(r, true)
}

func (a *API) conceptByCode(r *http.Request, membersOnly bool) (any, error) {
	code := strings.TrimSpace(r.PathValue("code"))
	if code == "" {
		return nil, httpserver.BadRequest("code 必须提供")
	}
	cutoff := strings.TrimSpace(firstQuery(queryMap(r), "cutoff"))
	if cutoff == "" {
		cutoff = nowISO()
	}
	catalog, err := a.listConcepts(r.Context(), cutoff, "hithink", 2000)
	if err != nil {
		return nil, err
	}
	var found *conceptRow
	for index := range catalog {
		if catalog[index].Code == code || catalog[index].SourceCode == code {
			found = &catalog[index]
			break
		}
	}
	if found == nil {
		return nil, httpserver.NotFound("概念不存在或已停用")
	}
	snapshot, members, err := a.conceptMembersAt(r.Context(), found.ID, cutoff)
	if err != nil {
		return nil, err
	}
	response := map[string]any{
		"concept": found, "cutoff": cutoff, "snapshot": snapshot, "members": members,
	}
	if membersOnly && snapshot == nil {
		response["missing"] = "截止 " + cutoff + " 没有可核成分快照：不能用当前成分回填历史"
	}
	return response, nil
}

func (a *API) listConcepts(
	ctx context.Context,
	cutoff, source string,
	limit int,
) ([]conceptRow, error) {
	db, err := a.oltp()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `
		SELECT CAST(concept.id AS TEXT), concept.source, concept.source_code,
		       CAST(concept.instrument_id AS TEXT), instrument.code, concept.name, concept.status,
		       concept.source_updated_at, concept.last_catalog_batch
		  FROM market_concept concept
		  JOIN market_instrument instrument ON instrument.id = concept.instrument_id
		 WHERE concept.status = 'active' AND concept.source = ?
		 ORDER BY lower(concept.name) LIMIT ?`, source, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]conceptRow, 0)
	ids := make([]string, 0)
	byID := map[string]int{}
	for rows.Next() {
		var item conceptRow
		var sourceUpdated, batch sql.NullString
		if err := rows.Scan(
			&item.ID, &item.Source, &item.SourceCode, &item.InstrumentID,
			&item.Code, &item.Name, &item.Status, &sourceUpdated, &batch,
		); err != nil {
			return nil, err
		}
		item.SourceUpdatedAt = asISOTime(sourceUpdated.String)
		item.LastCatalogBatch = nullStringPointer(batch)
		result = append(result, item)
		ids = append(ids, item.ID)
		byID[item.ID] = len(result) - 1
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return result, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	snapshotRows, err := db.QueryContext(ctx, `
		SELECT CAST(id AS TEXT), CAST(concept_id AS TEXT), available_at, member_count
		  FROM market_concept_snapshot
		 WHERE datetime(available_at) <= datetime(?) AND concept_id IN (`+placeholders+`)
		 ORDER BY concept_id, datetime(available_at) DESC, id DESC`, append([]any{cutoff}, stringArgs(ids)...)...)
	if err != nil {
		return nil, err
	}
	defer snapshotRows.Close()
	seen := map[string]bool{}
	for snapshotRows.Next() {
		var snapshotID, conceptID string
		var availableAt sql.NullString
		var memberCount sql.NullInt64
		if err := snapshotRows.Scan(&snapshotID, &conceptID, &availableAt, &memberCount); err != nil {
			return nil, err
		}
		if seen[conceptID] {
			continue
		}
		index, ok := byID[conceptID]
		if !ok {
			continue
		}
		seen[conceptID] = true
		normalized := ""
		if iso := asISOTime(availableAt.String); iso != nil {
			normalized = *iso
		}
		result[index].LatestSnapshot = &conceptSnapshotSummary{
			SnapshotID: snapshotID, AvailableAt: normalized, MemberCount: memberCount.Int64,
		}
	}
	if err := snapshotRows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func stringArgs(values []string) []any {
	result := make([]any, len(values))
	for index, value := range values {
		result[index] = value
	}
	return result
}

type mergedConceptsResult struct {
	items  []map[string]any
	counts map[string]int
}

func (a *API) mergedConcepts(ctx context.Context, cutoff string) (mergedConceptsResult, error) {
	result := mergedConceptsResult{items: []map[string]any{}, counts: map[string]int{
		"legacy": 0, "concept": 0, "merged": 0,
	}}
	db, err := a.oltp()
	if err != nil {
		return result, err
	}
	type simpleConcept struct {
		code    string
		name    string
		concept string
	}
	legacy := map[string]simpleConcept{}
	rows, err := db.QueryContext(ctx, `
		SELECT instrument.code, instrument.name
		  FROM market_board board JOIN market_instrument instrument ON instrument.id = board.instrument_id
		 WHERE board.active = 1 AND board.board_type = 'concept'`)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var item simpleConcept
		if err := rows.Scan(&item.code, &item.name); err != nil {
			_ = rows.Close()
			return result, err
		}
		legacy[item.code] = item
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return result, err
	}

	modern := map[string]simpleConcept{}
	rows, err = db.QueryContext(ctx, `
		SELECT CAST(concept.id AS TEXT), instrument.code, instrument.name
		  FROM market_concept concept
		  JOIN market_instrument instrument ON instrument.id = concept.instrument_id
		 WHERE concept.status = 'active'`)
	if err != nil {
		return result, err
	}
	ids := make([]string, 0)
	for rows.Next() {
		var item simpleConcept
		if err := rows.Scan(&item.concept, &item.code, &item.name); err != nil {
			_ = rows.Close()
			return result, err
		}
		modern[item.code] = item
		ids = append(ids, item.concept)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return result, err
	}

	snapshots := map[string]*conceptSnapshotSummary{}
	if len(ids) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
		args := append([]any{cutoff}, stringArgs(ids)...)
		snapshotRows, err := db.QueryContext(ctx, `
			SELECT CAST(id AS TEXT), CAST(concept_id AS TEXT), available_at, member_count
			  FROM market_concept_snapshot
			 WHERE datetime(available_at) <= datetime(?) AND concept_id IN (`+placeholders+`)
			 ORDER BY concept_id, datetime(available_at) DESC, id DESC`, args...)
		if err != nil {
			return result, err
		}
		for snapshotRows.Next() {
			var summary conceptSnapshotSummary
			var conceptID string
			var availableAt sql.NullString
			var count sql.NullInt64
			if err := snapshotRows.Scan(&summary.SnapshotID, &conceptID, &availableAt, &count); err != nil {
				_ = snapshotRows.Close()
				return result, err
			}
			if _, exists := snapshots[conceptID]; exists {
				continue
			}
			if iso := asISOTime(availableAt.String); iso != nil {
				summary.AvailableAt = *iso
			}
			summary.MemberCount = count.Int64
			snapshots[conceptID] = &summary
		}
		err = snapshotRows.Err()
		_ = snapshotRows.Close()
		if err != nil {
			return result, err
		}
	}

	codes := map[string]bool{}
	for code := range legacy {
		codes[code] = true
	}
	for code := range modern {
		codes[code] = true
	}
	sortedCodes := make([]string, 0, len(codes))
	for code := range codes {
		sortedCodes = append(sortedCodes, code)
	}
	sort.Slice(sortedCodes, func(left, right int) bool {
		leftName := legacy[sortedCodes[left]].name
		if value, ok := modern[sortedCodes[left]]; ok {
			leftName = value.name
		}
		rightName := legacy[sortedCodes[right]].name
		if value, ok := modern[sortedCodes[right]]; ok {
			rightName = value.name
		}
		return strings.ToLower(leftName) < strings.ToLower(rightName)
	})
	result.counts["legacy"] = len(legacy)
	result.counts["concept"] = len(modern)
	for _, code := range sortedCodes {
		if value, ok := modern[code]; ok {
			snapshot := snapshots[value.concept]
			item := map[string]any{
				"code": code, "name": value.name, "from": "concept",
				"snapshot": nil, "member_count": nil,
			}
			if snapshot != nil {
				item["snapshot"] = snapshot.SnapshotID
				item["member_count"] = snapshot.MemberCount
			}
			result.items = append(result.items, item)
		} else if value, ok := legacy[code]; ok {
			result.items = append(result.items, map[string]any{
				"code": code, "name": value.name, "from": "legacy",
				"snapshot": nil, "member_count": nil,
			})
		}
	}
	result.counts["merged"] = len(result.items)
	return result, nil
}

func (a *API) conceptMembersAt(
	ctx context.Context,
	conceptID, cutoff string,
) (*conceptSnapshotRow, []conceptMemberRow, error) {
	db, err := a.oltp()
	if err != nil {
		return nil, nil, err
	}
	row := db.QueryRowContext(ctx, `
		SELECT CAST(id AS TEXT), CAST(concept_id AS TEXT), observed_at, available_at,
		       effective_date, content_sha256, member_count, revision_no
		  FROM market_concept_snapshot
		 WHERE concept_id = ? AND datetime(available_at) <= datetime(?)
		 ORDER BY datetime(available_at) DESC, id DESC LIMIT 1`, conceptID, cutoff)
	var snapshot conceptSnapshotRow
	var observed, available, effective sql.NullString
	var memberCount, revision sql.NullInt64
	err = row.Scan(
		&snapshot.ID, &snapshot.ConceptID, &observed, &available,
		&effective, &snapshot.ContentSHA256, &memberCount, &revision,
	)
	if err == sql.ErrNoRows {
		return nil, []conceptMemberRow{}, nil
	}
	if err != nil {
		return nil, nil, err
	}
	snapshot.ObservedAt = asISOTime(observed.String)
	snapshot.AvailableAt = asISOTime(available.String)
	snapshot.EffectiveDate = asDateString(effective.String)
	snapshot.MemberCount = memberCount.Int64
	snapshot.RevisionNo = revision.Int64

	olap, err := a.olap()
	if err != nil {
		return nil, nil, err
	}
	rows, err := olap.QueryContext(ctx, `
		SELECT m.member_instrument_id, m.weight
		  FROM market_concept_snapshot_member m
		 WHERE m.snapshot_id = ?
		 ORDER BY m.member_instrument_id`, snapshot.ID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	type memberValue struct {
		id     int64
		weight *string
	}
	values := make([]memberValue, 0)
	ids := make([]int64, 0)
	for rows.Next() {
		var id int64
		var weight any
		if err := rows.Scan(&id, &weight); err != nil {
			return nil, nil, err
		}
		values = append(values, memberValue{id: id, weight: asStringPtr(weight)})
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	instruments, err := sqliteInstrumentBriefs(ctx, db, ids)
	if err != nil {
		return nil, nil, err
	}
	members := make([]conceptMemberRow, 0, len(values))
	for _, value := range values {
		instrument, ok := instruments[value.id]
		if !ok {
			continue
		}
		members = append(members, conceptMemberRow{
			InstrumentID: strconv.FormatInt(value.id, 10),
			Code:         instrument.Code, Name: instrument.Name, Weight: value.weight,
		})
	}
	sort.SliceStable(members, func(left, right int) bool {
		return members[left].Code < members[right].Code
	})
	return &snapshot, members, nil
}

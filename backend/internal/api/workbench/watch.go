package workbench

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"hi-stock/backend/internal/httpserver"
)

type watchItemRow struct {
	ID             int64
	InstrumentCode string
	Note           string
	Active         bool
	DailyEnabled   bool
	DailyAgentIDs  []string
	AddedAt        string
	RemovedAt      string
	UpdatedAt      string
}

type watchQuote struct {
	Close     float64  `json:"close"`
	Date      string   `json:"date"`
	ChangePct *float64 `json:"change_pct"`
}

type watchBoard struct {
	Code string `json:"code"`
	Name string `json:"name"`
}

type watchItemView struct {
	ID             string       `json:"id"`
	InstrumentCode string       `json:"instrument_code"`
	Note           *string      `json:"note"`
	Active         bool         `json:"active"`
	DailyEnabled   bool         `json:"daily_enabled"`
	DailyAgentIDs  []string     `json:"daily_agent_ids"`
	InstrumentName *string      `json:"instrument_name"`
	InstrumentKind *string      `json:"instrument_kind"`
	AddedAt        string       `json:"added_at"`
	RemovedAt      *string      `json:"removed_at"`
	UpdatedAt      string       `json:"updated_at"`
	Quote          *watchQuote  `json:"quote"`
	ChangePct60D   *float64     `json:"change_pct_60d"`
	Boards         []watchBoard `json:"boards"`
}

type watchRunView struct {
	RunID          string           `json:"run_id"`
	Date           string           `json:"date"`
	ItemID         string           `json:"item_id"`
	InstrumentCode string           `json:"instrument_code"`
	Trigger        string           `json:"trigger"`
	Status         string           `json:"status"`
	Reused         bool             `json:"reused"`
	Summary        map[string]int   `json:"summary"`
	Branches       []map[string]any `json:"branches"`
	Gaps           []string         `json:"gaps"`
	DateAdjusted   bool             `json:"date_adjusted"`
	DateNote       *string          `json:"date_note"`
}

func (w *Workbench) watchList(_ http.ResponseWriter, r *http.Request) (any, error) {
	includeRemoved := r.URL.Query().Get("include_removed") == "1"
	keyword := strings.TrimSpace(r.URL.Query().Get("keyword"))
	items, err := w.loadWatchItems(r.Context(), !includeRemoved, keyword)
	if err != nil {
		return nil, err
	}
	return items, nil
}

func (w *Workbench) loadWatchItems(ctx context.Context, activeOnly bool, keyword string) ([]watchItemView, error) {
	query := `SELECT id, instrument_code, COALESCE(note, ''), COALESCE(active, 0),
		COALESCE(daily_enabled, 0), COALESCE(daily_agent_ids, '[]'),
		COALESCE(added_at, ''), COALESCE(removed_at, ''), COALESCE(updated_at, '')
		FROM workbench_watch_item`
	if activeOnly {
		query += " WHERE active = 1"
	}
	query += " ORDER BY active DESC, added_at DESC, id DESC"
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []watchItemRow
	for rows.Next() {
		var item watchItemRow
		var active, daily sql.NullInt64
		var agentRaw sql.NullString
		if err := rows.Scan(&item.ID, &item.InstrumentCode, &item.Note, &active, &daily,
			&agentRaw, &item.AddedAt, &item.RemovedAt, &item.UpdatedAt); err != nil {
			return nil, err
		}
		item.Note, err = w.resolveText(item.Note)
		if err != nil {
			return nil, err
		}
		item.Active = active.Int64 == 1
		item.DailyEnabled = daily.Int64 == 1
		agentText, err := w.resolveText(agentRaw.String)
		if err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(agentText), &item.DailyAgentIDs)
		if item.DailyAgentIDs == nil {
			item.DailyAgentIDs = []string{}
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return []watchItemView{}, nil
	}
	codes := make([]string, 0, len(items))
	for _, item := range items {
		codes = append(codes, item.InstrumentCode)
	}
	instruments, err := w.duckInstrumentsByCodes(ctx, codes)
	if err != nil {
		return nil, err
	}
	quotes, err := w.watchQuotes(ctx, codes)
	if err != nil {
		return nil, err
	}
	boards, err := w.watchBoards(ctx, codes)
	if err != nil {
		return nil, err
	}
	out := make([]watchItemView, 0, len(items))
	for _, item := range items {
		quote := quotes[item.InstrumentCode]
		if keyword != "" {
			name := ""
			if instrument, ok := instruments[item.InstrumentCode]; ok {
				name = instrument.Name
			}
			term := strings.ToLower(keyword)
			if !strings.Contains(strings.ToLower(item.InstrumentCode), term) &&
				!strings.Contains(strings.ToLower(name), term) {
				continue
			}
		}
		view := watchItemView{
			ID: strconvFormat(item.ID), InstrumentCode: item.InstrumentCode,
			Note: nilIfEmptyPtr(item.Note), Active: item.Active,
			DailyEnabled: item.DailyEnabled, DailyAgentIDs: ensureNonNilStrings(item.DailyAgentIDs),
			AddedAt: isoOrEmpty(item.AddedAt), RemovedAt: nilIfEmptyPtr(isoOrEmpty(item.RemovedAt)),
			UpdatedAt: isoOrEmpty(item.UpdatedAt), Quote: quote.quote,
			ChangePct60D: quote.change60, Boards: boards[item.InstrumentCode],
		}
		if view.Boards == nil {
			view.Boards = []watchBoard{}
		}
		if instrument, ok := instruments[item.InstrumentCode]; ok {
			view.InstrumentName = nilIfEmptyPtr(instrument.Name)
			view.InstrumentKind = nilIfEmptyPtr(instrument.Kind)
		}
		out = append(out, view)
	}
	return out, nil
}

type watchQuoteResult struct {
	quote    *watchQuote
	change60 *float64
}

func (w *Workbench) watchQuotes(ctx context.Context, codes []string) (map[string]watchQuoteResult, error) {
	out := map[string]watchQuoteResult{}
	codes = uniqueStrings(codes)
	if len(codes) == 0 {
		return out, nil
	}
	args := anyArgs(codes)
	args = append(args, beijingDate(w.now()))
	rows, err := w.store.OLAP.DB.QueryContext(ctx, `WITH recent AS (
		SELECT i.code AS instrument_code, b.bar_date, b.close,
		       ROW_NUMBER() OVER (PARTITION BY i.id ORDER BY b.bar_date DESC) AS rn
		  FROM market_instrument i JOIN market_bar b ON b.instrument_id = i.id AND b.freq = 'day'
		 WHERE i.code IN (`+placeholderList(len(codes))+`) AND b.close > 0
		   AND b.bar_date <= CAST(? AS DATE)
	), last61 AS (SELECT * FROM recent WHERE rn <= 61)
	SELECT instrument_code, CAST(MAX(bar_date) AS VARCHAR),
	       MAX(CASE WHEN rn = 1 THEN close END),
	       MAX(CASE WHEN rn = 2 THEN close END),
	       MAX(CASE WHEN rn = 61 THEN close END),
	       COUNT(*)
	  FROM last61 GROUP BY instrument_code`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var code sql.NullString
		var date sql.NullString
		var latest, previous, base, count sql.NullFloat64
		if err := rows.Scan(&code, &date, &latest, &previous, &base, &count); err != nil {
			return nil, err
		}
		if !latest.Valid || date.String == "" {
			continue
		}
		result := watchQuoteResult{quote: &watchQuote{Close: latest.Float64, Date: date.String}}
		if previous.Valid && previous.Float64 > 0 {
			value := round2((latest.Float64/previous.Float64 - 1) * 100)
			result.quote.ChangePct = &value
		}
		if int(count.Float64) >= 61 && base.Valid && base.Float64 > 0 {
			value := round2((latest.Float64/base.Float64 - 1) * 100)
			result.change60 = &value
		}
		out[code.String] = result
	}
	return out, rows.Err()
}

func (w *Workbench) watchBoards(ctx context.Context, codes []string) (map[string][]watchBoard, error) {
	out := map[string][]watchBoard{}
	codes = uniqueStrings(codes)
	if len(codes) == 0 {
		return out, nil
	}
	args := anyArgs(codes)
	rows, err := w.store.OLAP.DB.QueryContext(ctx, `SELECT mi.code, m.board_instrument_id
		FROM market_board_membership m
		JOIN market_instrument mi ON mi.id = m.member_instrument_id
		WHERE mi.code IN (`+placeholderList(len(codes))+`)
		  AND m.effective_from <= current_date
		  AND (m.effective_to IS NULL OR m.effective_to > current_date)
		ORDER BY mi.code, m.board_instrument_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type membership struct {
		code    string
		boardID int64
	}
	var memberships []membership
	var boardIDs []int64
	for rows.Next() {
		var code string
		var boardID int64
		if err := rows.Scan(&code, &boardID); err != nil {
			return nil, err
		}
		memberships = append(memberships, membership{code: code, boardID: boardID})
		boardIDs = append(boardIDs, boardID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	boardIDs = uniqueInt64s(boardIDs)
	if len(boardIDs) == 0 {
		return out, nil
	}
	args = make([]any, len(boardIDs))
	for index, id := range boardIDs {
		args[index] = id
	}
	metaRows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT instrument_id, board_type, active
		FROM market_board WHERE instrument_id IN (`+placeholderList(len(boardIDs))+`) AND active = 1`,
		args...)
	if err != nil {
		return nil, err
	}
	valid := map[int64]bool{}
	for metaRows.Next() {
		var id, active sql.NullInt64
		var boardType sql.NullString
		if err := metaRows.Scan(&id, &boardType, &active); err != nil {
			metaRows.Close()
			return nil, err
		}
		if active.Int64 == 1 && boardType.String == "industry" {
			valid[id.Int64] = true
		}
	}
	metaRows.Close()
	instruments, err := w.duckInstrumentsByIDs(ctx, boardIDs)
	if err != nil {
		return nil, err
	}
	for _, item := range memberships {
		instrument, ok := instruments[item.boardID]
		if !ok || !valid[item.boardID] {
			continue
		}
		out[item.code] = append(out[item.code], watchBoard{Code: instrument.Code, Name: instrument.Name})
	}
	for code, list := range out {
		sort.SliceStable(list, func(i, j int) bool { return list[i].Code < list[j].Code })
		out[code] = list
	}
	return out, nil
}

func (w *Workbench) watchAdd(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	var body struct {
		InstrumentCode string `json:"instrument_code"`
		Note           string `json:"note"`
	}
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return 0, nil, err
	}
	code := strings.TrimSpace(body.InstrumentCode)
	if code == "" {
		return 0, nil, httpserver.BadRequest("instrument_code 必须提供")
	}
	instruments, err := w.duckInstrumentsByCodes(r.Context(), []string{code})
	if err != nil {
		return 0, nil, err
	}
	if _, ok := instruments[code]; !ok {
		return 0, nil, &httpserver.APIError{
			HTTPStatus: http.StatusNotFound, Code: "INSTRUMENT_NOT_FOUND",
			Message: fmt.Sprintf("标的 %s 不在本地目录", code),
		}
	}
	now := nowISO(w.now())
	var existingID int64
	err = w.store.OLTP.Reader.QueryRowContext(r.Context(),
		"SELECT id FROM workbench_watch_item WHERE lower(instrument_code) = lower(?) AND active = 1",
		code).Scan(&existingID)
	if err == nil {
		item, err := w.loadWatchItemView(r.Context(), existingID)
		return http.StatusCreated, map[string]any{"item": item, "added": false}, err
	}
	if err != sql.ErrNoRows {
		return 0, nil, err
	}
	var removedID int64
	err = w.store.OLTP.Reader.QueryRowContext(r.Context(),
		"SELECT id FROM workbench_watch_item WHERE lower(instrument_code) = lower(?) AND active = 0 ORDER BY id DESC LIMIT 1",
		code).Scan(&removedID)
	if err == nil {
		storedNote, err := w.offloadOptionalText(body.Note)
		if err != nil {
			return 0, nil, err
		}
		_, err = w.store.OLTP.Writer.ExecContext(r.Context(), `UPDATE workbench_watch_item
			SET active = 1, removed_at = NULL, note = COALESCE(?, note), updated_at = ?
			WHERE id = ?`, storedNote, now, removedID)
		if err != nil {
			return 0, nil, err
		}
		if w.OnStockAdded != nil {
			w.OnStockAdded(code)
		}
		item, err := w.loadWatchItemView(r.Context(), removedID)
		return http.StatusCreated, map[string]any{"item": item, "added": true}, err
	}
	if err != sql.ErrNoRows {
		return 0, nil, err
	}
	storedNote, err := w.offloadOptionalText(body.Note)
	if err != nil {
		return 0, nil, err
	}
	res, err := w.store.OLTP.Writer.ExecContext(r.Context(), `INSERT INTO workbench_watch_item
		(instrument_code, note, active, daily_enabled, daily_agent_ids, added_at, removed_at, updated_at)
		VALUES (?, ?, 1, 0, '[]', ?, NULL, ?)`, code, storedNote, now, now)
	if err != nil {
		return 0, nil, err
	}
	id, _ := res.LastInsertId()
	if w.OnStockAdded != nil {
		w.OnStockAdded(code)
	}
	item, err := w.loadWatchItemView(r.Context(), id)
	return http.StatusCreated, map[string]any{"item": item, "added": true}, err
}

func (w *Workbench) loadWatchItemView(ctx context.Context, id int64) (watchItemView, error) {
	items, err := w.loadWatchItems(ctx, false, "")
	if err != nil {
		return watchItemView{}, err
	}
	for _, item := range items {
		if item.ID == strconvFormat(id) {
			return item, nil
		}
	}
	return watchItemView{}, httpserver.NotFound("自选标的不存在")
}

func (w *Workbench) loadWatchItem(ctx context.Context, id int64) (*watchItemRow, error) {
	var item watchItemRow
	var active, daily sql.NullInt64
	var agentRaw sql.NullString
	err := w.store.OLTP.Reader.QueryRowContext(ctx, `SELECT id, instrument_code, COALESCE(note, ''),
		COALESCE(active, 0), COALESCE(daily_enabled, 0), COALESCE(daily_agent_ids, '[]'),
		COALESCE(added_at, ''), COALESCE(removed_at, ''), COALESCE(updated_at, '')
		FROM workbench_watch_item WHERE id = ?`, id,
	).Scan(&item.ID, &item.InstrumentCode, &item.Note, &active, &daily, &agentRaw,
		&item.AddedAt, &item.RemovedAt, &item.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	item.Note, err = w.resolveText(item.Note)
	if err != nil {
		return nil, err
	}
	item.Active = active.Int64 == 1
	item.DailyEnabled = daily.Int64 == 1
	text, err := w.resolveText(agentRaw.String)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(text), &item.DailyAgentIDs)
	if item.DailyAgentIDs == nil {
		item.DailyAgentIDs = []string{}
	}
	return &item, nil
}

func (w *Workbench) watchRemove(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := w.requireWrite(); err != nil {
		return nil, err
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "WATCH_ITEM_NOT_FOUND", Message: "自选标的不存在"}
	}
	var body struct {
		ExpectedUpdatedAt string `json:"expected_updated_at"`
	}
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	item, err := w.loadWatchItem(r.Context(), id)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "WATCH_ITEM_NOT_FOUND", Message: "自选标的不存在"}
	}
	if !item.Active {
		return w.loadWatchItemView(r.Context(), id)
	}
	if body.ExpectedUpdatedAt != "" && isoOrEmpty(body.ExpectedUpdatedAt) != isoOrEmpty(item.UpdatedAt) {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "REVISION_CONFLICT", Message: "该自选已变化，请重新读取后再操作"}
	}
	now := nowISO(w.now())
	_, err = w.store.OLTP.Writer.ExecContext(r.Context(), `UPDATE workbench_watch_item
		SET active = 0, daily_enabled = 0, daily_agent_ids = '[]', removed_at = ?, updated_at = ?
		WHERE id = ?`, now, now, id)
	if err != nil {
		return nil, err
	}
	return w.loadWatchItemView(r.Context(), id)
}

func (w *Workbench) watchDaily(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := w.requireWrite(); err != nil {
		return nil, err
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "WATCH_ITEM_NOT_FOUND", Message: "自选标的不存在"}
	}
	var body struct {
		Enabled           *bool  `json:"enabled"`
		AgentIDs          []any  `json:"agent_ids"`
		ExpectedUpdatedAt string `json:"expected_updated_at"`
	}
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	if body.Enabled == nil {
		return nil, httpserver.BadRequest("enabled 必须是布尔值")
	}
	agentIDs := uniqueStrings(stringSlice(body.AgentIDs))
	if *body.Enabled && len(agentIDs) == 0 {
		return nil, httpserver.BadRequest("开启每日复核必须选择 Agent")
	}
	if len(agentIDs) > 6 {
		return nil, httpserver.BadRequest("单次最多指定 6 个 Agent")
	}
	item, err := w.loadWatchItem(r.Context(), id)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "WATCH_ITEM_NOT_FOUND", Message: "自选标的不存在"}
	}
	if !item.Active {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "WATCH_ITEM_REMOVED", Message: "标的已移出自选，不能开启每日复核"}
	}
	if body.ExpectedUpdatedAt != "" && isoOrEmpty(body.ExpectedUpdatedAt) != isoOrEmpty(item.UpdatedAt) {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "REVISION_CONFLICT", Message: "该自选已变化，请重新读取后再操作"}
	}
	if !*body.Enabled {
		agentIDs = []string{}
	}
	raw, _ := json.Marshal(agentIDs)
	now := nowISO(w.now())
	_, err = w.store.OLTP.Writer.ExecContext(r.Context(), `UPDATE workbench_watch_item
		SET daily_enabled = ?, daily_agent_ids = ?, updated_at = ? WHERE id = ?`,
		boolInt(*body.Enabled), string(raw), now, id)
	if err != nil {
		return nil, err
	}
	return w.loadWatchItemView(r.Context(), id)
}

func (w *Workbench) watchRun(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "WATCH_ITEM_NOT_FOUND", Message: "自选标的不存在"}
	}
	var body struct {
		Date       string `json:"date"`
		AgentIDs   []any  `json:"agent_ids"`
		Question   string `json:"question"`
		RerunToken string `json:"rerun_token"`
	}
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return 0, nil, err
	}
	view, err := w.runWatchResearch(r.Context(), id, body.Date, stringSlice(body.AgentIDs),
		"manual", body.Question, body.RerunToken)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, view, nil
}

var rerunTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

func (w *Workbench) runWatchResearch(
	ctx context.Context, itemID int64, requestedDate string, agentIDs []string,
	trigger, question, rerunToken string,
) (watchRunView, error) {
	item, err := w.loadWatchItem(ctx, itemID)
	if err != nil {
		return watchRunView{}, err
	}
	if item == nil || !item.Active {
		return watchRunView{}, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "WATCH_ITEM_NOT_FOUND", Message: "自选标的已移出或不存在"}
	}
	explicitDate := strings.TrimSpace(requestedDate) != ""
	if explicitDate && !validDate(requestedDate) {
		return watchRunView{}, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
	}
	rerunToken = strings.TrimSpace(rerunToken)
	question = strings.TrimSpace(question)
	agentIDs = uniqueStrings(agentIDs)
	if len(agentIDs) == 0 {
		return watchRunView{}, httpserver.BadRequest("至少选择一个 Agent")
	}
	if len(agentIDs) > 6 {
		return watchRunView{}, httpserver.BadRequest("单次最多选择 6 个 Agent")
	}
	if trigger == "manual" && strings.TrimSpace(rerunToken) != "" && !rerunTokenPattern.MatchString(rerunToken) {
		return watchRunView{}, httpserver.BadRequest("rerun_token 只能是 8–64 位字母、数字、连字符或下划线")
	}
	today := beijingDate(w.now())
	requested := strings.TrimSpace(requestedDate)
	if requested == "" {
		requested = today
	}
	researchDate := requested
	dateAdjusted := false
	var dateNote *string
	if !explicitDate {
		resolved, note, err := w.resolveWatchDate(ctx, item.InstrumentCode, requested)
		if err != nil {
			return watchRunView{}, err
		}
		if resolved != "" {
			researchDate = resolved
			dateAdjusted = resolved != requested
			if dateAdjusted {
				dateNote = &note
			}
		}
	}
	ready, gaps := w.watchReadiness(ctx, researchDate, item.InstrumentCode)
	if !ready {
		note := fmt.Sprintf("%s 的日线尚未就绪，按目标日等待，不用前一交易日替代", researchDate)
		return watchRunView{
			RunID: "", Date: researchDate, ItemID: strconvFormat(item.ID),
			InstrumentCode: item.InstrumentCode, Trigger: trigger, Status: "waiting",
			Reused: false, Summary: map[string]int{"total": 0, "success": 0, "failed": 0},
			Branches: []map[string]any{}, Gaps: append(gaps, note),
			DateAdjusted: dateAdjusted, DateNote: dateNote,
		}, nil
	}
	key := watchBusinessKey(researchDate, item.ID, trigger, agentIDs, rerunToken)
	existing, err := w.findWatchRun(ctx, researchDate, key)
	if err != nil {
		return watchRunView{}, err
	}
	if existing != nil {
		view, _, err := w.watchRunFromArtifact(existing, item, trigger, true, dateAdjusted, dateNote)
		return view, err
	}
	params := map[string]any{
		"date": researchDate, "item_id": strconvFormat(item.ID),
		"instrument_code": item.InstrumentCode, "agent_ids": agentIDs,
		"trigger": trigger, "question": question, "rerun_token": rerunToken,
	}
	if result, called, err := w.callTrigger(ctx, "watch.run", params); err != nil {
		return watchRunView{}, err
	} else if called {
		if value := triggerMap(result); value != nil {
			raw, _ := json.Marshal(value)
			var view watchRunView
			if err := json.Unmarshal(raw, &view); err != nil {
				return watchRunView{}, err
			}
			return view, nil
		}
	}
	slots := map[string]any{}
	for _, agentID := range agentIDs {
		slots[agentID] = map[string]any{
			"agent_id": agentID, "agent_version_id": agentID, "version_no": 0,
			"status": "queued", "attempts": 0, "output": nil, "error": nil,
			"updated_at": nowISO(w.now()),
		}
	}
	artifact := map[string]any{
		"kind": branchArtifactKind, "business_key": key, "slots": slots,
		"question": nilIfEmpty(strings.TrimSpace(question)), "live": true,
	}
	runID, _, err := w.insertRun(ctx, insertRunInput{
		JobCode: "workbench_watch_research", JobName: "工作台watchResearch", JobType: "analysis",
		TargetDate: researchDate, TriggerKind: triggerKind(trigger), Status: "queued",
		ScopeKey: "global", PipelineProtocol: pipelineSchema, SideEffectPolicy: "none",
		Artifacts: []any{artifact}, Gaps: []string{},
	})
	if err != nil {
		return watchRunView{}, err
	}
	run := &jobRun{
		ID: runID, Code: "workbench_watch_research", TargetDate: researchDate,
		Status: "queued", TriggerKind: triggerKind(trigger), Artifacts: []any{artifact},
		CreatedAt: nowISO(w.now()),
	}
	view, _, err := w.watchRunFromArtifact(run, item, trigger, false, dateAdjusted, dateNote)
	if err != nil {
		return watchRunView{}, err
	}
	return view, nil
}

func (w *Workbench) resolveWatchDate(ctx context.Context, code, requested string) (string, string, error) {
	today := beijingDate(w.now())
	beforeClose := requested >= today && (func() bool {
		local := w.now().In(beijingLocation())
		return local.Hour()*60+local.Minute() < 900
	})()
	query := `SELECT CAST(MAX(b.bar_date) AS VARCHAR)
		FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
		JOIN market_trading_day d ON d.trade_date = b.bar_date AND d.is_open
		WHERE i.code = ? AND b.freq = 'day' AND b.bar_date <= CAST(? AS DATE) AND b.close > 0`
	args := []any{code, requested}
	if requested >= today {
		args[1] = today
	}
	if beforeClose {
		query += " AND b.bar_date < CAST(? AS DATE)"
		args = append(args, requested)
	}
	var resolved sql.NullString
	if err := w.store.OLAP.DB.QueryRowContext(ctx, query, args...).Scan(&resolved); err != nil {
		return "", "", err
	}
	if !resolved.Valid || resolved.String == "" {
		return requested, fmt.Sprintf("%s 在 %s 及之前没有任何日线，无法研究", code, requested), nil
	}
	if resolved.String == requested {
		return requested, "", nil
	}
	return resolved.String, fmt.Sprintf("%s 还没有 %s 的当日日线，按最近已收盘的 %s 研究", requested, code, resolved.String), nil
}

func (w *Workbench) watchReadiness(ctx context.Context, date, code string) (bool, []string) {
	var gaps []string
	barCount := 0
	if err := w.store.OLAP.DB.QueryRowContext(ctx, `SELECT COUNT(*)
		FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
		WHERE i.code = ? AND b.freq = 'day' AND b.bar_date = CAST(? AS DATE) AND b.close > 0`, code, date).Scan(&barCount); err != nil {
		return false, []string{err.Error()}
	}
	if barCount == 0 {
		gaps = append(gaps, fmt.Sprintf("%s 缺少 %s 日线", code, date))
	}
	prev, err := w.duckPrevOpenDay(ctx, date)
	if err != nil {
		gaps = append(gaps, err.Error())
	} else if prev == "" {
		gaps = append(gaps, "找不到上一开市日")
	} else {
		if err := w.store.OLAP.DB.QueryRowContext(ctx, `SELECT COUNT(*)
			FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
			WHERE i.code = ? AND b.freq = 'day' AND b.bar_date = CAST(? AS DATE) AND b.close > 0`, code, prev).Scan(&barCount); err != nil {
			gaps = append(gaps, err.Error())
		} else if barCount == 0 {
			gaps = append(gaps, fmt.Sprintf("%s 缺少 %s 日线（前一开市日）", code, prev))
		}
	}
	if gaps == nil {
		gaps = []string{}
	}
	return len(gaps) == 0, gaps
}

func watchBusinessKey(date string, itemID int64, trigger string, agentIDs []string, rerun string) string {
	sorted := append([]string{}, agentIDs...)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, ",")))
	base := fmt.Sprintf("workbench_watch_research:%s:%s:%d:%s", trigger, date, itemID, hex.EncodeToString(sum[:])[:12])
	if trigger == "manual" && rerun != "" {
		return base + ":" + rerun
	}
	return base
}

func (w *Workbench) findWatchRun(ctx context.Context, date, businessKey string) (*jobRun, error) {
	runs, err := w.loadRuns(ctx, `d.code IN (?, ?) AND r.target_date = ?`,
		"workbench_watch_research", "workbench_watch_daily", date)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		artifact := findArtifact(run.Artifacts, branchArtifactKind)
		if artifact != nil && asString(artifact["business_key"]) == businessKey {
			return run, nil
		}
	}
	return nil, nil
}

func (w *Workbench) watchRunFromArtifact(
	run *jobRun, item *watchItemRow, trigger string, reused bool, dateAdjusted bool, dateNote *string,
) (watchRunView, map[string]any, error) {
	artifact := findArtifact(run.Artifacts, branchArtifactKind)
	if artifact == nil {
		return watchRunView{}, nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "RUN_NOT_FOUND", Message: "研究运行缺少分支工件"}
	}
	slots := asMap(artifact["slots"])
	keys := sortedMapKeys(slots)
	branches := make([]map[string]any, 0, len(keys))
	success, failed := 0, 0
	for _, key := range keys {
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
			"web_evidence": slot["web_evidence"],
		})
	}
	status := "partial"
	if success == len(keys) && len(keys) > 0 {
		status = "success"
	} else if success == 0 && failed == len(keys) && len(keys) > 0 {
		status = "failed"
	} else if run.Status == "queued" || run.Status == "running" || run.Status == "acquiring" {
		status = run.Status
	}
	gaps := append([]string{}, run.Gaps...)
	return watchRunView{
		RunID: strconvFormat(run.ID), Date: run.TargetDate,
		ItemID: strconvFormat(item.ID), InstrumentCode: item.InstrumentCode,
		Trigger: trigger, Status: status, Reused: reused,
		Summary:  map[string]int{"total": len(keys), "success": success, "failed": failed},
		Branches: branches, Gaps: ensureNonNilStrings(gaps), DateAdjusted: dateAdjusted, DateNote: dateNote,
	}, artifact, nil
}

func (w *Workbench) watchHistoryRoute(_ http.ResponseWriter, r *http.Request) (any, error) {
	itemID, err := parseID(r.PathValue("id"))
	if err != nil {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "WATCH_ITEM_NOT_FOUND", Message: "自选标的不存在"}
	}
	item, err := w.loadWatchItem(r.Context(), itemID)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "WATCH_ITEM_NOT_FOUND", Message: "自选标的不存在"}
	}
	limit := 20
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if parsed, err := strconvAtoi(raw); err == nil {
			limit = minInt(maxInt(parsed, 1), 100)
		}
	}
	runs, err := w.loadRuns(r.Context(), `d.code IN (?, ?)`, "workbench_watch_research", "workbench_watch_daily")
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, run := range runs {
		artifact := findArtifact(run.Artifacts, branchArtifactKind)
		if artifact == nil {
			continue
		}
		key := asString(artifact["business_key"])
		if watchItemIDFromKey(key) != strconvFormat(item.ID) {
			continue
		}
		branches := watchBranchesFromArtifact(artifact)
		trigger := "manual"
		if run.TriggerKind == "cron" {
			trigger = "scheduled"
		}
		out = append(out, map[string]any{
			"run_id": strconvFormat(run.ID), "date": run.TargetDate, "trigger": trigger,
			"status": run.Status, "created_at": isoOrEmpty(run.CreatedAt),
			"question": nilIfEmpty(asString(artifact["question"])), "branches": branches,
		})
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func watchBranchesFromArtifact(artifact map[string]any) []map[string]any {
	slots := asMap(artifact["slots"])
	keys := sortedMapKeys(slots)
	out := make([]map[string]any, 0, len(keys))
	for _, key := range keys {
		slot := asMap(slots[key])
		out = append(out, map[string]any{
			"agent_id": asString(slot["agent_id"]), "version_no": asInt(slot["version_no"]),
			"status": asString(slot["status"]), "output": slot["output"],
			"error": nilIfEmpty(asString(slot["error"])), "web_evidence": slot["web_evidence"],
		})
	}
	return out
}

func (w *Workbench) watchRetry(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	runID, err := parseID(r.PathValue("runId"))
	if err != nil {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "RUN_NOT_FOUND", Message: "研究运行不存在"}
	}
	run, err := w.loadRunByID(r.Context(), runID, []string{"workbench_watch_research", "workbench_watch_daily"})
	if err != nil {
		return 0, nil, err
	}
	if run == nil {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "RUN_NOT_FOUND", Message: "研究运行不存在"}
	}
	artifact := findArtifact(run.Artifacts, branchArtifactKind)
	if artifact == nil {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "RUN_NOT_FOUND", Message: "研究运行缺少分支工件"}
	}
	key := asString(artifact["business_key"])
	itemID := watchItemIDFromKey(key)
	item, err := w.loadWatchItem(r.Context(), asInt64String(itemID))
	if err != nil {
		return 0, nil, err
	}
	if item == nil {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "WATCH_ITEM_NOT_FOUND", Message: "自选标的不存在"}
	}
	slots := asMap(artifact["slots"])
	failedKeys := []string{}
	for _, slotKey := range sortedMapKeys(slots) {
		if asString(asMap(slots[slotKey])["status"]) == "failed" {
			failedKeys = append(failedKeys, slotKey)
		}
	}
	trigger := "manual"
	if run.TriggerKind == "cron" {
		trigger = "scheduled"
	}
	if len(failedKeys) == 0 {
		view, _, viewErr := w.watchRunFromArtifact(run, item, trigger, true, false, nil)
		if viewErr == nil {
			view.Status = "success"
			view.Summary["failed"] = 0
		}
		return http.StatusCreated, view, viewErr
	}
	params := map[string]any{"run_id": strconvFormat(run.ID), "failed_branches": failedKeys}
	if result, called, err := w.callTrigger(r.Context(), "watch.retry", params); err != nil {
		return 0, nil, err
	} else if called {
		if value := triggerMap(result); value != nil {
			return http.StatusCreated, value, nil
		}
	}
	for _, slotKey := range failedKeys {
		slot := asMap(slots[slotKey])
		slot["status"] = "queued"
		slot["error"] = nil
		slot["updated_at"] = nowISO(w.now())
		slots[slotKey] = slot
	}
	artifact["slots"] = slots
	if err := w.updateRunArtifacts(r.Context(), run.ID, run.Artifacts); err != nil {
		return 0, nil, err
	}
	if _, err := w.store.OLTP.Writer.ExecContext(r.Context(), `UPDATE job_run SET status = 'queued',
		finished_at = NULL WHERE id = ?`, run.ID); err != nil {
		return 0, nil, err
	}
	run.Status = "queued"
	view, _, err := w.watchRunFromArtifact(run, item, trigger, false, false, nil)
	return http.StatusCreated, view, err
}

func (w *Workbench) watchDue(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	var body struct {
		Date string `json:"date"`
	}
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return 0, nil, err
	}
	date := strings.TrimSpace(body.Date)
	if date == "" {
		date = beijingDate(w.now())
	}
	if !validDate(date) {
		return 0, nil, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
	}
	ctx := r.Context()
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT id, COALESCE(daily_agent_ids, '[]')
		FROM workbench_watch_item WHERE active = 1 AND daily_enabled = 1 ORDER BY id`)
	if err != nil {
		return 0, nil, err
	}
	type dueItem struct {
		id       int64
		agentIDs []string
	}
	var due []dueItem
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return 0, nil, err
		}
		text, err := w.resolveText(raw)
		if err != nil {
			rows.Close()
			return 0, nil, err
		}
		var agentIDs []string
		_ = json.Unmarshal([]byte(text), &agentIDs)
		due = append(due, dueItem{id: id, agentIDs: agentIDs})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	if result, called, err := w.callTrigger(ctx, "watch.due", map[string]any{"date": date}); err != nil {
		return 0, nil, err
	} else if called {
		if value := triggerMap(result); value != nil {
			return http.StatusCreated, value, nil
		}
	}
	ran := []watchRunView{}
	waiting := []map[string]any{}
	for _, item := range due {
		if len(item.agentIDs) == 0 {
			continue
		}
		view, err := w.runWatchResearch(ctx, item.id, date, item.agentIDs, "scheduled", "", "")
		if err != nil {
			return 0, nil, err
		}
		if view.Status == "waiting" {
			waiting = append(waiting, map[string]any{
				"item_id": view.ItemID, "instrument_code": view.InstrumentCode,
				"gaps": ensureNonNilStrings(view.Gaps),
			})
			continue
		}
		ran = append(ran, view)
	}
	var activeCount int
	_ = w.store.OLTP.Reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM workbench_watch_item WHERE active = 1").Scan(&activeCount)
	return http.StatusCreated, map[string]any{
		"date": date, "ran": ran, "waiting": waiting,
		"skipped": maxInt(activeCount-len(due), 0),
	}, nil
}

func triggerKind(trigger string) string {
	if trigger == "scheduled" {
		return "cron"
	}
	return "manual"
}

func asInt64String(value string) int64 {
	parsed, _ := strconv.ParseInt(value, 10, 64)
	return parsed
}

package workbench

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/storage"
)

type poolEntryRow struct {
	ID                      int64
	Pool                    string
	InstrumentCode          string
	AgentID                 int64
	AgentVersionID          int64
	SourceRunID             int64
	SourceRef               string
	EntryDate               string
	ReviewOwner             string
	Status                  string
	Evidence                string
	Invalidation            string
	InvalidatedByRef        string
	InvalidatedReason       string
	LastReviewedAt          string
	ReviewedByAgentID       int64
	ReviewBaselineVersionID int64
	UpdatedAt               string
}

type poolSourceView struct {
	ID                string         `json:"id"`
	AgentID           string         `json:"agent_id"`
	AgentVersionID    string         `json:"agent_version_id"`
	SourceRunID       string         `json:"source_run_id"`
	SourceRef         string         `json:"source_ref"`
	EntryDate         string         `json:"entry_date"`
	Status            string         `json:"status"`
	AgentVersionNo    *int64         `json:"agent_version_no"`
	Evidence          string         `json:"evidence"`
	Invalidation      string         `json:"invalidation"`
	BoardCode         *string        `json:"board_code"`
	BoardName         *string        `json:"board_name"`
	ReviewOwner       string         `json:"review_owner"`
	LastReviewedAt    *string        `json:"last_reviewed_at"`
	EvidenceDetail    any            `json:"evidence_detail"`
	Preparation       map[string]any `json:"preparation,omitempty"`
	Check             map[string]any `json:"check,omitempty"`
	InvalidatedReason *string        `json:"invalidated_reason"`
	UpdatedAt         string         `json:"updated_at"`
}

type poolInstrumentView struct {
	InstrumentCode string           `json:"instrument_code"`
	InstrumentName *string          `json:"instrument_name"`
	Status         string           `json:"status"`
	ReviewOwner    string           `json:"review_owner"`
	Sources        []poolSourceView `json:"sources"`
	UpdatedAt      string           `json:"updated_at"`
}

func (w *Workbench) pool(_ http.ResponseWriter, r *http.Request) (any, error) {
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status != "" && status != "active" && status != "review_required" && status != "invalidated" {
		return nil, httpserver.BadRequest("status 非法")
	}
	page := 1
	if raw := strings.TrimSpace(r.URL.Query().Get("page")); raw != "" {
		if parsed, err := strconvAtoi(raw); err == nil {
			page = maxInt(parsed, 1)
		}
	}
	pageSize := 20
	if raw := strings.TrimSpace(r.URL.Query().Get("page_size")); raw != "" {
		if parsed, err := strconvAtoi(raw); err == nil {
			pageSize = minInt(maxInt(parsed, 1), 100)
		}
	}
	return w.listPool(r.Context(), status, page, pageSize)
}

func (w *Workbench) listPool(ctx context.Context, status string, page, pageSize int) (map[string]any, error) {
	entries, err := w.loadPoolEntries(ctx)
	if err != nil {
		return nil, err
	}
	filtered := make([]poolEntryRow, 0, len(entries))
	for _, entry := range entries {
		if status == "" || entry.Status == status {
			filtered = append(filtered, entry)
		}
	}
	grouped := map[string][]poolEntryRow{}
	var order []string
	for _, entry := range filtered {
		if _, ok := grouped[entry.InstrumentCode]; !ok {
			order = append(order, entry.InstrumentCode)
		}
		grouped[entry.InstrumentCode] = append(grouped[entry.InstrumentCode], entry)
	}
	total := len(order)
	codes := make([]string, 0, len(order))
	for _, code := range order {
		codes = append(codes, code)
	}
	instruments, err := w.duckInstrumentsByCodes(ctx, codes)
	if err != nil {
		return nil, err
	}
	versionNos, err := w.agentVersionNumbers(ctx)
	if err != nil {
		return nil, err
	}
	boardCodes := make([]string, 0, len(filtered))
	for _, entry := range filtered {
		if code := sourceBoardCode(entry.SourceRef); code != "" {
			boardCodes = append(boardCodes, code)
		}
	}
	boards, err := w.duckInstrumentsByCodes(ctx, boardCodes)
	if err != nil {
		return nil, err
	}
	details, err := w.loadPoolEvidenceDetails(ctx, filtered)
	if err != nil {
		return nil, err
	}
	type groupValue struct {
		code    string
		items   []poolEntryRow
		updated string
	}
	var groups []groupValue
	for _, code := range order {
		items := grouped[code]
		latest := ""
		for _, item := range items {
			if isoOrEmpty(item.UpdatedAt) > latest {
				latest = isoOrEmpty(item.UpdatedAt)
			}
		}
		groups = append(groups, groupValue{code: code, items: items, updated: latest})
	}
	sort.SliceStable(groups, func(i, j int) bool {
		if groups[i].updated != groups[j].updated {
			return groups[i].updated > groups[j].updated
		}
		return groups[i].code < groups[j].code
	})
	start := (page - 1) * pageSize
	if start > len(groups) {
		start = len(groups)
	}
	end := minInt(start+pageSize, len(groups))
	pageGroups := append([]groupValue{}, groups[start:end]...)
	active := map[string]poolEntryRow{}
	var runs []int64
	for _, group := range pageGroups {
		for _, entry := range group.items {
			if entry.Status == "active" {
				active[strconvFormat(entry.ID)] = entry
				runs = append(runs, entry.SourceRunID)
			}
		}
	}
	at := w.now()
	plans, planErr := EntryPlansAt(ctx, w.store, at)
	sector, sectorErr := PoolSectorPlans(ctx, w.store, runs)
	checks, checkErr := w.poolChecks(ctx, at, active)
	partial := planErr != nil || sectorErr != nil || checkErr != nil
	sort.SliceStable(pageGroups, func(i, j int) bool { return pageGroups[i].code < pageGroups[j].code })
	views := make([]poolInstrumentView, 0, end-start)
	for _, group := range pageGroups {
		view := poolInstrumentView{
			InstrumentCode: group.code, Status: "invalidated",
			UpdatedAt: group.updated, Sources: []poolSourceView{},
		}
		if instrument, ok := instruments[group.code]; ok {
			view.InstrumentName = nilIfEmptyPtr(instrument.Name)
		}
		hasActive, hasReview := false, false
		for _, entry := range group.items {
			if entry.Status == "active" {
				hasActive = true
			}
			if entry.Status == "review_required" {
				hasReview = true
			}
			if view.ReviewOwner == "" {
				view.ReviewOwner = entry.ReviewOwner
			}
			boardCode := sourceBoardCode(entry.SourceRef)
			var boardCodeValue, boardNameValue *string
			if boardCode != "" {
				boardCodeValue = &boardCode
				if board, ok := boards[boardCode]; ok {
					boardNameValue = nilIfEmptyPtr(board.Name)
				}
			}
			versionNo := versionNos[entry.AgentVersionID]
			source := poolSourceView{
				ID: strconvFormat(entry.ID), AgentID: strconvFormat(entry.AgentID),
				AgentVersionID: strconvFormat(entry.AgentVersionID),
				SourceRunID:    strconvFormat(entry.SourceRunID), SourceRef: entry.SourceRef,
				EntryDate: entry.EntryDate, Status: entry.Status, AgentVersionNo: versionNo,
				Evidence: entry.Evidence, Invalidation: entry.Invalidation,
				BoardCode: boardCodeValue, BoardName: boardNameValue,
				ReviewOwner:       entry.ReviewOwner,
				LastReviewedAt:    nilIfEmptyPtr(isoOrEmpty(entry.LastReviewedAt)),
				EvidenceDetail:    details[poolEvidenceKey(entry.SourceRunID, entry.AgentVersionID, boardCode, entry.InstrumentCode)],
				InvalidatedReason: nilIfEmptyPtr(entry.InvalidatedReason),
				UpdatedAt:         isoOrEmpty(entry.UpdatedAt),
			}
			if source.EvidenceDetail == nil {
				source.EvidenceDetail = details[poolEvidenceKey(entry.SourceRunID, 0, boardCode, entry.InstrumentCode)]
			}
			if source.EvidenceDetail == nil {
				source.EvidenceDetail = details[poolEvidenceKey(entry.SourceRunID, entry.AgentVersionID, "", entry.InstrumentCode)]
			}
			if source.EvidenceDetail == nil {
				source.EvidenceDetail = details[poolEvidenceKey(entry.SourceRunID, 0, "", entry.InstrumentCode)]
			}
			if entry.Status == "active" && !partial {
				source.Check = checks[source.ID]
				source.Preparation = plans.Latest[source.ID]
				if source.Preparation == nil {
					source.Preparation = sector[entry.SourceRunID][entry.InstrumentCode]
				}
			}
			view.Sources = append(view.Sources, source)
		}
		if hasActive {
			view.Status = "active"
		} else if hasReview {
			view.Status = "review_required"
		}
		views = append(views, view)
	}
	return map[string]any{
		"preparation_unavailable": partial,
		"items":                   views, "total": total, "page": page, "page_size": pageSize,
	}, nil
}

func (w *Workbench) loadPoolEntries(ctx context.Context) ([]poolEntryRow, error) {
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT id, COALESCE(pool, ''),
		COALESCE(instrument_code, ''), COALESCE(agent_id, 0), COALESCE(agent_version_id, 0),
		COALESCE(source_run_id, 0), COALESCE(source_ref, ''), COALESCE(entry_date, ''),
		COALESCE(review_owner, 'source_agent'), COALESCE(status, 'active'),
		COALESCE(evidence, ''), COALESCE(invalidation, ''),
		COALESCE(invalidated_by_ref, ''), COALESCE(invalidated_reason, ''),
		COALESCE(last_reviewed_at, ''), COALESCE(reviewed_by_agent_id, 0),
		COALESCE(review_baseline_version_id, 0), COALESCE(updated_at, '')
		FROM workbench_pool_entry WHERE pool = 'attention'
		ORDER BY instrument_code, entry_date, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []poolEntryRow
	for rows.Next() {
		var item poolEntryRow
		if err := rows.Scan(&item.ID, &item.Pool, &item.InstrumentCode, &item.AgentID,
			&item.AgentVersionID, &item.SourceRunID, &item.SourceRef, &item.EntryDate,
			&item.ReviewOwner, &item.Status, &item.Evidence, &item.Invalidation,
			&item.InvalidatedByRef, &item.InvalidatedReason, &item.LastReviewedAt,
			&item.ReviewedByAgentID, &item.ReviewBaselineVersionID, &item.UpdatedAt); err != nil {
			return nil, err
		}
		item.Evidence, err = w.resolveText(item.Evidence)
		if err != nil {
			return nil, err
		}
		item.Invalidation, err = w.resolveText(item.Invalidation)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (w *Workbench) loadPoolEntry(ctx context.Context, id int64) (*poolEntryRow, error) {
	rows, err := w.loadPoolEntries(ctx)
	if err != nil {
		return nil, err
	}
	for _, item := range rows {
		if item.ID == id {
			value := item
			return &value, nil
		}
	}
	return nil, nil
}

func (w *Workbench) agentVersionNumbers(ctx context.Context) (map[int64]*int64, error) {
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, "SELECT id, COALESCE(version_no, 0) FROM agent_version")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]*int64{}
	for rows.Next() {
		var id, version sql.NullInt64
		if err := rows.Scan(&id, &version); err != nil {
			return nil, err
		}
		value := version.Int64
		out[id.Int64] = &value
	}
	return out, rows.Err()
}

func (w *Workbench) loadPoolEvidenceDetails(ctx context.Context, entries []poolEntryRow) (map[string]any, error) {
	out := map[string]any{}
	runIDs := []int64{}
	for _, entry := range entries {
		runIDs = append(runIDs, entry.SourceRunID)
	}
	runIDs = uniqueInt64s(runIDs)
	if len(runIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(runIDs))
	for index, id := range runIDs {
		args[index] = id
	}
	rows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT run_id, agent_version_id, content
		FROM task_submission
		WHERE run_id IN (`+placeholderList(len(runIDs))+`)
		  AND stage IN ('sector_selection', 'sector_candidates')`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var runID, versionID sql.NullInt64
		var contentRaw sql.NullString
		if err := rows.Scan(&runID, &versionID, &contentRaw); err != nil {
			return nil, err
		}
		text, err := w.resolveText(contentRaw.String)
		if err != nil {
			return nil, err
		}
		var content map[string]any
		_ = json.Unmarshal([]byte(text), &content)
		for _, item := range asSlice(content["candidates"]) {
			candidate := asMap(item)
			code := asString(candidate["code"])
			if code == "" {
				continue
			}
			boardCode := asString(candidate["board_code"])
			detail := poolEvidenceDetail(candidate)
			key := poolEvidenceKey(runID.Int64, versionID.Int64, boardCode, code)
			out[key] = detail
			out[poolEvidenceKey(runID.Int64, 0, boardCode, code)] = detail
			if boardCode == "" {
				out[poolEvidenceKey(runID.Int64, versionID.Int64, "", code)] = detail
				out[poolEvidenceKey(runID.Int64, 0, "", code)] = detail
			}
		}
	}
	return out, rows.Err()
}

func poolEvidenceDetail(candidate map[string]any) map[string]any {
	missing := []string{}
	reason := strings.TrimSpace(asString(candidate["reason"]))
	if reason == "" {
		missing = append(missing, "reason")
	}
	metrics := []map[string]any{}
	for _, item := range asSlice(candidate["indicators"]) {
		row := asMap(item)
		name := asString(row["name"])
		if name == "" {
			continue
		}
		metrics = append(metrics, map[string]any{
			"name": name, "value": asString(row["value"]), "unit": nilIfEmpty(asString(row["unit"])),
			"observed_at": asString(row["observed_at"]), "evidence_ref": asString(row["evidence_ref"]),
		})
	}
	if len(metrics) == 0 {
		missing = append(missing, "indicators")
	}
	var entry any
	if raw := asMap(candidate["entry"]); raw != nil {
		entry = map[string]any{
			"for_date": asString(raw["target_date"]), "status": asString(raw["status"]),
			"price_zone": nilIfEmpty(asString(raw["price_zone"])),
			"stop_price": asFloat(raw["stop_price"]),
			"condition":  asString(raw["condition"]), "invalidation": asString(raw["invalidation"]),
		}
	} else {
		missing = append(missing, "entry")
	}
	refs := stringSlice(candidate["evidence_refs"])
	if len(refs) == 0 {
		missing = append(missing, "evidence_refs")
	}
	return map[string]any{
		"reason": reason, "key_metrics": metrics, "entry": entry,
		"evidence_refs": refs, "missing": missing,
	}
}

func poolEvidenceKey(runID, versionID int64, boardCode, code string) string {
	return fmt.Sprintf("%d:%d:%s:%s", runID, versionID, boardCode, code)
}

func sourceBoardCode(sourceRef string) string {
	parts := strings.Split(sourceRef, ":")
	if len(parts) >= 5 && parts[0] == "sector" {
		return parts[4]
	}
	return ""
}

type addPoolEntryInput struct {
	InstrumentCode      string
	AgentID             string
	AgentVersionID      string
	SourceRunID         string
	ValueSourceRef      string
	BoardCode           string
	EntryDate           string
	Evidence            string
	Invalidation        string
	Origin              string
	AdoptedFromRunID    string
	AdoptedBranchID     string
	AdoptedSubmissionID string
	EnforceDailyLimit   bool
	RequireInArtifact   bool
}

type addPoolEntryResult struct {
	ID             string
	InstrumentCode string
	Status         string
	Idempotent     bool
	RejectedReason *string
}

func (w *Workbench) addPoolEntry(ctx context.Context, input addPoolEntryInput) (result addPoolEntryResult, err error) {
	err = w.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		result, err = w.addPoolEntryTx(ctx, tx, input)
		return err
	})
	if err == nil && !result.Idempotent && result.Status == "active" && w.OnStockAdded != nil {
		w.OnStockAdded(result.InstrumentCode)
	}
	return result, err
}

// AddFormalSectorPoolEntry uses the publisher's transaction. The publisher
// verifies the run's eligibility and passes only frozen, completed candidates.
func AddFormalSectorPoolEntry(ctx context.Context, store *storage.Store, tx *sql.Tx, runID, agentID, versionID int64, day, code, board, evidence, invalidation string) (addPoolEntryResult, error) {
	w := &Workbench{store: store}
	if err := w.requireWrite(); err != nil {
		return addPoolEntryResult{}, err
	}
	return w.addPoolEntryTx(ctx, tx, addPoolEntryInput{
		InstrumentCode: code, BoardCode: board, EntryDate: day, Evidence: evidence, Invalidation: invalidation,
		SourceRunID: strconvFormat(runID), AgentID: strconvFormat(agentID), AgentVersionID: strconvFormat(versionID),
		Origin: "postclose_auto", EnforceDailyLimit: true,
	})
}

func (w *Workbench) addPoolEntryTx(ctx context.Context, tx *sql.Tx, input addPoolEntryInput) (addPoolEntryResult, error) {
	if !validDate(input.EntryDate) {
		return addPoolEntryResult{}, httpserver.BadRequest("entry_date 必须是 YYYY-MM-DD")
	}
	if strings.TrimSpace(input.InstrumentCode) == "" {
		return addPoolEntryResult{}, httpserver.BadRequest("instrument_code 必须提供")
	}
	origin := input.Origin
	if origin == "" {
		origin = "postclose_auto"
	}
	agentID, _ := parseID(input.AgentID)
	versionID, _ := parseID(input.AgentVersionID)
	runID, _ := parseID(input.SourceRunID)
	var sourceRef string
	if origin == "value_confirmed" {
		if !strings.HasPrefix(input.ValueSourceRef, "value:formal:") {
			return addPoolEntryResult{}, httpserver.BadRequest("价值来源无效")
		}
		sourceRef = input.ValueSourceRef
	} else {
		if strings.TrimSpace(input.BoardCode) == "" {
			return addPoolEntryResult{}, httpserver.BadRequest("board_code 必须提供")
		}
		sourceRef = fmt.Sprintf("sector:%s:%s:%s:%s:%s",
			input.SourceRunID, input.AgentID, input.AgentVersionID, input.BoardCode, input.InstrumentCode)
	}
	var existingID int64
	var existingStatus string
	err := tx.QueryRowContext(ctx, `SELECT id, COALESCE(status, 'active')
		FROM workbench_pool_entry WHERE pool = 'attention' AND instrument_code = ? AND source_ref = ?`,
		input.InstrumentCode, sourceRef).Scan(&existingID, &existingStatus)
	if err == nil {
		return addPoolEntryResult{
			ID: strconvFormat(existingID), InstrumentCode: input.InstrumentCode,
			Status: existingStatus, Idempotent: true,
		}, nil
	}
	if err != sql.ErrNoRows {
		return addPoolEntryResult{}, err
	}
	if input.RequireInArtifact {
		if err := w.assertSourceProduced(ctx, input); err != nil {
			return addPoolEntryResult{}, err
		}
	}
	if input.EnforceDailyLimit {
		var usedCount int
		var already bool
		if err := tx.QueryRowContext(ctx, sectorDailyUsage,
			input.InstrumentCode, agentID, input.EntryDate).Scan(&usedCount, &already); err != nil {
			return addPoolEntryResult{}, err
		}
		if !already && usedCount >= 2 {
			reason := fmt.Sprintf("该 Agent 在 %s 已新增 %d 只，达上限 2", input.EntryDate, usedCount)
			return addPoolEntryResult{InstrumentCode: input.InstrumentCode, Status: "review_required", RejectedReason: &reason}, nil
		}
	}
	now := nowISO(w.now())
	storedEvidence, err := w.offloadOptionalText(truncateRunes(input.Evidence, 4000))
	if err != nil {
		return addPoolEntryResult{}, err
	}
	storedInvalidation, err := w.offloadOptionalText(truncateRunes(input.Invalidation, 1000))
	if err != nil {
		return addPoolEntryResult{}, err
	}
	var adoptedRun, adoptedSubmission any
	if input.AdoptedFromRunID != "" {
		adoptedRun = input.AdoptedFromRunID
	}
	if input.AdoptedSubmissionID != "" {
		adoptedSubmission = input.AdoptedSubmissionID
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO workbench_pool_entry
		(pool, instrument_code, agent_id, agent_version_id, source_run_id, source_ref,
		 entry_date, review_owner, status, evidence, invalidation, entry_origin,
		 adopted_from_run_id, adopted_branch_id, adopted_submission_id, created_at, updated_at)
		VALUES ('attention', ?, ?, ?, ?, ?, ?, 'source_agent', 'active', ?, ?, ?, ?, ?, ?, ?, ?)`,
		input.InstrumentCode, agentID, versionID, runID, sourceRef, input.EntryDate,
		storedEvidence, storedInvalidation,
		origin, adoptedRun, nullString(input.AdoptedBranchID), adoptedSubmission, now, now)
	if err != nil {
		return addPoolEntryResult{}, err
	}
	id, _ := res.LastInsertId()
	return addPoolEntryResult{
		ID: strconvFormat(id), InstrumentCode: input.InstrumentCode,
		Status: "active", Idempotent: false,
	}, nil
}

func (w *Workbench) assertSourceProduced(ctx context.Context, input addPoolEntryInput) error {
	runID, err := parseID(input.SourceRunID)
	if err != nil {
		return &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "SOURCE_RUN_NOT_FOUND", Message: "来源运行不存在"}
	}
	run, err := w.loadRunByID(ctx, runID, nil)
	if err != nil {
		return err
	}
	if run == nil {
		runs, err := w.loadRunsQuery(ctx, jobRunSelect+" WHERE r.id = ? LIMIT 1", runID)
		if err != nil {
			return err
		}
		if len(runs) > 0 {
			run = runs[0]
		}
	}
	if run == nil {
		return &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "SOURCE_RUN_NOT_FOUND", Message: "来源运行不存在"}
	}
	if run.PipelineProtocol == evidenceSchema || asBool(run.RunSnapshot["simulation"]) || asBool(run.RunSnapshot["shadow_product"]) || run.SideEffectPolicy == "none" {
		return &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "SOURCE_NOT_FORMAL", Message: "来源运行不允许通过旧接口入池"}
	}
	if run.Status != "success" && run.Status != "partial" {
		return &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "SOURCE_NOT_FORMAL", Message: fmt.Sprintf("来源运行状态为 %s，不能入池", run.Status)}
	}
	for _, value := range run.Artifacts {
		artifact := asMap(value)
		if asString(artifact["kind"]) != branchArtifactKind {
			continue
		}
		slot := asMap(asMap(artifact["slots"])[input.AgentVersionID])
		if slot == nil || asString(slot["status"]) != "success" {
			continue
		}
		for _, pick := range asSlice(asMap(slot["output"])["instruments"]) {
			if normalizeCode(asString(asMap(pick)["code"])) == normalizeCode(input.InstrumentCode) {
				return nil
			}
		}
	}
	return &httpserver.APIError{
		HTTPStatus: http.StatusConflict, Code: "SOURCE_ARTIFACT_MISMATCH",
		Message: fmt.Sprintf("来源产物里没有 %s，拒绝入池", input.InstrumentCode),
	}
}

func (w *Workbench) poolAdd(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	var body struct {
		InstrumentCode string `json:"instrument_code"`
		AgentID        string `json:"agent_id"`
		AgentVersionID string `json:"agent_version_id"`
		SourceRunID    string `json:"source_run_id"`
		BoardCode      string `json:"board_code"`
		EntryDate      string `json:"entry_date"`
		Evidence       string `json:"evidence"`
		Invalidation   string `json:"invalidation"`
	}
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return 0, nil, err
	}
	for key, value := range map[string]string{
		"instrument_code": body.InstrumentCode, "agent_id": body.AgentID,
		"agent_version_id": body.AgentVersionID, "source_run_id": body.SourceRunID,
		"board_code": body.BoardCode, "entry_date": body.EntryDate,
	} {
		if strings.TrimSpace(value) == "" {
			return 0, nil, httpserver.BadRequest(key + " 必须提供")
		}
	}
	result, err := w.addPoolEntry(r.Context(), addPoolEntryInput{
		InstrumentCode: body.InstrumentCode, AgentID: body.AgentID,
		AgentVersionID: body.AgentVersionID, SourceRunID: body.SourceRunID,
		BoardCode: body.BoardCode, EntryDate: body.EntryDate,
		Evidence: body.Evidence, Invalidation: body.Invalidation,
		EnforceDailyLimit: true, RequireInArtifact: true,
	})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, map[string]any{
		"id": result.ID, "instrument_code": result.InstrumentCode,
		"status": result.Status, "idempotent": result.Idempotent,
		"rejected_reason": result.RejectedReason,
	}, nil
}

func poolEntryJSON(entry *poolEntryRow) map[string]any {
	return map[string]any{
		"id": strconvFormat(entry.ID), "pool": firstNonEmpty(entry.Pool, "attention"),
		"instrument_code": entry.InstrumentCode, "agent_id": strconvFormat(entry.AgentID),
		"agent_version_id": strconvFormat(entry.AgentVersionID),
		"source_run_id":    strconvFormat(entry.SourceRunID), "source_ref": entry.SourceRef,
		"entry_date": entry.EntryDate, "review_owner": entry.ReviewOwner,
		"status": entry.Status, "evidence": entry.Evidence, "invalidation": entry.Invalidation,
		"invalidated_by_ref": nilIfEmpty(entry.InvalidatedByRef),
		"invalidated_reason": nilIfEmpty(entry.InvalidatedReason),
		"last_reviewed_at":   nilIfEmpty(isoOrEmpty(entry.LastReviewedAt)),
		"reviewed_by_agent_id": func() any {
			if entry.ReviewedByAgentID == 0 {
				return nil
			}
			return strconvFormat(entry.ReviewedByAgentID)
		}(),
		"review_baseline_version_id": func() any {
			if entry.ReviewBaselineVersionID == 0 {
				return nil
			}
			return strconvFormat(entry.ReviewBaselineVersionID)
		}(),
		"updated_at": isoOrEmpty(entry.UpdatedAt),
	}
}

func (w *Workbench) poolInvalidate(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := w.requireWrite(); err != nil {
		return nil, err
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "POOL_ENTRY_NOT_FOUND", Message: "入池记录不存在"}
	}
	var body struct {
		Reason            string `json:"reason"`
		ExpectedUpdatedAt string `json:"expected_updated_at"`
	}
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(body.Reason)
	if reason == "" {
		return nil, httpserver.BadRequest("必须写明失效原因")
	}
	entry, err := w.loadPoolEntry(r.Context(), id)
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "POOL_ENTRY_NOT_FOUND", Message: "入池记录不存在"}
	}
	if entry.Status == "invalidated" {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "ALREADY_INVALIDATED", Message: "该来源已失效"}
	}
	if body.ExpectedUpdatedAt != "" && isoOrEmpty(body.ExpectedUpdatedAt) != isoOrEmpty(entry.UpdatedAt) {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "REVISION_CONFLICT", Message: "该记录已变化，请重新读取后再操作"}
	}
	now := nowISO(w.now())
	_, err = w.store.OLTP.Writer.ExecContext(r.Context(), `UPDATE workbench_pool_entry
		SET status = 'invalidated', invalidated_reason = ?, invalidated_by_ref = 'manual:invalidated',
		    updated_at = ? WHERE id = ?`, truncateRunes(reason, 500), now, id)
	if err != nil {
		return nil, err
	}
	entry.Status, entry.InvalidatedReason, entry.InvalidatedByRef, entry.UpdatedAt =
		"invalidated", truncateRunes(reason, 500), "manual:invalidated", now
	return poolEntryJSON(entry), nil
}

func (w *Workbench) poolInstrumentRemove(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := w.requireWrite(); err != nil {
		return nil, err
	}
	code := strings.TrimSpace(r.PathValue("code"))
	if code == "" {
		return nil, httpserver.BadRequest("instrument_code 必须提供")
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	entries, err := w.loadPoolEntries(r.Context())
	if err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(body.Reason)
	if reason == "" {
		reason = "用户手动移除"
	}
	now := nowISO(w.now())
	removed := []map[string]any{}
	var removedRows []poolEntryRow
	for _, entry := range entries {
		if entry.InstrumentCode == code && entry.Status != "invalidated" {
			_, err := w.store.OLTP.Writer.ExecContext(r.Context(), `UPDATE workbench_pool_entry
				SET status = 'invalidated', invalidated_reason = ?, invalidated_by_ref = 'manual:removed',
				    updated_at = ? WHERE id = ?`, truncateRunes(reason, 500), now, entry.ID)
			if err != nil {
				return nil, err
			}
			entry.Status = "invalidated"
			entry.InvalidatedReason = truncateRunes(reason, 500)
			entry.InvalidatedByRef = "manual:removed"
			entry.UpdatedAt = now
			removedRows = append(removedRows, entry)
			removed = append(removed, poolEntryJSON(&entry))
		}
	}
	if len(removedRows) == 0 {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "POOL_ENTRY_NOT_FOUND", Message: "该标的不在关注池，或来源已全部失效"}
	}
	return map[string]any{"instrument_code": code, "entries": removed}, nil
}

func (w *Workbench) poolHandover(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := w.requireWrite(); err != nil {
		return nil, err
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "POOL_ENTRY_NOT_FOUND", Message: "入池记录不存在"}
	}
	var body struct {
		ExpectedUpdatedAt string `json:"expected_updated_at"`
	}
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	entry, err := w.loadPoolEntry(r.Context(), id)
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "POOL_ENTRY_NOT_FOUND", Message: "入池记录不存在"}
	}
	if body.ExpectedUpdatedAt != "" && isoOrEmpty(body.ExpectedUpdatedAt) != isoOrEmpty(entry.UpdatedAt) {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "REVISION_CONFLICT", Message: "该记录已变化，请重新读取后再操作"}
	}
	now := nowISO(w.now())
	_, err = w.store.OLTP.Writer.ExecContext(r.Context(), `UPDATE workbench_pool_entry
		SET review_owner = 'source_agent', reviewed_by_agent_id = NULL, status = 'active',
		    review_baseline_version_id = agent_version_id, updated_at = ? WHERE id = ?`, now, id)
	if err != nil {
		return nil, err
	}
	entry.ReviewOwner, entry.ReviewedByAgentID, entry.Status = "source_agent", 0, "active"
	entry.ReviewBaselineVersionID, entry.UpdatedAt = entry.AgentVersionID, now
	return poolEntryJSON(entry), nil
}

func (w *Workbench) poolEntryReview(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "POOL_ENTRY_NOT_FOUND", Message: "入池记录不存在"}
	}
	var body struct {
		Date              string `json:"date"`
		ExpectedUpdatedAt string `json:"expected_updated_at"`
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
	open, err := w.duckTradingDayOpen(r.Context(), date)
	if err != nil {
		return 0, nil, err
	}
	if open == nil {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "TRADING_DAY_UNCONFIRMED", Message: "交易日日历未确认该日期，不能发起复核"}
	}
	if !*open {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusBadRequest, Code: "NOT_TRADING_DAY", Message: "该日期不是开市日"}
	}
	entry, err := w.loadPoolEntry(r.Context(), id)
	if err != nil {
		return 0, nil, err
	}
	if entry == nil {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "POOL_ENTRY_NOT_FOUND", Message: "入池记录不存在"}
	}
	if body.ExpectedUpdatedAt != "" && isoOrEmpty(body.ExpectedUpdatedAt) != isoOrEmpty(entry.UpdatedAt) {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "REVISION_CONFLICT", Message: "该来源已变化，请刷新后重新核对"}
	}
	if existing, err := w.findEntryReviewRun(r.Context(), entry.ID); err != nil {
		return 0, nil, err
	} else if existing != nil {
		artifact := existing.Artifact
		if isActiveStatus(existing.Run.Status) {
			return http.StatusCreated, map[string]any{
				"run_id": strconvFormat(existing.Run.ID), "date": date, "entry_id": strconvFormat(entry.ID),
				"state": "in_flight", "decision": nil, "reused": false, "in_flight": true,
				"artifact": artifact,
			}, nil
		}
		decision := asMap(artifact["decision"])
		if decision != nil && asString(decision["state"]) == "success" &&
			asString(artifact["entry_version_id"]) == strconvFormat(entry.AgentVersionID) &&
			isoOrEmpty(asString(artifact["entry_updated_at"])) == isoOrEmpty(entry.UpdatedAt) {
			return http.StatusCreated, map[string]any{
				"run_id": strconvFormat(existing.Run.ID), "date": asString(artifact["date"]),
				"entry_id": strconvFormat(entry.ID), "state": "reused",
				"decision": decision, "reused": true, "in_flight": false,
			}, nil
		}
	}
	if result, called, err := w.callTrigger(r.Context(), "pool.entry_review", map[string]any{
		"entry_id": strconvFormat(entry.ID), "date": date,
	}); err != nil {
		return 0, nil, err
	} else if called {
		if value := triggerMap(result); value != nil {
			return http.StatusCreated, value, nil
		}
	}
	attempt := int64(1)
	artifact := map[string]any{
		"kind": entryReviewKind, "business_key": fmt.Sprintf("%s:%s:%d", entryReviewKind, date, entry.ID),
		"entry_id": strconvFormat(entry.ID), "instrument_code": entry.InstrumentCode,
		"date": date, "attempt": attempt, "lock_protocol": "session-lock-v1",
		"stage": "running", "entry_version_id": strconvFormat(entry.AgentVersionID),
		"entry_updated_at":   isoOrEmpty(entry.UpdatedAt),
		"entry_invalidation": entry.Invalidation, "entry_evidence": entry.Evidence,
		"facts_dates": []any{}, "facts_fingerprint": "", "facts_meta": []any{},
		"captured_at": nil, "decision": nil, "confirmation": nil,
	}
	runID, _, err := w.insertRun(r.Context(), insertRunInput{
		JobCode: "workbench_pool_review", JobName: "系统关注池每日复核", JobType: "analysis",
		TargetDate: date, TriggerKind: "manual", Status: "queued",
		ScopeKey: fmt.Sprintf("entry:%d", entry.ID), PipelineProtocol: pipelineSchema,
		SideEffectPolicy: "none", Artifacts: []any{artifact}, Gaps: []string{},
	})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, map[string]any{
		"run_id": strconvFormat(runID), "date": date, "entry_id": strconvFormat(entry.ID),
		"state": "in_flight", "decision": nil, "reused": false, "in_flight": true,
	}, nil
}

type entryReviewRun struct {
	Run      *jobRun
	Artifact map[string]any
}

func (w *Workbench) findEntryReviewRun(ctx context.Context, entryID int64) (*entryReviewRun, error) {
	runs, err := w.loadRuns(ctx, "d.code = ?", "workbench_pool_review")
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		artifact := entryReviewArtifactForRun(run, entryID)
		if artifact != nil {
			return &entryReviewRun{Run: run, Artifact: artifact}, nil
		}
	}
	return nil, nil
}

func entryReviewArtifactForRun(run *jobRun, entryID int64) map[string]any {
	if artifact := findEntryReviewArtifact(run.Artifacts, entryID); artifact != nil {
		return artifact
	}
	if run.ScopeKey == "entry:"+strconvFormat(entryID) {
		return map[string]any{"date": run.TargetDate, "entry_id": strconvFormat(entryID)}
	}
	return nil
}

func findEntryReviewArtifact(artifacts []any, entryID int64) map[string]any {
	for _, value := range artifacts {
		artifact := asMap(value)
		if asString(artifact["kind"]) == entryReviewKind && asInt(artifact["entry_id"]) == entryID {
			return artifact
		}
	}
	return nil
}

func (w *Workbench) poolEntryReviewRead(_ http.ResponseWriter, r *http.Request) (any, error) {
	entryID, err := parseID(r.PathValue("id"))
	if err != nil {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "POOL_ENTRY_NOT_FOUND", Message: "入池记录不存在"}
	}
	entry, err := w.loadPoolEntry(r.Context(), entryID)
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "POOL_ENTRY_NOT_FOUND", Message: "入池记录不存在"}
	}
	var review *entryReviewRun
	if raw := strings.TrimSpace(r.URL.Query().Get("run_id")); raw != "" {
		runID, err := parseID(raw)
		if err != nil {
			return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "RUN_NOT_FOUND", Message: "复核运行不存在"}
		}
		run, err := w.loadRunByID(r.Context(), runID, []string{"workbench_pool_review"})
		if err != nil {
			return nil, err
		}
		if run == nil {
			return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "RUN_NOT_FOUND", Message: "复核运行不存在"}
		}
		artifact := entryReviewArtifactForRun(run, entry.ID)
		if artifact == nil {
			return nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "RUN_SOURCE_MISMATCH", Message: "该运行不属于所选来源"}
		}
		review = &entryReviewRun{Run: run, Artifact: artifact}
	} else {
		review, err = w.findEntryReviewRun(r.Context(), entry.ID)
		if err != nil {
			return nil, err
		}
	}
	name := w.instrumentName(r.Context(), entry.InstrumentCode)
	view := map[string]any{
		"run_id": "", "date": "", "status": "",
		"entry_id": strconvFormat(entry.ID), "instrument_code": entry.InstrumentCode,
		"instrument_name": name, "entry_status": entry.Status,
		"entry_version_id": strconvFormat(entry.AgentVersionID),
		"entry_updated_at": isoOrEmpty(entry.UpdatedAt),
		"invalidation":     entry.Invalidation, "evidence": entry.Evidence,
		"entry_invalidation": nil, "entry_evidence": nil,
		"facts_dates": []any{}, "captured_at": nil,
		"reviewer_agent_id": nil, "reviewer": nil,
		"decision": nil, "confirmation": nil, "action": "none",
	}
	if review == nil {
		return view, nil
	}
	artifact := review.Artifact
	decision := asMap(artifact["decision"])
	view["run_id"] = strconvFormat(review.Run.ID)
	view["date"] = asString(artifact["date"])
	view["status"] = review.Run.Status
	view["entry_invalidation"] = nilIfEmpty(asString(artifact["entry_invalidation"]))
	view["entry_evidence"] = nilIfEmpty(asString(artifact["entry_evidence"]))
	view["facts_dates"] = defaultEmptySlice(artifact["facts_dates"])
	view["captured_at"] = artifact["captured_at"]
	view["decision"] = artifact["decision"]
	view["confirmation"] = artifact["confirmation"]
	if decision != nil {
		view["reviewer_agent_id"] = decision["reviewer_agent_id"]
		view["reviewer"] = decision["reviewer"]
	}
	view["action"] = deriveEntryReviewAction(review.Run, artifact, entry)
	return view, nil
}

func (w *Workbench) poolEntryConfirmInvalidation(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := w.requireWrite(); err != nil {
		return nil, err
	}
	entryID, err := parseID(r.PathValue("id"))
	if err != nil {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "POOL_ENTRY_NOT_FOUND", Message: "入池记录不存在"}
	}
	runID, err := parseID(r.PathValue("runId"))
	if err != nil {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "RUN_NOT_FOUND", Message: "复核运行不存在"}
	}
	var body struct {
		ExpectedUpdatedAt string `json:"expected_updated_at"`
	}
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return nil, err
	}
	entry, err := w.loadPoolEntry(r.Context(), entryID)
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "POOL_ENTRY_NOT_FOUND", Message: "入池记录不存在"}
	}
	run, err := w.loadRunByID(r.Context(), runID, []string{"workbench_pool_review"})
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "RUN_NOT_FOUND", Message: "复核运行不存在"}
	}
	artifact := findEntryReviewArtifact(run.Artifacts, entry.ID)
	if artifact == nil {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "RUN_SOURCE_MISMATCH", Message: "该运行不属于所选来源"}
	}
	if confirmation := asMap(artifact["confirmation"]); confirmation != nil {
		return map[string]any{
			"entry": poolEntryJSON(entry), "confirmation": confirmation, "idempotent": true,
		}, nil
	}
	if entryReviewStage(artifact) != "settled" || run.Status != "success" {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "RUN_NOT_SETTLED", Message: "该建议尚未成功结算，不能确认"}
	}
	decision := asMap(artifact["decision"])
	if decision == nil || asString(decision["state"]) != "success" ||
		asString(decision["verdict"]) != "invalidated" {
		return nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "NOT_INVALIDATION_SUGGESTION", Message: "该建议不是成功的失效建议，不能确认"}
	}
	invalidatedByRef := fmt.Sprintf("review:%d:%s", run.ID, asString(artifact["entry_version_id"]))
	idempotent := false
	if entry.Status == "invalidated" {
		if entry.InvalidatedByRef != invalidatedByRef {
			return nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "ALREADY_INVALIDATED", Message: "该来源已失效，不能再用旧建议确认"}
		}
		idempotent = true
	} else {
		if strconvFormat(entry.AgentVersionID) != asString(artifact["entry_version_id"]) ||
			isoOrEmpty(entry.UpdatedAt) != isoOrEmpty(asString(artifact["entry_updated_at"])) {
			return nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "REVISION_CONFLICT", Message: "该来源在复核后已更新，旧建议不能确认"}
		}
		if body.ExpectedUpdatedAt != "" && isoOrEmpty(body.ExpectedUpdatedAt) != isoOrEmpty(entry.UpdatedAt) {
			return nil, &httpserver.APIError{HTTPStatus: http.StatusConflict, Code: "REVISION_CONFLICT", Message: "该来源已变化，请刷新后重新核对"}
		}
		reason := truncateRunes(firstNonEmpty(asString(decision["reason"]), "手动复核建议失效"), 500)
		now := nowISO(w.now())
		_, err = w.store.OLTP.Writer.ExecContext(r.Context(), `UPDATE workbench_pool_entry SET
			status = 'invalidated', invalidated_reason = ?, invalidated_by_ref = ?,
			last_reviewed_at = ?, updated_at = ? WHERE id = ?`,
			reason, invalidatedByRef, now, now, entry.ID)
		if err != nil {
			return nil, err
		}
		entry.Status, entry.InvalidatedReason, entry.InvalidatedByRef = "invalidated", reason, invalidatedByRef
		entry.LastReviewedAt, entry.UpdatedAt = now, now
	}
	confirmation := map[string]any{
		"at": nowISO(w.now()), "run_id": strconvFormat(run.ID), "entry_id": strconvFormat(entry.ID),
		"entry_version_id":   asString(artifact["entry_version_id"]),
		"invalidated_by_ref": invalidatedByRef,
		"reason":             firstNonEmpty(asString(decision["reason"]), entry.InvalidatedReason),
	}
	artifact["confirmation"] = confirmation
	if err := w.updateRunArtifacts(r.Context(), run.ID, run.Artifacts); err != nil {
		return nil, err
	}
	return map[string]any{
		"entry": poolEntryJSON(entry), "confirmation": confirmation, "idempotent": idempotent,
	}, nil
}

func entryReviewStage(artifact map[string]any) string {
	stage := asString(artifact["stage"])
	if stage == "running" || stage == "settled" {
		return stage
	}
	if asMap(artifact["decision"]) != nil {
		return "settled"
	}
	return "running"
}

func deriveEntryReviewAction(run *jobRun, artifact map[string]any, entry *poolEntryRow) string {
	if run == nil || artifact == nil {
		return "none"
	}
	if isActiveStatus(run.Status) {
		return "in_flight"
	}
	if asMap(artifact["confirmation"]) != nil {
		return "confirmed"
	}
	if entryReviewStage(artifact) != "settled" {
		return "failed"
	}
	decision := asMap(artifact["decision"])
	if decision == nil || asString(decision["state"]) == "failed" {
		return "failed"
	}
	if asString(decision["state"]) != "success" || asString(decision["verdict"]) != "invalidated" {
		return "no_action"
	}
	if entry.Status == "invalidated" {
		ownRef := fmt.Sprintf("review:%d:%s", run.ID, asString(artifact["entry_version_id"]))
		if entry.InvalidatedByRef == ownRef {
			return "confirmed"
		}
		return "invalidated_elsewhere"
	}
	if strconvFormat(entry.AgentVersionID) == asString(artifact["entry_version_id"]) &&
		isoOrEmpty(entry.UpdatedAt) == isoOrEmpty(asString(artifact["entry_updated_at"])) {
		return "pending_confirmation"
	}
	return "stale"
}

func (w *Workbench) poolReview(_ http.ResponseWriter, r *http.Request) (int, any, error) {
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
	if result, called, err := w.callTrigger(r.Context(), "pool.review", map[string]any{"date": date}); err != nil {
		return 0, nil, err
	} else if called {
		if value := triggerMap(result); value != nil {
			return http.StatusCreated, value, nil
		}
	}
	artifact := map[string]any{
		"kind": poolReviewKind, "business_key": "pool_review:" + date,
		"date": date, "entries": map[string]any{},
	}
	runID, _, err := w.insertRun(r.Context(), insertRunInput{
		JobCode: "workbench_pool_review", JobName: "系统关注池每日复核", JobType: "analysis",
		TargetDate: date, TriggerKind: "manual", Status: "queued", ScopeKey: "global",
		PipelineProtocol: pipelineSchema, SideEffectPolicy: "none",
		Artifacts: []any{artifact}, Gaps: []string{},
	})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, map[string]any{
		"run_id": strconvFormat(runID), "date": date, "status": "queued",
		"decisions": []any{}, "summary": map[string]int{"total": 0},
	}, nil
}

func (w *Workbench) poolRetry(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	var body struct {
		RunID string `json:"run_id"`
		Date  string `json:"date"`
	}
	if err := httpserver.ReadJSON(r, &body); err != nil {
		return 0, nil, err
	}
	runID, err := parseID(body.RunID)
	if err != nil || !validDate(body.Date) {
		return 0, nil, httpserver.BadRequest("run_id 与 date 必须提供")
	}
	run, err := w.loadRunByID(r.Context(), runID, []string{"workbench_pool_review"})
	if err != nil {
		return 0, nil, err
	}
	if run == nil {
		return 0, nil, &httpserver.APIError{HTTPStatus: http.StatusNotFound, Code: "RUN_NOT_FOUND", Message: "复核运行不存在"}
	}
	if result, called, err := w.callTrigger(r.Context(), "pool.retry", map[string]any{
		"run_id": strconvFormat(runID), "date": body.Date,
	}); err != nil {
		return 0, nil, err
	} else if called {
		if value := triggerMap(result); value != nil {
			return http.StatusCreated, value, nil
		}
	}
	_, err = w.store.OLTP.Writer.ExecContext(r.Context(), `UPDATE job_run SET status = 'queued',
		finished_at = NULL WHERE id = ?`, runID)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, map[string]any{
		"run_id": strconvFormat(runID), "date": body.Date, "status": "queued",
		"decisions": []any{}, "summary": map[string]int{"total": 0, "retried": 0},
	}, nil
}

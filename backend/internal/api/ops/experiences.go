package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

// 经验管理与提案审核 API。口径见 specs/经验管理与Agent进化闭环/评审说明.md §4：
// 新接口挂在 /api/ops/experiences/*，旧 /api/memory/*（及前端兼容的
// /api/ops/memory/*）保持完全可用。

const (
	// experienceDistillJobCode is the 经验提炼 Agent task registered by module B.
	experienceDistillJobCode = "workbench_experience_distill"

	experienceDefaultQueryLimit = 50
	experienceMaxQueryLimit     = 200
	experienceDefaultListLimit  = 100
	experienceMaxListLimit      = 500

	// experienceProposalTextMax bounds each free-text proposal field written to
	// the OLTP row; content is offloaded to the blob store past this size.
	experienceProposalTextMax = 8000
)

var (
	experienceDomains = map[string]struct{}{
		llm.ExperienceDomainMarketSector: {}, llm.ExperienceDomainStock: {},
	}
	experienceProposalStatuses = map[string]struct{}{
		"pending": {}, "approved": {}, "rejected": {},
	}
	experienceProposalActions = map[string]struct{}{
		"create": {}, "merge": {}, "conflict": {}, "verify": {},
	}
	experienceProposalResolutions = map[string]struct{}{
		"keep_both": {}, "replace": {}, "mark_review": {},
	}
	experienceProposalVerdicts = map[string]struct{}{
		"confirmed": {}, "refuted": {},
	}
	experienceDistillSourceTypes = map[string]struct{}{
		"distill": {}, "recap": {},
	}
)

// experienceProposalColumns is the column list shared by every proposal read.
const experienceProposalColumns = `id, run_id, source_type, source_label, target_date, action,
	target_memory_id, domain, title, summary, content, invalidation, tags_json, rationale,
	evidence_json, verdict, status, decision_note, applied_memory_id, created_at, decided_at`

type experienceProposalTarget struct {
	ID            int64  `json:"id"`
	Title         string `json:"title"`
	Summary       string `json:"summary"`
	Content       string `json:"content"`
	Invalidation  string `json:"invalidation"`
	Domain        string `json:"domain"`
	MemoryVersion int64  `json:"memory_version"`
	Status        string `json:"status"`
	LastVerified  string `json:"last_verified_at"`
}

type experienceProposalView struct {
	ID             int64                     `json:"id"`
	RunID          *int64                    `json:"run_id"`
	SourceType     string                    `json:"source_type"`
	SourceLabel    string                    `json:"source_label"`
	TargetDate     string                    `json:"target_date"`
	Action         string                    `json:"action"`
	TargetMemoryID *int64                    `json:"target_memory_id"`
	Domain         string                    `json:"domain"`
	Title          string                    `json:"title"`
	Summary        string                    `json:"summary"`
	Content        string                    `json:"content"`
	Invalidation   string                    `json:"invalidation"`
	Tags           []string                  `json:"tags"`
	Rationale      string                    `json:"rationale"`
	Evidence       []any                     `json:"evidence"`
	Verdict        string                    `json:"verdict"`
	Status         string                    `json:"status"`
	DecisionNote   string                    `json:"decision_note"`
	AppliedID      *int64                    `json:"applied_memory_id"`
	CreatedAt      string                    `json:"created_at"`
	DecidedAt      *string                   `json:"decided_at"`
	TargetMemory   *experienceProposalTarget `json:"target_memory,omitempty"`
}

func (a *API) resolveProposalText(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	if !strings.HasPrefix(raw, storage.BlobPrefix) {
		return raw, nil
	}
	return a.store.Blobs.Resolve(raw)
}

func (a *API) scanProposal(row rowScanner) (*experienceProposalView, error) {
	view := &experienceProposalView{}
	var runID, targetMemoryID, appliedID sql.NullInt64
	var decidedAt sql.NullString
	var sourceType, sourceLabel, targetDate, action, domain sql.NullString
	var title, summary, content, invalidation, tagsJSON, rationale, evidenceJSON sql.NullString
	var verdict, status, decisionNote, createdAt sql.NullString
	if err := row.Scan(&view.ID, &runID, &sourceType, &sourceLabel, &targetDate, &action,
		&targetMemoryID, &domain, &title, &summary, &content, &invalidation, &tagsJSON, &rationale,
		&evidenceJSON, &verdict, &status, &decisionNote, &appliedID, &createdAt, &decidedAt); err != nil {
		return nil, err
	}
	if sourceType.Valid && sourceLabel.Valid && sourceLabel.String != "" {
		if resolved, err := a.resolveProposalText(sourceLabel.String); err == nil {
			sourceLabel.String = resolved
		}
	}
	if sourceType.Valid && sourceType.String == "recap" && (!sourceLabel.Valid || strings.TrimSpace(sourceLabel.String) == "") {
		sourceLabel.String = "盘后复盘"
	}
	if runID.Valid {
		value := runID.Int64
		view.RunID = &value
	}
	if targetMemoryID.Valid {
		value := targetMemoryID.Int64
		view.TargetMemoryID = &value
	}
	if appliedID.Valid {
		value := appliedID.Int64
		view.AppliedID = &value
	}
	if decidedAt.Valid && strings.TrimSpace(decidedAt.String) != "" {
		value := decidedAt.String
		view.DecidedAt = &value
	}
	var err error
	fields := []struct {
		raw   sql.NullString
		dest  *string
		label string
	}{
		{sourceType, &view.SourceType, "source_type"},
		{sourceLabel, &view.SourceLabel, "source_label"},
		{targetDate, &view.TargetDate, "target_date"},
		{action, &view.Action, "action"},
		{domain, &view.Domain, "domain"},
		{title, &view.Title, "title"},
		{summary, &view.Summary, "summary"},
		{content, &view.Content, "content"},
		{invalidation, &view.Invalidation, "invalidation"},
		{rationale, &view.Rationale, "rationale"},
		{verdict, &view.Verdict, "verdict"},
		{status, &view.Status, "status"},
		{decisionNote, &view.DecisionNote, "decision_note"},
		{createdAt, &view.CreatedAt, "created_at"},
	}
	for _, field := range fields {
		resolved, err := a.resolveProposalText(field.raw.String)
		if err != nil {
			return nil, fmt.Errorf("resolve proposal %s: %w", field.label, err)
		}
		*field.dest = resolved
	}
	resolvedTags, err := a.resolveProposalText(tagsJSON.String)
	if err != nil {
		return nil, err
	}
	view.Tags = []string{}
	if strings.TrimSpace(resolvedTags) != "" {
		if err := json.Unmarshal([]byte(resolvedTags), &view.Tags); err != nil || view.Tags == nil {
			view.Tags = []string{}
		}
	}
	resolvedEvidence, err := a.resolveProposalText(evidenceJSON.String)
	if err != nil {
		return nil, err
	}
	view.Evidence = []any{}
	if strings.TrimSpace(resolvedEvidence) != "" {
		if err := json.Unmarshal([]byte(resolvedEvidence), &view.Evidence); err != nil || view.Evidence == nil {
			view.Evidence = []any{}
		}
	}
	if view.Domain == "" {
		view.Domain = "market"
	}
	return view, nil
}

func (a *API) scanProposalRows(rows *sql.Rows) ([]*experienceProposalView, error) {
	out := make([]*experienceProposalView, 0, 16)
	for rows.Next() {
		view, err := a.scanProposal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, view)
	}
	return out, rows.Err()
}

// readProposal loads one proposal by id, or nil when it does not exist.
func (a *API) readProposal(ctx context.Context, id int64) (*experienceProposalView, error) {
	row := a.store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT `+experienceProposalColumns+` FROM experience_proposal WHERE id = ?`, id)
	view, err := a.scanProposal(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return view, nil
}

// attachTargetMemories fills target_memory for proposals pointing at an
// existing experience so the console can render a merge/conflict diff.
func (a *API) attachTargetMemories(ctx context.Context, items []*experienceProposalView) error {
	ids := make([]int64, 0, len(items))
	seen := map[int64]struct{}{}
	for _, item := range items {
		if item.TargetMemoryID == nil || *item.TargetMemoryID <= 0 {
			continue
		}
		if _, ok := seen[*item.TargetMemoryID]; ok {
			continue
		}
		seen[*item.TargetMemoryID] = struct{}{}
		ids = append(ids, *item.TargetMemoryID)
	}
	if len(ids) == 0 {
		return nil
	}
	targets := make(map[int64]*experienceProposalTarget, len(ids))
	for _, id := range ids {
		row := a.store.OLTP.Reader.QueryRowContext(ctx,
			"SELECT "+memorySelect+" FROM agent_memory_artifact WHERE id = ?", id)
		memory, err := a.scanMemoryRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		domain := experienceDomainFromApplies(memory.AppliesTo, memory.Category, memory.Scope)
		invalidation, _ := memory.Invalidation.(string)
		parsedID, _ := strconv.ParseInt(memory.ID, 10, 64)
		targets[id] = &experienceProposalTarget{
			ID: parsedID, Title: memory.Title, Summary: memory.Summary,
			Content: memory.Content, Invalidation: invalidation, Domain: domain,
			MemoryVersion: memory.MemoryVersion, Status: memory.Status,
			LastVerified: memory.LastVerifiedAt,
		}
	}
	for _, item := range items {
		if item.TargetMemoryID == nil {
			continue
		}
		if target, ok := targets[*item.TargetMemoryID]; ok {
			item.TargetMemory = target
		}
	}
	return nil
}

// experienceDomainFromApplies mirrors llm.experienceDomain for the ops layer:
// applies_to.kind wins, legacy category/scope is the fallback, and all values
// normalize onto market_sector or stock.
func experienceDomainFromApplies(appliesTo map[string]any, category, scope string) string {
	if kind, _ := appliesTo["kind"].(string); strings.TrimSpace(kind) != "" {
		return llm.NormalizeExperienceDomain(kind)
	}
	for _, candidate := range []string{category, scope} {
		if strings.TrimSpace(candidate) != "" {
			return llm.NormalizeExperienceDomain(candidate)
		}
	}
	return llm.ExperienceDomainMarketSector
}

// countPendingProposals backs the pending-proposal badge.
func (a *API) countPendingProposals(ctx context.Context) (int64, error) {
	var total int64
	err := a.store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT count(*) FROM experience_proposal WHERE status = 'pending'`).Scan(&total)
	return total, err
}

// experiencesList serves GET /api/ops/experiences: the approved experience
// library with its pending-proposal counter.
func (a *API) experiencesList(_ http.ResponseWriter, r *http.Request) (any, error) {
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status != "" {
		if _, ok := memoryStatuses[status]; !ok {
			return nil, badRequest("status 非法")
		}
	}
	domain := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("domain")))
	if domain != "" && domain != "all" {
		if _, ok := experienceDomains[domain]; !ok {
			return nil, badRequest("domain 非法")
		}
	}
	limit, err := parseLimit(r, experienceDefaultQueryLimit, experienceMaxQueryLimit)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	items, err := a.queryMemories(ctx, status, "", r.URL.Query().Get("q"), experienceMaxQueryLimit, func(item *memoryView) {
		a.experienceSourceFor(ctx, item)
	})
	if err != nil {
		return nil, err
	}
	domainCounts := map[string]int{
		llm.ExperienceDomainMarketSector: 0,
		llm.ExperienceDomainStock:        0,
	}
	out := make([]memoryView, 0, limit)
	for _, item := range items {
		itemDomain := experienceDomainFromApplies(item.AppliesTo, item.Category, item.Scope)
		domainCounts[itemDomain]++
		if domain != "" && domain != "all" && itemDomain != domain {
			continue
		}
		if len(out) < limit {
			item.Domain = itemDomain
			a.experienceSourceFor(ctx, &item)
			out = append(out, item)
		}
	}
	pending, err := a.countPendingProposals(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"items":             out,
		"pending_proposals": pending,
		"domain_counts":     domainCounts,
	}, nil
}

// experienceSourceFor uses the approval snapshot when present, including for
// merges that share the target id. Older approved rows resolve from the newest
// decision linked to the experience; pending/rejected proposals never count.
func idInt(id any) int64 {
	switch value := id.(type) {
	case int64:
		return value
	case string:
		parsed, _ := strconv.ParseInt(value, 10, 64)
		return parsed
	case uint64:
		return int64(value)
	default:
		parsed, _ := strconv.ParseInt(fmt.Sprint(value), 10, 64)
		return parsed
	}
}

func (a *API) experienceSourceFor(ctx context.Context, item *memoryView) {
	var evidence sql.NullString
	if err := a.store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT evidence FROM agent_memory_artifact WHERE id = ?`, item.ID).Scan(&evidence); err != nil {
		return
	}
	if evidence.Valid {
		if text, err := a.resolveProposalText(evidence.String); err == nil {
			var envelope struct {
				Source *approvalSource `json:"approval_source"`
			}
			if json.Unmarshal([]byte(text), &envelope) == nil && envelope.Source != nil {
				item.SourceType, item.SourceLabel = envelope.Source.SourceType, envelope.Source.SourceLabel
				if item.SourceRunID == nil && envelope.Source.RunID != nil {
					item.SourceRunID = envelope.Source.RunID
				}
				return
			}
		}
	}
	if item.SourceType == "manual" {
		item.SourceLabel = "用户填写"
		return
	}
	var runID sql.NullInt64
	var sourceType, sourceLabel sql.NullString
	if err := a.store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT run_id, source_type, source_label
		   FROM experience_proposal
		  WHERE status = 'approved' AND applied_memory_id = ?
		  ORDER BY julianday(decided_at) DESC, id DESC LIMIT 1`, idInt(item.ID)).
		Scan(&runID, &sourceType, &sourceLabel); err != nil {
		return
	}
	item.SourceType = sourceType.String
	if resolved, err := a.resolveProposalText(sourceType.String); err == nil {
		item.SourceType = resolved
	}
	if label, err := a.resolveProposalText(sourceLabel.String); err == nil {
		item.SourceLabel = label
	}
	if item.SourceRunID == nil && runID.Valid {
		item.SourceRunID = idString(runID.Int64)
	}
	if run, ok := item.SourceRunID.(int64); ok {
		item.SourceRunID = idString(run)
	}
	if item.SourceType == "recap" && strings.TrimSpace(item.SourceLabel) == "" {
		item.SourceLabel = "盘后复盘"
	}
}

// experienceProposalsList serves GET /api/ops/experiences/proposals.
func (a *API) experienceProposalsList(_ http.ResponseWriter, r *http.Request) (any, error) {
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status == "" {
		status = "pending"
	}
	if _, ok := experienceProposalStatuses[status]; !ok {
		return nil, badRequest("status 非法")
	}
	action := strings.TrimSpace(r.URL.Query().Get("action"))
	if action != "" {
		if _, ok := experienceProposalActions[action]; !ok {
			return nil, badRequest("action 非法")
		}
	}
	domain := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("domain")))
	limit, err := parseLimit(r, experienceDefaultListLimit, experienceMaxListLimit)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	query := `SELECT ` + experienceProposalColumns + ` FROM experience_proposal WHERE status = ?`
	args := []any{status}
	if action != "" {
		query += ` AND action = ?`
		args = append(args, action)
	}
	if domain != "" && domain != "all" {
		query += ` AND domain = ?`
		args = append(args, domain)
	}
	query += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := a.store.OLTP.Reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items, err := a.scanProposalRows(rows)
	if err != nil {
		return nil, err
	}
	if err := a.attachTargetMemories(ctx, items); err != nil {
		return nil, err
	}
	return items, nil
}

// experienceDistill serves POST /api/ops/experiences/distill: it validates the
// fed viewpoint and hands the run to the 经验提炼 Agent task.
func (a *API) experienceDistill(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	body, err := readBodyMap(r)
	if err != nil {
		return 0, nil, err
	}
	if err := assertOnlyFields(body, "target_date", "source_label", "domain", "symbols", "viewpoint"); err != nil {
		return 0, nil, err
	}
	ctx := r.Context()

	viewpoint, err := requiredExperienceText(body, "viewpoint", 20000)
	if err != nil {
		return 0, nil, err
	}
	if err := assertSafeMemoryText(viewpoint); err != nil {
		return 0, nil, err
	}
	sourceLabel := ""
	if raw, exists := body["source_label"]; exists && raw != nil {
		text, ok := raw.(string)
		if !ok {
			return 0, nil, badRequest("source_label 必须是字符串")
		}
		sourceLabel = truncateText(strings.TrimSpace(text), 60)
	}
	if sourceLabel == "" {
		sourceLabel = "自研"
	}
	domain := llm.ExperienceDomainMarketSector
	if raw, exists := body["domain"]; exists && raw != nil {
		text, ok := raw.(string)
		if !ok {
			return 0, nil, badRequest("domain 必须是字符串")
		}
		domain = strings.ToLower(strings.TrimSpace(text))
		if domain == "" {
			domain = llm.ExperienceDomainMarketSector
		}
	}
	if _, ok := experienceDomains[domain]; !ok {
		return 0, nil, badRequest("domain 非法")
	}
	symbols := []string{}
	if raw, exists := body["symbols"]; exists && raw != nil {
		list, ok := raw.([]any)
		if !ok {
			return 0, nil, badRequest("symbols 必须是字符串数组")
		}
		for _, entry := range list {
			text, ok := entry.(string)
			if !ok {
				return 0, nil, badRequest("symbols 必须是字符串数组")
			}
			text = strings.ToUpper(strings.TrimSpace(text))
			if text == "" {
				continue
			}
			if len(text) > 16 {
				return 0, nil, badRequest("symbols 中存在非法标的代码：" + text)
			}
			symbols = append(symbols, text)
		}
	}
	targetDate := ""
	if raw, exists := body["target_date"]; exists && raw != nil {
		text, ok := raw.(string)
		if !ok || !validDate(strings.TrimSpace(text)) {
			return 0, nil, badRequest("target_date 必须是 YYYY-MM-DD")
		}
		targetDate = strings.TrimSpace(text)
	}
	if targetDate == "" {
		targetDate, err = a.defaultExperienceTargetDate(ctx)
		if err != nil {
			return 0, nil, err
		}
	}

	definition, err := a.findJobByCode(ctx, experienceDistillJobCode)
	if err != nil {
		return 0, nil, err
	}
	if definition == nil {
		return 0, nil, apiErr(http.StatusConflict, "JOB_NOT_REGISTERED",
			"经验提炼任务 "+experienceDistillJobCode+" 尚未注册，无法投喂观点；请先完成任务定义注册后再试")
	}
	if a.hooks.TriggerJob == nil || (a.hooks.HasHandler != nil && !a.hooks.HasHandler(experienceDistillJobCode)) {
		return 0, nil, conflict("EXECUTOR_NOT_CONFIGURED", "经验提炼任务没有接入真实执行器：拒绝执行")
	}

	storedViewpoint, _, err := a.store.Blobs.MaybeOffload(viewpoint, storage.DefaultOffloadThreshold)
	if err != nil {
		return 0, nil, err
	}
	input := map[string]any{
		"target_date":  targetDate,
		"source_label": sourceLabel,
		"domain":       domain,
		"symbols":      symbols,
		"viewpoint":    storedViewpoint,
	}
	result, err := a.hooks.TriggerJob(ctx, experienceDistillJobCode, input)
	if err != nil {
		return 0, nil, err
	}
	runID, status := experienceRunResult(result)
	if runID <= 0 {
		return 0, nil, apiErr(http.StatusBadGateway, "JOB_RUN_MISSING", "经验提炼任务已受理但没有返回运行编号")
	}
	return http.StatusAccepted, map[string]any{
		"run_id":      idString(runID),
		"job_code":    experienceDistillJobCode,
		"status":      status,
		"target_date": targetDate,
	}, nil
}

// experienceRunResult reads run_id/status out of a scheduler Trigger result.
func experienceRunResult(result any) (int64, string) {
	mapped, ok := result.(map[string]any)
	if !ok {
		return 0, ""
	}
	var runID int64
	for _, key := range []string{"run_id", "id"} {
		switch value := mapped[key].(type) {
		case int64:
			runID = value
		case int:
			runID = int64(value)
		case float64:
			runID = int64(value)
		case json.Number:
			parsed, err := value.Int64()
			if err == nil {
				runID = parsed
			}
		}
		if runID > 0 {
			break
		}
	}
	status, _ := mapped["status"].(string)
	if status == "" {
		status = "queued"
	}
	return runID, status
}

// defaultExperienceTargetDate is today, or the most recent confirmed open day
// when today has no confirmed trading calendar row yet.
func (a *API) defaultExperienceTargetDate(ctx context.Context) (string, error) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	today := time.Now().In(loc).Format("2006-01-02")
	if a.store.OLAP == nil || a.store.OLAP.DB == nil {
		return today, nil
	}
	var latest sql.NullString
	err = a.store.OLAP.DB.QueryRowContext(ctx,
		`SELECT CAST(MAX(trade_date) AS VARCHAR) FROM market_trading_day WHERE is_open AND trade_date <= CAST(? AS DATE)`,
		today,
	).Scan(&latest)
	if err != nil {
		// The calendar is advisory here: a missing DuckDB table must not block
		// feeding a viewpoint, so fall back to today.
		return today, nil
	}
	if latest.Valid {
		value := latest.String
		if len(value) > 10 {
			value = value[:10]
		}
		if validDate(value) {
			return value, nil
		}
	}
	return today, nil
}

// requiredExperienceText reads a mandatory non-empty string field.
func requiredExperienceText(body map[string]any, key string, max int) (string, error) {
	raw, exists := body[key]
	if !exists || raw == nil {
		return "", badRequest(key + " 必填")
	}
	text, ok := raw.(string)
	if !ok {
		return "", badRequest(key + " 必须是字符串")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", badRequest(key + " 必填")
	}
	if utf8.RuneCountInString(text) > max {
		return "", badRequest(fmt.Sprintf("%s 超过 %d 字上限", key, max))
	}
	return text, nil
}

func truncateText(value string, max int) string {
	if utf8.RuneCountInString(value) <= max {
		return value
	}
	return string([]rune(value)[:max])
}

// optionalExperienceText reads an optional string override for a proposal field.
func optionalExperienceText(body map[string]any, key string) (string, bool, error) {
	raw, exists := body[key]
	if !exists || raw == nil {
		return "", false, nil
	}
	text, ok := raw.(string)
	if !ok {
		return "", false, badRequest(key + " 必须是字符串")
	}
	return strings.TrimSpace(text), true, nil
}

// experienceApprove serves POST /api/ops/experiences/proposals/{id}/approve.
//
// Every action mutates agent_memory_artifact and the proposal status in one
// transaction: a half-applied approval would leave the queue and the library
// disagreeing about what is active.
func (a *API) experienceApprove(_ http.ResponseWriter, r *http.Request) (any, error) {
	proposalID, err := parsePositiveID(r.PathValue("id"), "提案编号")
	if err != nil {
		return nil, err
	}
	body, err := readBodyMap(r)
	if err != nil {
		return nil, err
	}
	if err := assertOnlyFields(body, "title", "summary", "content", "invalidation", "domain", "resolution", "decision_note"); err != nil {
		return nil, err
	}
	overrides := map[string]string{}
	for _, key := range []string{"title", "summary", "content", "invalidation"} {
		text, provided, err := optionalExperienceText(body, key)
		if err != nil {
			return nil, err
		}
		if !provided {
			continue
		}
		if utf8.RuneCountInString(text) > experienceProposalTextMax {
			return nil, badRequest(fmt.Sprintf("%s 超过 %d 字上限", key, experienceProposalTextMax))
		}
		if err := assertSafeMemoryText(text); err != nil {
			return nil, err
		}
		overrides[key] = text
	}
	domain, domainProvided, err := optionalExperienceText(body, "domain")
	if err != nil {
		return nil, err
	}
	if domainProvided {
		domain = strings.ToLower(domain)
		if _, ok := experienceDomains[domain]; !ok {
			return nil, badRequest("domain 非法")
		}
	}
	resolution, _, err := optionalExperienceText(body, "resolution")
	if err != nil {
		return nil, err
	}
	if resolution != "" {
		if _, ok := experienceProposalResolutions[resolution]; !ok {
			return nil, badRequest("resolution 非法")
		}
	}
	note, _, err := optionalExperienceText(body, "decision_note")
	if err != nil {
		return nil, err
	}
	if utf8.RuneCountInString(note) > 2000 {
		return nil, badRequest("decision_note 超过 2000 字上限")
	}

	ctx := r.Context()
	proposal, err := a.readProposal(ctx, proposalID)
	if err != nil {
		return nil, err
	}
	if proposal == nil {
		return nil, notFound("NOT_FOUND", "提案不存在")
	}
	if proposal.Status != "pending" {
		return nil, conflict("PROPOSAL_DECIDED", "提案已审核，不能重复处理")
	}

	if _, err := a.applyExperienceProposal(ctx, proposal, overrides, domain, domainProvided, resolution, note); err != nil {
		return nil, err
	}
	updated, err := a.readProposal(ctx, proposalID)
	if err != nil {
		return nil, err
	}
	if updated == nil {
		return nil, notFound("NOT_FOUND", "提案不存在")
	}
	if err := a.attachTargetMemories(ctx, []*experienceProposalView{updated}); err != nil {
		return nil, err
	}
	return updated, nil
}

// applyExperienceProposal performs the atomic approval write.
func (a *API) applyExperienceProposal(
	ctx context.Context,
	proposal *experienceProposalView,
	overrides map[string]string,
	domain string,
	domainProvided bool,
	resolution, note string,
) (int64, error) {
	now := nowISO()
	proposalDomain := proposal.Domain
	if proposalDomain == "" {
		proposalDomain = "market"
	}
	if domainProvided {
		proposalDomain = domain
	}
	pick := func(key, fallback string) string {
		if value, ok := overrides[key]; ok {
			return value
		}
		return fallback
	}
	title := truncateText(pick("title", proposal.Title), 200)
	summary := truncateText(pick("summary", proposal.Summary), 1000)
	content := pick("content", proposal.Content)
	invalidation := pick("invalidation", proposal.Invalidation)

	var appliedID int64
	err := a.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		switch proposal.Action {
		case "create":
			appliedID, txErr = a.insertExperienceFromProposal(ctx, tx, proposal, proposalDomain, title, summary, content, invalidation, now, 0)
		case "merge":
			appliedID, txErr = a.mergeExperience(ctx, tx, proposal, proposalDomain, title, summary, content, invalidation, now)
		case "conflict":
			appliedID, txErr = a.resolveConflict(ctx, tx, proposal, proposalDomain, title, summary, content, invalidation, resolution, now)
		case "verify":
			appliedID, txErr = a.verifyExperience(ctx, tx, proposal, now)
		default:
			return badRequest("提案 action 非法：" + proposal.Action)
		}
		if txErr != nil {
			return txErr
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE experience_proposal
			    SET status = 'approved', applied_memory_id = ?, decision_note = ?, decided_at = ?
			  WHERE id = ? AND status = 'pending'`,
			nullIfZero(appliedID), truncateText(note, 2000), now, proposal.ID)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return conflict("PROPOSAL_DECIDED", "提案已审核，不能重复处理")
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return appliedID, nil
}

func nullIfZero(value int64) any {
	if value <= 0 {
		return nil
	}
	return value
}

// proposalTagsJSON keeps the proposal's curated tags when present.
func proposalTagsJSON(proposal *experienceProposalView) string {
	if len(proposal.Tags) == 0 {
		return "[]"
	}
	return marshalJSON(proposal.Tags)
}

// approvalSource records explicit provenance without pretending to be a
// formal-recap review_ref artifact locator. The evidence envelope follows the
// existing blob/offload rules, even when its original text is not JSON.
type approvalSource struct {
	ProposalID  int64  `json:"proposal_id"`
	SourceType  string `json:"source_type"`
	SourceLabel string `json:"source_label"`
	RunID       any    `json:"run_id"`
}

func approvalSnapshot(p *experienceProposalView) string {
	sourceType := strings.TrimSpace(p.SourceType)
	label := strings.TrimSpace(p.SourceLabel)
	switch sourceType {
	case "":
		sourceType, label = "distill", "自研复盘"
	case "recap":
		if label == "" {
			label = "盘后复盘"
		}
	case "manual":
		label = "用户填写"
	}
	raw, err := json.Marshal(map[string]any{"approval_source": approvalSource{ProposalID: p.ID, SourceType: sourceType, SourceLabel: label, RunID: p.RunID}})
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func (a *API) recordApprovalSource(ctx context.Context, tx *sql.Tx, memoryID int64, proposal *experienceProposalView) error {
	var existing sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT evidence FROM agent_memory_artifact WHERE id = ?`, memoryID).Scan(&existing); err != nil {
		return err
	}
	var envelope map[string]any
	if existing.Valid && strings.TrimSpace(existing.String) != "" {
		raw, err := a.resolveProposalText(existing.String)
		if err != nil {
			return err
		}
		if json.Unmarshal([]byte(raw), &envelope) != nil || envelope == nil {
			envelope = map[string]any{"rationale": raw}
		}
	}
	if envelope == nil {
		envelope = map[string]any{}
	}
	var snapshot map[string]any
	if err := json.Unmarshal([]byte(approvalSnapshot(proposal)), &snapshot); err != nil {
		return err
	}
	envelope["approval_source"] = snapshot["approval_source"]
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	stored, _, err := a.store.Blobs.MaybeOffload(string(encoded), storage.DefaultOffloadThreshold)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE agent_memory_artifact SET evidence = ?, source_run_type = ?, source_run_id = ? WHERE id = ?`, stored, fallbackString(proposal.SourceType, "distill"), proposal.RunID, memoryID)
	return err
}

// insertExperienceFromProposal writes a brand-new active experience.
func (a *API) insertExperienceFromProposal(
	ctx context.Context, tx *sql.Tx, proposal *experienceProposalView, domain, title, summary, content, invalidation, now string,
	supersedesID int64,
) (int64, error) {
	storedContent, _, err := a.store.Blobs.MaybeOffload(content, storage.DefaultOffloadThreshold)
	if err != nil {
		return 0, err
	}
	storedSummary, _, err := a.store.Blobs.MaybeOffload(summary, storage.DefaultOffloadThreshold)
	if err != nil {
		return 0, err
	}
	storedInvalidation, _, err := a.store.Blobs.MaybeOffload(invalidation, storage.DefaultOffloadThreshold)
	if err != nil {
		return 0, err
	}
	appliesTo := marshalJSON(map[string]any{"kind": domain})
	var runType, runID any
	if proposal.RunID != nil && *proposal.RunID > 0 {
		runType = fallbackString(proposal.SourceType, "distill")
		runID = *proposal.RunID
	}
	var id int64
	err = tx.QueryRowContext(ctx,
		`INSERT INTO agent_memory_artifact
		   (title, category, summary, content, tags, scope, source_run_type, source_run_id,
		    applies_to, memory_version, evidence, status, invalidation, supersedes_id,
		    review_ref, last_verified_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, 'active', ?, ?, ?, ?, ?, ?)
		 RETURNING id`,
		title, domain, storedSummary, storedContent, proposalTagsJSON(proposal), domain,
		runType, runID, appliesTo, truncateText(proposal.Rationale, 2000),
		storedInvalidation, nullIfZero(supersedesID), approvalSnapshot(proposal), now, now, now,
	).Scan(&id)
	if err != nil {
		return 0, err
	}
	return id, nil
}

// targetMemoryVersion reads the current version of a target experience so the
// approval can bump it.
func targetMemoryVersion(ctx context.Context, tx *sql.Tx, memoryID int64) error {
	var id int64
	return tx.QueryRowContext(ctx,
		`SELECT id FROM agent_memory_artifact WHERE id = ?`, memoryID).Scan(&id)
}

// mergeExperience folds a similar proposal into the target experience and
// increments memory_version.
func (a *API) mergeExperience(
	ctx context.Context, tx *sql.Tx, proposal *experienceProposalView, domain, title, summary, content, invalidation, now string,
) (int64, error) {
	memoryID := proposalTargetMemoryID(proposal)
	if memoryID <= 0 {
		return 0, badRequest("合并提案缺少目标经验编号")
	}
	if err := targetMemoryVersion(ctx, tx, memoryID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, notFound("TARGET_MEMORY_MISSING", "目标经验不存在，无法合并")
		}
		return 0, err
	}
	storedSummary, _, err := a.store.Blobs.MaybeOffload(summary, storage.DefaultOffloadThreshold)
	if err != nil {
		return 0, err
	}
	storedContent, _, err := a.store.Blobs.MaybeOffload(content, storage.DefaultOffloadThreshold)
	if err != nil {
		return 0, err
	}
	storedInvalidation, _, err := a.store.Blobs.MaybeOffload(invalidation, storage.DefaultOffloadThreshold)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE agent_memory_artifact
		    SET title = ?, summary = ?, content = ?, invalidation = ?,
		        memory_version = COALESCE(memory_version, 1) + 1,
		        updated_at = ?, last_verified_at = ?
		  WHERE id = ?`,
		truncateText(title, 200), storedSummary, storedContent, storedInvalidation, now, now, memoryID,
	); err != nil {
		return 0, err
	}
	return memoryID, a.recordApprovalSource(ctx, tx, memoryID, proposal)
}

func proposalTargetMemoryID(proposal *experienceProposalView) int64 {
	if proposal.TargetMemoryID == nil {
		return 0
	}
	return *proposal.TargetMemoryID
}

// resolveConflict applies the reviewer's resolution to an opposing experience.
func (a *API) resolveConflict(
	ctx context.Context, tx *sql.Tx, proposal *experienceProposalView, domain, title, summary, content, invalidation, resolution, now string,
) (int64, error) {
	memoryID := proposalTargetMemoryID(proposal)
	if memoryID <= 0 {
		return 0, badRequest("冲突提案缺少目标经验编号")
	}
	if err := targetMemoryVersion(ctx, tx, memoryID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, notFound("TARGET_MEMORY_MISSING", "目标经验不存在，无法核对冲突")
		}
		return 0, err
	}
	switch resolution {
	case "replace":
		storedSummary, _, err := a.store.Blobs.MaybeOffload(summary, storage.DefaultOffloadThreshold)
		if err != nil {
			return 0, err
		}
		storedContent, _, err := a.store.Blobs.MaybeOffload(content, storage.DefaultOffloadThreshold)
		if err != nil {
			return 0, err
		}
		storedInvalidation, _, err := a.store.Blobs.MaybeOffload(invalidation, storage.DefaultOffloadThreshold)
		if err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE agent_memory_artifact
			    SET title = ?, summary = ?, content = ?, invalidation = ?,
			        memory_version = COALESCE(memory_version, 1) + 1,
			        updated_at = ?, last_verified_at = ?
			  WHERE id = ?`,
			truncateText(title, 200), storedSummary, storedContent, storedInvalidation, now, now, memoryID,
		); err != nil {
			return 0, err
		}
		return memoryID, a.recordApprovalSource(ctx, tx, memoryID, proposal)
	case "mark_review":
		if _, err := tx.ExecContext(ctx,
			`UPDATE agent_memory_artifact SET status = 'review_required', updated_at = ? WHERE id = ?`,
			now, memoryID,
		); err != nil {
			return 0, err
		}
		return memoryID, nil
	default: // keep_both
		// Keep the original as-is and add the new rule as its own experience so
		// the boundary between the two readings stays auditable.
		newID, err := a.insertExperienceFromProposal(ctx, tx, proposal, domain, title, summary, content, invalidation, now, 0)
		if err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE agent_memory_artifact
			    SET refutation_conflict = ?, updated_at = ?
			  WHERE id = ?`,
			marshalJSON(map[string]any{
				"proposal_id":   proposal.ID,
				"conflict_with": newID,
				"note":          truncateText(proposal.Rationale, 600),
			}),
			now, memoryID,
		); err != nil {
			return 0, err
		}
		return newID, nil
	}
}

// verifyExperience applies a positive/negative verification verdict.
func (a *API) verifyExperience(ctx context.Context, tx *sql.Tx, proposal *experienceProposalView, now string) (int64, error) {
	memoryID := proposalTargetMemoryID(proposal)
	if memoryID <= 0 {
		return 0, badRequest("验证提案缺少目标经验编号")
	}
	if err := targetMemoryVersion(ctx, tx, memoryID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, notFound("TARGET_MEMORY_MISSING", "目标经验不存在，无法验证")
		}
		return 0, err
	}
	verdict := strings.ToLower(strings.TrimSpace(proposal.Verdict))
	if verdict == "" {
		return 0, badRequest("验证提案缺少 verdict")
	}
	if _, ok := experienceProposalVerdicts[verdict]; !ok {
		return 0, badRequest("verdict 非法")
	}
	if verdict == "confirmed" {
		if _, err := tx.ExecContext(ctx,
			`UPDATE agent_memory_artifact SET last_verified_at = ?, updated_at = ? WHERE id = ?`,
			now, now, memoryID,
		); err != nil {
			return 0, err
		}
		return memoryID, nil
	}
	// refuted: stop injecting the rule and keep the counter-evidence.
	conflictJSON := marshalJSON(map[string]any{
		"proposal_id": proposal.ID,
		"run_id":      proposal.RunID,
		"target_date": proposal.TargetDate,
		"rationale":   truncateText(proposal.Rationale, 2000),
		"evidence":    proposal.Evidence,
		"decided_at":  now,
	})
	if _, err := tx.ExecContext(ctx,
		`UPDATE agent_memory_artifact
		    SET status = 'review_required', refutation_conflict = ?, updated_at = ?
		  WHERE id = ?`,
		conflictJSON, now, memoryID,
	); err != nil {
		return 0, err
	}
	return memoryID, nil
}

// experienceReject serves POST /api/ops/experiences/proposals/{id}/reject.
func (a *API) experienceReject(_ http.ResponseWriter, r *http.Request) (any, error) {
	proposalID, err := parsePositiveID(r.PathValue("id"), "提案编号")
	if err != nil {
		return nil, err
	}
	body, err := readBodyMap(r)
	if err != nil {
		return nil, err
	}
	if err := assertOnlyFields(body, "decision_note"); err != nil {
		return nil, err
	}
	note, _, err := optionalExperienceText(body, "decision_note")
	if err != nil {
		return nil, err
	}
	if utf8.RuneCountInString(note) > 2000 {
		return nil, badRequest("decision_note 超过 2000 字上限")
	}
	ctx := r.Context()
	proposal, err := a.readProposal(ctx, proposalID)
	if err != nil {
		return nil, err
	}
	if proposal == nil {
		return nil, notFound("NOT_FOUND", "提案不存在")
	}
	res, err := a.store.OLTP.Exec(ctx,
		`UPDATE experience_proposal SET status = 'rejected', decision_note = ?, decided_at = ?
		  WHERE id = ? AND status = 'pending'`,
		note, nowISO(), proposalID)
	if err != nil {
		return nil, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if affected == 0 {
		return nil, conflict("PROPOSAL_DECIDED", "提案已审核，不能重复处理")
	}
	updated, err := a.readProposal(ctx, proposalID)
	if err != nil {
		return nil, err
	}
	if updated == nil {
		return nil, notFound("NOT_FOUND", "提案不存在")
	}
	if err := a.attachTargetMemories(ctx, []*experienceProposalView{updated}); err != nil {
		return nil, err
	}
	return updated, nil
}

func fallbackString(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

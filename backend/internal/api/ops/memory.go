package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

const memorySelect = `id, title, category, summary, content, tags, scope,
	source_session_id, source_run_type, source_run_id, review_ref, refuted_by_ref,
	refutation_conflict, refutation_pending_ref, invalidation, applies_to,
	memory_version, evidence, status, supersedes_id,
	last_verified_at, created_at, updated_at`

type memoryView struct {
	ID                   string         `json:"id"`
	Title                string         `json:"title"`
	Category             string         `json:"category"`
	Summary              string         `json:"summary"`
	Content              string         `json:"content"`
	Tags                 []string       `json:"tags"`
	Scope                string         `json:"scope"`
	SourceSessionID      any            `json:"source_session_id"`
	SourceRunType        any            `json:"source_run_type"`
	SourceRunID          any            `json:"source_run_id"`
	SourceType           string         `json:"source_type"`
	SourceLabel          string         `json:"source_label"`
	Domain               string         `json:"domain,omitempty"`
	ReviewRef            any            `json:"review_ref"`
	RefutedByRef         any            `json:"refuted_by_ref"`
	RefutationConflict   any            `json:"refutation_conflict"`
	RefutationPendingRef any            `json:"refutation_pending_ref"`
	Invalidation         any            `json:"invalidation"`
	AppliesTo            map[string]any `json:"applies_to"`
	MemoryVersion        int64          `json:"memory_version"`
	Evidence             string         `json:"evidence"`
	Status               string         `json:"status"`
	SupersedesID         any            `json:"supersedes_id"`
	LastVerifiedAt       string         `json:"last_verified_at"`
	CreatedAt            string         `json:"created_at"`
	UpdatedAt            string         `json:"updated_at"`
}

type MemoryPolicy struct {
	ValidityDays        int64 `json:"validity_days"`
	StaleDays           int64 `json:"stale_days"`
	InjectLimit         int64 `json:"inject_limit"`
	PendingConfirmation bool  `json:"pending_confirmation"`
}

var (
	memoryStatuses = map[string]struct{}{
		"active": {}, "review_required": {}, "superseded": {}, "deprecated": {},
	}
	memoryKinds = map[string]struct{}{
		"market": {}, "agent": {}, "instrument": {},
	}
)

func (a *API) memoryList(_ http.ResponseWriter, r *http.Request) (any, error) {
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status != "" {
		if _, ok := memoryStatuses[status]; !ok {
			return nil, badRequest("status 非法")
		}
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	if kind != "" {
		if _, ok := memoryKinds[kind]; !ok {
			return nil, badRequest("kind 非法")
		}
	}
	limit, err := parseLimit(r, 50, 200)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	return a.queryMemories(ctx, status, kind, r.URL.Query().Get("keyword"), limit, func(item *memoryView) {
		item.Domain = experienceDomainFromApplies(item.AppliesTo, item.Category, item.Scope)
		a.experienceSourceFor(ctx, item)
	})
}

func (a *API) memoryDetail(_ http.ResponseWriter, r *http.Request) (any, error) {
	item, err := a.getMemory(r.Context(), strings.TrimSpace(r.PathValue("id")))
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, notFound("NOT_FOUND", "记忆不存在")
	}
	return item, nil
}

func (a *API) memoryApplicable(_ http.ResponseWriter, r *http.Request) (any, error) {
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	if kind == "" {
		kind = "market"
	}
	if _, ok := memoryKinds[kind]; !ok {
		return nil, badRequest("kind 非法")
	}
	policy, err := a.readMemoryPolicy(context.Background())
	if err != nil {
		return nil, err
	}
	limit := policy.InjectLimit
	if limit < 1 {
		limit = 1
	}
	if limit > 20 {
		limit = 20
	}
	reverifyBefore := time.Now().Add(-time.Duration(policy.ValidityDays) * 24 * time.Hour)
	rows, err := a.store.OLTP.Reader.QueryContext(context.Background(),
		`SELECT `+memorySelect+`
		   FROM agent_memory_artifact
		  WHERE status = 'active' AND review_ref IS NOT NULL AND review_ref <> '' AND refuted_by_ref IS NULL
		  ORDER BY last_verified_at DESC, id DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]map[string]any, 0)
	for rows.Next() {
		item, err := a.scanMemory(rows)
		if err != nil {
			return nil, err
		}
		if itemKind, _ := item.AppliesTo["kind"].(string); itemKind != kind {
			continue
		}
		verified, err := parseTime(item.LastVerifiedAt)
		out = append(out, map[string]any{
			"id": item.ID, "title": item.Title, "scope": item.Scope,
			"content": item.Content, "evidence": item.Evidence,
			"memory_version": item.MemoryVersion, "review_ref": item.ReviewRef,
			"last_verified_at": item.LastVerifiedAt, "applies_to": item.AppliesTo,
			"reverify_due": err == nil && verified.Before(reverifyBefore),
		})
		if int64(len(out)) >= limit {
			break
		}
	}
	return out, rows.Err()
}

func (a *API) memoryPolicyGet(http.ResponseWriter, *http.Request) (any, error) {
	return a.readMemoryPolicy(context.Background())
}

func (a *API) memoryPolicySave(_ http.ResponseWriter, r *http.Request) (any, error) {
	body, err := readBodyMap(r)
	if err != nil {
		return nil, err
	}
	current, err := a.readMemoryPolicy(context.Background())
	if err != nil {
		return nil, err
	}
	next := current
	provided := 0
	for _, key := range []string{"validity_days", "stale_days", "inject_limit"} {
		raw, exists := body[key]
		if !exists {
			continue
		}
		value, ok := numericValue(raw)
		if !ok || value <= 0 {
			return nil, badRequest(key + " 必须是正整数")
		}
		provided++
		switch key {
		case "validity_days":
			next.ValidityDays = clampInt(value, 1, 3650)
		case "stale_days":
			next.StaleDays = clampInt(value, 1, 3650)
		case "inject_limit":
			next.InjectLimit = clampInt(value, 1, 20)
		}
	}
	if provided == 0 {
		return nil, badRequest("至少提供一个参数")
	}
	next.PendingConfirmation = false
	stored := map[string]any{
		"validity_days": next.ValidityDays, "stale_days": next.StaleDays,
		"inject_limit": next.InjectLimit, "pending_confirmation": next.PendingConfirmation,
	}
	now := nowISO()
	if _, err := a.store.OLTP.Writer.ExecContext(context.Background(),
		`INSERT INTO system_setting (singleton, memory_policy, updated_at)
		 VALUES (1, ?, ?)
		 ON CONFLICT(singleton) DO UPDATE SET memory_policy = excluded.memory_policy, updated_at = excluded.updated_at`,
		marshalJSON(stored), now,
	); err != nil {
		return nil, err
	}
	return next, nil
}

func (a *API) memoryArchiveCandidates(_ http.ResponseWriter, r *http.Request) (any, error) {
	limit, err := parseLimit(r, 100, 200)
	if err != nil {
		return nil, err
	}
	policy, err := a.readMemoryPolicy(r.Context())
	if err != nil {
		return nil, err
	}
	suggestions, _, err := a.memoryRecommendations(r.Context(), policy, time.Now(), limit, 0)
	return suggestions, err
}

// MemoryCleanupRecommendations reads the same policy and archive rules as the
// Memory API and adds the legacy task's independent reverify reminders.
func MemoryCleanupRecommendations(ctx context.Context, store *storage.Store, now time.Time) (MemoryPolicy, []map[string]any, []map[string]any, error) {
	a := API{store: store}
	policy, err := a.readMemoryPolicy(ctx)
	if err != nil {
		return policy, nil, nil, err
	}
	suggestions, reverify, err := a.memoryRecommendations(ctx, policy, now, 100, 50)
	return policy, suggestions, reverify, err
}

func (a *API) memoryRecommendations(ctx context.Context, policy MemoryPolicy, now time.Time, archiveLimit, reverifyLimit int) ([]map[string]any, []map[string]any, error) {
	rows, err := a.store.OLTP.Reader.QueryContext(ctx,
		`SELECT id, title, status, review_ref, refuted_by_ref, refutation_pending_ref,
		        last_verified_at, updated_at, content
		   FROM agent_memory_artifact
		  WHERE status IN ('active', 'review_required')`,
	)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	type candidate struct {
		id                                  int64
		title, status, verified, updatedAt  string
		reviewRef, refutedByRef, pendingRef sql.NullString
		lastVerified                        time.Time
		contentHash                         string
	}
	var candidates []candidate
	hashCounts := map[string]int{}
	for rows.Next() {
		var item candidate
		var content string
		if err := rows.Scan(&item.id, &item.title, &item.status, &item.reviewRef, &item.refutedByRef,
			&item.pendingRef, &item.verified, &item.updatedAt, &content); err != nil {
			return nil, nil, err
		}
		item.lastVerified, err = parseTime(item.verified)
		if err != nil {
			return nil, nil, err
		}
		resolved, err := a.resolveRequiredText(content)
		if err != nil {
			return nil, nil, err
		}
		item.contentHash = hashText(resolved)
		hashCounts[item.contentHash]++
		candidates = append(candidates, item)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	// SQLite stores timestamps as text; order by their instants like PostgreSQL.
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.lastVerified.Equal(b.lastVerified) {
			return a.id < b.id
		}
		return a.lastVerified.Before(b.lastVerified)
	})
	const legacyTimestamp = "2006-01-02T15:04:05.000000Z"
	const day = 24 * time.Hour
	staleBefore := now.Add(-time.Duration(policy.StaleDays) * day)
	reverifyBefore := now.Add(-time.Duration(policy.ValidityDays) * day)
	suggestions := make([]map[string]any, 0)
	reverify := make([]map[string]any, 0)
	for i, item := range candidates {
		// Legacy archive caps the ordered live rows before filtering reasons.
		// Reverify instead filters by active + due before applying its own limit.
		due := len(reverify) < reverifyLimit && item.status == "active" && item.lastVerified.Before(reverifyBefore)
		if i >= archiveLimit && !due {
			continue
		}
		title, err := a.resolveRequiredText(item.title)
		if err != nil {
			return nil, nil, err
		}
		lastVerified := item.lastVerified.UTC().Format(legacyTimestamp)
		if due {
			elapsedSeconds := now.Unix() - item.lastVerified.Unix()
			if now.Nanosecond() < item.lastVerified.Nanosecond() {
				elapsedSeconds--
			}
			reverify = append(reverify, map[string]any{
				"id": idString(item.id), "title": title, "last_verified_at": lastVerified,
				"days_since_verified": elapsedSeconds / 86400,
			})
		}
		if i >= archiveLimit {
			continue
		}
		reasons := make([]string, 0, 3)
		if item.status == "review_required" && item.lastVerified.Before(staleBefore) {
			reasons = append(reasons, fmt.Sprintf("待核：超过 %d 天未补证", policy.StaleDays))
		}
		if hashCounts[item.contentHash] > 1 {
			reasons = append(reasons, "重复：与另一条正文完全相同")
		}
		if item.refutedByRef.Valid {
			ref, err := a.resolveRequiredText(item.refutedByRef.String)
			if err != nil {
				return nil, nil, err
			}
			reasons = append(reasons, "反例已核实、已暂停引用，待你归档："+ref)
		} else if item.pendingRef.Valid {
			ref, err := a.resolveRequiredText(item.pendingRef.String)
			if err != nil {
				return nil, nil, err
			}
			reasons = append(reasons, "反例待核（未核实，仍在引用）："+ref)
		}
		if len(reasons) == 0 {
			continue
		}
		reviewRef, err := a.resolveText(item.reviewRef)
		if err != nil {
			return nil, nil, err
		}
		updatedAt := item.updatedAt
		if reverifyLimit == 0 {
			// The HTTP API returns the stored optimistic-lock baseline unchanged.
			lastVerified = item.verified
		} else {
			instant, err := parseTime(updatedAt)
			if err != nil {
				return nil, nil, err
			}
			updatedAt = instant.UTC().Format(legacyTimestamp)
		}
		suggestions = append(suggestions, map[string]any{
			"id": idString(item.id), "title": title, "status": item.status, "review_ref": reviewRef,
			"last_verified_at": lastVerified, "updated_at": updatedAt, "reasons": reasons,
		})
	}
	return suggestions, reverify, nil
}

func (a *API) memoryArchive(_ http.ResponseWriter, r *http.Request) (any, error) {
	body, err := readBodyMap(r)
	if err != nil {
		return nil, err
	}
	reason, _ := body["reason"].(string)
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, badRequest("必须写明归档原因")
	}
	if err := assertSafeMemoryText(reason); err != nil {
		return nil, err
	}
	rawItems, ok := body["items"].([]any)
	if !ok || len(rawItems) == 0 {
		return nil, badRequest("items 必须是非空数组")
	}
	type archiveItem struct {
		id              string
		expectedUpdated string
	}
	items := make([]archiveItem, 0, len(rawItems))
	for _, raw := range rawItems {
		object, ok := raw.(map[string]any)
		if !ok {
			return nil, badRequest("items[] 必须是对象")
		}
		id, _ := object["id"].(string)
		if strings.TrimSpace(id) == "" {
			return nil, badRequest("items[].id 必须提供")
		}
		expected, _ := object["expected_updated_at"].(string)
		items = append(items, archiveItem{id: strings.TrimSpace(id), expectedUpdated: expected})
	}

	results := make([]map[string]any, 0, len(items))
	err = a.store.OLTP.WithTx(context.Background(), func(tx *sql.Tx) error {
		for _, item := range items {
			var status, updatedAt string
			var evidence sql.NullString
			err := tx.QueryRowContext(context.Background(),
				"SELECT status, updated_at, evidence FROM agent_memory_artifact WHERE id = ?", item.id,
			).Scan(&status, &updatedAt, &evidence)
			if errors.Is(err, sql.ErrNoRows) {
				results = append(results, archiveFailure(item.id, nil, "记忆不存在"))
				continue
			}
			if err != nil {
				return err
			}
			if status == "deprecated" {
				results = append(results, map[string]any{"id": item.id, "ok": true, "status": status, "error": nil})
				continue
			}
			if status == "superseded" {
				results = append(results, archiveFailure(item.id, status, "已被新版本替代，不需要归档"))
				continue
			}
			if item.expectedUpdated != "" && !sameTimestamp(updatedAt, item.expectedUpdated) {
				results = append(results, archiveFailure(item.id, status, "基线已变化，请重新读取后再归档"))
				continue
			}
			existingEvidence := ""
			if evidence.Valid {
				existingEvidence, err = a.resolveRequiredText(evidence.String)
				if err != nil {
					return err
				}
			}
			updatedEvidence := truncateRunes(existingEvidence+"\n归档原因："+truncateRunes(reason, 300), 4000)
			stored, _, err := a.store.Blobs.MaybeOffload(updatedEvidence, storage.DefaultOffloadThreshold)
			if err != nil {
				return err
			}
			now := nowISO()
			if _, err := tx.ExecContext(context.Background(),
				"UPDATE agent_memory_artifact SET status = 'deprecated', evidence = ?, updated_at = ? WHERE id = ?",
				stored, now, item.id,
			); err != nil {
				return err
			}
			results = append(results, map[string]any{"id": item.id, "ok": true, "status": "deprecated", "error": nil})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"results": results}, nil
}

func archiveFailure(id string, status any, message string) map[string]any {
	return map[string]any{"id": id, "ok": false, "status": status, "error": message}
}

func (a *API) readMemoryPolicy(ctx context.Context) (MemoryPolicy, error) {
	policy := MemoryPolicy{ValidityDays: 90, StaleDays: 30, InjectLimit: 6}
	var raw sql.NullString
	err := a.store.OLTP.Reader.QueryRowContext(ctx,
		"SELECT memory_policy FROM system_setting WHERE singleton = 1",
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return policy, nil
	}
	if err != nil {
		return policy, err
	}
	return normalizeMemoryPolicy(raw), nil
}

func normalizeMemoryPolicy(raw sql.NullString) MemoryPolicy {
	policy := MemoryPolicy{ValidityDays: 90, StaleDays: 30, InjectLimit: 6}
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return policy
	}
	var stored map[string]any
	if err := json.Unmarshal([]byte(raw.String), &stored); err != nil {
		return policy
	}
	policy.ValidityDays = storedMemoryDays(stored, "validity_days", policy.ValidityDays, 3650)
	policy.StaleDays = storedMemoryDays(stored, "stale_days", policy.StaleDays, 3650)
	policy.InjectLimit = storedMemoryDays(stored, "inject_limit", policy.InjectLimit, 20)
	policy.PendingConfirmation, _ = stored["pending_confirmation"].(bool)
	return policy
}

// Legacy normalization clamps finite stored values (even zero or negative);
// the HTTP save path still requires positive values.
func storedMemoryDays(stored map[string]any, key string, fallback, max int64) int64 {
	raw, exists := stored[key]
	if !exists {
		return fallback
	}
	var n float64
	switch value := raw.(type) {
	case float64:
		n = value
	case string:
		if str := strings.TrimSpace(value); str != "" {
			var err error
			n, err = strconv.ParseFloat(str, 64)
			if err != nil {
				return fallback
			}
		}
	case bool:
		if value {
			n = 1
		}
	case nil:
	default:
		return fallback
	}
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return fallback
	}
	return int64(math.Min(math.Max(math.Round(n), 1), float64(max)))
}

func numericValue(raw any) (int64, bool) {
	switch value := raw.(type) {
	case float64:
		if value <= 0 {
			return 0, false
		}
		return int64(value + 0.5), true
	case int:
		if value <= 0 {
			return 0, false
		}
		return int64(value), true
	case int64:
		if value <= 0 {
			return 0, false
		}
		return value, true
	case json.Number:
		parsed, err := strconv.ParseFloat(string(value), 64)
		if err != nil || parsed <= 0 {
			return 0, false
		}
		return int64(parsed + 0.5), true
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || parsed <= 0 {
			return 0, false
		}
		return int64(parsed + 0.5), true
	default:
		return 0, false
	}
}

func clampInt(value, min, max int64) int64 {
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

func (a *API) queryMemories(ctx context.Context, status, kind, keyword string, limit int, withSource func(*memoryView)) ([]memoryView, error) {
	query := "SELECT " + memorySelect + " FROM agent_memory_artifact"
	where := make([]string, 0, 1)
	args := make([]any, 0, 1)
	if status != "" {
		where = append(where, "status = ?")
		args = append(args, status)
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY last_verified_at DESC, id DESC"
	rows, err := a.store.OLTP.Reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]memoryView, 0)
	keyword = strings.ToLower(strings.TrimSpace(keyword))
	for rows.Next() {
		item, err := a.scanMemory(rows)
		if err != nil {
			return nil, err
		}
		if kind != "" {
			if itemKind, _ := item.AppliesTo["kind"].(string); itemKind != kind {
				continue
			}
		}
		if keyword != "" &&
			!strings.Contains(strings.ToLower(item.Title), keyword) &&
			!strings.Contains(strings.ToLower(item.Summary), keyword) &&
			!strings.Contains(strings.ToLower(item.Content), keyword) {
			continue
		}
		if withSource != nil {
			withSource(&item)
		}
		out = append(out, item)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

func (a *API) getMemory(ctx context.Context, id string) (*memoryView, error) {
	row := a.store.OLTP.Reader.QueryRowContext(ctx,
		"SELECT "+memorySelect+" FROM agent_memory_artifact WHERE id = ?", id,
	)
	item, err := a.scanMemoryRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	item.Domain = experienceDomainFromApplies(item.AppliesTo, item.Category, item.Scope)
	a.experienceSourceFor(ctx, &item)
	return &item, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func (a *API) scanMemory(rows *sql.Rows) (memoryView, error) {
	return a.scanMemoryRow(rows)
}

func (a *API) scanMemoryRow(row rowScanner) (memoryView, error) {
	var item memoryView
	var id, memoryVersion sql.NullInt64
	var sourceSessionID, sourceRunID, supersedesID sql.NullInt64
	var title, category, summary, content, tags, scope, lastVerified, createdAt, updatedAt sql.NullString
	var sourceRunType, reviewRef, refutedByRef, conflict, pendingRef, invalidation, appliesTo sql.NullString
	var evidence, status sql.NullString
	if err := row.Scan(
		&id, &title, &category, &summary, &content, &tags, &scope,
		&sourceSessionID, &sourceRunType, &sourceRunID, &reviewRef, &refutedByRef,
		&conflict, &pendingRef, &invalidation, &appliesTo,
		&memoryVersion, &evidence, &status, &supersedesID,
		&lastVerified, &createdAt, &updatedAt,
	); err != nil {
		return item, err
	}
	resolveString := func(value sql.NullString) (string, error) {
		if !value.Valid {
			return "", nil
		}
		return a.resolveRequiredText(value.String)
	}
	resolveAny := func(value sql.NullString) (any, error) {
		if !value.Valid {
			return nil, nil
		}
		return a.resolveRequiredText(value.String)
	}
	var err error
	if item.Title, err = resolveString(title); err != nil {
		return item, err
	}
	if item.Category, err = resolveString(category); err != nil {
		return item, err
	}
	if item.Summary, err = resolveString(summary); err != nil {
		return item, err
	}
	if item.Content, err = resolveString(content); err != nil {
		return item, err
	}
	if item.Scope, err = resolveString(scope); err != nil {
		return item, err
	}
	if item.Evidence, err = resolveString(evidence); err != nil {
		return item, err
	}
	if item.Status, err = resolveString(status); err != nil {
		return item, err
	}
	item.ID = idString(id.Int64)
	item.SourceSessionID = nullIntString(sourceSessionID)
	item.SourceRunID = nullIntString(sourceRunID)
	item.SupersedesID = nullIntString(supersedesID)
	if item.SourceRunType, err = resolveAny(sourceRunType); err != nil {
		return item, err
	}
	sourceType, _ := item.SourceRunType.(string)
	if sourceType == "manual" {
		item.SourceType = sourceType
	}
	if item.ReviewRef, err = resolveAny(reviewRef); err != nil {
		return item, err
	}
	if item.RefutedByRef, err = resolveAny(refutedByRef); err != nil {
		return item, err
	}
	if item.RefutationConflict, err = resolveAny(conflict); err != nil {
		return item, err
	}
	if item.RefutationPendingRef, err = resolveAny(pendingRef); err != nil {
		return item, err
	}
	if item.Invalidation, err = resolveAny(invalidation); err != nil {
		return item, err
	}
	item.MemoryVersion = memoryVersion.Int64
	item.LastVerifiedAt = lastVerified.String
	item.CreatedAt = createdAt.String
	item.UpdatedAt = updatedAt.String
	item.Tags = []string{}
	item.AppliesTo = map[string]any{}

	if tags.Valid {
		resolved, err := a.resolveRequiredText(tags.String)
		if err != nil {
			return item, err
		}
		_ = json.Unmarshal([]byte(resolved), &item.Tags)
		if item.Tags == nil {
			item.Tags = []string{}
		}
	}
	if appliesTo.Valid {
		resolved, err := a.resolveRequiredText(appliesTo.String)
		if err != nil {
			return item, err
		}
		_ = json.Unmarshal([]byte(resolved), &item.AppliesTo)
		if item.AppliesTo == nil {
			item.AppliesTo = map[string]any{}
		}
	}
	return item, nil
}

var (
	privateKeyPattern  = regexp.MustCompile(`(?i)-----BEGIN (?:RSA |EC |OPENSSH )?PRIVATE KEY-----`)
	apiKeyPattern      = regexp.MustCompile(`(?i)\b(?:api[_ -]?key|access[_ -]?token|secret[_ -]?key)\b\s*[:=]`)
	bearerTokenPattern = regexp.MustCompile(`\b(?:sk|rk|pk)-[A-Za-z0-9_-]{16,}\b`)
	positionPattern    = regexp.MustCompile(`(?i)(?:当前持仓|portfolio_position)\s*[:：].*(?:数量|成本|quantity|cost)`)
	strategyPattern    = regexp.MustCompile(`(?is)(?:当前策略正文|strategy_document)\s*[:：].{200,}`)
)

func assertSafeMemoryText(value string) error {
	switch {
	case privateKeyPattern.MatchString(value):
		return apiErr(http.StatusBadRequest, "MEMORY_TEXT_FORBIDDEN", "记忆不得保存私钥")
	case apiKeyPattern.MatchString(value):
		return apiErr(http.StatusBadRequest, "MEMORY_TEXT_FORBIDDEN", "记忆不得保存密钥或令牌")
	case bearerTokenPattern.MatchString(value):
		return apiErr(http.StatusBadRequest, "MEMORY_TEXT_FORBIDDEN", "记忆不得保存疑似密钥")
	case positionPattern.MatchString(value):
		return apiErr(http.StatusBadRequest, "MEMORY_TEXT_FORBIDDEN", "记忆不得保存当前持仓副本")
	case strategyPattern.MatchString(value):
		return apiErr(http.StatusBadRequest, "MEMORY_TEXT_FORBIDDEN", "记忆不得保存策略正文副本")
	default:
		return nil
	}
}

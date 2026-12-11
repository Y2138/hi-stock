package llm

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

// Experience domains split A-share experiences into two orthogonal buckets:
// macro/market/sector rules vs individual stock analysis rules.
const (
	ExperienceDomainMarketSector = "market_sector"
	ExperienceDomainStock        = "stock"
)

// DefaultExperienceLimit bounds the direct-injection context block.
const DefaultExperienceLimit = 8

// maxExperienceScan bounds the candidate scan behind every retrieval so the
// keyword/domain filter never degenerates into a full-library walk.
const maxExperienceScan = 500

// ExperienceItem is one active experience recalled from agent_memory_artifact.
type ExperienceItem struct {
	ID             int64    `json:"id"`
	Version        int64    `json:"version"`
	Domain         string   `json:"domain"`
	Title          string   `json:"title"`
	Summary        string   `json:"summary"`
	Content        string   `json:"content"`
	Invalidation   string   `json:"invalidation"`
	Tags           []string `json:"tags"`
	SourceType     string   `json:"source_type"`
	LastVerifiedAt string   `json:"last_verified_at"`
}

// experienceSelect reads only the columns the recall path needs. Text columns
// may hold content-addressed Zstd references, so every value is resolved
// through the blob store before use.
const experienceSelect = `id, COALESCE(memory_version, 1), COALESCE(title, ''), COALESCE(summary, ''),
	COALESCE(content, ''), COALESCE(invalidation, ''), COALESCE(tags, ''), COALESCE(applies_to, ''),
	COALESCE(category, ''), COALESCE(scope, ''), COALESCE(source_run_type, ''),
	COALESCE(last_verified_at, ''), COALESCE(updated_at, ''), COALESCE(created_at, '')`

// scanExperience reads one row of experienceSelect into a resolved item.
func scanExperience(scanner rowScanner, store *storage.Store) (ExperienceItem, error) {
	var item ExperienceItem
	var title, summary, content, invalidation, tags, appliesTo, category, scope, sourceType string
	var lastVerified, updatedAt, createdAt string
	if err := scanner.Scan(&item.ID, &item.Version, &title, &summary, &content, &invalidation, &tags,
		&appliesTo, &category, &scope, &sourceType, &lastVerified, &updatedAt, &createdAt); err != nil {
		return item, err
	}
	var err error
	if item.Title, err = resolveExperienceText(store, title); err != nil {
		return item, err
	}
	if item.Summary, err = resolveExperienceText(store, summary); err != nil {
		return item, err
	}
	if item.Content, err = resolveExperienceText(store, content); err != nil {
		return item, err
	}
	if item.Invalidation, err = resolveExperienceText(store, invalidation); err != nil {
		return item, err
	}
	resolvedTags, err := resolveExperienceText(store, tags)
	if err != nil {
		return item, err
	}
	resolvedApplies, err := resolveExperienceText(store, appliesTo)
	if err != nil {
		return item, err
	}
	item.Tags = parseExperienceTags(resolvedTags)
	item.Domain = experienceDomain(resolvedApplies, category, scope)
	item.SourceType = strings.TrimSpace(sourceType)
	item.LastVerifiedAt = experienceStamp(lastVerified, updatedAt, createdAt)
	item.Summary = strings.TrimSpace(item.Summary)
	item.Content = strings.TrimSpace(item.Content)
	return item, nil
}

func resolveExperienceText(store *storage.Store, value string) (string, error) {
	if !strings.HasPrefix(value, storage.BlobPrefix) {
		return value, nil
	}
	if store == nil || store.Blobs == nil {
		return "", errors.New("blob store is not available")
	}
	return store.Blobs.Resolve(value)
}

// rowScanner is satisfied by both *sql.Rows and *sql.Row.
type rowScanner interface {
	Scan(dest ...any) error
}

func parseExperienceTags(raw string) []string {
	out := []string{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return []string{}
	}
	return out
}

// experienceDomain resolves the applies_to kind, falling back to the legacy
// category/scope columns when applies_to is missing or has no kind.
func experienceDomain(appliesTo, category, scope string) string {
	if strings.TrimSpace(appliesTo) != "" {
		var object map[string]any
		if err := json.Unmarshal([]byte(appliesTo), &object); err == nil {
			if kind, _ := object["kind"].(string); strings.TrimSpace(kind) != "" {
				return normalizeExperienceDomain(kind)
			}
		}
	}
	// Legacy fallback: the original extractor wrote the domain into category,
	// and older rows only carry a free-text scope.
	for _, candidate := range []string{category, scope} {
		if domain := classifyExperienceScope(candidate); domain != "" {
			return domain
		}
	}
	return ExperienceDomainMarketSector
}

// classifyExperienceScope maps a legacy free-text category/scope onto a domain.
func classifyExperienceScope(value string) string {
	text := strings.ToLower(strings.TrimSpace(value))
	if text == "" {
		return ""
	}
	switch text {
	case ExperienceDomainMarketSector, "market", "sector", "board":
		return ExperienceDomainMarketSector
	case ExperienceDomainStock, "pool", "watch":
		return ExperienceDomainStock
	}
	switch {
	case strings.Contains(text, "stock") || strings.Contains(text, "pool") || strings.Contains(text, "watch") ||
		strings.Contains(text, "个股") || strings.Contains(text, "标的池") || strings.Contains(text, "盯盘") || strings.Contains(text, "自选"):
		return ExperienceDomainStock
	case strings.Contains(text, "market") || strings.Contains(text, "sector") || strings.Contains(text, "board") ||
		strings.Contains(text, "大盘") || strings.Contains(text, "板块"):
		return ExperienceDomainMarketSector
	}
	return ""
}

// NormalizeExperienceDomain maps any current or legacy domain value onto one
// of the two canonical domains (market_sector / stock).
func NormalizeExperienceDomain(value string) string {
	return normalizeExperienceDomain(value)
}

func normalizeExperienceDomain(value string) string {
	if domain := classifyExperienceScope(value); domain != "" {
		return domain
	}
	return ExperienceDomainMarketSector
}

// experienceStamp keeps the raw stored timestamp and falls back to the later
// bookkeeping columns when last_verified_at is empty.
func experienceStamp(lastVerified, updatedAt, createdAt string) string {
	for _, candidate := range []string{lastVerified, updatedAt, createdAt} {
		if strings.TrimSpace(candidate) != "" {
			return strings.TrimSpace(candidate)
		}
	}
	return ""
}

// domainMatches reports whether an item's domain matches the requested filter.
func domainMatches(itemDomain, domain string) bool {
	domain = strings.TrimSpace(domain)
	if domain == "" || domain == "all" || domain == "*" {
		return true
	}
	return normalizeExperienceDomain(itemDomain) == normalizeExperienceDomain(domain)
}

// experienceKeywordMatches reports whether every whitespace-separated keyword
// appears in the title, summary, content or tags, so multi-word queries narrow
// rather than merely widen the result.
func experienceKeywordMatches(item ExperienceItem, keywords []string) bool {
	if len(keywords) == 0 {
		return true
	}
	haystack := strings.ToLower(strings.Join([]string{
		item.Title, item.Summary, item.Content, strings.Join(item.Tags, " "),
	}, "\n"))
	for _, keyword := range keywords {
		if !strings.Contains(haystack, keyword) {
			return false
		}
	}
	return true
}

func experienceKeywords(query string) []string {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	out := make([]string, 0, len(fields))
	seen := map[string]struct{}{}
	for _, field := range fields {
		if _, ok := seen[field]; ok {
			continue
		}
		seen[field] = struct{}{}
		out = append(out, field)
	}
	if len(out) > 8 {
		out = out[:8]
	}
	return out
}

// queryActiveExperiences runs the shared active-experience scan.
//
// status='active' already excludes superseded/deprecated rows, but a memory can
// hold both active and review_required copies of one proposition, so an
// out-of-band review_required row is skipped to keep refutations from resurfacing.
func queryActiveExperiences(ctx context.Context, store *storage.Store, cutoff time.Time, limit int) ([]ExperienceItem, error) {
	if store == nil || store.OLTP == nil || store.OLTP.Reader == nil {
		return nil, errors.New("experience store is not available")
	}
	query := `SELECT ` + experienceSelect + `
		   FROM agent_memory_artifact
		  WHERE status = 'active' AND COALESCE(refuted_by_ref, '') = ''`
	args := make([]any, 0, 1)
	if !cutoff.IsZero() {
		query += ` AND julianday(created_at) <= julianday(?)`
		args = append(args, cutoff.UTC().Format(time.RFC3339Nano))
	}
	scanLimit := limit * 4
	if scanLimit < maxExperienceScan {
		scanLimit = maxExperienceScan
	}
	query += ` ORDER BY julianday(COALESCE(last_verified_at, updated_at, created_at)) DESC, id DESC LIMIT ?`
	args = append(args, scanLimit)
	rows, err := store.OLTP.Reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]ExperienceItem, 0, 16)
	ids := make([]int64, 0, 16)
	for rows.Next() {
		item, err := scanExperience(rows, store)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
		ids = append(ids, item.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return items, nil
	}
	superseded, err := supersededExperienceIDs(ctx, store, ids)
	if err != nil {
		return nil, err
	}
	if len(superseded) > 0 {
		kept := items[:0]
		for _, item := range items {
			if _, done := superseded[item.ID]; done {
				continue
			}
			kept = append(kept, item)
		}
		items = kept
	}
	return items, nil
}

// supersededExperienceIDs returns the active ids whose id is listed in another
// active row's supersedes_id: the newer version owns the rule, so the older
// copy must not be injected twice.
func supersededExperienceIDs(ctx context.Context, store *storage.Store, ids []int64) (map[int64]struct{}, error) {
	out := map[int64]struct{}{}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := store.OLTP.Reader.QueryContext(ctx,
		`SELECT supersedes_id FROM agent_memory_artifact
		  WHERE status = 'active' AND supersedes_id IN (`+strings.Join(placeholders, ",")+`)`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var supersededID sql.NullInt64
		if err := rows.Scan(&supersededID); err != nil {
			return nil, err
		}
		if supersededID.Valid {
			out[supersededID.Int64] = struct{}{}
		}
	}
	return out, rows.Err()
}

// ReadActiveExperiences recalls active A-share experiences injected verbatim
// into an analysis Agent's initial context, filtered by domain
// (market_sector or stock; empty/all returns all). A non-zero cutoff keeps a
// historical replay from seeing experiences distilled after it.
func ReadActiveExperiences(ctx context.Context, store *storage.Store, domain string, cutoff time.Time, limit int) ([]ExperienceItem, error) {
	if limit <= 0 {
		limit = DefaultExperienceLimit
	}
	if limit > 50 {
		limit = 50
	}
	items, err := queryActiveExperiences(ctx, store, cutoff, limit)
	if err != nil {
		return nil, err
	}
	out := make([]ExperienceItem, 0, limit)
	for _, item := range items {
		if !domainMatches(item.Domain, domain) {
			continue
		}
		out = append(out, item)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// SearchExperiences answers the `search_experiences` tool: keyword + optional
// domain match over active A-share experiences, no cutoff.
func SearchExperiences(ctx context.Context, store *storage.Store, query, domain string, limit int) ([]ExperienceItem, error) {
	if limit <= 0 || limit > 50 {
		limit = DefaultExperienceLimit
	}
	items, err := queryActiveExperiences(ctx, store, time.Time{}, limit)
	if err != nil {
		return nil, err
	}
	keywords := experienceKeywords(query)
	out := make([]ExperienceItem, 0, limit)
	for _, item := range items {
		if !domainMatches(item.Domain, domain) {
			continue
		}
		if !experienceKeywordMatches(item, keywords) {
			continue
		}
		out = append(out, item)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// FormatExperiencesContext renders the direct-injection block as compact
// Markdown: one `[EXP#<id>]` entry per item with its domain, rule and
// invalidation condition.
func FormatExperiencesContext(items []ExperienceItem) string {
	if len(items) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## 已生效核心经验（经验库直注，供交叉参考）\n")
	b.WriteString("以下经验来自经验管理库，是历史复盘沉淀的规则。引用时用 [EXP#编号] 标注；经验的前提条件与当前盘面不符时以当前数据为准，并说明失效条件。\n\n")
	for _, item := range items {
		title := strings.TrimSpace(item.Title)
		if title == "" {
			title = "（未命名经验）"
		}
		fmt.Fprintf(&b, "### [EXP#%d] %s\n", item.ID, collapseWhitespace(title))
		meta := make([]string, 0, 3)
		if item.Version > 1 {
			meta = append(meta, fmt.Sprintf("版本：v%d", item.Version))
		}
		if item.LastVerifiedAt != "" {
			meta = append(meta, "最近验证："+item.LastVerifiedAt)
		}
		if len(item.Tags) > 0 {
			meta = append(meta, "标签："+strings.Join(item.Tags, "、"))
		}
		if len(meta) > 0 {
			b.WriteString(strings.Join(meta, " · "))
			b.WriteString("\n")
		}
		body := item.Content
		if strings.TrimSpace(body) == "" {
			body = item.Summary
		}
		if strings.TrimSpace(body) != "" {
			fmt.Fprintf(&b, "核心规则：%s\n", collapseWhitespace(truncateRunes(body, 600)))
		}
		if strings.TrimSpace(item.Invalidation) != "" {
			fmt.Fprintf(&b, "失效条件：%s\n", collapseWhitespace(truncateRunes(item.Invalidation, 240)))
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

func domainLabel(domain string) string {
	switch normalizeExperienceDomain(domain) {
	case ExperienceDomainStock:
		return "个股"
	default:
		return "大盘/板块"
	}
}

func collapseWhitespace(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func truncateRunes(value string, max int) string {
	runes := []rune(value)
	if len(runes) <= max {
		return value
	}
	return string(runes[:max]) + "…"
}

// ExperienceSearchTool exposes the active experience library as the
// `search_experiences` read-only tool for analysis Agents.
func ExperienceSearchTool(store *storage.Store) RegisteredTool {
	return RegisteredTool{
		Version: "v1",
		Kind:    ToolKindAction,
		Spec: ToolSpec{
			Name: "search_experiences",
			Description: "Search the human-approved A-share experience library (agent memory) for previously distilled rules across market, sector and individual stock analysis. " +
				"Returns active experiences matching the keywords, including each experience's core rule and invalidation condition. " +
				"Call it before concluding so you can cross-check today's read against verified experience, and cite matches as [EXP#id].",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":  map[string]any{"type": "string", "description": "Keywords matched against experience title/summary/content/tags; omit to list the freshest experiences."},
					"domain": map[string]any{"type": "string", "enum": []string{ExperienceDomainMarketSector, ExperienceDomainStock}, "description": "Optional category filter: market_sector (大盘/板块) or stock (个股). Omit to search all."},
					"limit":  map[string]any{"type": "integer", "description": "Max experiences to return (default 8, max 50)."},
				},
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct {
				Query  string `json:"query"`
				Domain string `json:"domain"`
				Limit  int    `json:"limit"`
			}
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &args); err != nil {
					return nil, err
				}
			}
			items, err := SearchExperiences(ctx, store, args.Query, args.Domain, args.Limit)
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"query":   strings.TrimSpace(args.Query),
				"domain":  strings.TrimSpace(args.Domain),
				"count":   len(items),
				"items":   items,
				"context": FormatExperiencesContext(items),
			}, nil
		},
	}
}

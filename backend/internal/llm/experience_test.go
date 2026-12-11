package llm

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

func newExperienceStore(t *testing.T) *storage.Store {
	t.Helper()
	store, err := storage.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	return store
}

type experienceSeed struct {
	title, content, status, appliesTo, category, scope string
	verified, created, refuted, reviewRef              string
	version                                            int64
}

func insertExperience(t *testing.T, store *storage.Store, seed experienceSeed) int64 {
	t.Helper()
	if seed.version == 0 {
		seed.version = 1
	}
	if seed.created == "" {
		seed.created = seed.verified
	}
	status := seed.status
	if status == "" {
		status = "active"
	}
	storedContent, _, err := store.Blobs.MaybeOffload(seed.content, storage.DefaultOffloadThreshold)
	if err != nil {
		t.Fatalf("offload content: %v", err)
	}
	var refuted, review any
	if seed.refuted != "" {
		refuted = seed.refuted
	}
	if seed.reviewRef != "" {
		review = seed.reviewRef
	}
	var id int64
	if err := store.OLTP.Writer.QueryRowContext(context.Background(),
		`INSERT INTO agent_memory_artifact
		   (title, category, summary, content, tags, scope, review_ref, refuted_by_ref,
		    applies_to, memory_version, status, last_verified_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, '["测试"]', ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 RETURNING id`,
		seed.title, seed.category, seed.title+" 摘要", storedContent, seed.scope, review, refuted,
		seed.appliesTo, seed.version, status, seed.verified, seed.created, seed.verified,
	).Scan(&id); err != nil {
		t.Fatalf("insert experience: %v", err)
	}
	return id
}

func TestReadActiveExperiencesDomainCutoffAndLimit(t *testing.T) {
	store := newExperienceStore(t)
	// A recap-reviewed market experience must now be recalled even without the
	// review_ref LIKE 'recap:%' gate the old executor recall imposed.
	marketID := insertExperience(t, store, experienceSeed{
		title: "广度修复需要成交确认", content: "指数回补缺口后若成交额未放大，按反弹而非反转处理。",
		status: "active", appliesTo: `{"kind":"market"}`, verified: "2026-12-05T00:00:00Z",
		reviewRef: "recap:1:2",
	})
	generalID := insertExperience(t, store, experienceSeed{
		title: "分歧转一致的次日高开易回落", content: "情绪从分歧走到一致后，次日高开需防兑现。",
		status: "active", appliesTo: `{"kind":"general"}`, verified: "2026-12-04T00:00:00Z",
	})
	insertExperience(t, store, experienceSeed{
		title: "板块内部高低切", content: "龙头滞涨后资金向补涨扩散。",
		status: "active", appliesTo: `{"kind":"sector"}`, verified: "2026-12-03T00:00:00Z",
	})
	insertExperience(t, store, experienceSeed{
		title: "已停用经验", content: "不该出现", status: "deprecated",
		appliesTo: `{"kind":"market"}`, verified: "2026-12-06T00:00:00Z",
	})
	insertExperience(t, store, experienceSeed{
		title: "被反例暂停", content: "不该出现", status: "active",
		appliesTo: `{"kind":"market"}`, verified: "2026-12-06T00:00:00Z", refuted: "recap:9:1",
	})
	futureID := insertExperience(t, store, experienceSeed{
		title: "未来才提炼的经验", content: "不该出现在历史回放", status: "active",
		appliesTo: `{"kind":"market"}`, verified: "2027-01-10T00:00:00Z",
	})

	ctx := context.Background()
	items, err := ReadActiveExperiences(ctx, store, "", time.Time{}, 8)
	if err != nil {
		t.Fatalf("ReadActiveExperiences: %v", err)
	}
	ids := make([]int64, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	if len(items) != 4 || items[0].ID != futureID || items[1].ID != marketID || items[2].ID != generalID {
		t.Fatalf("active recall = %v, want [future, market, general, sector]", ids)
	}

	// A cutoff must drop experiences distilled after the replayed day.
	cutoff := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	items, err = ReadActiveExperiences(ctx, store, "", cutoff, 8)
	if err != nil {
		t.Fatalf("ReadActiveExperiences cutoff: %v", err)
	}
	for _, item := range items {
		if item.ID == futureID {
			t.Fatalf("cutoff leaked a future experience: %+v", item)
		}
	}
	if len(items) != 3 {
		t.Fatalf("cutoff recall = %+v", items)
	}

	// limit caps the recall.
	limited, err := ReadActiveExperiences(ctx, store, "", time.Time{}, 1)
	if err != nil {
		t.Fatalf("ReadActiveExperiences limit: %v", err)
	}
	if len(limited) != 1 {
		t.Fatalf("limited recall = %d, want 1", len(limited))
	}
}

func TestReadActiveExperiencesLegacyCategoryFallback(t *testing.T) {
	store := newExperienceStore(t)
	// applies_to is empty: all active rows are recalled uniformly regardless of legacy category/scope.
	categoryID := insertExperience(t, store, experienceSeed{
		title: "板块强弱排序优先看大单净额", content: "板块内大单净流入居前的方向优先。",
		appliesTo: "", category: "sector", scope: "板块研究", verified: "2026-12-05T00:00:00Z",
	})
	scopeID := insertExperience(t, store, experienceSeed{
		title: "盯盘只看价格中枢", content: "盯盘以价格中枢判断强弱。",
		appliesTo: "", category: "", scope: "watch", verified: "2026-12-04T00:00:00Z",
	})
	items, err := ReadActiveExperiences(context.Background(), store, "", time.Time{}, 8)
	if err != nil {
		t.Fatalf("ReadActiveExperiences: %v", err)
	}
	if len(items) != 2 || items[0].ID != categoryID || items[1].ID != scopeID {
		t.Fatalf("legacy recall = %+v", items)
	}
}

func TestSearchExperiencesKeywordAndDomain(t *testing.T) {
	store := newExperienceStore(t)
	breadthID := insertExperience(t, store, experienceSeed{
		title: "广度修复需要成交确认", content: "指数回补缺口后成交额未放大，按反弹处理。",
		status: "active", appliesTo: `{"kind":"market"}`, verified: "2026-12-05T00:00:00Z",
	})
	insertExperience(t, store, experienceSeed{
		title: "板块内部高低切", content: "龙头滞涨后资金向补涨扩散。",
		status: "active", appliesTo: `{"kind":"sector"}`, verified: "2026-12-04T00:00:00Z",
	})

	items, err := SearchExperiences(context.Background(), store, "成交", "", 8)
	if err != nil {
		t.Fatalf("SearchExperiences: %v", err)
	}
	if len(items) != 1 || items[0].ID != breadthID {
		t.Fatalf("keyword search = %+v", items)
	}
	// Multi-word queries narrow the result.
	items, err = SearchExperiences(context.Background(), store, "成交 不存在的词", "", 8)
	if err != nil {
		t.Fatalf("SearchExperiences multi: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("multi-keyword search should narrow to nothing, got %+v", items)
	}
	// Empty query returns all active experiences without domain filtering.
	items, err = SearchExperiences(context.Background(), store, "", "", 8)
	if err != nil {
		t.Fatalf("SearchExperiences all: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("all search = %+v", items)
	}
}

func TestExperienceSearchToolHandler(t *testing.T) {
	store := newExperienceStore(t)
	id := insertExperience(t, store, experienceSeed{
		title: "广度修复需要成交确认", content: "指数回补缺口后成交额未放大，按反弹处理。",
		status: "active", appliesTo: `{"kind":"general"}`, verified: "2026-12-05T00:00:00Z",
	})
	tool := ExperienceSearchTool(store)
	if tool.Spec.Name != "search_experiences" || tool.Handler == nil {
		t.Fatalf("tool = %+v", tool.Spec)
	}
	props, _ := tool.Spec.Parameters["properties"].(map[string]any)
	for _, key := range []string{"query", "limit"} {
		if _, ok := props[key]; !ok {
			t.Fatalf("missing parameter %q", key)
		}
	}
	result, err := tool.Handler(context.Background(), json.RawMessage(`{"query":"成交","limit":3}`))
	if err != nil {
		t.Fatalf("tool handler: %v", err)
	}
	payload, ok := result.(map[string]any)
	if !ok {
		t.Fatalf("tool payload = %T", result)
	}
	if payload["count"] != 1 {
		t.Fatalf("tool count = %v", payload["count"])
	}
	// An omitted argument object must not error.
	if _, err := tool.Handler(context.Background(), json.RawMessage(`{}`)); err != nil {
		t.Fatalf("empty args: %v", err)
	}
	if _, err := tool.Handler(context.Background(), nil); err != nil {
		t.Fatalf("nil args: %v", err)
	}
	block, _ := payload["context"].(string)
	if !strings.Contains(block, "[EXP#"+strconv.FormatInt(id, 10)+"]") || !strings.Contains(block, "核心规则：") {
		t.Fatalf("context block = %q", block)
	}
}

func TestFormatExperiencesContext(t *testing.T) {
	if got := FormatExperiencesContext(nil); got != "" {
		t.Fatalf("empty context = %q", got)
	}
	block := FormatExperiencesContext([]ExperienceItem{{
		ID: 7, Version: 2, Domain: "general", Title: "宽度修复",
		Content: "需要成交确认。", Invalidation: "成交额连续两日低于万亿",
		Tags: []string{"广度"}, LastVerifiedAt: "2026-12-05T00:00:00Z",
	}})
	for _, want := range []string{"[EXP#7]", "版本：v2", "核心规则：需要成交确认。", "失效条件：成交额连续两日低于万亿", "标签：广度"} {
		if !strings.Contains(block, want) {
			t.Fatalf("context block missing %q:\n%s", want, block)
		}
	}
}

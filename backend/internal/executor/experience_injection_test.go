package executor

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

// seedExperience inserts one active experience row for the recall paths.
func seedExperience(t *testing.T, store *storage.Store, title, content, appliesTo, reviewRef, verified string) int64 {
	t.Helper()
	stored, _, err := store.Blobs.MaybeOffload(content, storage.DefaultOffloadThreshold)
	if err != nil {
		t.Fatal(err)
	}
	var review any
	if reviewRef != "" {
		review = reviewRef
	}
	var id int64
	if err := store.OLTP.Writer.QueryRowContext(t.Context(),
		`INSERT INTO agent_memory_artifact
		   (title, summary, content, tags, review_ref, applies_to, memory_version, status, last_verified_at, created_at, updated_at)
		 VALUES (?, ?, ?, '[]', ?, ?, 1, 'active', ?, ?, ?) RETURNING id`,
		title, title+" 摘要", stored, review, appliesTo, verified, verified, verified,
	).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestReadMarketMemoryRecallsEveryActiveExperience pins the recall widening: a
// human-approved market experience is injected even when it was not produced by
// a recap, plus the general ones, and the cutoff still hides later distillates.
func TestReadMarketMemoryRecallsEveryActiveExperience(t *testing.T) {
	store := maintenanceTestStore(t)
	ctx := t.Context()
	marketID := seedExperience(t, store, "广度修复需成交确认", "指数回补缺口后若成交额未放大，按反弹而非反转处理。", `{"kind":"market"}`, "", "2026-12-05T00:00:00Z")
	generalID := seedExperience(t, store, "分歧转一致的次日高开易回落", "情绪从分歧走到一致后，次日高开需防兑现。", `{"kind":"general"}`, "recap:1:1", "2026-12-04T00:00:00Z")
	seedExperience(t, store, "板块内部高低切", "龙头滞涨后资金向补涨扩散。", `{"kind":"sector"}`, "", "2026-12-03T00:00:00Z")
	futureID := seedExperience(t, store, "未来经验", "不应回放。", `{"kind":"market"}`, "", "2027-01-10T00:00:00Z")

	items, err := readMarketMemory(ctx, store, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 4 || items[0].ID != futureID || items[1].ID != marketID || items[2].ID != generalID {
		t.Fatalf("market memory = %+v", items)
	}
	if items[1].Ref != "memory:"+itoa(marketID)+":v1" || items[1].SHA == "" || !strings.Contains(items[1].Content, "反弹") {
		t.Fatalf("memory item = %+v", items[1])
	}

	cutoff := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	items, err = readMarketMemory(ctx, store, cutoff)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.ID == futureID {
			t.Fatalf("cutoff leaked a future experience: %+v", item)
		}
	}
	if len(items) != 3 {
		t.Fatalf("cutoff memory = %+v", items)
	}
}

// TestIntradayFactsCarryActiveMemory verifies the intraday pass recalls the same
// experience block 盘后 and 盘前 already get.
func TestIntradayFactsCarryActiveMemory(t *testing.T) {
	store := maintenanceTestStore(t)
	ctx := t.Context()
	id := seedExperience(t, store, "盘中冲高回落先看量能", "冲高若不伴随量能放大，按诱多处理。", `{"kind":"market"}`, "", "2026-01-04T00:00:00Z")
	var count int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM agent_memory_artifact`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("seed = %d %v", count, err)
	}
	mem, err := readMarketMemory(ctx, store, time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC))
	if err != nil || len(mem) != 1 || mem[0].ID != id {
		t.Fatalf("intraday memory = %+v %v", mem, err)
	}
}

func itoa(v int64) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// TestValidateMemoryCandidatesFiltersUnusableEntries keeps only proposals a
// reviewer could adopt: unknown action/domain, missing fields and verify without
// a target or verdict are dropped instead of failing the recap.
func TestValidateMemoryCandidatesFiltersUnusableEntries(t *testing.T) {
	list := []marketMemoryCandidate{
		{Action: "create", Domain: "market", Title: "新规律", Content: "规则", Invalidation: "失效", Rationale: "归因"},
		{Action: "bogus", Domain: "market", Title: "非法动作", Content: "规则", Invalidation: "失效", Rationale: "归因"},
		{Action: "create", Domain: "futures", Title: "非法领域", Content: "规则", Invalidation: "失效", Rationale: "归因"},
		{Action: "create", Domain: "market", Title: "缺失效", Content: "规则", Rationale: "归因"},
		{Action: "merge", Domain: "sector", Title: "缺目标", Content: "规则", Invalidation: "失效", Rationale: "归因"},
		{Action: "verify", Domain: "general", Title: "缺结论", TargetMemoryID: 7, Content: "规则", Invalidation: "失效", Rationale: "归因"},
		{Action: "verify", Domain: " General ", Title: "确认", TargetMemoryID: 7, Content: "规则", Invalidation: "失效", Rationale: "归因", Verdict: " CONFIRMED "},
	}
	got, err := validateMemoryCandidates(list)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Action != "create" || got[0].Domain != "general" || got[2].Action != "verify" || got[2].Domain != "general" || got[2].Verdict != "confirmed" {
		t.Fatalf("validated = %+v", got)
	}
}

// TestRecapCandidatesEnterReviewQueue covers the evolution loop: the recap
// receipt is accepted, publish stages each candidate as a pending proposal from
// source_type=recap, and the envelope records what was staged.
func TestRecapCandidatesEnterReviewQueue(t *testing.T) {
	store := maintenanceTestStore(t)
	ctx := t.Context()
	target := seedExperience(t, store, "原经验", "原规则", `{"kind":"market"}`, "", "2026-01-04T00:00:00Z")
	if _, err := store.OLTP.Exec(ctx, `INSERT INTO job_run(id,status,attempt_count,target_date) VALUES (1,'running',1,'2026-01-05')`); err != nil {
		t.Fatal(err)
	}
	var approved []string
	validate := func(raw json.RawMessage) (any, error) {
		var c marketRecap
		if err := decodeMarketSubmission(raw, &c); err != nil {
			return nil, err
		}
		candidates, err := validateMemoryCandidates(c.MemoryCandidates)
		if err != nil {
			return nil, err
		}
		c.MemoryCandidates = candidates
		approved = append(approved, c.Rationale)
		return c, nil
	}
	recap := marketRecap{
		Rationale:  "按实盘复盘",
		Deviations: []string{"实际路径"},
		Refs:       []string{"market_bar:000001.SH:2026-01-05"},
		MemoryCandidates: []marketMemoryCandidate{
			{Action: "create", Domain: "market", Title: "缩量回补缺口不是反转", Summary: "摘要", Content: "规则正文", Invalidation: "放量突破则失效", Rationale: "今日缩量"},
			{Action: "verify", TargetMemoryID: target, Domain: "market", Title: "原经验", Content: "规则正文", Invalidation: "失效", Rationale: "今日再次验证", Verdict: "confirmed"},
			{Action: "create", Domain: "", Title: "", Content: "", Invalidation: "", Rationale: ""},
		},
	}
	raw, _ := json.Marshal(recap)
	if _, err := validate(raw); err != nil || len(approved) != 1 {
		t.Fatalf("recap validation = %v %v", approved, err)
	}

	r := marketRun{id: 1, kind: "recap", phase: "postclose", date: "2026-01-05", attempt: 1, at: time.Now()}
	f := marketFacts{TradeDate: "2026-01-05", ForDate: "2026-01-06", Complete: true, AsOf: r.at}
	if _, err := publishMarketResult(ctx, store, r, f, marketResult{Recap: &recap}); err != nil {
		t.Fatal(err)
	}
	rows, err := store.OLTP.Reader.QueryContext(ctx, `SELECT action,source_type,source_label,target_date,domain,status,COALESCE(target_memory_id,0),COALESCE(verdict,'') FROM experience_proposal WHERE run_id=1 ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var action, sourceType, label, targetDate, domain, status, verdict string
		var memoryID int64
		if err := rows.Scan(&action, &sourceType, &label, &targetDate, &domain, &status, &memoryID, &verdict); err != nil {
			t.Fatal(err)
		}
		got = append(got, strings.Join([]string{action, sourceType, label, targetDate, domain, status, itoa(memoryID), verdict}, "|"))
	}
	if len(got) != 2 ||
		got[0] != "create|recap|盘后复盘|2026-01-05|general|pending|0|" ||
		got[1] != "verify|recap|盘后复盘|2026-01-05|general|pending|"+itoa(target)+"|confirmed" {
		t.Fatalf("proposals = %v", got)
	}
	var staged string
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT json_array_length(json_extract(artifacts,'$[0].memory_candidates')) FROM job_run WHERE id=1`).Scan(&staged); err != nil || staged != "2" {
		t.Fatalf("envelope candidates = %q %v", staged, err)
	}
	// A rerun of the same run must not duplicate the queue.
	if _, err := store.OLTP.Exec(ctx, `UPDATE job_run SET artifacts=NULL WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := publishMarketResult(ctx, store, r, f, marketResult{Recap: &recap}); err != nil {
		t.Fatal(err)
	}
	var total int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM experience_proposal WHERE run_id=1`).Scan(&total); err != nil || total != 2 {
		t.Fatalf("rerun duplicated proposals: %d %v", total, err)
	}
	// Candidates must never become active experience without review.
	var active int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM agent_memory_artifact WHERE status='active'`).Scan(&active); err != nil || active != 1 {
		t.Fatalf("publish changed the active library: %d %v", active, err)
	}
}

// TestExperienceBlockInjectsDomainRules covers the shared sector/pool/watch
// prompt block and its cutoff behaviour.
func TestExperienceBlockInjectsDomainRules(t *testing.T) {
	store := maintenanceTestStore(t)
	ctx := t.Context()
	sectorID := seedExperience(t, store, "板块高低切", "龙头滞涨后资金向补涨扩散。", `{"kind":"sector"}`, "", "2026-12-05T00:00:00Z")
	seedExperience(t, store, "盯盘只看价格中枢", "盯盘以价格中枢判断强弱。", `{"kind":"watch"}`, "", "2026-12-05T00:00:00Z")
	seedExperience(t, store, "未来经验", "不应出现。", `{"kind":"sector"}`, "", "2027-01-10T00:00:00Z")

	block := experienceBlock(ctx, store, "", time.Time{})
	if !strings.Contains(block, "已生效核心经验") || !strings.Contains(block, "EXP#"+itoa(sectorID)) || !strings.Contains(block, "补涨") || !strings.Contains(block, "价格中枢") {
		t.Fatalf("experience block = %s", block)
	}
	if cutoff := experienceBlock(ctx, store, "", time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)); !strings.Contains(cutoff, "EXP#"+itoa(sectorID)) || strings.Contains(cutoff, "未来经验") {
		t.Fatalf("experience block with cutoff = %s", cutoff)
	}
	if nilStore := experienceBlock(ctx, nil, "", time.Time{}); nilStore != "" {
		t.Fatalf("nil store block = %q", nilStore)
	}
}

// TestPoolExperienceAnchorUsesFrozenBarDate keeps a replayed pool review from
// recalling experiences distilled after the bars it judges.
func TestPoolExperienceAnchorUsesFrozenBarDate(t *testing.T) {
	anchor := poolExperienceAnchor(poolSource{Facts: []poolFact{{Date: "2026-01-02"}, {Date: "2026-01-05"}}})
	if !anchor.Equal(time.Date(2026, 1, 2, 15, 0, 0, 0, marketTZ)) {
		t.Fatalf("anchor = %s", anchor)
	}
	if empty := poolExperienceAnchor(poolSource{}); !empty.IsZero() {
		t.Fatalf("empty anchor = %s", empty)
	}
}

// TestWatchToolsExposeExperienceSearch checks the watch Agent always gets the
// read-only experience tool on top of its granted market tools.
func TestWatchToolsExposeExperienceSearch(t *testing.T) {
	store := maintenanceTestStore(t)
	w := &WatchExecutors{store: store}
	names := map[string]bool{}
	for _, tool := range append(w.watchTools("2026-01-05", "600519.SH", time.Now(), []string{"market"}), llm.ExperienceSearchTool(store)) {
		names[tool.Spec.Name] = true
	}
	if !names["search_experiences"] || !names["read_instrument_bars"] {
		t.Fatalf("watch tools = %v", names)
	}
}

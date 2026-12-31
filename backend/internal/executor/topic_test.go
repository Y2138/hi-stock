package executor

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"hi-stock/backend/internal/storage"
)

// TestEnsureTopicJobDefinitionsIsIdempotent 校验旧 6 条主题定时任务平滑退役与 2 条新周期任务幂等写入。
func TestEnsureTopicJobDefinitionsIsIdempotent(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	// 模拟旧库仍启用的 6 条历史任务，升级后必须全部置 enabled=0, cron=''。
	for _, legacy := range RetiredTopicJobCodes() {
		if _, err := store.OLTP.Exec(ctx, `
			INSERT INTO job_definition(code, name, cron, job_type, enabled, created_at, updated_at)
			VALUES (?, ?, '0 20 * * 1-5', 'analysis', 1, '2026-12-10T00:00:00Z', '2026-12-10T00:00:00Z')
		`, legacy, legacy); err != nil {
			t.Fatalf("seed legacy %s: %v", legacy, err)
		}
	}

	for round := 0; round < 3; round++ {
		if err := EnsureTopicJobDefinitions(ctx, store); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
	}

	for _, legacy := range RetiredTopicJobCodes() {
		var cron string
		var enabled int
		if err := store.OLTP.Reader.QueryRowContext(ctx,
			`SELECT COALESCE(cron,''), COALESCE(enabled,0) FROM job_definition WHERE code = ?`, legacy,
		).Scan(&cron, &enabled); err != nil {
			t.Fatalf("read legacy %s: %v", legacy, err)
		}
		if enabled != 0 || cron != "" {
			t.Fatalf("legacy %s not retired: cron=%q enabled=%d", legacy, cron, enabled)
		}
	}

	want := map[string]struct {
		cron    string
		jobType string
	}{
		IndustryJobCode:        {cron: "35 17 * * 1-5", jobType: "datasource"},
		IndustrySearchJobCode:  {cron: "40 17 * * 1-5", jobType: "analysis"},
		CyclicalMetricsJobCode: {cron: "10 18 * * 1-5", jobType: "datasource"},
		CyclicalWeeklyJobCode:  {cron: "30 19 * * 5", jobType: "analysis"},
	}
	for code, expected := range want {
		var gotCron, jobType string
		var enabled int
		err := store.OLTP.Reader.QueryRowContext(ctx,
			`SELECT COALESCE(cron,''), COALESCE(job_type,''), COALESCE(enabled,0) FROM job_definition WHERE code = ?`, code,
		).Scan(&gotCron, &jobType, &enabled)
		if err != nil {
			t.Fatalf("read %s: %v", code, err)
		}
		if gotCron != expected.cron || jobType != expected.jobType || enabled != 1 {
			t.Fatalf("%s = cron %q type %q enabled %d", code, gotCron, jobType, enabled)
		}
	}

	// An operator edit on the new job must survive a later boot.
	if _, err := store.OLTP.Exec(ctx, `UPDATE job_definition SET enabled = 0, cron = '0 20 * * 5' WHERE code = ?`, CyclicalWeeklyJobCode); err != nil {
		t.Fatalf("operator edit: %v", err)
	}
	if err := EnsureTopicJobDefinitions(ctx, store); err != nil {
		t.Fatalf("re-seed: %v", err)
	}
	var cron string
	var enabled int
	if err := store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT COALESCE(cron,''), COALESCE(enabled,0) FROM job_definition WHERE code = ?`, CyclicalWeeklyJobCode,
	).Scan(&cron, &enabled); err != nil {
		t.Fatalf("read weekly job: %v", err)
	}
	if cron != "0 20 * * 5" || enabled != 0 {
		t.Fatalf("seed overwrote an operator edit: cron=%q enabled=%d", cron, enabled)
	}
}

// TestSeedResearchAgentsIsIdempotent 校验 2 个内置 Agent 与首版提示词的幂等写入。
func TestSeedResearchAgentsIsIdempotent(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	for round := 0; round < 3; round++ {
		if err := storage.SeedResearchAgents(ctx, store.OLTP); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
	}
	for _, seed := range storage.TopicAgentSeeds() {
		var agentID int64
		if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT id FROM agent WHERE name = ?`, seed.Name).Scan(&agentID); err != nil {
			t.Fatalf("agent %s missing: %v", seed.Name, err)
		}
		var versions, prompts, revisions int
		if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_version WHERE agent_id = ?`, agentID).Scan(&versions); err != nil {
			t.Fatalf("count versions: %v", err)
		}
		if versions != 1 {
			t.Fatalf("%s versions = %d, want exactly 1", seed.Name, versions)
		}
		if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM job_prompt WHERE code = ?`, seed.PromptCode).Scan(&prompts); err != nil {
			t.Fatalf("count prompts: %v", err)
		}
		if err := store.OLTP.Reader.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM job_prompt_revision r JOIN job_prompt p ON p.id = r.prompt_id WHERE p.code = ?`, seed.PromptCode,
		).Scan(&revisions); err != nil {
			t.Fatalf("count revisions: %v", err)
		}
		if prompts != 1 || revisions != 1 {
			t.Fatalf("%s prompts=%d revisions=%d, want 1/1", seed.Name, prompts, revisions)
		}
		// The version must point at the seeded prompt so runs have a system prompt.
		var promptRevision sql.NullInt64
		if err := store.OLTP.Reader.QueryRowContext(ctx,
			`SELECT prompt_revision_id FROM agent_version WHERE agent_id = ? ORDER BY version_no DESC LIMIT 1`, agentID,
		).Scan(&promptRevision); err != nil {
			t.Fatalf("read prompt revision: %v", err)
		}
		if !promptRevision.Valid || promptRevision.Int64 <= 0 {
			t.Fatalf("%s has no prompt revision bound", seed.Name)
		}
	}

	// The executor must resolve the seeded agent, prompt and tools.
	// 空库没有选定当前模型，因此模型仍为空：这是可诊断的失败，不是静默用错模型。
	branch := frozenTopicBranch(ctx, store, 1, TopicNonferrousJobCode)
	if branch.AgentID <= 0 || branch.ModelID != 0 || branch.Prompt == "" {
		t.Fatalf("frozen branch = %+v", branch)
	}
	if len(branch.Tools) == 0 {
		t.Fatalf("seeded agent has no tool grants")
	}
}

// TestSeedResearchAgentsBindsActiveModel 校验内置 Agent 会用系统当前生效模型，
// 使主题任务能在设置页选好模型后直接执行，而不是每次都因模型为空失败。
func TestSeedResearchAgentsBindsActiveModel(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	// storage.Open 已在空模型状态下种子过这 2 个 Agent，这里复现线上顺序：
	// 先在设置页选好模型，再重启补种。已有版本必须被补上当前生效模型。
	modelID := seedTestModel(t, ctx, store)
	if err := storage.SeedResearchAgents(ctx, store.OLTP); err != nil {
		t.Fatalf("seed agents: %v", err)
	}
	for _, seed := range storage.TopicAgentSeeds() {
		var agentID, versionModel int64
		if err := store.OLTP.Reader.QueryRowContext(ctx,
			`SELECT a.id, COALESCE(v.model_id, 0) FROM agent a JOIN agent_version v ON v.agent_id = a.id
			  WHERE a.name = ? ORDER BY v.version_no DESC LIMIT 1`, seed.Name).Scan(&agentID, &versionModel); err != nil {
			t.Fatalf("%s version: %v", seed.Name, err)
		}
		if agentID <= 0 || versionModel != modelID {
			t.Fatalf("%s model_id = %d, want %d", seed.Name, versionModel, modelID)
		}
		var snapshot string
		if err := store.OLTP.Reader.QueryRowContext(ctx,
			`SELECT COALESCE(model_snapshot, '') FROM agent_version WHERE agent_id = ?`, agentID).Scan(&snapshot); err != nil {
			t.Fatalf("%s snapshot: %v", seed.Name, err)
		}
		if snapshot == "" {
			t.Fatalf("%s has no model snapshot", seed.Name)
		}
	}
	if err := storage.SeedResearchAgents(ctx, store.OLTP); err != nil {
		t.Fatalf("second seed: %v", err)
	}
	branch := frozenTopicBranch(ctx, store, 1, TopicNonferrousJobCode)
	if branch.ModelID != modelID {
		t.Fatalf("frozen branch model_id = %d, want %d", branch.ModelID, modelID)
	}

	// operator 在设置页选过的模型不能被种子覆盖。
	otherID := seedTestModel(t, ctx, store)
	if _, err := store.OLTP.Writer.ExecContext(ctx,
		`UPDATE agent_version SET model_id = ? WHERE agent_id = ?`, otherID, branch.AgentID); err != nil {
		t.Fatalf("operator edit: %v", err)
	}
	if err := storage.SeedResearchAgents(ctx, store.OLTP); err != nil {
		t.Fatalf("third seed: %v", err)
	}
	var kept int64
	if err := store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT COALESCE(model_id, 0) FROM agent_version WHERE agent_id = ?`, branch.AgentID).Scan(&kept); err != nil {
		t.Fatalf("read kept model: %v", err)
	}
	if kept != otherID {
		t.Fatalf("seed overwrote operator model: %d, want %d", kept, otherID)
	}
}

// seedTestModel 写入一个可用的厂商、模型并把它设为当前生效模型，返回模型 id。
func seedTestModel(t *testing.T, ctx context.Context, store *storage.Store) int64 {
	t.Helper()
	var providerID int64
	if err := store.OLTP.Writer.QueryRowContext(ctx,
		`INSERT INTO llm_provider (provider_key, name, api_protocol, api_key, enabled, created_at, updated_at)
		 VALUES (?, ?, 'openai-responses', 'test-placeholder', 1, datetime('now'), datetime('now')) RETURNING id`,
		fmt.Sprintf("test-provider-%d", time.Now().UnixNano()), "测试厂商").Scan(&providerID); err != nil {
		t.Fatalf("insert provider: %v", err)
	}
	var modelID int64
	if err := store.OLTP.Writer.QueryRowContext(ctx,
		`INSERT INTO llm_model (provider_id, model_key, name, enabled, context_window, max_tokens, created_at, updated_at)
		 VALUES (?, ?, '测试模型', 1, 128000, 8192, datetime('now'), datetime('now')) RETURNING id`,
		providerID, fmt.Sprintf("test-model-%d", time.Now().UnixNano())).Scan(&modelID); err != nil {
		t.Fatalf("insert model: %v", err)
	}
	// 空库没有 singleton 行：线上是设置页写入的，这里补齐后与线上同形。
	if _, err := store.OLTP.Writer.ExecContext(ctx,
		`INSERT INTO llm_setting (singleton, active_model_id, updated_at) VALUES (1, ?, datetime('now'))
		 ON CONFLICT(singleton) DO UPDATE SET active_model_id = excluded.active_model_id`, modelID); err != nil {
		t.Fatalf("set active model: %v", err)
	}
	return modelID
}

// TestLoadTopicBranchesForJobCodes 校验周期周度任务的周期分支与全可交易标的。
func TestLoadTopicBranchesForJobCodes(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	branches, err := loadTopicBranches(ctx, store, CyclicalWeeklyJobCode)
	if err != nil {
		t.Fatalf("load cyclical branches: %v", err)
	}
	wantBranches := []string{"copper", "aluminum", "gold", "lithium", "coal", "steel", "chemicals", "potash", "livestock", "pv", "wind", "shipping"}
	if len(branches) != len(wantBranches) {
		t.Fatalf("cyclical branches = %d, want %d", len(branches), len(wantBranches))
	}
	seen := map[string]bool{}
	for _, branch := range branches {
		if branch.TopicCode == "" || branch.FocusPrompt == "" || len(branch.Symbols) == 0 {
			t.Fatalf("branch is incomplete: %+v", branch)
		}
		for _, s := range branch.Symbols {
			if !s.Tradable {
				t.Fatalf("expected all seeded cyclical symbols to be tradable: %s/%s", branch.TopicCode, s.Code)
			}
		}
		seen[branch.BranchID] = true
	}
	for _, want := range wantBranches {
		if !seen[want] {
			t.Fatalf("branch %s missing: %v", want, seen)
		}
	}
	if seen["electronics"] {
		t.Fatal("electronics should be retired from cyclical branches")
	}
}

// TestTopicDayReadyRequiresBars 校验目标日没有收盘日线时显式失败。
func TestTopicDayReadyRequiresBars(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	if err := topicDayReady(ctx, store, "2026-12-10"); err == nil {
		t.Fatal("topicDayReady passed without any daily bar")
	}
	if _, err := store.OLAP.DB.ExecContext(ctx, `
		INSERT INTO market_instrument(id,code,name,kind) VALUES (1,'601899.SH','紫金矿业','stock')
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OLAP.DB.ExecContext(ctx, `
		INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,close,adjustment,fetched_at)
		VALUES (1,'day','2026-12-10','2026-12-10 07:00:00+00',18.5,'none','2026-12-10 08:00:00+00')
	`); err != nil {
		t.Fatal(err)
	}
	if err := topicDayReady(ctx, store, "2026-12-10"); err != nil {
		t.Fatalf("topicDayReady: %v", err)
	}
}

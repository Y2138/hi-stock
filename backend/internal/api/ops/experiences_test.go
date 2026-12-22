package ops

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// insertProposal seeds one experience_proposal row.
func insertProposal(t *testing.T, api *testAPI, fields map[string]any) int64 {
	t.Helper()
	get := func(key, fallback string) string {
		if raw, ok := fields[key].(string); ok && raw != "" {
			return raw
		}
		return fallback
	}
	var targetMemory any
	if raw, ok := fields["target_memory_id"].(int64); ok && raw > 0 {
		targetMemory = raw
	}
	verdict := get("verdict", "")
	evidence := get("evidence_json", "[]")
	var id int64
	if err := api.store.OLTP.Writer.QueryRowContext(context.Background(),
		`INSERT INTO experience_proposal
		   (run_id, source_type, source_label, target_date, action, target_memory_id, domain,
		    title, summary, content, invalidation, tags_json, rationale, evidence_json,
		    verdict, status, decision_note, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', '', ?)
		 RETURNING id`,
		fields["run_id"], get("source_type", "distill"), get("source_label", "自研"),
		get("target_date", "2026-12-09"), get("action", "create"), targetMemory, get("domain", "market"),
		get("title", "新经验"), get("summary", "摘要"), get("content", "正文内容"),
		get("invalidation", "失效条件"), get("tags_json", "[]"), get("rationale", "归因"),
		evidence, verdict, nowISO(),
	).Scan(&id); err != nil {
		t.Fatalf("insert proposal: %v", err)
	}
	return id
}

func memoryRow(t *testing.T, api *testAPI, id int64) (title, summary, content, invalidation, status, appliesTo string, version int64, lastVerified string) {
	t.Helper()
	var sTitle, sSummary, sContent, sInvalidation, sStatus, sApplies sql.NullString
	var sVersion sql.NullInt64
	var sVerified sql.NullString
	if err := api.store.OLTP.Reader.QueryRowContext(context.Background(),
		`SELECT title, summary, content, invalidation, status, applies_to, COALESCE(memory_version,1), COALESCE(last_verified_at,'')
		   FROM agent_memory_artifact WHERE id = ?`, id,
	).Scan(&sTitle, &sSummary, &sContent, &sInvalidation, &sStatus, &sApplies, &sVersion, &sVerified); err != nil {
		t.Fatalf("read memory %d: %v", id, err)
	}
	resolve := func(value sql.NullString) string {
		if !value.Valid {
			return ""
		}
		resolved, err := api.store.Blobs.Resolve(value.String)
		if err != nil {
			t.Fatalf("resolve blob: %v", err)
		}
		return resolved
	}
	return resolve(sTitle), resolve(sSummary), resolve(sContent), resolve(sInvalidation),
		resolve(sStatus), resolve(sApplies), sVersion.Int64, sVerified.String
}

func TestExperiencesListAndLegacyCompatibility(t *testing.T) {
	api := newTestAPI(t, Hooks{})
	now := nowISO()
	marketID := insertMemory(t, api, "大盘广度先验", "广度修复需要成交确认。", "active", "market", "recap:1:2", now)
	insertMemory(t, api, "个股量价突破", "放量突破前高回踩不破。", "active", "pool", "recap:3:4", now)
	insertProposal(t, api, map[string]any{"title": "待审提案"})

	status, raw := requestJSON(t, api.mux, http.MethodGet, "/api/ops/experiences?limit=10", nil)
	requireStatus(t, status, http.StatusOK, raw)
	body := asMap(t, raw)
	items := asSlice(t, body["items"])
	if len(items) != 2 {
		t.Fatalf("experience list = %v", body)
	}
	if body["pending_proposals"].(float64) != 1 {
		t.Fatalf("pending_proposals = %v", body["pending_proposals"])
	}
	counts := asMap(t, body["domain_counts"])
	if counts["market_sector"].(float64) != 1 || counts["stock"].(float64) != 1 {
		t.Fatalf("domain_counts = %v", counts)
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/ops/experiences?domain=stock", nil)
	requireStatus(t, status, http.StatusOK, raw)
	scoped := asSlice(t, asMap(t, raw)["items"])
	if len(scoped) != 1 || asMap(t, scoped[0])["title"] != "个股量价突破" {
		t.Fatalf("domain filter = %v", scoped)
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/ops/experiences?status=active&q=广度", nil)
	requireStatus(t, status, http.StatusOK, raw)
	if len(asSlice(t, asMap(t, raw)["items"])) != 1 {
		t.Fatalf("keyword filter = %v", raw)
	}

	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/ops/experiences?domain=nope", nil)
	requireStatus(t, status, http.StatusBadRequest, raw)

	// Legacy routes stay byte-compatible.
	status, raw = requestJSON(t, api.mux, http.MethodGet, fmt.Sprintf("/api/memory/%d", marketID), nil)
	requireStatus(t, status, http.StatusOK, raw)
	status, raw = requestJSON(t, api.mux, http.MethodGet, fmt.Sprintf("/api/ops/memory/%d", marketID), nil)
	requireStatus(t, status, http.StatusOK, raw)
	if asMap(t, raw)["title"] != "大盘广度先验" {
		t.Fatalf("legacy detail = %v", raw)
	}
	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/memory?status=active&limit=20", nil)
	requireStatus(t, status, http.StatusOK, raw)
	if len(asSlice(t, raw)) != 2 {
		t.Fatalf("legacy list = %v", raw)
	}
}

func TestExperienceSourceForLegacyAndNewApprovals(t *testing.T) {
	api := newTestAPI(t, Hooks{})
	// 不把已有证据文字当成 JSON 抹掉，合并不覆盖原内容。
	large := insertMemory(t, api, "长证据", "原正文", "active", "market", "recap:7:1", nowISO())
	execSQL(t, api.store, `UPDATE agent_memory_artifact SET evidence = ? WHERE id = ?`, strings.Repeat("原始依据", 2000), large)
	for _, action := range []string{"merge", "conflict"} {
		id := insertProposal(t, api, map[string]any{"action": action, "target_memory_id": large, "source_label": "博主-长证据"})
		payload := map[string]any{}
		if action == "conflict" {
			payload["resolution"] = "replace"
		}
		status, raw := requestJSON(t, api.mux, http.MethodPost, fmt.Sprintf("/api/ops/experiences/proposals/%d/approve", id), payload)
		requireStatus(t, status, http.StatusOK, raw)
	}
	status, raw := requestJSON(t, api.mux, http.MethodGet, "/api/ops/memory/"+idString(large), nil)
	requireStatus(t, status, http.StatusOK, raw)
	body := asMap(t, raw)
	if body["source_label"] != "博主-长证据" || body["review_ref"] != "recap:7:1" || !strings.Contains(fmt.Sprint(body["evidence"]), "原始依据") {
		t.Fatalf("large evidence/source = %v", body)
	}
	now := nowISO()
	// 存量新建提案，以及没有审核来源的行，不借用待审/驳回提案的来源。
	recapID := insertMemory(t, api, "盘后复盘经验", "实际复盘正文", "active", "market", "recap:24:7", now)
	execSQL(t, api.store, `UPDATE agent_memory_artifact SET source_run_type='recap', source_run_id=24 WHERE id=?`, recapID)
	insertProposal(t, api, map[string]any{"run_id": int64(24), "source_type": "recap", "source_label": "盘后复盘", "title": "待审"})
	execSQL(t, api.store, `UPDATE experience_proposal SET status='approved', applied_memory_id=?`, recapID)
	insertProposal(t, api, map[string]any{"run_id": int64(25), "source_label": "仅驳回"})
	execSQL(t, api.store, `UPDATE experience_proposal SET status='rejected', applied_memory_id=?`, recapID)
	unverifiedID := insertMemory(t, api, "老经验", "无审核链路", "active", "market", "", now)
	originID := insertMemory(t, api, "用户填写", "自己总结", "active", "market", "", now)
	execSQL(t, api.store, `UPDATE agent_memory_artifact SET source_run_type='manual', source_run_id=99 WHERE id=?`, originID)
	requireRecap := func(body map[string]any) {
		t.Helper()
		if body["source_type"] != "recap" || body["source_label"] != "盘后复盘" || body["source_run_id"] == nil {
			t.Fatalf("recap source = %v", body)
		}
	}
	first := insertProposal(t, api, map[string]any{"run_id": int64(25), "source_label": "仅驳回"})
	execSQL(t, api.store, `UPDATE experience_proposal SET status='rejected', decided_at='2099-01-01T00:00:00Z', applied_memory_id=? WHERE id=?`, recapID, first)
	seeded := insertProposal(t, api, map[string]any{"run_id": int64(24), "source_type": "recap", "source_label": "盘后复盘", "title": "待审"})
	execSQL(t, api.store, `UPDATE experience_proposal SET status='approved', applied_memory_id=?, decided_at=? WHERE id=?`, recapID, now, seeded)
	read := func(id interface{}) map[string]any {
		t.Helper()
		status, raw := requestJSON(t, api.mux, http.MethodGet, fmt.Sprintf("/api/ops/memory/%v", id), nil)
		requireStatus(t, status, http.StatusOK, raw)
		return asMap(t, raw)
	}
	recap := read(recapID)
	requireRecap(recap)
	for _, id := range []int64{recapID, originID} {
		for _, path := range []string{"/api/ops/memory/", "/api/memory/"} {
			status, raw := requestJSON(t, api.mux, http.MethodGet, fmt.Sprintf("%s%d", path, id), nil)
			requireStatus(t, status, http.StatusOK, raw)
			body := asMap(t, raw)
			if body["source_type"] == "" || body["source_label"] == "" {
				t.Fatalf("source at %s = %v", path, body)
			}
		}
	}
	if body := read(originID); body["source_type"] != "manual" || body["source_label"] != "用户填写" {
		t.Fatalf("manual source = %v", body)
	}
	if body := read(unverifiedID); body["source_type"] != "" || body["source_label"] != "" {
		t.Fatalf("rejected source leaked = %v", body)
	}
	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/memory?status=active", nil)
	requireStatus(t, status, http.StatusOK, raw)
	items := asSlice(t, raw)
	if len(items) != 4 {
		t.Fatalf("legacy list count = %d", len(items))
	}
	for _, item := range items {
		entry := asMap(t, item)
		if entry["id"] == idString(originID) && entry["source_label"] != "用户填写" {
			t.Fatalf("legacy origin = %v", entry["source_label"])
		}
	}

	// 新采纳落来源；合并沿用经验 id，必须保留本次审核来源。
	userProposal := insertProposal(t, api, map[string]any{"run_id": int64(41), "source_label": "用户-小魔女"})
	status, raw = requestJSON(t, api.mux, http.MethodPost, fmt.Sprintf("/api/ops/experiences/proposals/%d/approve", userProposal), map[string]any{})
	requireStatus(t, status, http.StatusOK, raw)
	appliedId := asMap(t, raw)["applied_memory_id"]
	if body := read(appliedId); body["source_label"] != "用户-小魔女" || body["source_run_id"] != "41" {
		t.Fatalf("new approval source = %v", body)
	}
	mergeProposal := insertProposal(t, api, map[string]any{
		"run_id": int64(42), "source_type": "recap", "source_label": "盘后复盘", "action": "merge", "target_memory_id": recapID,
	})
	status, raw = requestJSON(t, api.mux, http.MethodPost, fmt.Sprintf("/api/ops/experiences/proposals/%d/approve", mergeProposal), map[string]any{})
	requireStatus(t, status, http.StatusOK, raw)
	body = read(recapID)
	requireRecap(body)
	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/ops/experiences?status=active", nil)
	requireStatus(t, status, http.StatusOK, raw)
	for _, item := range asSlice(t, asMap(t, raw)["items"]) {
		entry := asMap(t, item)
		if entry["id"] == idString(recapID) && entry["source_run_id"] == "42" {
			requireRecap(entry)
		}
	}
}

func TestExperienceDistillRequiresViewpointAndRegisteredJob(t *testing.T) {
	api := newTestAPI(t, Hooks{})
	status, raw := requestJSON(t, api.mux, http.MethodPost, "/api/ops/experiences/distill", map[string]any{
		"source_label": "博主-A",
	})
	requireStatus(t, status, http.StatusBadRequest, raw)

	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/ops/experiences/distill", map[string]any{
		"viewpoint": "今天早盘高开回落，午后震荡修复", "domain": "bogus",
	})
	requireStatus(t, status, http.StatusBadRequest, raw)

	// The distill task definition is owned by module B: until it is registered
	// the endpoint must fail with a clear message instead of a 500.
	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/ops/experiences/distill", map[string]any{
		"viewpoint": "今天早盘高开回落，午后震荡修复", "source_label": "自研", "domain": "market_sector",
		"symbols": []string{"600519.SH"},
	})
	requireStatus(t, status, http.StatusConflict, raw)
	if errorCode(t, raw) != "JOB_NOT_REGISTERED" {
		t.Fatalf("distill error = %v", raw)
	}
}

func TestExperienceDistillTriggersRegisteredJob(t *testing.T) {
	var captured map[string]any
	api := newTestAPI(t, Hooks{
		HasHandler: func(code string) bool { return code == experienceDistillJobCode },
		TriggerJob: func(_ context.Context, code string, input map[string]any) (any, error) {
			if code != experienceDistillJobCode {
				t.Fatalf("triggered %q", code)
			}
			captured = input
			return map[string]any{"run_id": int64(42), "status": "running"}, nil
		},
	})
	execSQL(t, api.store, `INSERT INTO job_definition (id, code, name, job_type, enabled, created_at, updated_at)
		VALUES (9001, ?, '经验提炼', 'analysis', 1, ?, ?)`, experienceDistillJobCode, nowISO(), nowISO())

	status, raw := requestJSON(t, api.mux, http.MethodPost, "/api/ops/experiences/distill", map[string]any{
		"viewpoint":    "早盘高开回落，午后震荡修复",
		"source_label": "博主-某",
		"domain":       "market_sector",
		"symbols":      []string{"600519.sh"},
		"target_date":  "2026-12-09",
	})
	requireStatus(t, status, http.StatusAccepted, raw)
	body := asMap(t, raw)
	if body["run_id"] != "42" || body["job_code"] != experienceDistillJobCode || body["status"] != "running" {
		t.Fatalf("distill response = %v", body)
	}
	if captured["target_date"] != "2026-12-09" || captured["domain"] != "market_sector" || captured["source_label"] != "博主-某" {
		t.Fatalf("distill input = %v", captured)
	}
	if symbols, _ := captured["symbols"].([]string); len(symbols) != 1 || symbols[0] != "600519.SH" {
		t.Fatalf("distill symbols = %v", captured["symbols"])
	}
	viewpoint, _ := captured["viewpoint"].(string)
	resolved, err := api.store.Blobs.Resolve(viewpoint)
	if err != nil || resolved != "早盘高开回落，午后震荡修复" {
		t.Fatalf("distill viewpoint = %q err=%v", viewpoint, err)
	}
}

func TestExperienceProposalsListAndApproveCreate(t *testing.T) {
	api := newTestAPI(t, Hooks{})
	id := insertProposal(t, api, map[string]any{
		"run_id": int64(7), "title": "缩量反弹不加仓", "content": "缩量反弹不做趋势跟随。",
		"invalidation": "成交额放大到 1.2 万亿以上", "tags_json": `["量能"]`,
	})
	status, raw := requestJSON(t, api.mux, http.MethodGet, "/api/ops/experiences/proposals", nil)
	requireStatus(t, status, http.StatusOK, raw)
	items := asSlice(t, raw)
	if len(items) != 1 || asMap(t, items[0])["title"] != "缩量反弹不加仓" {
		t.Fatalf("proposal list = %v", raw)
	}

	status, raw = requestJSON(t, api.mux, http.MethodPost,
		fmt.Sprintf("/api/ops/experiences/proposals/%d/approve", id),
		map[string]any{"title": "缩量反弹不加仓（微调）", "decision_note": "同意"})
	requireStatus(t, status, http.StatusOK, raw)
	decided := asMap(t, raw)
	if decided["status"] != "approved" || decided["decision_note"] != "同意" {
		t.Fatalf("approve response = %v", decided)
	}
	applied := int64(decided["applied_memory_id"].(float64))
	title, _, content, invalidation, memStatus, applies, version, verified := memoryRow(t, api, applied)
	if title != "缩量反弹不加仓（微调）" || content != "缩量反弹不做趋势跟随。" {
		t.Fatalf("applied memory = %q / %q", title, content)
	}
	if invalidation != "成交额放大到 1.2 万亿以上" || memStatus != "active" || version != 1 || verified == "" {
		t.Fatalf("applied memory status = %q v%d %q", memStatus, version, verified)
	}
	if applies != `{"kind":"market"}` {
		t.Fatalf("applies_to = %q", applies)
	}
	// Re-approving the same proposal must be refused.
	status, raw = requestJSON(t, api.mux, http.MethodPost,
		fmt.Sprintf("/api/ops/experiences/proposals/%d/approve", id), map[string]any{})
	requireStatus(t, status, http.StatusConflict, raw)
}

func TestExperienceProposalApproveMerge(t *testing.T) {
	api := newTestAPI(t, Hooks{})
	target := insertMemory(t, api, "广度修复", "原正文", "active", "market", "recap:1:2", "2026-12-01T00:00:00Z")
	proposalID := insertProposal(t, api, map[string]any{
		"action": "merge", "target_memory_id": target, "title": "广度修复（合并）",
		"summary": "合并摘要", "content": "合并正文", "invalidation": "合并失效条件",
	})
	status, raw := requestJSON(t, api.mux, http.MethodGet, "/api/ops/experiences/proposals", nil)
	requireStatus(t, status, http.StatusOK, raw)
	targetMemory, ok := asMap(t, asSlice(t, raw)[0])["target_memory"].(map[string]any)
	if !ok || targetMemory["content"] != "原正文" || targetMemory["domain"] != "market_sector" {
		t.Fatalf("target_memory snapshot = %v", raw)
	}

	status, raw = requestJSON(t, api.mux, http.MethodPost,
		fmt.Sprintf("/api/ops/experiences/proposals/%d/approve", proposalID), map[string]any{})
	requireStatus(t, status, http.StatusOK, raw)
	title, summary, content, _, memStatus, _, version, _ := memoryRow(t, api, target)
	if title != "广度修复（合并）" || summary != "合并摘要" || content != "合并正文" {
		t.Fatalf("merged memory = %q / %q / %q", title, summary, content)
	}
	if memStatus != "active" || version != 2 {
		t.Fatalf("merged version = %d status = %q", version, memStatus)
	}
}

func TestExperienceProposalApproveConflictResolutions(t *testing.T) {
	cases := []struct {
		name       string
		resolution string
		verify     func(t *testing.T, api *testAPI, target, applied int64)
	}{
		{"replace", "replace", func(t *testing.T, api *testAPI, target, applied int64) {
			title, _, content, _, status, _, version, _ := memoryRow(t, api, target)
			if title != "冲突新经验" || content != "冲突正文" || status != "active" || version != 2 {
				t.Fatalf("replace target = %q %q %q v%d", title, content, status, version)
			}
			if applied != target {
				t.Fatalf("replace applied id = %d, want target %d", applied, target)
			}
		}},
		{"mark_review", "mark_review", func(t *testing.T, api *testAPI, target, _ int64) {
			title, _, content, _, status, _, version, _ := memoryRow(t, api, target)
			if title != "原经验" || content != "原正文" || status != "review_required" || version != 1 {
				t.Fatalf("mark_review target = %q %q %q v%d", title, content, status, version)
			}
		}},
		{"keep_both", "", func(t *testing.T, api *testAPI, target, applied int64) {
			title, _, content, _, status, _, _, _ := memoryRow(t, api, target)
			if title != "原经验" || content != "原正文" || status != "active" {
				t.Fatalf("keep_both original changed = %q %q %q", title, content, status)
			}
			newTitle, _, newContent, _, newStatus, _, _, _ := memoryRow(t, api, applied)
			if applied == target || newTitle != "冲突新经验" || newContent != "冲突正文" || newStatus != "active" {
				t.Fatalf("keep_both new experience = %d %q %q %q", applied, newTitle, newContent, newStatus)
			}
			var conflictJSON string
			if err := api.store.OLTP.Reader.QueryRowContext(context.Background(),
				`SELECT COALESCE(refutation_conflict,'') FROM agent_memory_artifact WHERE id = ?`, target,
			).Scan(&conflictJSON); err != nil || !strings.Contains(conflictJSON, "conflict_with") {
				t.Fatalf("keep_both conflict record = %q err=%v", conflictJSON, err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newTestAPI(t, Hooks{})
			target := insertMemory(t, api, "原经验", "原正文", "active", "market", "recap:1:2", "2026-12-01T00:00:00Z")
			proposalID := insertProposal(t, api, map[string]any{
				"action": "conflict", "target_memory_id": target, "title": "冲突新经验",
				"content": "冲突正文", "invalidation": "新失效条件",
			})
			payload := map[string]any{}
			if tc.resolution != "" {
				payload["resolution"] = tc.resolution
			}
			status, raw := requestJSON(t, api.mux, http.MethodPost,
				fmt.Sprintf("/api/ops/experiences/proposals/%d/approve", proposalID), payload)
			requireStatus(t, status, http.StatusOK, raw)
			applied := int64(asMap(t, raw)["applied_memory_id"].(float64))
			tc.verify(t, api, target, applied)
		})
	}
}

func TestExperienceProposalApproveVerify(t *testing.T) {
	api := newTestAPI(t, Hooks{})
	target := insertMemory(t, api, "待验证经验", "正文", "active", "market", "recap:1:2", "2026-12-01T00:00:00Z")
	confirmed := insertProposal(t, api, map[string]any{
		"action": "verify", "target_memory_id": target, "verdict": "confirmed",
	})
	status, raw := requestJSON(t, api.mux, http.MethodPost,
		fmt.Sprintf("/api/ops/experiences/proposals/%d/approve", confirmed), map[string]any{})
	requireStatus(t, status, http.StatusOK, raw)
	_, _, _, _, memStatus, _, _, verified := memoryRow(t, api, target)
	if memStatus != "active" || verified == "2026-12-01T00:00:00Z" || verified == "" {
		t.Fatalf("confirmed verify = %q %q", memStatus, verified)
	}

	refuted := insertProposal(t, api, map[string]any{
		"action": "verify", "target_memory_id": target, "verdict": "refuted",
		"rationale": "当日放量突破反例", "evidence_json": `[{"ref":"bar:600519.SH:2026-12-09"}]`,
	})
	status, raw = requestJSON(t, api.mux, http.MethodPost,
		fmt.Sprintf("/api/ops/experiences/proposals/%d/approve", refuted), map[string]any{})
	requireStatus(t, status, http.StatusOK, raw)
	_, _, _, _, memStatus, _, _, _ = memoryRow(t, api, target)
	if memStatus != "review_required" {
		t.Fatalf("refuted verify status = %q", memStatus)
	}
	var conflictJSON string
	if err := api.store.OLTP.Reader.QueryRowContext(context.Background(),
		`SELECT COALESCE(refutation_conflict,'') FROM agent_memory_artifact WHERE id = ?`, target,
	).Scan(&conflictJSON); err != nil || !strings.Contains(conflictJSON, "bar:600519.SH:2026-12-09") {
		t.Fatalf("refutation record = %q err=%v", conflictJSON, err)
	}
}

func TestExperienceProposalRejectAndNotFound(t *testing.T) {
	api := newTestAPI(t, Hooks{})
	id := insertProposal(t, api, map[string]any{"title": "驳回提案"})
	status, raw := requestJSON(t, api.mux, http.MethodPost,
		fmt.Sprintf("/api/ops/experiences/proposals/%d/reject", id),
		map[string]any{"decision_note": "与现有经验重复"})
	requireStatus(t, status, http.StatusOK, raw)
	if asMap(t, raw)["status"] != "rejected" || asMap(t, raw)["decision_note"] != "与现有经验重复" {
		t.Fatalf("reject response = %v", raw)
	}
	status, raw = requestJSON(t, api.mux, http.MethodPost,
		fmt.Sprintf("/api/ops/experiences/proposals/%d/approve", id), map[string]any{})
	requireStatus(t, status, http.StatusConflict, raw)

	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/ops/experiences/proposals/999/approve", map[string]any{})
	requireStatus(t, status, http.StatusNotFound, raw)
	status, raw = requestJSON(t, api.mux, http.MethodPost, "/api/ops/experiences/proposals/999/reject", map[string]any{})
	requireStatus(t, status, http.StatusNotFound, raw)
	status, raw = requestJSON(t, api.mux, http.MethodGet, "/api/ops/experiences/proposals?status=bogus", nil)
	requireStatus(t, status, http.StatusBadRequest, raw)

	// Rejecting also persists decided_at.
	var decidedAt string
	if err := api.store.OLTP.Reader.QueryRowContext(context.Background(),
		`SELECT COALESCE(decided_at,'') FROM experience_proposal WHERE id = ?`, id).Scan(&decidedAt); err != nil || decidedAt == "" {
		t.Fatalf("decided_at = %q err=%v", decidedAt, err)
	}
}

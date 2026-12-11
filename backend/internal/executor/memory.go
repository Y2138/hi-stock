package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"hi-stock/backend/internal/api/ops"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

// MemoryCleanup implements workbench_memory_cleanup. The scheduler owns artifact
// persistence; this handler only reads memory and never archives any entry.
func MemoryCleanup(store *storage.Store) scheduler.JobHandler {
	return memoryCleanup(store, time.Now)
}

func memoryCleanup(store *storage.Store, clock func() time.Time) scheduler.JobHandler {
	return func(ctx context.Context, _ int64, input map[string]any) (string, error) {
		date, _ := input["target_date"].(string)
		if _, err := time.Parse(time.DateOnly, date); err != nil {
			return "", errors.New("记忆清理目标日必须是有效 YYYY-MM-DD")
		}
		if store == nil || store.OLTP == nil || store.OLTP.Reader == nil {
			return "", errors.New("记忆清理未装配 SQLite")
		}
		now := clock().UTC().Truncate(time.Millisecond)
		policy, suggestions, reverify, err := ops.MemoryCleanupRecommendations(ctx, store, now)
		if err != nil {
			return "", fmt.Errorf("生成记忆清理建议: %w", err)
		}
		const note = "本任务只生成归档建议与复验提醒，归档需用户确认"
		envelope, err := json.MarshalIndent(map[string]any{
			"schema": "workbench.task_run.v1", "namespace": "workbench", "output_type": "task_run",
			"task_code": "workbench_memory_cleanup", "target_date": date,
			"policy": policy, "suggestions": suggestions, "reverify": reverify,
			"auto_archived": 0, "note": note, "status": "success", "gaps": []string{},
			"created_at": now.Format("2006-01-02T15:04:05.000Z"),
		}, "", "  ")
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("## 记忆清理建议\n\n%s。归档建议 %d 条，复验提醒 %d 条。\n\n```json\n%s\n```\n", note, len(suggestions), len(reverify), envelope), nil
	}
}

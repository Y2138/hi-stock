package scheduler

import (
	"context"
	"testing"

	"hi-stock/backend/internal/storage"
)

// topicBarrierFixture 建一个只含主题任务的调度器，用来验证 Barrier 汇合判断。
func topicBarrierFixture(t *testing.T) (*Scheduler, *storage.Store) {
	t.Helper()
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	s := New(store)
	t.Cleanup(s.Stop)
	s.Register(TopicDailyDigestJobCode, func(context.Context, int64, map[string]any) (string, error) {
		return "digest ok", nil
	})
	if _, err := store.OLTP.Exec(ctx, `
		INSERT INTO job_definition (id, code, name, cron, job_type, enabled)
		VALUES (1, 'topic_nonferrous', '有色金属主题研究', '0 20 * * 1-5', 'analysis', 1),
		       (2, 'topic_steel', '钢铁主题研究', '0 20 * * 1-5', 'analysis', 1),
		       (3, 'topic_pv', '光伏设备主题研究', '0 20 * * 1-5', 'analysis', 1),
		       (4, 'topic_livestock', '养殖主题研究', '0 20 * * 1-5', 'analysis', 1),
		       (5, 'topic_electronics', '消费电子主题研究', '0 20 * * 1-5', 'analysis', 1),
		       (6, 'topic_daily_digest', '主题研究每日汇总与邮件', '0 21 * * 1-5', 'analysis', 1)
	`); err != nil {
		t.Fatalf("insert job definitions: %v", err)
	}
	return s, store
}

// finishTopicRun 插入一条指定终态的 job_run。
func finishTopicRun(t *testing.T, store *storage.Store, jobID int64, day, status string) {
	t.Helper()
	if _, err := store.OLTP.Exec(context.Background(), `
		INSERT INTO job_run (job_id, target_date, trigger_kind, status, attempt_count, created_at, analysis_at)
		VALUES (?, ?, 'cron', ?, 1, '2026-12-10T12:00:00Z', '2026-12-10T12:00:00Z')
	`, jobID, day, status); err != nil {
		t.Fatalf("insert topic run: %v", err)
	}
}

func TestTopicBarrierWaitsForAllThemes(t *testing.T) {
	s, store := topicBarrierFixture(t)
	ctx := context.Background()
	day := "2026-12-10"

	// 4 of 5 themes finished: the barrier must not enqueue anything yet.
	for jobID := int64(1); jobID <= 4; jobID++ {
		finishTopicRun(t, store, jobID, day, "success")
	}
	result, err := s.TopicBarrier(ctx, day)
	if err != nil {
		t.Fatalf("barrier: %v", err)
	}
	if result.Triggered || len(result.Pending) != 1 || result.Pending[0] != "topic_electronics" {
		t.Fatalf("barrier should wait for topic_electronics: %+v", result)
	}
	if result.Reason != "THEMES_NOT_TERMINAL" {
		t.Fatalf("reason = %q", result.Reason)
	}

	// A failed theme run is still terminal: the digest must run and report the gap.
	finishTopicRun(t, store, 5, day, "failed")
	result, err = s.TopicBarrier(ctx, day)
	if err != nil {
		t.Fatalf("barrier: %v", err)
	}
	if !result.Triggered || result.DigestRunID <= 0 {
		t.Fatalf("barrier should trigger the digest: %+v", result)
	}
	if result.Reason != "TRIGGERED" {
		t.Fatalf("reason = %q", result.Reason)
	}
	var runs int
	if err := store.OLTP.Reader.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM job_run r JOIN job_definition d ON d.id = r.job_id
		 WHERE d.code = ? AND r.target_date = ?
	`, TopicDailyDigestJobCode, day).Scan(&runs); err != nil {
		t.Fatalf("count digest runs: %v", err)
	}
	if runs != 1 {
		t.Fatalf("digest runs = %d, want 1", runs)
	}

	// A second theme finishing later must not enqueue a duplicate digest.
	second, err := s.TopicBarrier(ctx, day)
	if err != nil {
		t.Fatalf("barrier twice: %v", err)
	}
	if second.Triggered {
		t.Fatalf("barrier triggered twice: %+v", second)
	}
}

func TestTopicBarrierSkipsWhenDigestSent(t *testing.T) {
	s, store := topicBarrierFixture(t)
	ctx := context.Background()
	day := "2026-12-10"
	for jobID := int64(1); jobID <= 5; jobID++ {
		finishTopicRun(t, store, jobID, day, "partial")
	}
	if _, err := store.OLTP.Exec(ctx, `
		INSERT INTO research_daily_digest (trade_date, title, summary_md, mail_status, created_at, updated_at)
		VALUES (?, '汇总', '正文', 'sent', '2026-12-10T13:00:00Z', '2026-12-10T13:00:00Z')
	`, day); err != nil {
		t.Fatalf("insert digest: %v", err)
	}
	result, err := s.TopicBarrier(ctx, day)
	if err != nil {
		t.Fatalf("barrier: %v", err)
	}
	if result.Triggered {
		t.Fatalf("barrier must skip a sent digest: %+v", result)
	}
	if result.Reason != "DIGEST_ALREADY_TERMINAL" {
		t.Fatalf("reason = %q", result.Reason)
	}
	sent, err := s.SkipTopicDigestIfSent(ctx, day)
	if err != nil || !sent {
		t.Fatalf("skip if sent = %v %v", sent, err)
	}
}

func TestTopicBarrierIgnoresDisabledThemes(t *testing.T) {
	s, store := topicBarrierFixture(t)
	ctx := context.Background()
	// A distinct day keeps the process-wide dedup marker from an earlier case out.
	day := "2026-12-11"
	if _, err := store.OLTP.Exec(ctx, `UPDATE job_definition SET enabled = 0 WHERE code = 'topic_pv'`); err != nil {
		t.Fatalf("disable topic: %v", err)
	}
	for _, jobID := range []int64{1, 2, 4, 5} {
		finishTopicRun(t, store, jobID, day, "success")
	}
	result, err := s.TopicBarrier(ctx, day)
	if err != nil {
		t.Fatalf("barrier: %v", err)
	}
	if !result.Triggered {
		t.Fatalf("a disabled theme must not block the barrier: %+v", result)
	}
}

func TestParseRecipients(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{`["a@x.com"," b@x.com "]`, 2},
		{`{a@x.com,b@x.com}`, 2},
		{``, 0},
		{`[]`, 0},
	} {
		if got := len(parseRecipients(tc.raw)); got != tc.want {
			t.Fatalf("parseRecipients(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

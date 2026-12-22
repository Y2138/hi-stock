package executor

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/storage"
)

func TestOvernightFlashes(t *testing.T) {
	now := time.Date(2024, 1, 1, 8, 45, 0, 0, marketTZ)
	items, missing := overnightFlashes(t.Context(), now, func(_ context.Context, endpoint string) ([]datasource.NewsItem, error) {
		u, err := url.Parse(endpoint)
		if err != nil {
			t.Fatal(err)
		}
		end := u.Query().Get("max_time")
		switch end {
		case "2024-01-01 08:45:00":
			return []datasource.NewsItem{{ExternalID: "future", PublishedAt: "2024-01-01 08:46:00"}, {ExternalID: "early", PublishedAt: "2023-12-31 14:59:59"}, {ExternalID: "a", PublishedAt: end, Content: "盘前"}}, nil
		case "2023-12-31 23:45:00":
			return []datasource.NewsItem{{ExternalID: "a", PublishedAt: end}, {ExternalID: "b", PublishedAt: end, Content: "一般"}, {ExternalID: "c", PublishedAt: end, Content: "一般"}, {ExternalID: "d", PublishedAt: end, Content: "一般"}, {ExternalID: "e", PublishedAt: end, Importance: 1, Content: "隔夜"}}, nil
		case "2023-12-31 15:45:00":
			return []datasource.NewsItem{{ExternalID: "f", PublishedAt: "2023-12-31T15:00:00+08:00", Title: "收盘"}}, nil
		}
		return nil, nil
	})
	if missing != 15 || len(items) != 5 || items[0].Title != "盘前" || items[1].Title != "隔夜" || items[4].Text != "收盘" {
		t.Fatalf("unexpected samples %+v, missing %d", items, missing)
	}
}

func TestMarketNewsKeepOnlyValidatedPicks(t *testing.T) {
	now := time.Now().UTC()
	f := marketNewsFacts{AsOf: now, CoverageVersion: 1, CheckedCodes: []string{"000001.SZ"}, Items: []marketNewsSource{
		{Ref: "jin10:ok", Title: "已核", Text: "公开正文", Published: now.Add(-time.Hour)},
		{Ref: "web:no-time", BodyVerified: true},
		{Ref: "web:no-body", Published: now.Add(-time.Hour)},
	}}
	const header = `{"checked_codes":["000001.SZ"],"market_bias":"positive","summary":"不可靠判断","items":[`
	const pick = `{"ref":"jin10:ok","category":"macro","impact_level":"medium","direction":"neutral","impact_note":"观察"}`
	raw := header + pick + `,` + pick + `,` + strings.Replace(pick, "jin10:ok", "fake", 1) + `,` + strings.Replace(pick, "jin10:ok", "web:no-time", 1) + `,` + strings.NewReplacer("jin10:ok", "web:no-body", "medium", "high").Replace(pick) + `,{"ref":1}]}`
	v, err := decodeMarketNews([]byte(raw), f)
	if err != nil || len(v.Items) != 1 || v.Items[0].Ref != "jin10:ok" || v.MarketBias != "unknown" || strings.Contains(v.Summary, "不可靠") || len(v.Gaps) != 5 {
		t.Fatalf("filtered submission %+v, %v", v, err)
	}
	for i, reason := range []string{"重复", "冻结来源", "发布时间", "正文", "格式错误"} {
		if !strings.Contains(v.Gaps[i], reason) {
			t.Fatalf("missing %s in %v", reason, v.Gaps)
		}
	}
	if _, err := decodeMarketNews([]byte(header+strings.Replace(pick, "jin10:ok", "fake", 1)+`]}`), f); err == nil || !strings.Contains(err.Error(), "第1条") {
		t.Fatalf("expected actionable rejection, got %v", err)
	}
	if _, err := decodeMarketNews([]byte(strings.Replace(raw, "000001.SZ", "000002.SZ", 1)), f); err == nil || !strings.Contains(err.Error(), "checked_codes") {
		t.Fatalf("coverage accepted: %v", err)
	}
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.OLTP.Exec(ctx, `INSERT INTO job_run(id,status,attempt_count,formal,side_effect_policy) VALUES (1,'running',1,1,'full')`); err != nil {
		t.Fatal(err)
	}
	r := marketRun{id: 1, date: now.In(marketTZ).Format(time.DateOnly), attempt: 1}
	if _, err := publishMarketNews(ctx, s, r, f, v); err != nil {
		t.Fatal(err)
	}
	var gaps, status string
	if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT gaps,status FROM market_news_snapshot WHERE run_id=1`).Scan(&gaps, &status); err != nil || status != "partial" || !strings.Contains(gaps, "第2条") {
		t.Fatalf("snapshot %s %s %v", status, gaps, err)
	}
	check := func(cut time.Time, want int) {
		t.Helper()
		messages, err := marketReadMessages(ctx, s, cut.In(marketTZ).Format(time.DateOnly), cut, false)
		if err != nil || len(messages) != want || want > 0 && messages[0].Title != "已核" {
			t.Fatalf("messages %v %v", messages, err)
		}
	}
	cut := now.Add(9 * time.Hour)
	check(cut, 1)
	check(f.Items[0].Published.Add(36*time.Hour), 0)
	for _, sql := range []string{
		`UPDATE job_run SET formal=0`,
		`UPDATE job_run SET formal=1,side_effect_policy='none'`,
		`UPDATE job_run SET side_effect_policy='full',evidence_replay_only=1`,
		`UPDATE job_run SET evidence_replay_only=0; UPDATE market_news_item SET expires_at='2000-01-01T00:00:00Z'`,
	} {
		if _, err := s.OLTP.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
		check(cut, 0)
	}
}

func TestMarketNewsPreopenWindow(t *testing.T) {
	ctx := t.Context()
	s, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.OLTP.Exec(ctx, `INSERT INTO market_news_snapshot(id,target_date,captured_at,status) VALUES(1,'2026-12-16','2026-12-16T09:20:00+08:00','success');
	INSERT INTO market_news_item(snapshot_id,title,source_url,source_level,published_at,fetched_at,impact_level) VALUES
	(1,'盘前','https://example.org/a','professional','2026-12-16T09:10:00+08:00','2026-12-16T09:16:00+08:00','low'),
	(1,'晚到','https://example.org/b','professional','2026-12-16T09:11:00+08:00','2026-12-16T09:30:00.000000001+08:00','medium')`)
	if err != nil {
		t.Fatal(err)
	}
	cut := time.Date(2026, 12, 16, 14, 0, 0, 0, marketTZ)
	messages, err := marketReadMessages(ctx, s, "2026-12-16", cut, true)
	if err != nil || len(messages) != 1 || messages[0].Title != "盘前" {
		t.Fatalf("preopen messages %v %v", messages, err)
	}
}

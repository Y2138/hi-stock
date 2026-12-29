package executor

import (
	"encoding/json"
	"testing"
	"time"

	"hi-stock/backend/internal/llm"
)

func TestDistillWeeklyBarsAndNewsTools(t *testing.T) {
	store := maintenanceTestStore(t)
	ctx := t.Context()
	if _, err := store.OLAP.DB.ExecContext(ctx, `INSERT INTO market_instrument(id, code, name, kind) VALUES (1, '000001.SH', '上证指数', 'index')`); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC) // Monday
	for w := 0; w < 6; w++ {
		for d := 0; d < 5; d++ {
			day := base.AddDate(0, 0, w*7+d)
			closePx := 3000.0 + float64(w*20+d*2)
			fetched := day.Add(16 * time.Hour)
			if _, err := store.OLAP.DB.ExecContext(ctx,
				`INSERT INTO market_bar(instrument_id, freq, adjustment, bar_date, bar_time, open, high, low, close, volume, turnover, channel, fetched_at)
				 VALUES (1, 'day', 'none', ?, ?, ?, ?, ?, ?, 1000, 50000, 'hithink', ?)`,
				day, day, closePx-1, closePx+3, closePx-2, closePx, fetched,
			); err != nil {
				t.Fatal(err)
			}
		}
	}
	run := distillRun{id: 1, day: "2026-11-15", cutoff: time.Date(2026, 11, 15, 23, 59, 0, 0, time.UTC)}
	weeklyTool := distillWeeklyBarsTool(store, run)
	out, err := weeklyTool.Handler(ctx, json.RawMessage(`{"codes":["000001.SH"],"weeks":6}`))
	if err != nil {
		t.Fatalf("weekly tool failed: %v", err)
	}
	ev := out.(llm.EvidenceResult)
	payload := ev.Payload.(map[string]any)
	series := payload["series"].(map[string][]weeklyBarRow)["000001.SH"]
	if len(series) != 6 {
		t.Fatalf("expected 6 weekly bars, got %d", len(series))
	}
	if series[5].TradingDays != 5 || series[5].MA5 == nil || series[5].ChangePct == nil {
		t.Fatalf("expected 5 trading days and MA5/ChangePct on week 6, got %+v", series[5])
	}

	if _, err := store.OLTP.Writer.ExecContext(ctx,
		`INSERT INTO market_news_item(id, title, summary, category, direction, impact_level, source_name, published_at, created_at)
		 VALUES (10, '央行降准落地', '释放长期流动性', 'macro', 'positive', 'high', '财联社', '2026-11-12T08:00:00Z', '2026-11-12T08:00:00Z')`,
	); err != nil {
		t.Fatal(err)
	}
	newsTool := distillNewsTool(store, run)
	newsOut, err := newsTool.Handler(ctx, json.RawMessage(`{"days":14,"keyword":"降准"}`))
	if err != nil {
		t.Fatalf("news tool failed: %v", err)
	}
	newsPayload := newsOut.(llm.EvidenceResult).Payload.(map[string]any)
	if newsPayload["count"] != 1 {
		t.Fatalf("expected 1 news item, got %v", newsPayload)
	}
}

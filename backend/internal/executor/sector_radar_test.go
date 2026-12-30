package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/storage"
)

func TestSectorRadarQuietBaseAndBreakdown(t *testing.T) {
	// A quiet base can trade above its last five days' mean while still well below the preceding push.
	bars := []indicators.TopicBar{
		{High: 10, Low: 9, Volume: 200}, {High: 12, Low: 10, Volume: 300}, {High: 11.8, Low: 11, Volume: 160},
		{High: 11.8, Low: 11, Volume: 130}, {High: 11.7, Low: 11, Volume: 100}, {High: 11.7, Low: 11, Volume: 120},
		{High: 11.6, Low: 11, Volume: 80}, {High: 11.5, Low: 11, Close: 11.3, Volume: 110},
	}
	v := 120.0
	s := sectorStock{Price: 11, Low: 10.8, High: 11.2, Volume: &v, VolumeUnit: "股"}
	r := sectorPullback(s, bars)
	if r == nil || r.Rank <= 0 || r.VolumeRatio <= 1 || r.RecentRatio >= 0.85 || r.Signal != "缩量下探收回" || r.Distance <= 0 || r.Distance >= 1 {
		t.Fatalf("quiet retest: %+v", r)
	}
	s.Price = 10.9
	v = 200
	if got := sectorPullback(s, bars); got.Signal != "放量破位" || got.Rank >= 0 {
		t.Fatalf("breakdown: %+v", got)
	}
	s.Price, s.High, s.Change = 12.1, 12.2, 3
	s.Radar = sectorPullback(s, bars)
	amount := 3e8
	s.Turnover = &amount
	if lane, _ := s.trendLane(); lane != "突破" || s.radarRank() > 0 {
		t.Fatalf("breakout mixed with pullbacks: %+v", s.Radar)
	}
	s.Price, s.High, s.Change = 12.3, 12.3, 9
	if got := sectorPullback(s, bars); got.Rank >= 0 {
		t.Fatalf("chasing: %+v", got)
	}
	bars[2].Volume = 0
	if sectorPullback(s, bars) != nil {
		t.Fatal("bridged missing volume")
	}
}

func TestSectorRadarFrozenCutoffAndRecall(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, q := range []string{
		`INSERT INTO market_instrument(id,code,name,kind) VALUES(1,'A','缩量股','stock'),(2,'B','破位股','stock'),(3,'C','缺量股','stock'),(4,'WEAK','回调行业','board'),(5,'WIN','强势行业','board')`,
		`INSERT INTO market_trading_day(trade_date,is_open,fetched_at) SELECT '2026-12-01'::DATE+i::INT,true,'2026-11-30T01:00:00Z' FROM range(10) x(i)`,
		`INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,close,high,low,prev_close,volume,volume_unit,adjustment,channel,fetched_at)
		 SELECT id,'day',trade_date,trade_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai',10,CASE WHEN trade_date='2026-12-04' THEN 12 ELSE 10.5 END,9.5,10,CASE WHEN trade_date>='2026-12-07' THEN 60 ELSE 150 END,'股','forward','fixture','2026-12-08T09:00:00Z'
		 FROM market_instrument CROSS JOIN market_trading_day WHERE id<=3 AND trade_date<'2026-12-09'`,
		`INSERT INTO market_bar(instrument_id,freq,bar_date,bar_time,close,high,low,prev_close,volume,volume_unit,adjustment,channel,fetched_at)
		 SELECT id,'day','2026-12-09','2026-12-09T07:00:00Z',CASE id WHEN 2 THEN 9 WHEN 5 THEN 11 ELSE 9.8 END,11,8.9,10,CASE id WHEN 2 THEN 220 ELSE 55 END,CASE id WHEN 3 THEN '手' ELSE '股' END,'forward','fixture','2026-12-09T08:00:00Z' FROM market_instrument`,
		`UPDATE market_bar SET turnover=300000000 WHERE bar_date='2026-12-09'`,
		`INSERT INTO market_bar SELECT * REPLACE(999 AS high, '2026-12-09T10:00:00Z'::TIMESTAMPTZ AS fetched_at) FROM market_bar WHERE bar_date='2026-12-04'`,
	} {
		if _, err := store.OLAP.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	run := sectorRun{Phase: "postclose", Day: "2026-12-09", Anchor: time.Date(2026, 12, 9, 15, 0, 0, 0, marketTZ), Cutoff: time.Date(2026, 12, 9, 17, 0, 0, 0, marketTZ)}
	run.ForDate = "2026-12-10"
	run.Boards = map[string]sectorBoard{"WEAK": {Members: map[string]int64{"A": 1, "B": 2}}, "WIN": {Members: map[string]int64{"C": 3}}}
	if err := run.freezeSectorDaily(ctx, store); err != nil {
		t.Fatal(err)
	}
	stocks := run.Daily.Stocks
	if !strings.Contains(strings.Join(run.Gaps, "；"), "当日成交股数无效1只") {
		t.Fatal(run.Gaps)
	}
	if stocks["A"].radarRank() <= 0 || stocks["A"].Resistance != 12 || stocks["B"].radarRank() >= 0 || stocks["C"].Radar != nil {
		t.Fatalf("frozen: %+v %v", stocks, run.Gaps)
	}
	prompt := run.radarPrompt()
	if !strings.Contains(prompt, "A缩量股 WEAK offset=0") || !strings.Contains(prompt, "可比2/3") || strings.Contains(prompt, "WIN") {
		t.Fatal(prompt)
	}
	raw, err := json.Marshal(run.Daily)
	if err != nil {
		t.Fatal(err)
	}
	run.Daily = nil
	if err := json.Unmarshal(raw, &run.Daily); err != nil || run.radarPrompt() != prompt {
		t.Fatalf("replay %v: %s", err, run.radarPrompt())
	}
}

func TestSectorCoverageReasons(t *testing.T) {
	anchor := time.Date(2026, 12, 9, 15, 0, 0, 0, marketTZ)
	run := sectorRun{Phase: "postclose", Day: "2026-12-09", Anchor: anchor, Cutoff: anchor.Add(time.Hour)}
	run.ForDate = "2026-12-10"
	run.Daily = &sectorSnapshot{AsOf: anchor, CapturedAt: anchor, Stocks: map[string]sectorStock{"A": {}}}
	run.Boards = map[string]sectorBoard{
		"I": {Kind: "industry", Members: map[string]int64{"A": 1, "B": 2}},
		"C": {Kind: "concept", Members: map[string]int64{"A": 1, "B": 2}},
		"D": {Name: "未收录"},
		"E": {Name: "无行情", Members: map[string]int64{"Z": 3}},
	}
	value := 1e8
	if err := run.buildSectorSummary(map[string]sectorObservation{"I": {}, "C": {turnover: &value}, "E": {}, "000300.SH": {}}); err != nil {
		t.Fatal(err)
	}
	gaps := strings.Join(run.Gaps, "；")
	for _, text := range []string{"2个不可评估", "缺涨跌1、缺成分名单1、成分均无可比行情1", "未收录(D)", "2个覆盖不完整", "缺成交额1个", "行业1个、概念1个", "成分去重1只"} {
		if !strings.Contains(gaps, text) {
			t.Fatal(text, gaps)
		}
	}
	if !run.Daily.Eligible["I"] || !run.Daily.Eligible["C"] || len(run.Daily.Eligible) != 2 {
		t.Fatal(run.Daily.Eligible)
	}
	bars := make([]indicators.TopicBar, 8)
	for i := range bars {
		bars[i] = indicators.TopicBar{Low: 10, High: 10, Close: 10, Volume: 1}
	}
	stock := sectorStock{Low: 10, Volume: &value, VolumeUnit: "股"}
	if _, reason := sectorPullbackResult(stock, bars[:7], "前收链不符"); reason != "前收链不符" {
		t.Fatal(reason)
	}
	if _, reason := sectorPullbackResult(stock, bars, "前收链不符"); reason != "前5日均振幅为零" {
		t.Fatal(reason)
	}
}

func TestSectorRadarStockFirstAndPagination(t *testing.T) {
	run := sectorRun{}
	members := map[string]int64{"A": 1, "B": 2, "C": 3}
	run.Boards = map[string]sectorBoard{"WEAK": {Kind: "industry", Members: members}, "CONCEPT": {Kind: "concept", Members: members}}
	stocks := map[string]sectorStock{}
	run.Daily = &sectorSnapshot{Stocks: stocks, Eligible: map[string]bool{"WEAK": true, "CONCEPT": true}}
	// An unmapped leader still contributes to the market rank, not to the prompt.
	for i, code := range []string{"UNMAPPED", "A", "B", "C"} {
		amount := 1e9 / float64(i+1)
		stocks[code] = sectorStock{Code: code, Price: 11, Low: 10, Turnover: &amount, Radar: &sectorRadar{Rank: 2, Range: 1, Low: 10, Push: 2, RecentRatio: 0.7, VolumeRatio: 1.1}}
	}
	stocks["C"].Radar.Fading = true
	for i := range 40 {
		code := fmt.Sprint(i)
		members[code] = int64(i + 4)
		stocks[code] = sectorStock{Code: code, Change: 2, Radar: &sectorRadar{Rank: 3}}
	}
	prompt := run.radarPrompt()
	for _, want := range []string{"近3缩量今日达均守低#2 A WEAK offset=30", "近3缩量今日达均守低#3 B WEAK offset=30"} {
		if !strings.Contains(prompt, want) {
			t.Fatal(prompt)
		}
	}
	if strings.Contains(prompt, "UNMAPPED") || strings.Contains(prompt, " C WEAK") || strings.Contains(prompt, "CONCEPT") {
		t.Fatal(prompt)
	}
}

func TestSectorRadarBigTrendFilterAndIntraday(t *testing.T) {
	// 25 bars: steady uptrend from 10 to 13 (+30%), then 3-day shrinking pullback to 12.2 above MA20.
	up := make([]indicators.TopicBar, 0, 25)
	for i := 0; i < 20; i++ {
		px := 10.0 + float64(i)*0.15
		up = append(up, indicators.TopicBar{High: px + 0.3, Low: px - 0.2, Close: px, Volume: 200})
	}
	for i := 0; i < 5; i++ {
		px := 13.0 - float64(i)*0.15
		vol := 180.0
		if i >= 2 {
			vol = 90.0
		}
		up = append(up, indicators.TopicBar{High: px + 0.2, Low: px - 0.2, Close: px, Volume: vol})
	}
	vol := 80.0
	turn := 4e8
	stock := sectorStock{Code: "300001.SZ", Price: 12.3, Low: 12.15, High: 12.45, Change: -0.5, Volume: &vol, VolumeUnit: "股", Turnover: &turn}
	got := sectorPullback(stock, up)
	if got == nil || !got.BigTrend || got.Rank <= 0 || got.MA20 <= 0 {
		t.Fatalf("expected big-trend pullback to qualify, got %+v", got)
	}
	intra := sectorIntradayPullback(stock, up)
	if intra == nil || !intra.BigTrend || intra.Rank <= 0 || intra.Signal != "盘中趋势回踩守位" {
		t.Fatalf("expected intraday big-trend pullback, got %+v", intra)
	}

	// Downtrend 25 bars: falling from 15 to 11 (below MA20), tiny bounce must be rejected.
	down := make([]indicators.TopicBar, 0, 25)
	for i := 0; i < 25; i++ {
		px := 15.0 - float64(i)*0.16
		volBar := 200.0
		if i >= 22 {
			volBar = 80.0
		}
		down = append(down, indicators.TopicBar{High: px + 0.3, Low: px - 0.2, Close: px, Volume: volBar})
	}
	weak := sectorStock{Code: "000001.SZ", Price: 11.1, Low: 10.95, High: 11.2, Change: -0.3, Volume: &vol, VolumeUnit: "股", Turnover: &turn}
	if r := sectorPullback(weak, down); r != nil && r.Rank > 0 {
		t.Fatalf("downtrend stock must not rank as trend pullback: %+v", r)
	}
}

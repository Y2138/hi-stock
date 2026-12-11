package executor

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/llm"
	"hi-stock/backend/internal/storage"
)

type marketBar struct {
	Code          string    `json:"code"`
	Name          string    `json:"name"`
	Date          string    `json:"date"`
	Freq          string    `json:"freq"`
	Ref           string    `json:"ref"`
	At            time.Time `json:"bar_time"`
	Open          *float64  `json:"open"`
	High          *float64  `json:"high"`
	Low           *float64  `json:"low"`
	Close         float64   `json:"close"`
	PrevClose     *float64  `json:"prev_close"`
	Return        *float64  `json:"return_pct"`
	Turnover      *float64  `json:"turnover"`
	Interval      string    `json:"interval_shanghai,omitempty"`
	PriorTurnover *float64  `json:"prior_day_same_interval_turnover,omitempty"`
}
type marketMessage struct {
	Ref         string `json:"ref"`
	Title       string `json:"title"`
	Summary     string `json:"summary"`
	SourceURL   string `json:"source_url"`
	PublishedAt string `json:"published_at"`
}
type marketPrior struct {
	Ref     string          `json:"ref"`
	Kind    string          `json:"kind"`
	Version string          `json:"version_id,omitempty"`
	Indices json.RawMessage `json:"indices,omitempty"`
	Summary string          `json:"summary,omitempty"`
}
type marketFacts struct {
	TradeDate          string                               `json:"trade_date"`
	ForDate            string                               `json:"for_date"`
	AsOf               time.Time                            `json:"as_of"`
	Indices            []marketBar                          `json:"indices"`
	History            []marketBar                          `json:"history"`
	Intraday           []marketBar                          `json:"intraday"`
	IntradayIndicators map[string]indicators.IndicatorPoint `json:"intraday_indicators,omitempty"`
	Messages           []marketMessage                      `json:"messages"`
	Previous           []marketPrior                        `json:"previous_versions"`
	Breadth            map[string]any                       `json:"breadth,omitempty"`
	Rotation           []marketRotation                     `json:"board_rotation,omitempty"`
	Structure          []marketStructureFact                `json:"market_structure,omitempty"`
	Recaps             []marketPrior                        `json:"recent_formal_recaps,omitempty"`
	Memory             []marketMemory                       `json:"active_market_memory,omitempty"`
	Funds              []map[string]any                     `json:"market_funds,omitempty"`
	Gaps               []string                             `json:"gaps"`
	Complete           bool                                 `json:"complete"`
}

func marketFactRefs(f marketFacts) map[string]bool {
	x := map[string]bool{}
	if ref, ok := f.Breadth["ref"].(string); ok {
		x[ref] = true
	}
	for _, set := range [][]marketBar{f.Indices, f.History, f.Intraday} {
		for _, b := range set {
			x[b.Ref] = true
		}
	}
	for _, m := range f.Messages {
		x[m.Ref] = true
	}
	for _, v := range f.Previous {
		x[v.Ref] = true
	}
	for _, g := range f.Rotation {
		if g.Comparable == 0 {
			continue
		}
		x[g.Ref] = true
		for _, rows := range [][]marketBoardFact{g.Leaders, g.Laggards} {
			for _, b := range rows {
				x[b.Ref] = true
			}
		}
	}
	for _, row := range f.Structure {
		if row.Status != "missing" {
			x[row.Ref] = true
		}
	}
	for _, v := range f.Recaps {
		x[v.Ref] = true
	}
	for _, v := range f.Memory {
		x[v.Ref] = true
	}
	for _, row := range f.Funds {
		if ref, ok := row["ref"].(string); ok {
			x[ref] = true
		}
	}
	return x
}

func freezeMarketFacts(ctx context.Context, s *storage.Store, r *marketRun) (marketFacts, error) {
	var f marketFacts
	var raw string
	err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT a.id,p.payload_json FROM analysis_snapshot a JOIN analysis_snapshot_part p ON p.snapshot_id=a.id AND p.part_key='market_facts' WHERE a.run_id=?`, r.id).Scan(&r.snapshotID, &raw)
	if err == nil {
		return f, json.Unmarshal([]byte(raw), &f)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return f, err
	}
	if r.replay || r.attempt > 1 {
		return f, errors.New("续跑缺已冻结大盘快照")
	}
	f = marketFacts{TradeDate: r.date, ForDate: r.date, Indices: []marketBar{}, History: []marketBar{}, Intraday: []marketBar{}, Messages: []marketMessage{}, Previous: []marketPrior{}, Gaps: []string{}}
	db := s.OLAP.DB
	var open bool
	if err = db.QueryRowContext(ctx, `SELECT COALESCE(is_open,false) FROM market_trading_day WHERE trade_date=?::DATE AND fetched_at<=?`, r.date, r.cutoff).Scan(&open); err != nil || !open {
		return f, fmt.Errorf("%s 缺可确认的开市日历", r.date)
	}
	prev, err := marketAdjacentDay(ctx, db, r.date, r.cutoff, false)
	if err != nil {
		return f, err
	}
	switch r.kind {
	case "preopen":
		f.TradeDate = prev
		if prev == "" {
			return f, errors.New("缺上一开市日历")
		}
	case "postclose":
		f.ForDate, err = marketAdjacentDay(ctx, db, r.date, r.cutoff, true)
		if err != nil {
			return f, err
		}
		if f.ForDate == "" {
			return f, errors.New("缺下一开市日日历")
		}
	}
	day, err := marketReadBars(ctx, db, f.TradeDate, r.cutoff, false)
	if err != nil {
		return f, err
	}
	intraday, err := marketReadBars(ctx, db, f.TradeDate, r.cutoff, true)
	if err != nil {
		return f, err
	}
	f.Intraday = intraday
	expected := marketFive
	if r.kind == "intraday" {
		expected = marketCore
	}
	for _, b := range day {
		if b.Date == f.TradeDate && r.kind != "intraday" {
			f.Indices = append(f.Indices, b)
		} else if b.Date < f.TradeDate {
			f.History = append(f.History, b)
		}
	}
	if r.kind == "intraday" {
		if err = acquireMarketIntraday(ctx, s, r, &f, prev); err != nil {
			return f, err
		}
	} else if r.kind == "recap" || r.kind == "postclose" {
		if err = addMarketIntradayContext(ctx, s.OLAP.DB, &f, prev, r.cutoff); err != nil {
			return f, err
		}
	}

	if r.kind != "intraday" {
		previousBarDay := prev
		if f.TradeDate != r.date {
			previousBarDay, err = marketAdjacentDay(ctx, db, f.TradeDate, r.cutoff, false)
			if err != nil {
				return f, err
			}
		}
		for i := range f.Indices {
			b := &f.Indices[i]
			if date, parseErr := time.ParseInLocation(time.DateOnly, b.Date, marketTZ); parseErr == nil {
				b.At = date.Add(15 * time.Hour)
			}
			if b.PrevClose != nil && *b.PrevClose > 0 {
				continue
			}
			b.PrevClose, b.Return = nil, nil
			for _, h := range f.History {
				if h.Code == b.Code && h.Date == previousBarDay {
					v := h.Close
					ret := 100 * (b.Close/v - 1)
					b.PrevClose = &v
					b.Return = &ret
					break
				}
			}
		}
	}
	var missing []string
	for _, code := range expected {
		at := slices.IndexFunc(f.Indices, func(b marketBar) bool { return b.Code == code })
		if at < 0 {
			missing = append(missing, code)
			continue
		}
		b := f.Indices[at]
		if b.At.After(f.AsOf) {
			f.AsOf = b.At
		}
		if b.Open == nil || b.High == nil || b.Low == nil || b.PrevClose == nil {
			f.Gaps = append(f.Gaps, "行情字段缺失："+code)
		}
	}
	if len(missing) > 0 {
		return f, fmt.Errorf("%s 必要指数行情缺项：%v", f.TradeDate, missing)
	}
	f.Complete = len(f.Gaps) == 0
	if r.kind == "intraday" {
		f.Gaps = append(f.Gaps, "本次盘中快照未纳入全市场个股广度")
		if r.cutoff.In(marketTZ).Format("15:04") == "11:30" && !r.at.In(marketTZ).Before(r.cutoff) {
			f.Gaps = append(f.Gaps, "午休采用截至 11:30 已完成的分时行情，指数开高低为末段区间值")
		}
	}
	if len(f.Intraday) == 0 && (r.kind != "intraday" || r.cutoff.In(marketTZ).Hour() >= 10) {
		f.Gaps = append(f.Gaps, "缺当日指数分时")
	}
	if r.kind != "intraday" {
		rows, err := llm.MarketBreadth(ctx, db, f.TradeDate, r.cutoff)
		if err != nil {
			return f, fmt.Errorf("读取市场广度: %w", err)
		}
		if len(rows) == 1 {
			if comparable, _ := rows[0]["comparable"].(int64); comparable > 0 {
				f.Breadth = rows[0]
				f.Breadth["ref"] = "breadth:" + f.TradeDate
			}
		}
		if f.Breadth == nil {
			f.Gaps = append(f.Gaps, "缺截止前可比 A 股涨跌家数")
		}
	}

	if r.kind == "preopen" || r.kind == "recap" {
		base, err := readMarketPrior(ctx, s, "postclose", prev, r.date, r.cutoff)
		if err != nil {
			return f, err
		}
		if base.Ref == "" {
			f.Gaps = append(f.Gaps, "缺上一开市日面向当日的盘后预期")
		} else {
			f.Previous = append(f.Previous, base)
		}
		if r.kind == "recap" {
			pre, err := readMarketPrior(ctx, s, "preopen", r.date, r.date, r.cutoff)
			if err != nil {
				return f, err
			}
			if pre.Ref == "" {
				f.Gaps = append(f.Gaps, "缺同目标日盘前调整")
			} else {
				f.Previous = append(f.Previous, pre)
			}
		}
	}
	if r.kind == "preopen" || r.kind == "postclose" || r.kind == "recap" {
		f.Messages, err = marketReadMessages(ctx, s, r.date, r.cutoff, r.kind == "preopen")
		if err != nil {
			return f, err
		}
		if r.kind == "preopen" {
			var exists bool
			err = s.OLTP.Reader.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM market_news_snapshot q LEFT JOIN job_run r ON r.id=q.run_id WHERE q.target_date=? AND q.status IN ('success','partial') AND COALESCE(r.evidence_replay_only,0)=0 AND julianday(q.captured_at)<=julianday(?))`, r.date, r.cutoff.Format(time.RFC3339Nano)).Scan(&exists)
			if err != nil {
				return f, err
			}
			if !exists {
				f.Gaps = append(f.Gaps, "截止前缺盘前消息快照")
			}
		}
	}
	if r.kind != "intraday" {
		if err = readMarketContext(ctx, s, *r, &f); err != nil {
			return f, err
		}
	} else {
		// An intraday read still gets the active market experiences: the rule set
		// is anchored to the same cutoff, so live evidence stays frozen and only
		// the recalled context is shared with the close-of-day passes.
		f.Memory, err = readMarketMemory(ctx, s, r.cutoff)
		if err != nil {
			return f, err
		}
	}
	err = writeMarketSnapshot(ctx, s, r, f)
	return f, err
}

func marketAdjacentDay(ctx context.Context, db *sql.DB, date string, cutoff time.Time, next bool) (string, error) {
	op, agg := "<", "MAX"
	if next {
		op, agg = ">", "MIN"
	}
	var day string
	err := db.QueryRowContext(ctx, `SELECT COALESCE(CAST(`+agg+`(trade_date) AS VARCHAR),'') FROM market_trading_day WHERE is_open AND trade_date`+op+`?::DATE AND fetched_at<=?`, date, cutoff).Scan(&day)
	return day, err
}

func marketReadBars(ctx context.Context, db *sql.DB, date string, cutoff time.Time, intraday bool) ([]marketBar, error) {
	codes := append(slices.Clone(marketFive), "000016.SH", "000905.SH", "399001.SZ")
	window := `b.freq='day' AND b.bar_date BETWEEN ?::DATE - INTERVAL 14 DAY AND CAST(? AS DATE)`
	args := []any{codes, date, date, cutoff, cutoff}
	if intraday {
		window = `b.freq IN ('30m','60m') AND b.bar_date=?::DATE`
		args = []any{codes, date, cutoff, cutoff}
	}
	rows, err := db.QueryContext(ctx, `SELECT i.code,COALESCE(i.name,i.code),CAST(b.bar_date AS VARCHAR),b.freq,b.bar_time,b.open,b.high,b.low,b.close,b.prev_close,b.turnover FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id WHERE i.code IN (SELECT unnest(?::VARCHAR[])) AND `+window+` AND b.bar_time<=? AND b.fetched_at<=? AND isfinite(b.close) AND b.close>0 AND COALESCE(b.adjustment,'none') IN ('none','raw','') QUALIFY row_number() OVER (PARTITION BY i.code,b.freq,b.bar_date,CASE WHEN b.freq='day' THEN NULL ELSE b.bar_time END ORDER BY b.fetched_at DESC,b.bar_time DESC,b.channel)=1 ORDER BY b.bar_date DESC,b.bar_time DESC,i.code`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []marketBar{}
	for rows.Next() {
		var b marketBar
		if err = rows.Scan(&b.Code, &b.Name, &b.Date, &b.Freq, &b.At, &b.Open, &b.High, &b.Low, &b.Close, &b.PrevClose, &b.Turnover); err != nil {
			return nil, err
		}
		for _, value := range []**float64{&b.Open, &b.High, &b.Low, &b.PrevClose, &b.Turnover} {
			if *value != nil && (math.IsNaN(**value) || math.IsInf(**value, 0)) {
				*value = nil
			}
		}
		b.Ref = "market_bar:" + b.Code + ":" + b.Date
		if b.Freq != "day" {
			b.Ref += ":" + b.Freq + ":" + b.At.UTC().Format(time.RFC3339)
		}
		if b.PrevClose != nil && *b.PrevClose > 0 {
			v := 100 * (b.Close / *b.PrevClose - 1)
			b.Return = &v
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func readMarketPrior(ctx context.Context, s *storage.Store, kind, date, forDate string, cutoff time.Time) (marketPrior, error) {
	var out marketPrior
	if date == "" {
		return out, nil
	}
	var run int64
	var raw string
	ts := cutoff.Format(time.RFC3339Nano)
	err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT r.id,m.indices_json FROM market_analysis_result m JOIN job_run r ON r.id=m.run_id JOIN analysis_run_index i ON i.run_id=r.id WHERE m.kind=? AND i.target_date=? AND i.for_date=? AND r.status IN ('success','partial') AND julianday(i.published_at)<=julianday(?) ORDER BY julianday(i.published_at) DESC,r.id DESC LIMIT 1`, kind, date, forDate, ts).Scan(&run, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return readLegacyMarketPrior(ctx, s, kind, date, forDate, cutoff)
	}
	if err != nil {
		return out, err
	}
	if !json.Valid([]byte(raw)) {
		return out, errors.New("无效正式预期正文")
	}
	return marketPrior{Ref: fmt.Sprintf("%s:run:%d", kind, run), Kind: kind, Version: fmt.Sprintf("run:%d", run), Indices: json.RawMessage(raw)}, nil
}

func marketReadMessages(ctx context.Context, s *storage.Store, date string, cutoff time.Time, preopen bool) ([]marketMessage, error) {
	ts := cutoff.Format(time.RFC3339Nano)
	rows, err := s.OLTP.Reader.QueryContext(ctx, `SELECT 'news:'||n.id,n.title,COALESCE(n.summary,''),n.source_url,n.published_at FROM market_news_item n JOIN market_news_snapshot q ON q.id=n.snapshot_id LEFT JOIN job_run r ON r.id=q.run_id WHERE ((? AND q.target_date=?) OR (NOT ? AND q.target_date<=? AND n.impact_level IN ('medium','high'))) AND COALESCE(r.evidence_replay_only,0)=0 AND q.status IN ('success','partial') AND n.source_level IN ('primary','professional') AND COALESCE(n.source_url,'')<>'' AND julianday(q.captured_at)<=julianday(?) AND julianday(n.fetched_at)<=julianday(?) AND julianday(n.published_at) BETWEEN julianday(?) AND julianday(?) AND (NOT ? OR n.expires_at IS NULL OR julianday(n.expires_at)>julianday(?)) ORDER BY julianday(n.published_at) DESC,n.id DESC LIMIT 20`, preopen, date, preopen, date, ts, ts, cutoff.Add(-36*time.Hour).Format(time.RFC3339Nano), ts, preopen, ts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []marketMessage{}
	for rows.Next() {
		var m marketMessage
		if err := rows.Scan(&m.Ref, &m.Title, &m.Summary, &m.SourceURL, &m.PublishedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func writeMarketSnapshot(ctx context.Context, s *storage.Store, r *marketRun, f marketFacts) error {
	source := "duckdb+sqlite"
	if r.kind == "intraday" {
		source = "盘中行情快照"
	}
	return writeMarketPart(ctx, s, r, "market_facts", source, f.AsOf, f.TradeDate, f.ForDate, f.Complete, len(f.Indices), f.Gaps, f)
}

func writeMarketPart(ctx context.Context, s *storage.Store, r *marketRun, key, source string, observed time.Time, tradeDate, forDate string, complete bool, count int, gaps []string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	now := time.Now().UTC().Format(time.RFC3339Nano)
	asOf := observed.UTC().Format(time.RFC3339Nano)
	return s.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		if err := currentMarketClaim(ctx, tx, *r); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, `INSERT INTO analysis_snapshot (run_id,domain,trade_date,for_date,session_phase,as_of,captured_at,complete,coverage_json,gaps_json,digest_sha256) VALUES (?,'market',?,?,?,?,?,?,?,?,?) RETURNING id`, r.id, tradeDate, forDate, r.phase, asOf, now, complete, marketJSONString(map[string]int{"rows": count}), marketJSONString(gaps), digest).Scan(&r.snapshotID)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO analysis_snapshot_part (snapshot_id,part_key,data_source,as_of,row_count,payload_json,payload_sha256,algo_version,fetched_at) VALUES (?,?,?,?,?,?,?, 'v1',?)`, r.snapshotID, key, source, asOf, count, string(raw), digest, now); err != nil {
			return err
		}
		if f, ok := payload.(marketFacts); ok {
			rows := marketJSONString(f.Indices)
			if _, err = tx.ExecContext(ctx, `INSERT INTO analysis_snapshot_part (snapshot_id,part_key,data_source,as_of,row_count,payload_json,payload_sha256,algo_version,fetched_at) VALUES (?,'indices',?,?,?,?,?, 'v1',?)`, r.snapshotID, source, asOf, len(f.Indices), rows, fmt.Sprintf("%x", sha256.Sum256([]byte(rows))), now); err != nil {
				return err
			}
		}
		if r.kind == "intraday" {
			_, err = tx.ExecContext(ctx, `UPDATE job_run SET snapshot_id=?,analysis_at=?,evidence_cutoff_at=? WHERE id=?`, r.snapshotID, asOf, r.cutoff.UTC().Format(time.RFC3339Nano), r.id)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE job_run SET snapshot_id=? WHERE id=?`, r.snapshotID, r.id)
		}
		return err
	})
}

func marketJSONString(v any) string { raw, _ := json.Marshal(v); return string(raw) }

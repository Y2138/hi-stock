package executor

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/storage"
)

// bars 是雷达已核对前收及复权链的升序历史，不含当日。短链保留近端事实。
func sectorDeepHistory(bars []indicators.TopicBar, stock sectorStock) string {
	n := len(bars)
	if n == 0 {
		return "同基准前复权历史缺"
	}
	window := bars[max(0, n-120):]
	low, high := window[0].Low, window[0].High
	for _, b := range window {
		low, high = min(low, b.Low), max(high, b.High)
	}
	var text strings.Builder
	fmt.Fprintf(&text, "前复权%d/120日范围%.2f~%.2f(非目标)", len(window), low, high)
	for _, d := range []int{20, 60, 120} {
		if n >= d {
			fmt.Fprintf(&text, " %d日%+.1f%%", d, 100*(stock.Price/bars[n-d].Close-1))
		}
	}
	text.WriteString("；此前低/高/收/量万股")
	for _, b := range bars[max(0, n-3):] {
		fmt.Fprintf(&text, " %s:%.2f/%.2f/%.2f/", b.Date, b.Low, b.High, b.Close)
		if b.Volume > 0 {
			fmt.Fprintf(&text, "%.1f", b.Volume/1e4)
		} else {
			text.WriteString("缺")
		}
	}
	return text.String()
}

// 仅在盘后冻结阶段执行；主审和分支复用同一批事实，回放不重读。
func freezeSectorDeep(ctx context.Context, store *storage.Store, run *sectorRun) error {
	if run.Daily == nil || len(run.Daily.Stocks) == 0 {
		return nil
	}
	s := run.Daily
	rows, err := store.OLAP.DB.QueryContext(ctx, `SELECT i.code,e.trade_date::VARCHAR,e.event_type,e.streak_count,e.open_count,e.first_event_time,e.event_price,e.fetched_at
 FROM market_limit_event e JOIN market_instrument i ON i.id=e.instrument_id
 WHERE e.trade_date BETWEEN ?::DATE-13 AND ?::DATE AND e.event_type IN ('up','break','down')
 AND e.fetched_at BETWEEN ((e.trade_date+INTERVAL 15 HOUR) AT TIME ZONE 'Asia/Shanghai') AND ?
 AND (e.first_event_time IS NULL OR e.first_event_time<=e.fetched_at)
 AND (e.last_event_time IS NULL OR e.last_event_time<=e.fetched_at)
 QUALIFY row_number() OVER(PARTITION BY i.code ORDER BY e.trade_date DESC,e.event_type DESC)<=3
 ORDER BY i.code,e.trade_date DESC,e.event_type DESC`, run.Day, run.Day, run.Cutoff)
	if err != nil {
		return err
	}
	defer rows.Close()
	events := map[string]string{}
	for rows.Next() {
		var code, day, kind string
		var count, opens sql.NullInt64
		var first sql.NullTime
		var price sql.NullFloat64
		var fetched time.Time
		if err := rows.Scan(&code, &day, &kind, &count, &opens, &first, &price, &fetched); err != nil {
			return err
		}
		stock, ok := s.Stocks[code]
		if !ok {
			continue
		}
		if fetched.After(s.CapturedAt) {
			s.CapturedAt = fetched
		}
		label := map[string]string{"break": "炸板", "down": "跌停", "up": "涨停(板数缺)"}[kind]
		if day == run.Day && price.Valid && !sameSectorPrice(stock.Price, price.Float64) {
			label = "事件价与收盘不符，未核"
		} else if kind == "up" {
			if count.Int64 > 0 {
				label = fmt.Sprintf("%d连板", count.Int64)
				if count.Int64 == 1 {
					label = "首板"
				}
				if day == run.Day {
					stock.Streak = int(count.Int64)
				}
			}
			if first.Valid && first.Time.In(marketTZ).Format(time.DateOnly) == day {
				label += "@" + first.Time.In(marketTZ).Format("15:04")
			}
			if opens.Valid {
				label += fmt.Sprintf("开板%d次", opens.Int64)
			}
		}
		events[code] += " " + day[5:] + ":" + label
		s.Stocks[code] = stock
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	minutes, err := store.OLAP.DB.QueryContext(ctx, `SELECT i.code,b.bar_time,b.close,b.fetched_at
 FROM market_bar b JOIN market_instrument i ON i.id=b.instrument_id
 WHERE b.freq='30m' AND b.bar_date=?::DATE AND (b.bar_time AT TIME ZONE 'Asia/Shanghai')::DATE=b.bar_date
 AND b.adjustment='none' AND b.bar_time<=b.fetched_at AND b.fetched_at<=? AND (`+dailyValid+`)
 QUALIFY row_number() OVER(PARTITION BY i.code,b.bar_time ORDER BY b.fetched_at DESC,b.channel,b.close)=1
 ORDER BY i.code,b.bar_time`, run.Day, run.Cutoff)
	if err != nil {
		return err
	}
	defer minutes.Close()
	paths := map[string][]string{}
	for minutes.Next() {
		var code string
		var at, fetched time.Time
		var closePrice float64
		if err := minutes.Scan(&code, &at, &closePrice, &fetched); err != nil {
			return err
		}
		stock, ok := s.Stocks[code]
		if !ok || dailySlot(at) == 0 || (at.In(marketTZ).Format("15:04") == "15:00" && !sameSectorPrice(stock.Price, closePrice)) {
			continue
		}
		if fetched.After(s.CapturedAt) {
			s.CapturedAt = fetched
		}
		paths[code] = append(paths[code], fmt.Sprintf("%.2f", closePrice))
	}
	if err := minutes.Err(); err != nil {
		return err
	}
	for code, stock := range s.Stocks {
		if stock.Deep == "" {
			stock.Deep = "同基准前复权历史缺"
		}
		if events[code] != "" {
			stock.Deep += "；两周最近事件" + events[code]
		}
		if stock.Streak == 0 {
			stock.Deep += "；今日连板数未核"
		}
		if path := paths[code]; len(path) == len(dailySlots) {
			stock.Deep += "；30分收盘序列" + strings.Join(path, "/")
		} else {
			stock.Deep += fmt.Sprintf("；分时缺(%d/8)", len(path))
		}
		s.Stocks[code] = stock
	}
	return nil
}

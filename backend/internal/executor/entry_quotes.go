package executor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/indicators"
	"hi-stock/backend/internal/storage"
)

func entryQuotes(ctx context.Context, s *storage.Store, day, phase string, codes []string) (map[string]manualStock, time.Time, error) {
	client, _ := datasource.NewHithinkClientFromStore(ctx, s)
	return entryQuoteBatch(ctx, s, day, phase, codes, client, time.Now)
}

func entryQuoteBatch(ctx context.Context, s *storage.Store, day, phase string, codes []string, client *datasource.HithinkClient, clock func() time.Time) (map[string]manualStock, time.Time, error) {
	r := manualRequest{Day: day, Phase: phase, Cutoff: clock().In(marketTZ)}
	if !manualWindow(r, r.Cutoff) {
		return nil, time.Time{}, errors.New("不在目标交易时段，请重新核价")
	}
	if phase == "intraday" {
		if _, lunch, _ := marketIntradayWindow(r.Cutoff, day); lunch {
			return nil, time.Time{}, errors.New("午间休市，请在复市后重新核价")
		}
	}
	codes = slices.Clone(codes)
	slices.Sort(codes)
	codes = slices.Compact(codes)
	// The ordinary manual loader requests all A shares and boards on a cache miss.
	// Entry confirmation is restricted to the selected stocks, including after lunch.
	noQuote := errors.New("缺当期可核盘中行情，未用昨收替代")
	load := func(ctx context.Context, _ *storage.Store, _ string, _ bool) (*intradayQuotes, error) {
		if client == nil {
			return nil, noQuote
		}
		rows, err := client.FetchStockRecheck(ctx, codes, clock())
		if err != nil {
			return nil, noQuote
		}
		q := &intradayQuotes{CapturedAt: clock(), Stocks: map[string]datasource.BarRecord{}}
		for _, code := range codes {
			b, ok := rows[code]
			at, e := time.Parse(time.RFC3339Nano, b.BarTime)
			if ok && e == nil && quoteFresh(at, q.CapturedAt, day) {
				q.Stocks[code] = b
				q.includeTime(at)
			}
		}
		if len(q.Stocks) == 0 {
			return nil, noQuote
		}
		return q, nil
	}
	data, err := manualStockBatch(ctx, s, r, codes, clock, load, func(ctx context.Context, code string) ([]datasource.BarRecord, error) {
		return datasource.FetchSina30mBars(ctx, nil, code, len(dailySlots))
	})
	if errors.Is(err, noQuote) {
		data = make(map[string]manualStock, len(codes))
		for _, code := range codes {
			data[code] = manualStock{Code: code, Gaps: []string{noQuote.Error()}}
		}
	} else if err != nil {
		return nil, time.Time{}, err
	}
	if phase == "postclose" && len(data) > 0 {
		if err = entryClosingFacts(ctx, s, r, codes, data, client, clock); err != nil {
			return nil, time.Time{}, err
		}
	}
	frozen := clock().In(marketTZ)
	if ctx.Err() != nil {
		return nil, time.Time{}, ctx.Err()
	}
	if !manualWindow(r, frozen) {
		return nil, time.Time{}, errors.New("核价期间交易时段已切换，请重新发起")
	}
	for code, item := range data {
		if item.Price == 0 {
			continue
		}
		f := item.Facts.(manualStockFacts)
		f.Price.At = item.AsOf
		if f.Volume == nil || *f.Volume <= 0 {
			item.Gaps = append(item.Gaps, "缺可核正成交量，不能确认交易条件")
		}
		if phase == "intraday" {
			if !quoteFresh(item.AsOf, frozen, day) {
				data[code] = manualStock{Code: code, Gaps: []string{"冻结时盘中报价已过期，请重新核价"}}
				continue
			}
			f.Price.Ref = "hithink_snapshot:" + f.Price.Ref
		}
		if f.Resistance == 0 {
			item.Gaps = append(item.Gaps, "未核实高于当前价的强压力，不推算目标与盈亏比")
		}
		item.Facts = f
		data[code] = item
	}
	return data, frozen, nil
}

func entryClosingFacts(ctx context.Context, s *storage.Store, r manualRequest, codes []string, data map[string]manualStock, client *datasource.HithinkClient, clock func() time.Time) error {
	var missing []string
	for _, code := range codes {
		if data[code].Price == 0 {
			missing = append(missing, code)
		}
	}
	var snapshots map[string]datasource.BarRecord
	if len(missing) > 0 && client != nil {
		// Strict collection parser requires a supplier timestamp today at/after 15:00,
		// rejects future batches and duplicate or incomplete rows. Never persist it.
		snapshots, _ = client.FetchCollectionSnapshot(ctx, missing, true, r.Day, clock())
	}
	captured := clock().In(marketTZ)
	closeAt := time.Date(captured.Year(), captured.Month(), captured.Day(), 15, 0, 0, 0, marketTZ)
	for _, code := range missing {
		b, ok := snapshots[code]
		if !ok || b.BarDate != r.Day || b.Freq != "day" || b.Adjustment != "none" || !dailyOHLC(b) {
			data[code] = manualStock{Code: code, Gaps: []string{"缺当日可核收盘日线或收盘快照，未用昨收替代"}}
			continue
		}
		p := liveMarketBar(code, b, closeAt)
		p.At = closeAt
		p.Ref = "hithink_closing_snapshot:" + code + ":" + r.Day
		p.AvailableAt = &captured
		item := manualStock{Code: code, Price: p.Close, AsOf: closeAt, Gaps: []string{"当日日线未核实，采用同日扶摇收盘快照；未核实同期行业及分时"}}
		if p.PrevClose != nil && *p.PrevClose > 0 {
			pct := 100 * (p.Close / *p.PrevClose - 1)
			p.Return = &pct
		} else {
			item.Gaps = append(item.Gaps, "缺同口径前收，涨跌幅待核")
		}
		item.Facts = manualStockFacts{Phase: r.Phase, Price: &p, Volume: b.Volume, VolumeUnit: b.VolumeUnit, History: []manualBar{{marketBar: p, Source: "hithink_closing_snapshot", Adjustment: b.Adjustment, Volume: b.Volume, VolumeUnit: b.VolumeUnit}}}
		data[code] = item
	}
	// Only completed sessions BEFORE today can anchor the close. Never append
	// today's price twice or join the raw snapshot to an unverified price series.
	quotes := map[string]datasource.BarRecord{}
	for code, item := range data {
		if f, ok := item.Facts.(manualStockFacts); ok {
			quotes[code] = datasource.BarRecord{PrevClose: f.Price.PrevClose}
		}
	}
	if len(quotes) == 0 {
		return nil
	}
	forward, err := forwardPriceBars(ctx, s, r.Day, r.Cutoff, quotes, codes)
	if err != nil {
		return err
	}
	days, err := manualCompletedDays(ctx, s, r)
	if err != nil {
		return err
	}
	prior := r
	prior.Phase = "intraday"
	history, _, err := manualStockBars(ctx, s, prior, codes)
	if err != nil {
		return err
	}
	check, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	for _, code := range codes {
		item := data[code]
		if item.Price == 0 {
			continue
		}
		f := item.Facts.(manualStockFacts)
		bars := forward[code]
		local := history[code]
		if client != nil && len(bars) > 0 && len(bars) < min(len(days), len(local)) && check.Err() == nil {
			if batch, e := client.FetchKline(check, code, days[len(days)-1], days[0], "forward"); e == nil {
				if verified := matchedForwardHistory(batch, local, days, *f.Price.PrevClose); len(verified) > len(bars) {
					bars = verified
					at := clock()
					f.ForwardCheckedAt = &at
				}
			}
		}
		f.ForwardDays = len(bars)
		f.History = f.History[:1]
		for i, b := range local {
			j := len(bars) - 1 - i
			if j < 0 || i >= 19 || b.Adjustment != "forward" || bars[j].Date != b.Date || !sameSectorPrice(bars[j].Close, b.Close) {
				break
			}
			f.History = append(f.History, b)
		}
		closes := make([]float64, 0, len(bars)+1)
		for _, b := range bars {
			closes = append(closes, b.Close)
		}
		points, e := indicators.CalculateIndicators(append(closes, item.Price))
		if e != nil {
			return e
		}
		f.Indicators = &points[len(points)-1]
		if len(points) < 60 {
			item.Gaps = append(item.Gaps, fmt.Sprintf("收盘与前收连续核实仅 %d 日，未成熟指标留空", len(points)))
		}
		if p := f.Price; p.High != nil && p.Low != nil && *p.Low > 0 && *p.Low <= item.Price && *p.High >= item.Price {
			today := indicators.TopicBar{Date: r.Day, High: *p.High, Low: *p.Low, Close: item.Price}
			if f.Volume != nil && f.VolumeUnit == "股" {
				today.Volume = *f.Volume
			}
			bars = append(bars, today)
		}
		f.Resistance, f.Basis, f.Evidence = indicators.StrongResistance(bars, item.Price)
		item.Facts = f
		data[code] = item
	}
	return nil
}

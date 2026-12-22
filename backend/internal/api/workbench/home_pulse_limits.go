package workbench

import (
	"context"
	"maps"
	"time"

	"hi-stock/backend/internal/datasource"
)

func startPulseLimits(ctx context.Context, day string) <-chan *datasource.PulseLimits {
	now := time.Now()
	if beijingDate(now) != day || pulsePhase(now) == 0 || pulsePhase(now) == 4 {
		return nil
	}
	ch := make(chan *datasource.PulseLimits, 1)
	go func() {
		defer close(ch)
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
			ch <- datasource.FetchPulseLimits(ctx, day)
		}
	}()
	return ch
}

func (p *pulseData) finishPulseLimits(ch <-chan *datasource.PulseLimits, counts map[string]int, limits map[string]bool) {
	if ch == nil || len(counts) == 3 && len(limits) == counts["up"] {
		return
	}
	alt := <-ch
	if alt == nil {
		return
	}
	clear(counts)
	maps.Copy(counts, alt.Counts)
	clear(limits)
	maps.Copy(limits, alt.Up)
	p.Streak = nil
	p.streak(&alt.Streak)
	p.LimitBasis = "eastmoney_hs"
	p.Gaps = append(p.Gaps, "涨跌停、连板和炸板按东方财富沪深行情池统计，读取于 "+alt.At.In(beijingLocation()).Format(time.TimeOnly))
}

package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// FetchCollectionSnapshot accepts only complete OHLC from the provider. Unlike the live
// display adapter, it never fills missing OHLC or substitutes the fetch time.
func (c *HithinkClient) FetchCollectionSnapshot(ctx context.Context, codes []string, stock bool, day string, now time.Time) (map[string]BarRecord, error) {
	return c.fetchStrictSnapshot(ctx, codes, stock, day, now, true)
}

// FetchIntradayIndexSnapshot preserves the supplier's timestamp and validated OHLC.
func (c *HithinkClient) FetchIntradayIndexSnapshot(ctx context.Context, codes []string, day string, now time.Time) (map[string]BarRecord, error) {
	return c.fetchStrictSnapshot(ctx, codes, false, day, now, false)
}

func (c *HithinkClient) fetchStrictSnapshot(ctx context.Context, codes []string, stock bool, day string, now time.Time, closing bool) (map[string]BarRecord, error) {
	path := "/api/a-share-index/prices/snapshot"
	if stock {
		path = "/api/a-share/prices/snapshot"
	}
	if len(codes) == 0 || len(codes) > 200 {
		return nil, errors.New("快照批次必须包含 1–200 个代码")
	}
	started := time.Now()
	data, err := c.Get(ctx, path, map[string]string{"thscodes": strings.Join(codes, ",")})
	if err != nil {
		return nil, err
	}
	var payload struct {
		Timestamp any              `json:"timestamp"`
		Item      []map[string]any `json:"item"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("快照解析: %w", err)
	}
	ms, ok := anyFloat(payload.Timestamp)
	if !ok || ms <= 0 || ms > float64(now.Add(time.Since(started)).UnixMilli()) {
		return nil, errors.New("快照缺少可信行情时点")
	}
	at := time.UnixMilli(int64(ms)).In(shanghaiLoc)
	if at.Format(time.DateOnly) != day || (at.Hour() >= 15) != closing {
		return nil, errors.New("快照不属于目标日指定交易阶段")
	}
	out := make(map[string]BarRecord, len(payload.Item))
	seen := make(map[string]bool, len(payload.Item))
	for _, row := range payload.Item {
		code := strings.ToUpper(strings.TrimSpace(anyStr(row["thscode"])))
		bar, valid := dailyProviderBar(row, day, "last_price", "none")
		if seen[code] {
			delete(out, code)
		} else if valid {
			if !closing {
				bar.Freq, bar.BarTime = "quote", at.Format(time.RFC3339Nano)
			}
			out[code] = bar
		}
		seen[code] = true
	}
	return out, nil
}

// FetchCollectionDay routes by the catalogue kind rather than treating a
// successful response from a different asset endpoint as the requested price basis.
func (c *HithinkClient) FetchCollectionDay(ctx context.Context, code, day string, stock bool, adjust string) (BarRecord, error) {
	start, err := shanghaiDateStartMs(day)
	if err != nil {
		return BarRecord{}, err
	}
	if !priceCodeRe.MatchString(code) || (stock && !aShareCodeRe.MatchString(code)) {
		return BarRecord{}, errors.New("行情代码与标的类型不匹配")
	}
	path := "/api/a-share-index/prices/historical"
	params := map[string]string{"thscode": code, "interval": "1d", "start": strconv.FormatInt(start, 10), "end": strconv.FormatInt(start+86400000-1, 10)}
	if stock {
		if adjust != "forward" && adjust != "none" {
			return BarRecord{}, errors.New("无效复权口径")
		}
		path = "/api/a-share/prices/historical"
		params["adjust"] = adjust
	} else {
		adjust = "none"
	}
	data, err := c.Get(ctx, path, params)
	if err != nil {
		return BarRecord{}, err
	}
	var payload struct {
		Item []map[string]any `json:"item"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return BarRecord{}, fmt.Errorf("历史日线解析: %w", err)
	}
	var out BarRecord
	for _, row := range payload.Item {
		ms, ok := anyFloat(row["date_ms"])
		if !ok || ms < float64(start) || ms >= float64(start+86400000) {
			continue
		}
		if codeInRow := anyStr(row["thscode"]); codeInRow != "" && codeInRow != code {
			continue
		}
		if bar, valid := dailyProviderBar(row, day, "close_price", adjust); valid {
			if out.BarDate != "" {
				return BarRecord{}, errors.New("目标交易日日线重复")
			}
			out = bar
		}
	}
	if out.BarDate == "" {
		return BarRecord{}, fmt.Errorf("%w：目标日无有效 %s 日线", ErrNoKline, adjust)
	}
	return out, nil
}

func dailyProviderBar(row map[string]any, day, closeKey, adjust string) (BarRecord, bool) {
	o, okO := anyFloat(row["open_price"])
	h, okH := anyFloat(row["high_price"])
	l, okL := anyFloat(row["low_price"])
	c, okC := anyFloat(row[closeKey])
	if !okO || !okH || !okL || !okC || l <= 0 || l > min(o, c) || h < max(o, c) {
		return BarRecord{}, false
	}
	b := BarRecord{Freq: "day", BarDate: day, BarTime: day + "T00:00:00Z", Open: o, High: h, Low: l, Close: c, Adjustment: adjust, Channel: "hithink", VolumeUnit: "股"}
	if n, ok := anyFloat(row["volume"]); ok && n >= 0 {
		b.Volume = &n
	}
	if n, ok := anyFloat(row["turnover"]); ok && n >= 0 {
		b.Turnover = &n
	}
	if n, ok := anyFloat(row["prev_price"]); ok && n > 0 {
		b.PrevClose = &n
	}
	return b, true
}

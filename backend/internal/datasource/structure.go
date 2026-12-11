package datasource

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
)

const structurePath = "/api/a-share/special-data/"

type StructureLimitPage struct {
	SourceTime time.Time
	Pages      int
	Total      int
	Items      []map[string]any
}

func (c *HithinkClient) FetchStructureLimitPage(ctx context.Context, kind, date string, page int) (StructureLimitPage, error) {
	var out StructureLimitPage
	if kind != "up" && kind != "down" && kind != "break" {
		return out, errors.New("未知涨跌停数据集")
	}
	ms, err := shanghaiDateStartMs(date)
	if err != nil {
		return out, errors.New("目标交易日无效")
	}
	const maxPages = 10_000
	if page < 1 || page > maxPages {
		return out, errors.New("涨跌停分页超出范围")
	}
	var data struct {
		Timestamp json.Number `json:"timestamp"`
		Paging    struct {
			Page  json.Number `json:"page"`
			Pages json.Number `json:"pages"`
			Total json.Number `json:"total"`
		} `json:"pagination"`
		Items []map[string]any `json:"item"`
	}
	err = c.getStructure(ctx, "limit-"+kind+"-pool", map[string]string{"date_ms": strconv.FormatInt(ms, 10), "page": strconv.Itoa(page), "size": "200"}, &data)
	if err != nil {
		return out, err
	}
	stamp, err := structureTime(data.Timestamp)
	if err != nil {
		return out, err
	}
	if echoed := stamp.In(shanghaiLoc).Format(time.DateOnly); echoed != date {
		return out, fmt.Errorf("扶摇涨跌停数据日 %s 与目标日 %s 不一致", echoed, date)
	}
	gotPage, e1 := strconv.Atoi(string(data.Paging.Page))
	pages, e2 := strconv.Atoi(string(data.Paging.Pages))
	total, e3 := strconv.Atoi(string(data.Paging.Total))
	empty := page == 1 && pages == 0 && total == 0 && len(data.Items) == 0
	if e1 != nil || e2 != nil || e3 != nil || data.Items == nil || gotPage != page || pages > maxPages || (!empty && pages < page) || total < len(data.Items) || len(data.Items) > 200 {
		return out, errors.New("扶摇涨跌停分页格式或回显无效")
	}
	return StructureLimitPage{stamp, pages, total, data.Items}, nil
}

type StructureLadder struct {
	SourceTime time.Time        `json:"-"`
	StartDate  string           `json:"-"`
	EndDate    string           `json:"-"`
	Window     map[string]any   `json:"window"`
	Items      []map[string]any `json:"item"`
}

func (c *HithinkClient) FetchStructureLadder(ctx context.Context, date string) (StructureLadder, error) {
	var data struct {
		StructureLadder
		Timestamp json.Number `json:"timestamp"`
	}
	if err := c.getStructure(ctx, "limit-up-ladder", nil, &data); err != nil {
		return StructureLadder{}, err
	}
	dates, _ := data.Window["date_list"].([]any)
	if len(dates) == 0 || data.Items == nil {
		return StructureLadder{}, errors.New("扶摇连板天梯格式无效")
	}
	data.EndDate = structureDate(dates[0])
	data.StartDate = structureDate(dates[len(dates)-1])
	if data.EndDate != date || data.StartDate == "" || data.StartDate > data.EndDate {
		return StructureLadder{}, errors.New("扶摇连板天梯窗口与目标日不一致")
	}
	// The ladder only serves the latest window, not an arbitrary historical date.
	for _, item := range data.Items {
		if _, ok := item["boards"].(map[string]any); structureDate(item["date"]) == date && ok {
			var err error
			data.SourceTime, err = structureTime(data.Timestamp)
			return data.StructureLadder, err
		}
	}
	return StructureLadder{}, errors.New("扶摇连板天梯缺少目标日")
}

func (c *HithinkClient) FetchStructureDragonTiger(ctx context.Context, kind, date string) (time.Time, []map[string]any, error) {
	var data struct {
		Timestamp json.Number      `json:"timestamp"`
		BoardType string           `json:"board_type"`
		TradeDate string           `json:"trade_date"`
		Stocks    []map[string]any `json:"stock_items"`
		Groups    []struct {
			Name *string          `json:"name"`
			Rows []map[string]any `json:"rows"`
		} `json:"hot_money_items"`
	}
	if err := c.getStructure(ctx, "dragon-tiger-list", map[string]string{"board_type": kind, "date": date}, &data); err != nil {
		return time.Time{}, nil, err
	}
	if data.BoardType != kind || data.TradeDate != date || data.Stocks == nil || data.Groups == nil {
		return time.Time{}, nil, errors.New("扶摇龙虎榜格式或回显无效")
	}
	stamp, err := structureTime(data.Timestamp)
	if err != nil {
		return time.Time{}, nil, err
	}
	if kind != "hot_money" {
		return stamp, data.Stocks, nil
	}
	var rows []map[string]any
	for _, group := range data.Groups {
		if group.Rows == nil {
			return time.Time{}, nil, errors.New("扶摇游资榜分组格式无效")
		}
		for _, row := range group.Rows {
			if row == nil {
				return time.Time{}, nil, errors.New("扶摇游资榜记录无效")
			}
			row["hot_money_name"] = group.Name
			rows = append(rows, row)
		}
	}
	return stamp, rows, nil
}

func (c *HithinkClient) getStructure(ctx context.Context, endpoint string, params map[string]string, out any) error {
	raw, err := c.Get(ctx, structurePath+endpoint, params)
	if err != nil {
		var broker *HithinkEnvelopeError
		if errors.As(err, &broker) {
			return fmt.Errorf("扶摇业务码 %d", broker.Code)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("扶摇请求或业务信封失败")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(out); err != nil {
		return errors.New("扶摇市场结构响应格式无效")
	}
	return nil
}

func structureTime(raw json.Number) (time.Time, error) {
	ms, err := raw.Int64()
	if err != nil || ms <= 0 || ms >= 253402300800000 {
		return time.Time{}, errors.New("扶摇市场结构缺有效时间戳")
	}
	return time.UnixMilli(ms).UTC(), nil
}

func structureDate(raw any) string {
	for _, layout := range []string{time.DateOnly, "20060102"} {
		if d, err := time.Parse(layout, fmt.Sprint(raw)); err == nil {
			return d.Format(time.DateOnly)
		}
	}
	return ""
}

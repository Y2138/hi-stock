package datasource

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ShfeNotFoundError indicates that SHFE returned HTTP 404 for the requested date (e.g. non-trading/holiday).
type ShfeNotFoundError struct {
	Date string
}

func (e *ShfeNotFoundError) Error() string {
	return fmt.Sprintf("上期所 %s 无可用数据（404）", e.Date)
}

// SHFEWeeklyInventory holds weekly warehouse inventory and warrant totals from SHFE.
type SHFEWeeklyInventory struct {
	ReportDate               string
	PublishedAt              string
	Inventory                float64
	PreviousInventory        float64
	WarehouseWarrant         float64
	PreviousWarehouseWarrant float64
	Unit                     string
	SourceURL                string
	RawSummary               map[string]any
}

var (
	shfeDateRe      = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	shfeUpdateRe    = regexp.MustCompile(`^(\d{8})\s+(\d{2}:\d{2}:\d{2})$`)
	shfeHTMLBrRe    = regexp.MustCompile(`(?i)<br\s*/?>`)
	shfeHTMLTagRe   = regexp.MustCompile(`<[^>]+>`)
	shfeTDRe        = regexp.MustCompile(`(?is)<td\b[^>]*>(.*?)</td>`)
	shfeSpecialTrRe = regexp.MustCompile(`(?is)<tr\b[^>]*special_row_type[^>]*>.*?</tr>`)
	shfeTotalTrRe   = regexp.MustCompile(`(?is)<tr\b[^>]*isTotal[^>]*>.*?</tr>`)
	shfeTableEndRe  = regexp.MustCompile(`(?i)</table>`)
)

func shfeInventoryNumber(raw any, field string) (float64, error) {
	s := strings.ReplaceAll(strings.TrimSpace(anyStr(raw)), ",", "")
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, fmt.Errorf("上期所库存字段 %s 非法", field)
	}
	return v, nil
}

func shfePublishedAt(reportDate string, updateDate any) string {
	s := strings.TrimSpace(anyStr(updateDate))
	if m := shfeUpdateRe.FindStringSubmatch(s); len(m) == 3 {
		d := m[1]
		return fmt.Sprintf("%s-%s-%sT%s+08:00", d[:4], d[4:6], d[6:8], m[2])
	}
	return reportDate + "T23:59:59+08:00"
}

func parseSHFEWeeklyInventoryJSON(body, reportDate, sourceURL, productCode, productName string) (*SHFEWeeklyInventory, error) {
	var payload map[string]any
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		return nil, fmt.Errorf("上期所库存周报 JSON 解析失败: %w", err)
	}
	echoedRaw := anyStr(payload["o_tradingday"])
	if echoedRaw == "" {
		echoedRaw = anyStr(payload["report_date"])
	}
	echoed := strings.ReplaceAll(echoedRaw, "-", "")
	if len(echoed) > 8 {
		echoed = echoed[:8]
	}
	compact := strings.ReplaceAll(reportDate, "-", "")
	if echoed != compact {
		if echoed == "" {
			echoed = "空"
		}
		return nil, fmt.Errorf("上期所库存周报日期回显不一致：%s", echoed)
	}
	cursorRaw, ok := payload["o_cursor"].([]any)
	if !ok {
		return nil, errors.New("上期所库存周报缺少o_cursor数组")
	}
	codeLower := strings.ToLower(productCode)
	namePrefix := strings.ToLower(productName) + "$$"
	var totalRow map[string]any
	for _, item := range cursorRaw {
		row, ok := item.(map[string]any)
		if !ok {
			continue
		}
		prod := strings.ToLower(strings.TrimSpace(anyStr(row["VARID"])))
		if prod == "" {
			prod = strings.ToLower(strings.TrimSpace(anyStr(row["VARNAME"])))
		}
		wh := strings.TrimSpace(anyStr(row["WHABBRNAME"]))
		if (prod == codeLower || strings.HasPrefix(prod, namePrefix)) && strings.HasPrefix(wh, "总计$$Total") {
			totalRow = row
			break
		}
	}
	if totalRow == nil {
		return nil, fmt.Errorf("上期所库存周报缺少%s总计行", productName)
	}
	inv, err := shfeInventoryNumber(totalRow["SPOTWGHTS"], "SPOTWGHTS")
	if err != nil {
		return nil, err
	}
	prevInv, err := shfeInventoryNumber(totalRow["PRESPOTWGHTS"], "PRESPOTWGHTS")
	if err != nil {
		return nil, err
	}
	wrt, err := shfeInventoryNumber(totalRow["WRTWGHTS"], "WRTWGHTS")
	if err != nil {
		return nil, err
	}
	prevWrt, err := shfeInventoryNumber(totalRow["PREWRTWGHTS"], "PREWRTWGHTS")
	if err != nil {
		return nil, err
	}
	return &SHFEWeeklyInventory{
		ReportDate:               reportDate,
		PublishedAt:              shfePublishedAt(reportDate, payload["update_date"]),
		Inventory:                inv,
		PreviousInventory:        prevInv,
		WarehouseWarrant:         wrt,
		PreviousWarehouseWarrant: prevWrt,
		Unit:                     "吨",
		SourceURL:                sourceURL,
		RawSummary: map[string]any{
			"issue_no":       payload["o_issueno"],
			"total_issue_no": payload["o_totalissueno"],
		},
	}, nil
}

func shfePlainText(html string) string {
	s := shfeHTMLBrRe.ReplaceAllString(html, " ")
	s = shfeHTMLTagRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "&nbsp;", " ")
	return strings.TrimSpace(s)
}

func parseSHFEWeeklyInventoryHTML(body, reportDate, sourceURL, productName string) (*SHFEWeeklyInventory, error) {
	if !strings.Contains(body, reportDate) {
		return nil, errors.New("上期所库存周报HTML日期回显不一致")
	}
	headerRe := regexp.MustCompile(`(?is)<tr\b[^>]*special_row_type[^>]*>.*?<div\b[^>]*class="cell"[^>]*>\s*` + regexp.QuoteMeta(productName) + `\s*</div>.*?</tr>`)
	loc := headerRe.FindStringIndex(body)
	if loc == nil {
		return nil, fmt.Errorf("上期所库存周报HTML缺少%s分区", productName)
	}
	after := body[loc[1]:]
	endIdx := len(after)
	if next := shfeSpecialTrRe.FindStringIndex(after); next != nil && next[0] < endIdx {
		endIdx = next[0]
	}
	if tbl := shfeTableEndRe.FindStringIndex(after); tbl != nil && tbl[0] < endIdx {
		endIdx = tbl[0]
	}
	section := after[:endIdx]

	var lastTotal []string
	for _, tr := range shfeTotalTrRe.FindAllString(section, -1) {
		matches := shfeTDRe.FindAllStringSubmatch(tr, -1)
		cells := make([]string, 0, len(matches))
		for _, m := range matches {
			cells = append(cells, shfePlainText(m[1]))
		}
		if len(cells) > 0 && cells[0] == "总计" {
			lastTotal = cells
		}
	}
	if len(lastTotal) < 5 {
		return nil, fmt.Errorf("上期所库存周报HTML缺少%s总计数值", productName)
	}
	prevInv, err := shfeInventoryNumber(lastTotal[1], "上周库存小计")
	if err != nil {
		return nil, err
	}
	prevWrt, err := shfeInventoryNumber(lastTotal[2], "上周期货库存")
	if err != nil {
		return nil, err
	}
	inv, err := shfeInventoryNumber(lastTotal[3], "本周库存小计")
	if err != nil {
		return nil, err
	}
	wrt, err := shfeInventoryNumber(lastTotal[4], "本周期货库存")
	if err != nil {
		return nil, err
	}
	return &SHFEWeeklyInventory{
		ReportDate:               reportDate,
		PublishedAt:              reportDate + "T23:59:59+08:00",
		Inventory:                inv,
		PreviousInventory:        prevInv,
		WarehouseWarrant:         wrt,
		PreviousWarehouseWarrant: prevWrt,
		Unit:                     "吨",
		SourceURL:                sourceURL,
		RawSummary:               map[string]any{"format": "html"},
	}, nil
}

// FetchSHFEWeeklyInventory fetches SHFE weekly inventory for a product, trying JSON first
// and falling back to official HTML when JSON returns 404.
func FetchSHFEWeeklyInventory(ctx context.Context, client *http.Client, reportDate, productCode, productName string) (*SHFEWeeklyInventory, error) {
	if !shfeDateRe.MatchString(reportDate) {
		return nil, fmt.Errorf("报告日期格式非法：%s", reportDate)
	}
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	compact := strings.ReplaceAll(reportDate, "-", "")
	fetchText := func(targetURL string) (int, string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return 0, "", err
		}
		req.Header.Set("User-Agent", "Mozilla/5.0")
		resp, err := client.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if err != nil {
			return resp.StatusCode, "", err
		}
		return resp.StatusCode, string(raw), nil
	}

	jsonURL := fmt.Sprintf("https://www.shfe.com.cn/data/tradedata/future/weeklydata/%sweeklystock.dat", compact)
	status, body, err := fetchText(jsonURL)
	if err != nil {
		return nil, err
	}
	if status == http.StatusOK {
		return parseSHFEWeeklyInventoryJSON(body, reportDate, jsonURL, productCode, productName)
	}
	if status != http.StatusNotFound {
		return nil, fmt.Errorf("上期所库存周报 HTTP %d", status)
	}

	htmlURL := fmt.Sprintf("https://www.shfe.com.cn/data/tradedata/future/stockdata/weeklystock_%s/ZH/all.html", compact)
	status, body, err = fetchText(htmlURL)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, &ShfeNotFoundError{Date: reportDate}
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("上期所库存周报 HTTP %d", status)
	}
	return parseSHFEWeeklyInventoryHTML(body, reportDate, htmlURL, productName)
}

// FetchSHFECopperWeeklyInventory is a convenience wrapper for SHFE copper (CU / 铜) weekly inventory.
func FetchSHFECopperWeeklyInventory(ctx context.Context, client *http.Client, reportDate string) (*SHFEWeeklyInventory, error) {
	return FetchSHFEWeeklyInventory(ctx, client, reportDate, "CU", "铜")
}

// CoastalPowerCoalPoint holds coastal 6-power-plant coal inventory, daily consumption, and available days.
type CoastalPowerCoalPoint struct {
	Date                              string
	InventoryTenThousandTonnes        float64
	DailyConsumptionTenThousandTonnes float64
	AvailableDays                     float64
}

const defaultJin10EnergyURL = "https://cdn.jin10.com/dc/reports/dc_qihuo_energy_report_all.js"

// FetchCoastalPowerCoalHistory fetches Jin10's public coastal power-plant coal archive.
func FetchCoastalPowerCoalHistory(ctx context.Context, client *http.Client, endpoint string) ([]CoastalPowerCoalPoint, error) {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	if strings.TrimSpace(endpoint) == "" {
		now := time.Now().UnixMilli()
		endpoint = fmt.Sprintf("%s?v=%d&_=%d", defaultJin10EnergyURL, now, now+90)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Accept", "application/javascript,text/plain,*/*")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("沿海六大电厂归档 HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	text := string(raw)
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start < 0 || end <= start {
		return nil, errors.New("沿海六大电厂归档不是预期JS对象")
	}
	var payload struct {
		Kinds []any `json:"kinds"`
		List  []struct {
			Date  any            `json:"date"`
			Datas map[string]any `json:"datas"`
		} `json:"list"`
	}
	if err := json.Unmarshal([]byte(text[start:end+1]), &payload); err != nil {
		return nil, fmt.Errorf("沿海六大电厂归档解析失败: %w", err)
	}
	if payload.Kinds == nil || payload.List == nil {
		return nil, errors.New("沿海六大电厂归档结构异常")
	}

	compactRe := regexp.MustCompile(`^\d{8}$`)
	rows := make([]CoastalPowerCoalPoint, 0, len(payload.List))
	for _, item := range payload.List {
		compact := strings.TrimSpace(anyStr(item.Date))
		if !compactRe.MatchString(compact) || item.Datas == nil {
			continue
		}
		vals, ok := item.Datas["沿海六大电厂库存动态报告"].([]any)
		if !ok || len(vals) < 3 {
			continue
		}
		inv, ok1 := anyFloat(vals[0])
		cons, ok2 := anyFloat(vals[1])
		days, ok3 := anyFloat(vals[2])
		if !ok1 || !ok2 || !ok3 || inv < 0 || cons < 0 || days < 0 {
			return nil, errors.New("沿海六大电厂字段非法")
		}
		rows = append(rows, CoastalPowerCoalPoint{
			Date:                              fmt.Sprintf("%s-%s-%s", compact[:4], compact[4:6], compact[6:8]),
			InventoryTenThousandTonnes:        inv,
			DailyConsumptionTenThousandTonnes: cons,
			AvailableDays:                     days,
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Date < rows[j].Date })
	if len(rows) < 100 {
		return nil, errors.New("沿海六大电厂归档有效记录不足")
	}
	return rows, nil
}

// MacroHistoricalPublicationLagDays is the conservative publication lag (month-end + 45 days)
// used for historical OECD CLI backfill to prevent look-ahead bias.
const MacroHistoricalPublicationLagDays = 45

const defaultOECDCopperCLIURL = "https://sdmx.oecd.org/public/rest/data/OECD.SDD.STES,DSD_STES@DF_CLI,4.1/.M.LI...AA...H?startPeriod=2014-01&dimensionAtObservation=AllDimensions"

// CopperMacroPoint represents a single OECD CLI monthly observation for G7 or China.
type CopperMacroPoint struct {
	SeriesKey string // oecd.g7.cli | oecd.chn.cli
	Period    string // YYYY-MM
	Value     float64
}

// FetchOECDCopperMacroCLI fetches and parses OECD G7 and China CLI monthly CSV observations.
func FetchOECDCopperMacroCLI(ctx context.Context, client *http.Client, endpoint string) ([]CopperMacroPoint, error) {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	if strings.TrimSpace(endpoint) == "" {
		endpoint = defaultOECDCopperCLIURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/csv")
	req.Header.Set("User-Agent", "hi-stock/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("OECD CLI HTTP %d", resp.StatusCode)
	}
	r := csv.NewReader(io.LimitReader(resp.Body, 16<<20))
	records, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("OECD CLI CSV 解析失败: %w", err)
	}
	if len(records) < 2 {
		return nil, errors.New("OECD CLI CSV 为空")
	}
	idx := make(map[string]int, len(records[0]))
	for i, h := range records[0] {
		idx[strings.TrimSpace(h)] = i
	}
	refIdx, okRef := idx["REF_AREA"]
	timeIdx, okTime := idx["TIME_PERIOD"]
	valIdx, okVal := idx["OBS_VALUE"]
	if !okRef || !okTime || !okVal {
		return nil, errors.New("OECD CLI CSV 缺少必要列(REF_AREA/TIME_PERIOD/OBS_VALUE)")
	}
	periodRe := regexp.MustCompile(`^\d{4}-\d{2}$`)
	var out []CopperMacroPoint
	for _, row := range records[1:] {
		if len(row) <= max(refIdx, max(timeIdx, valIdx)) {
			continue
		}
		var seriesKey string
		switch strings.TrimSpace(row[refIdx]) {
		case "G7":
			seriesKey = "oecd.g7.cli"
		case "CHN":
			seriesKey = "oecd.chn.cli"
		default:
			continue
		}
		period := strings.TrimSpace(row[timeIdx])
		if !periodRe.MatchString(period) {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(row[valIdx]), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		out = append(out, CopperMacroPoint{SeriesKey: seriesKey, Period: period, Value: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SeriesKey != out[j].SeriesKey {
			return out[i].SeriesKey < out[j].SeriesKey
		}
		return out[i].Period < out[j].Period
	})
	return out, nil
}

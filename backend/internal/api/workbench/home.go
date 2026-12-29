package workbench

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/httpserver"
)

var requiredIndexCodes = []string{"000001.SH", "000300.SH", "000852.SH"}
var auxIndexCodes = []string{"000016.SH", "000688.SH", "000905.SH", "399001.SZ", "399006.SZ"}
var homeIndexCodes = []string{"000001.SH", "000300.SH", "399006.SZ", "000688.SH"}

// Package-level hooks for deterministic unit testing without altering Workbench's public API.
var relayIndexQuotesFn = datasource.RelayIndexQuotes
var homeIndexMinutesFn = datasource.TencentIndexMinutes
var homeNowFunc func() time.Time

func (w *Workbench) homeNow() time.Time {
	if homeNowFunc != nil {
		return homeNowFunc()
	}
	return w.now()
}

type homeBlockStatus struct {
	State   string  `json:"state"`
	Message *string `json:"message"`
}

type homeIndexPoint struct {
	At    string  `json:"at"`
	Price float64 `json:"price"`
}

type homeIndexCoverage struct {
	Bars    int    `json:"bars"`
	FirstAt string `json:"first_at"`
	LastAt  string `json:"last_at"`
	Breaks  int    `json:"breaks"`
}

type homeIndexView struct {
	Code          string             `json:"code"`
	Name          string             `json:"name"`
	Price         *float64           `json:"price"`
	ChangePct     *float64           `json:"change_pct"`
	BarDate       *string            `json:"bar_date"`
	AsOf          *string            `json:"as_of"`
	FetchedAt     *string            `json:"fetched_at"`
	PriceSource   *string            `json:"price_source"`
	QuoteProvider string             `json:"quote_provider,omitempty"`
	ChartProvider string             `json:"chart_provider,omitempty"`
	Points        []homeIndexPoint   `json:"points"`
	Segments      [][]homeIndexPoint `json:"segments"`
	Freq          *string            `json:"freq"`
	Coverage      *homeIndexCoverage `json:"coverage"`
	Gap           *string            `json:"gap"`
}

type homeIndexBoardView struct {
	Indices       []homeIndexView       `json:"indices"`
	MainIndexCode *string               `json:"main_index_code"`
	Refresh       bool                  `json:"refresh_indices"`
	Status        homeBlockStatus       `json:"status"`
	RelayMeta     *datasource.RelayMeta `json:"relay_meta,omitempty"`
}

type indexCoverageRow struct {
	Code     string   `json:"code"`
	Name     *string  `json:"name"`
	Required bool     `json:"required"`
	HasBar   bool     `json:"has_bar"`
	Close    *float64 `json:"close"`
	Turnover *float64 `json:"turnover"`
}

type dateCoverageRow struct {
	TargetDate      string   `json:"target_date"`
	PrevOpenDate    *string  `json:"prev_open_date"`
	IsOpen          bool     `json:"is_open"`
	Universe        int      `json:"universe"`
	ValidBars       int      `json:"valid_bars"`
	Comparable      int      `json:"comparable"`
	TurnoverValid   int      `json:"turnover_valid"`
	ValidRatio      float64  `json:"valid_ratio"`
	ComparableRatio float64  `json:"comparable_ratio"`
	TurnoverRatio   float64  `json:"turnover_ratio"`
	TurnoverSum     *float64 `json:"turnover_sum"`
}

type readinessReport struct {
	Status             string             `json:"status"`
	BlockedAt          *string            `json:"blocked_at"`
	CoverageApplicable bool               `json:"coverage_applicable"`
	CheckedAt          string             `json:"checked_at"`
	TargetDate         *string            `json:"target_date"`
	PrevOpenDate       *string            `json:"prev_open_date"`
	Coverage           *dateCoverageRow   `json:"coverage"`
	Indices            []indexCoverageRow `json:"indices"`
	Threshold          float64            `json:"threshold"`
	Gaps               []string           `json:"gaps"`
	Notes              []string           `json:"notes"`
}

type indexBoardQuote struct {
	Code      string   `json:"code"`
	Name      string   `json:"name"`
	Required  bool     `json:"required"`
	Close     *float64 `json:"close"`
	PrevClose *float64 `json:"prev_close"`
	Change    *float64 `json:"change"`
	ChangePct *float64 `json:"change_pct"`
	Status    string   `json:"status"`
}

type indexBoardResponse struct {
	TargetDate   *string           `json:"target_date"`
	PrevOpenDate *string           `json:"prev_open_date"`
	Indices      []indexBoardQuote `json:"indices"`
}

func (w *Workbench) instance(_ http.ResponseWriter, _ *http.Request) (any, error) {
	readOnly := false
	mode := "takeover"
	reason := ""
	if strings.EqualFold(strings.TrimSpace(getenv("WORKBENCH_MODE")), "readonly") || getenv("WORKBENCH_READONLY") == "1" {
		readOnly = true
		mode = "readonly"
		reason = "工作台处于只读模式"
	}
	declared := strings.ToLower(strings.TrimSpace(getenv("WORKBENCH_SCHEDULER")))
	running := !readOnly && declared != "off"
	if w.CronEnabled != nil {
		running = !readOnly && *w.CronEnabled
	}
	schedulerReason := "本地调度在运行，按任务目录领取任务"
	if readOnly {
		schedulerReason = "只读实例不启动调度器"
	} else if !running {
		schedulerReason = "定时调度已关闭"
	}
	return map[string]any{
		"service":            "asset-allocation",
		"pid":                processID(),
		"database":           "oltp.db",
		"database_oid":       nil,
		"server_addr":        nil,
		"server_port":        nil,
		"server_version":     "SQLite WAL + DuckDB",
		"identity_pinned":    nil,
		"mode":               mode,
		"takeover_declared":  nil,
		"takeover_confirmed": !readOnly,
		"write_enabled":      !readOnly,
		"can_write":          !readOnly,
		"write_code":         nil,
		"write_reason":       nilIfEmpty(reason),
		"write_capabilities": []string{"plan", "collect", "settings", "export"},
		"read_only":          readOnly,
		"scheduler": map[string]any{
			"running":  running,
			"declared": nilIfEmpty(declared),
			"reason":   schedulerReason,
		},
	}, nil
}

func (w *Workbench) homeReadDate(query string) (string, bool, error) {
	today := beijingDate(w.homeNow())
	day := strings.TrimSpace(query)
	if day == "" {
		return today, false, nil
	}
	if !validDate(day) || day > today {
		return "", false, httpserver.BadRequest("请选择北京时间今天或更早的有效日期")
	}
	return day, day < today, nil
}

func isForceRefreshQuery(r *http.Request) bool {
	if r == nil {
		return false
	}
	v := strings.TrimSpace(r.URL.Query().Get("refresh"))
	return v == "1" || strings.EqualFold(v, "true")
}

func (w *Workbench) homeIndices(_ http.ResponseWriter, r *http.Request) (any, error) {
	day, _, err := w.homeReadDate(r.URL.Query().Get("date"))
	if err != nil {
		return nil, err
	}
	view, err := w.buildHomeIndexBoard(r.Context(), day, isForceRefreshQuery(r))
	if err != nil {
		return nil, err
	}
	return view, nil
}

func (w *Workbench) homeBriefing(_ http.ResponseWriter, r *http.Request) (any, error) {
	ctx := r.Context()
	day, historical, err := w.homeReadDate(r.URL.Query().Get("date"))
	if err != nil {
		return nil, err
	}
	indexView, indexErr := w.buildHomeIndexBoard(ctx, day, isForceRefreshQuery(r))
	if indexErr != nil {
		names := indexNames(homeIndexCodes)
		empty := make([]homeIndexView, 0, len(homeIndexCodes))
		for _, code := range homeIndexCodes {
			empty = append(empty, emptyHomeIndex(code, names[code], "行情区暂不可用"))
		}
		msg := "行情区读取失败，可稍后重试"
		indexView = homeIndexBoardView{
			Indices: empty,
			Refresh: !historical && isIndexRefreshWindow(w.homeNow()),
			Status:  homeBlockStatus{State: "error", Message: &msg},
		}
	}
	latestMarket, latestFailure, marketErr := w.readLatestMarket(ctx, day, historical)
	newsBias, newsErr := w.readHomeNewsBias(ctx, day, historical)
	if newsErr != nil {
		newsBias = map[string]any{
			"label": "未知", "as_of": nil, "summary": nil, "target_date": nil,
			"stale": true, "previous": nil,
		}
	}
	sectorToday, sectorErr := w.readHomeSectorToday(ctx, day)
	recap, recapErr := w.readHomeRecap(ctx, day)
	poolReview, poolErr := w.readHomePoolReview(ctx, day)
	watchResearch, watchErr := w.readHomeWatchResearch(ctx, day)

	sectorErrMsg := "今日关注板块读取失败，可稍后重试"
	if historical {
		sectorErrMsg = "所选日关注板块读取失败，可稍后重试"
	}
	blocks := map[string]homeBlockStatus{
		"market":         blockStateWithMessage(latestMarket == nil, marketErr, "报告区读取失败，可稍后重试"),
		"indices":        indexView.Status,
		"news":           blockStateWithMessage(newsBias["as_of"] == nil, newsErr, "消息区读取失败，可稍后重试"),
		"sector_today":   blockStateWithMessage(sectorToday == nil || sectorToday["branches_done"] == nil, sectorErr, sectorErrMsg),
		"recap":          blockStateWithMessage(recap == nil || asString(recap["status"]) != "published", recapErr, "复盘读取失败，可稍后重试"),
		"pool_review":    blockStateWithMessage(poolReview == nil || poolReview["counts"] == nil, poolErr, "关注池复核读取失败，可稍后重试"),
		"watch_research": blockStateWithMessage(watchResearch == nil || watchResearch["reports"] == nil, watchErr, "自选研究读取失败，可稍后重试"),
	}
	return map[string]any{
		"generated_at":    nowISO(w.now()),
		"view_date":       day,
		"historical":      historical,
		"blocks":          blocks,
		"indices":         indexView.Indices,
		"main_index_code": indexView.MainIndexCode,
		"refresh_indices": indexView.Refresh,
		"latest_market":   latestMarket,
		"latest_failure":  latestFailure,
		"news_bias":       newsBias,
		"quick_entries": []map[string]string{
			{"key": "expectation", "label": "大盘结论", "to": "/expectation", "hint": "按批次读结论与缺项 →"},
			{"key": "sectors", "label": "板块分析", "to": "/sectors", "hint": "各派别结论与候选 →"},
			{"key": "pool", "label": "关注池", "to": "/pool", "hint": "进入关注池 →"},
			{"key": "news", "label": "市场消息", "to": "/news", "hint": "打开完整市场消息流 →"},
		},
		"sector_today": sectorToday,
		"daily_results": map[string]any{
			"recap":          recap,
			"pool_review":    poolReview,
			"watch_research": watchResearch,
		},
	}, nil
}

func currentHomeQuote(q datasource.SnapshotQuote, now time.Time) bool {
	at := time.UnixMilli(q.TimestampMs).In(beijingLocation())
	if !q.TimestampKnown || !(q.Close > 0) || at.After(now) || beijingDate(at) != beijingDate(now) || (q.TradeDate != "" && q.TradeDate != beijingDate(now)) {
		return false
	}
	if pulsePhase(now) == 2 {
		return pulsePhase(at) == 2
	}
	return pulsePhase(at) == pulsePhase(now) && now.Sub(at) < 3*time.Minute
}

func (w *Workbench) buildHomeIndexBoard(ctx context.Context, day string, forceRefresh bool) (homeIndexBoardView, error) {
	now := w.homeNow()
	today := beijingDate(now)
	historical := day < today
	names := indexNames(homeIndexCodes)
	var barDate sql.NullString
	args := anyArgs(homeIndexCodes)
	args = append(args, anyArgs(homeIndexCodes)...)
	args = append(args, day)
	err := w.store.OLAP.DB.QueryRowContext(ctx, `SELECT CAST(MAX(d) AS VARCHAR) FROM (
		SELECT b.bar_date AS d FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
		 WHERE i.code IN (`+placeholderList(len(homeIndexCodes))+`) AND b.freq = 'day' AND b.close > 0
		UNION ALL
		SELECT b.bar_date AS d FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
		 WHERE i.code IN (`+placeholderList(len(homeIndexCodes))+`) AND b.freq IN ('30m','60m') AND b.close > 0
		) s WHERE s.d <= CAST(? AS DATE)`, args...).Scan(&barDate)
	if err != nil {
		return homeIndexBoardView{}, err
	}
	inRefreshWindow := isIndexRefreshWindow(now)
	afterClose := !now.Before(beijingInstant(today, "15:00"))
	view := homeIndexBoardView{Indices: []homeIndexView{}, Refresh: !historical && inRefreshWindow}

	hasTodayDayBar := false
	if day == today && barDate.Valid && barDate.String == today {
		var cnt int
		if qErr := w.store.OLAP.DB.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM market_bar b JOIN market_instrument i ON i.id = b.instrument_id
			 WHERE i.code IN (`+placeholderList(len(homeIndexCodes))+`) AND b.freq = 'day' AND b.close > 0 AND b.bar_date = CAST(? AS DATE)`,
			append(anyArgs(homeIndexCodes), today)...).Scan(&cnt); qErr == nil {
			hasTodayDayBar = cnt > 0
		}
	}

	shouldRelay := day == today && (inRefreshWindow || (afterClose && (!barDate.Valid || barDate.String < today || !hasTodayDayBar)))
	live := map[string]datasource.SnapshotQuote{}
	var relayMeta *datasource.RelayMeta
	relayFallback := false
	var minuteRows map[string]datasource.IndexMinutes
	usedTencent := map[string]bool{}
	trading := day == today && inRefreshWindow
	if trading {
		if open, _ := w.duckTradingDayOpen(ctx, today); open != nil && !*open {
			trading = false
			shouldRelay = false
			view.Refresh = false
		}
	}
	if shouldRelay {
		var minutes chan map[string]datasource.IndexMinutes
		if trading {
			minutes = make(chan map[string]datasource.IndexMinutes, 1)
			go func() { minutes <- homeIndexMinutesFn(ctx, homeIndexCodes, forceRefresh) }()
		}
		relayRes := relayIndexQuotesFn(ctx, w.store, homeIndexCodes, forceRefresh)
		if trading {
			minuteRows = <-minutes
			now = w.homeNow()
			// Never let a missing intraday quote silently choose the previous day's bars.
			barDate = sql.NullString{String: today, Valid: true}
		}
		metaCopy := relayRes.Meta
		relayMeta = &metaCopy
		openAt := beijingInstant(today, "09:30")
		for code, q := range relayRes.Items {
			if trading && !currentHomeQuote(q, now) {
				continue
			}
			if q.Close <= 0 {
				continue
			}
			if q.TradeDate != "" && q.TradeDate != today {
				continue
			}
			validToday := q.TradeDate == today
			if !validToday && q.TimestampKnown && q.TimestampMs > 0 {
				at := time.UnixMilli(q.TimestampMs)
				if !at.Before(openAt) && !at.After(now.Add(5*time.Minute)) {
					validToday = true
				}
			}
			if validToday {
				live[code] = q
			}
		}
		for code, row := range minuteRows {
			if !currentHomeQuote(row.Quote, now) {
				continue
			}
			// During lunch the provider refreshes its snapshot clock while the
			// last completed trading minute remains 11:30. Prefer that actual bar.
			if pulsePhase(now) == 2 && len(row.Points) > 0 {
				last := row.Points[len(row.Points)-1]
				if last.At.Equal(beijingInstant(today, "11:30")) && last.Price > 0 {
					q := row.Quote
					q.TimestampMs, q.Close = last.At.UnixMilli(), last.Price
					live[code], usedTencent[code] = q, true
					continue
				}
			}
			if q, ok := live[code]; !ok || (relayRes.Meta.Freshness == datasource.FreshnessFallback && row.Quote.TimestampMs > q.TimestampMs) {
				live[code] = row.Quote
				usedTencent[code] = true
			}
		}
		if len(live) > 0 {
			barDate = sql.NullString{String: today, Valid: true}
		} else if relayRes.Meta.Freshness == datasource.FreshnessFallback || relayRes.Meta.Warning != "" || len(relayRes.Items) == 0 {
			relayFallback = true
		}
	}
	view.RelayMeta = relayMeta

	if historical && barDate.String != day {
		barDate = sql.NullString{}
	}
	if !barDate.Valid || barDate.String == "" {
		for _, code := range homeIndexCodes {
			view.Indices = append(view.Indices, emptyHomeIndex(code, names[code], "暂无可用收盘行情"))
		}
		status := homeBlockStatus{State: "empty"}
		if relayFallback {
			msg := "实时行情中转暂不可用，且本地暂无可用收盘行情"
			if relayMeta != nil && relayMeta.Warning != "" {
				msg = msg + "（" + relayMeta.Warning + "）"
			}
			status.Message = &msg
		}
		view.Status = status
		return view, nil
	}
	targetDate := barDate.String
	prevOpen, err := w.duckPrevOpenDay(ctx, targetDate)
	if err != nil {
		return view, err
	}
	board, err := w.readIndexBoard(ctx, targetDate)
	if err != nil {
		return view, err
	}
	bars, err := w.duckBars(ctx, homeIndexCodes, []string{"day", "5m", "30m", "60m"}, targetDate, targetDate)
	if err != nil {
		return view, err
	}
	prevBars, err := w.duckBars(ctx, homeIndexCodes, []string{"day"}, prevOpen, prevOpen)
	if err != nil {
		return view, err
	}
	daily := map[string]marketBarRow{}
	prevClose := map[string]*float64{}
	intraday := map[string]map[string][]marketBarRow{}
	for _, bar := range bars {
		switch bar.Freq {
		case "day":
			if bar.Date == targetDate {
				daily[bar.Code] = bar
			}
		case "5m", "30m", "60m":
			if bar.Date != targetDate {
				continue
			}
			if intraday[bar.Code] == nil {
				intraday[bar.Code] = map[string][]marketBarRow{}
			}
			intraday[bar.Code][bar.Freq] = append(intraday[bar.Code][bar.Freq], bar)
		}
	}
	for _, bar := range prevBars {
		if bar.Date == prevOpen {
			prevClose[bar.Code] = bar.Close
		}
	}
	quoteByCode := map[string]indexBoardQuote{}
	for _, quote := range board.Indices {
		quoteByCode[quote.Code] = quote
	}
	closeReady := historical || !now.Before(beijingInstant(targetDate, "15:00"))
	var mainCode string
	for _, code := range homeIndexCodes {
		quote := quoteByCode[code]
		name := names[code]
		if quote.Name != "" {
			name = quote.Name
		}
		row := daily[code]
		freq := ""
		for _, candidate := range []string{"5m", "30m", "60m"} {
			if len(intraday[code][candidate]) > 0 {
				freq = candidate
				break
			}
		}
		pointRows := intraday[code][freq]
		sort.Slice(pointRows, func(i, j int) bool { return pointRows[i].BarTime.Before(pointRows[j].BarTime) })
		points := []homeIndexPoint{}
		seenClock := map[string]bool{}
		stepMinutes := 0
		if freq != "" {
			_, _ = fmt.Sscanf(freq, "%dm", &stepMinutes)
		}
		if stepMinutes <= 0 {
			stepMinutes = 5
		}
		var firstBarOpen *float64
		for _, point := range pointRows {
			if point.Close == nil || *point.Close <= 0 || point.BarTime.IsZero() || (trading && point.BarTime.After(now)) {
				continue
			}
			at := point.BarTime.In(beijingLocation()).Format("15:04")
			if !inTradingClock(at) || seenClock[at] {
				continue
			}
			if len(points) == 0 && point.Open != nil && *point.Open > 0 {
				firstBarOpen = point.Open
			}
			seenClock[at] = true
			points = append(points, homeIndexPoint{At: at, Price: *point.Close})
		}
		if len(points) > 0 && !seenClock["09:30"] {
			if firstMin, ok := clockMinutes(points[0].At); ok && firstMin == 570+stepMinutes {
				openPrice := firstBarOpen
				if openPrice == nil && row.Open != nil && *row.Open > 0 {
					openPrice = row.Open
				}
				if openPrice != nil && *openPrice > 0 {
					points = append([]homeIndexPoint{{At: "09:30", Price: *openPrice}}, points...)
				}
			}
		}
		chartProvider := "local"
		liveQuote, hasLive := live[code]
		if series, ok := minuteRows[code]; ok && currentHomeQuote(series.Quote, now) && hasLive {
			var minutes []homeIndexPoint
			for _, p := range series.Points {
				if p.At.UnixMilli() > liveQuote.TimestampMs {
					break
				}
				minutes = append(minutes, homeIndexPoint{At: p.At.In(beijingLocation()).Format("15:04"), Price: p.Price})
			}
			if len(minutes) > 0 && (len(points) == 0 || minutes[len(minutes)-1].At >= points[len(points)-1].At) {
				points, stepMinutes, freq, chartProvider = minutes, 1, "1m", "tencent"
			}
		}
		if len(points) == 0 {
			chartProvider = ""
		}
		segments := splitHomePoints(points, stepMinutes)
		pc := prevClose[code]
		if pc == nil {
			pc = quote.PrevClose
		}
		var price *float64
		priceSource := ""
		var asOf *string
		var fetchedAt *string
		usedLive := false
		switch {
		case closeReady && quote.Close != nil:
			price = quote.Close
			priceSource = "close"
			value := targetDate + "T15:00:00+08:00"
			asOf = &value
			if row.FetchedAt != "" {
				value = row.FetchedAt
				fetchedAt = &value
			}
		case hasLive && (len(points) == 0 || !liveQuote.TimestampKnown || !time.UnixMilli(liveQuote.TimestampMs).Before(beijingInstant(targetDate, points[len(points)-1].At))):
			usedLive = true
			p := liveQuote.Close
			price = &p
			if liveQuote.TimestampKnown && liveQuote.TimestampMs > 0 {
				snapAt := time.UnixMilli(liveQuote.TimestampMs).In(beijingLocation())
				at := snapAt.Format(time.RFC3339)
				if trading && pulsePhase(now) == 2 {
					at = beijingInstant(today, "11:30").Format(time.RFC3339)
				}
				asOf = &at
				if closeReady && !snapAt.Before(beijingInstant(targetDate, "15:00")) {
					priceSource = "close"
				} else {
					priceSource = "quote"
				}
			} else if closeReady {
				priceSource = "close"
				at := targetDate + "T15:00:00+08:00"
				asOf = &at
			} else {
				priceSource = "quote"
				at := now.In(beijingLocation()).Format(time.RFC3339)
				asOf = &at
			}
			if usedTencent[code] {
				fetchedAt = stringPtr(minuteRows[code].Fetched.Format(time.RFC3339))
			} else if relayMeta != nil && relayMeta.FetchedAt != "" {
				fa := relayMeta.FetchedAt
				fetchedAt = &fa
			}
			if pc == nil && liveQuote.PrevClose != nil && *liveQuote.PrevClose > 0 {
				pc = liveQuote.PrevClose
			}
		case len(points) > 0:
			value := points[len(points)-1].Price
			price = &value
			priceSource = "intraday"
			valueAt := points[len(points)-1].At
			asOf = &valueAt
			if trading {
				asOf = stringPtr(beijingInstant(targetDate, valueAt).Format(time.RFC3339))
			}
			for _, last := range pointRows {
				if last.BarTime.In(beijingLocation()).Format("15:04") == valueAt && last.FetchedAt != "" {
					fetchedAt = stringPtr(last.FetchedAt)
					break
				}
			}
		case quote.Close != nil && !trading:
			price = quote.Close
			priceSource = "day"
			value := targetDate + "T15:00:00+08:00"
			asOf = &value
		}
		var changePct *float64
		if price != nil && pc != nil && *pc > 0 {
			value := round2((*price / *pc - 1) * 100)
			changePct = &value
		}
		var coverage *homeIndexCoverage
		if len(points) > 0 {
			coverage = &homeIndexCoverage{
				Bars: len(points), FirstAt: points[0].At,
				LastAt: points[len(points)-1].At,
				Breaks: maxInt(len(segments)-1, 0),
			}
		}
		gapText := ""
		provider := "local"
		if usedLive {
			provider = "hithink"
		}
		if usedTencent[code] && usedLive {
			provider = "tencent"
		}
		if price == nil {
			provider = ""
			gapText = fmt.Sprintf("无 %s 行情", targetDate)
		} else if trading && !usedLive {
			gapText = "实时快照缺失，仅显示当日已采集分时"
		} else if usedTencent[code] && len(points) == 0 {
			gapText = "腾讯快照可用，暂无分时曲线"
		} else if usedLive && len(points) == 0 {
			if closeReady && priceSource == "close" {
				gapText = "收盘快照（实时中转）"
			} else {
				gapText = "实时快照（实时中转），暂无分时曲线"
			}
		} else if len(points) == 0 && priceSource == "intraday" {
			gapText = "实时快照可用，暂无分时曲线"
		} else if len(points) == 0 {
			gapText = "无当日分时，按日线展示"
		} else if len(segments) > 1 {
			gapText = fmt.Sprintf("分时中间缺 %d 段，缺段不连线", len(segments)-1)
		}
		item := homeIndexView{
			QuoteProvider: provider, ChartProvider: chartProvider,
			Code: code, Name: name, Price: price, ChangePct: changePct,
			BarDate: &targetDate, AsOf: asOf, FetchedAt: fetchedAt,
			PriceSource: nilIfEmptyPtr(priceSource), Points: points, Segments: segments,
			Freq: nilIfEmptyPtr(freq), Coverage: coverage, Gap: nilIfEmptyPtr(gapText),
		}
		view.Indices = append(view.Indices, item)
		if mainCode == "" && len(points) > 0 {
			mainCode = code
		}
	}
	if mainCode == "" && historical {
		for _, item := range view.Indices {
			if item.Price != nil {
				mainCode = item.Code
				break
			}
		}
	}
	if mainCode != "" {
		view.MainIndexCode = &mainCode
	}
	if allHomePricesNil(view.Indices) {
		view.Status = homeBlockStatus{State: "empty"}
	} else {
		view.Status = homeBlockStatus{State: "ok"}
	}
	if trading && len(live) < len(homeIndexCodes) {
		view.Status.Message = stringPtr(fmt.Sprintf("%d 个指数缺当日实时快照，未用昨收替代", len(homeIndexCodes)-len(live)))
	} else if len(usedTencent) > 0 {
		view.Status.Message = stringPtr(fmt.Sprintf("%d 个指数使用腾讯实时行情", len(usedTencent)))
	} else if relayFallback {
		msg := fmt.Sprintf("实时行情中转不可用，已回退至 %s 本地收盘数据", targetDate)
		if relayMeta != nil && relayMeta.Warning != "" {
			msg = msg + "（" + relayMeta.Warning + "）"
		}
		view.Status.Message = &msg
	}
	return view, nil
}

func emptyHomeIndex(code, name, gap string) homeIndexView {
	return homeIndexView{
		Code: code, Name: name, Points: []homeIndexPoint{}, Segments: [][]homeIndexPoint{},
		Gap: &gap,
	}
}

func (w *Workbench) indexBoard(_ http.ResponseWriter, r *http.Request) (any, error) {
	date := strings.TrimSpace(r.URL.Query().Get("date"))
	if date != "" && !validDate(date) {
		return nil, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
	}
	return w.readIndexBoard(r.Context(), date)
}

func (w *Workbench) readIndexBoard(ctx context.Context, requested string) (indexBoardResponse, error) {
	var target string
	var err error
	if requested != "" {
		target = requested
	} else {
		target, err = w.duckLatestTradingDate(ctx, "", beijingDate(w.now()))
		if err != nil {
			return indexBoardResponse{}, err
		}
	}
	if target == "" {
		return indexBoardResponse{Indices: []indexBoardQuote{}}, nil
	}
	prev, err := w.duckPrevOpenDay(ctx, target)
	if err != nil {
		return indexBoardResponse{}, err
	}
	codes := append(append([]string{}, requiredIndexCodes...), auxIndexCodes...)
	instruments, err := w.duckInstrumentsByCodes(ctx, codes)
	if err != nil {
		return indexBoardResponse{}, err
	}
	bars, err := w.duckBars(ctx, codes, []string{"day"}, prev, target)
	if err != nil {
		return indexBoardResponse{}, err
	}
	byCode := map[string]map[string]*float64{}
	for _, bar := range bars {
		if byCode[bar.Code] == nil {
			byCode[bar.Code] = map[string]*float64{}
		}
		byCode[bar.Code][bar.Date] = bar.Close
	}
	names := indexNames(codes)
	out := indexBoardResponse{TargetDate: &target, Indices: []indexBoardQuote{}}
	if prev != "" {
		out.PrevOpenDate = &prev
	}
	for _, code := range codes {
		closeValue := byCode[code][target]
		prevValue := byCode[code][prev]
		name := names[code]
		if item, ok := instruments[code]; ok && item.Name != "" {
			name = item.Name
		}
		quote := indexBoardQuote{
			Code: code, Name: name, Required: contains(requiredIndexCodes, code),
			Close: closeValue, PrevClose: prevValue, Status: "missing",
		}
		if closeValue != nil && prevValue != nil && *closeValue > 0 && *prevValue > 0 {
			change := round2(*closeValue - *prevValue)
			pct := round2((*closeValue/(*prevValue) - 1) * 100)
			quote.Change = &change
			quote.ChangePct = &pct
			quote.Status = "ok"
		}
		out.Indices = append(out.Indices, quote)
	}
	return out, nil
}

func (w *Workbench) readiness(_ http.ResponseWriter, r *http.Request) (any, error) {
	date := strings.TrimSpace(r.URL.Query().Get("date"))
	if date != "" && !validDate(date) {
		return nil, httpserver.BadRequest("date 必须是 YYYY-MM-DD")
	}
	return w.buildReadiness(r.Context(), date)
}

func (w *Workbench) buildReadiness(ctx context.Context, requested string) (readinessReport, error) {
	const threshold = 0.95
	checkedAt := nowISO(w.now())
	target, err := w.duckLatestTradingDate(ctx, requested, beijingDate(w.now()))
	if err != nil {
		return readinessReport{}, err
	}
	if target == "" {
		return readinessReport{
			Status: "closed", CoverageApplicable: false, CheckedAt: checkedAt,
			Indices: []indexCoverageRow{}, Threshold: threshold,
			Gaps: []string{"本地交易日历中没有已确认的开市日"}, Notes: []string{},
		}, nil
	}
	coverage, err := w.buildDateCoverage(ctx, target)
	if err != nil {
		return readinessReport{}, err
	}
	indices, err := w.readIndexCoverage(ctx, target)
	if err != nil {
		return readinessReport{}, err
	}
	report := readinessReport{
		CheckedAt: checkedAt, TargetDate: &target, PrevOpenDate: coverage.PrevOpenDate,
		Coverage: &coverage, Indices: indices, Threshold: threshold,
		Gaps: []string{}, Notes: []string{},
	}
	if !coverage.IsOpen {
		report.Status = "closed"
		report.Gaps = append(report.Gaps, fmt.Sprintf("目标日 %s 不是本地日历确认的开市日", target))
		return report, nil
	}
	report.CoverageApplicable = true
	if coverage.PrevOpenDate == nil {
		report.Gaps = append(report.Gaps, "缺少上一个确认开市日，无法计算可比涨跌与广度")
	}
	for _, index := range indices {
		if index.Required && !index.HasBar {
			report.Gaps = append(report.Gaps, fmt.Sprintf("必需指数 %s 缺少目标日日线", index.Code))
		}
		if !index.Required && !index.HasBar {
			report.Notes = append(report.Notes, fmt.Sprintf("辅助指数 %s 缺少目标日日线，按缺项展示", index.Code))
		}
	}
	if coverage.ValidRatio < threshold {
		report.Gaps = append(report.Gaps, fmt.Sprintf("有效日线覆盖 %.2f%% 低于阈值 %.0f%%", coverage.ValidRatio*100, threshold*100))
	}
	if coverage.ComparableRatio < threshold {
		report.Gaps = append(report.Gaps, fmt.Sprintf("可比涨跌覆盖 %.2f%% 低于阈值 %.0f%%", coverage.ComparableRatio*100, threshold*100))
	}
	if coverage.TurnoverRatio < threshold {
		report.Gaps = append(report.Gaps, fmt.Sprintf("有效成交额覆盖 %.2f%% 低于阈值 %.0f%%", coverage.TurnoverRatio*100, threshold*100))
	}
	report.Notes = append(report.Notes,
		fmt.Sprintf("分母为当前标的中沪/深普通 A 股（kind=stock，排除 .BJ），共 %d 只；未核目标日历史成分", coverage.Universe),
		"本地库没有停牌证据表：缺日线只记为缺项，不推断为停牌或平盘",
		"广度与涨跌使用目标日收盘对比上一个确认开市日收盘；market_bar.prev_close 当前为空，不使用该列",
	)
	requiredMissing := false
	for _, index := range indices {
		if index.Required && !index.HasBar {
			requiredMissing = true
			break
		}
	}
	switch {
	case requiredMissing:
		report.Status, report.BlockedAt = "blocked", stringPtr("indices")
	case coverage.ValidRatio < threshold:
		report.Status, report.BlockedAt = "blocked", stringPtr("target_date")
	case coverage.ComparableRatio < threshold:
		report.Status, report.BlockedAt = "blocked", stringPtr("prev_open_date")
	case len(report.Gaps) > 0 || coverage.TurnoverRatio < threshold:
		report.Status = "partial"
	default:
		report.Status = "ready"
	}
	return report, nil
}

func (w *Workbench) buildDateCoverage(ctx context.Context, target string) (dateCoverageRow, error) {
	out := dateCoverageRow{TargetDate: target}
	open, err := w.duckTradingDayOpen(ctx, target)
	if err != nil {
		return out, err
	}
	out.IsOpen = open != nil && *open
	prev, err := w.duckPrevOpenDay(ctx, target)
	if err != nil {
		return out, err
	}
	if prev != "" {
		out.PrevOpenDate = &prev
	}
	var universe, validBars, turnoverValid sql.NullInt64
	var turnoverSum sql.NullFloat64
	err = w.store.OLAP.DB.QueryRowContext(ctx, `SELECT COUNT(*),
		SUM(CASE WHEN b.close > 0 THEN 1 ELSE 0 END),
		SUM(CASE WHEN b.turnover IS NOT NULL AND b.volume_unit = '股' THEN 1 ELSE 0 END),
		SUM(CASE WHEN b.turnover IS NOT NULL AND b.volume_unit = '股' THEN b.turnover END)
		FROM market_instrument i
		LEFT JOIN market_bar b ON b.instrument_id = i.id AND b.freq = 'day' AND b.bar_date = CAST(? AS DATE)
		WHERE i.kind = 'stock' AND i.code NOT LIKE '%.BJ' AND i.lifecycle_status = 'active'`, target,
	).Scan(&universe, &validBars, &turnoverValid, &turnoverSum)
	if err != nil {
		return out, err
	}
	out.Universe = int(universe.Int64)
	out.ValidBars = int(validBars.Int64)
	out.TurnoverValid = int(turnoverValid.Int64)
	if prev != "" {
		var comparable sql.NullInt64
		err = w.store.OLAP.DB.QueryRowContext(ctx, `SELECT COUNT(*)
			FROM market_instrument i
			JOIN market_bar b ON b.instrument_id = i.id AND b.freq = 'day' AND b.bar_date = CAST(? AS DATE)
			JOIN market_bar p ON p.instrument_id = i.id AND p.freq = 'day' AND p.bar_date = CAST(? AS DATE)
			WHERE i.kind = 'stock' AND i.code NOT LIKE '%.BJ' AND i.lifecycle_status = 'active'
			  AND b.close > 0 AND p.close > 0`, target, prev).Scan(&comparable)
		if err != nil {
			return out, err
		}
		out.Comparable = int(comparable.Int64)
	}
	if turnoverSum.Valid {
		value := turnoverSum.Float64
		out.TurnoverSum = &value
	}
	out.ValidRatio = ratio4(out.ValidBars, out.Universe)
	out.ComparableRatio = ratio4(out.Comparable, out.Universe)
	out.TurnoverRatio = ratio4(out.TurnoverValid, out.Universe)
	return out, nil
}

func (w *Workbench) readIndexCoverage(ctx context.Context, target string) ([]indexCoverageRow, error) {
	codes := append(append([]string{}, requiredIndexCodes...), auxIndexCodes...)
	instruments, err := w.duckInstrumentsByCodes(ctx, codes)
	if err != nil {
		return nil, err
	}
	bars, err := w.duckBars(ctx, codes, []string{"day"}, target, target)
	if err != nil {
		return nil, err
	}
	byCode := map[string]marketBarRow{}
	for _, bar := range bars {
		if bar.Date == target {
			byCode[bar.Code] = bar
		}
	}
	names := indexNames(codes)
	out := make([]indexCoverageRow, 0, len(codes))
	for _, code := range codes {
		row := indexCoverageRow{Code: code, Required: contains(requiredIndexCodes, code)}
		name := names[code]
		if item, ok := instruments[code]; ok && item.Name != "" {
			name = item.Name
			row.Name = &name
		}
		if bar, ok := byCode[code]; ok && bar.Close != nil {
			row.Close = bar.Close
			row.Turnover = bar.Turnover
			row.HasBar = *bar.Close > 0
		}
		out = append(out, row)
	}
	return out, nil
}

func (w *Workbench) coverage(_ http.ResponseWriter, r *http.Request) (any, error) {
	limit := 10
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if parsed, err := strconvAtoi(raw); err == nil {
			limit = minInt(maxInt(parsed, 1), 60)
		}
	}
	dates, err := w.duckRecentOpenDays(r.Context(), beijingDate(w.now()), limit)
	if err != nil {
		return nil, err
	}
	items := make([]dateCoverageRow, 0, len(dates))
	for _, date := range dates {
		item, err := w.buildDateCoverage(r.Context(), date)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return map[string]any{"threshold": 0.95, "items": items}, nil
}

func (w *Workbench) readLatestMarket(ctx context.Context, day string, historical bool) (map[string]any, map[string]any, error) {
	type candidate struct {
		publishedAt string
		report      map[string]any
	}
	var candidates []candidate
	runs, err := w.loadRuns(ctx, "d.code IN (?, ?, ?)", "market_postclose_expectation", "market_preopen_adjust", "market_postclose_review")
	if err != nil {
		return nil, nil, err
	}
	for _, run := range runs {
		envelope := expectationEnvelope(run.Artifacts)
		if envelope == nil || (run.Status != "success" && run.Status != "partial") {
			continue
		}
		target := asString(envelope["target_date"])
		if target == "" {
			target = run.TargetDate
		}
		if target > day || (historical && target != day) {
			continue
		}
		kind := asString(envelope["kind"])
		if kind != "postclose" && kind != "intraday" {
			continue
		}
		if !visibleMarketEnvelope(envelope) {
			continue
		}
		published := run.FinishedAt
		if published == "" {
			published = run.CreatedAt
		}
		if created := asString(envelope["created_at"]); created > published {
			published = created
		}
		candidates = append(candidates, candidate{publishedAt: isoOrEmpty(published), report: legacyHomeReport(run, envelope)})
	}

	rowRows, err := w.store.OLTP.Reader.QueryContext(ctx, `SELECT r.id, m.commentary_json, m.indices_json,
			COALESCE(m.recap_json, '{}'), COALESCE(m.gaps_json, '[]'), COALESCE(r.target_date, ''),
			COALESCE(r.session_phase, ''), COALESCE(r.analysis_at, r.created_at, ''),
			COALESCE(r.status, ''), COALESCE(r.trigger_kind, ''),
			COALESCE(r.evidence_anchor_at, ''), COALESCE(r.data_gaps, '[]'),
			COALESCE(i.formal, 0), COALESCE(i.status, ''), COALESCE(i.for_date, ''),
			COALESCE(i.headline_json, '{}'),
			COALESCE(i.published_at, r.finished_at, r.created_at, '')
		FROM market_analysis_result m
		JOIN job_run r ON r.id = m.run_id
		LEFT JOIN analysis_run_index i ON i.run_id = r.id
		WHERE r.target_date <= ? AND r.status IN ('success', 'partial')
		  AND m.kind IN ('postclose', 'intraday')
		ORDER BY COALESCE(i.published_at, r.finished_at, r.created_at) DESC, r.id DESC LIMIT 20`, day)
	if err != nil {
		return nil, nil, err
	}
	pipelineRunIDs := map[string]bool{}
	for rowRows.Next() {
		var runID, formal sql.NullInt64
		var indexStatus, indexForDate sql.NullString
		var commentaryRaw, indicesRaw, recapRaw, gapsRaw sql.NullString
		var target, phase, analysisAt, runStatus, runTrigger, anchorAt, runGapsRaw, headlineRaw, published sql.NullString
		if err := rowRows.Scan(&runID, &commentaryRaw, &indicesRaw, &recapRaw, &gapsRaw,
			&target, &phase, &analysisAt, &runStatus, &runTrigger,
			&anchorAt, &runGapsRaw,
			&formal, &indexStatus, &indexForDate, &headlineRaw, &published); err != nil {
			rowRows.Close()
			return nil, nil, err
		}
		if historical && target.String != day {
			continue
		}
		envelope := map[string]any{
			"kind": "postclose", "target_date": target.String,
			"commentary": w.decodeJSONText(commentaryRaw.String),
			"indices":    w.decodeJSONText(indicesRaw.String),
			"recap":      w.decodeJSONText(recapRaw.String),
			"gaps":       w.decodeJSONText(gapsRaw.String),
			"formal":     formal.Int64 == 1,
			"headline":   w.decodeJSONText(headlineRaw.String),
		}
		if !visibleMarketEnvelope(envelope) {
			continue
		}
		recap := jsonMapValue(envelope, "recap")
		forDateVal := nilIfEmpty(firstNonEmpty(indexForDate.String, asString(recap["for_date"])))
		marketAsOf := nilIfEmpty(firstNonEmpty(isoOrEmpty(anchorAt.String), asString(recap["as_of"])))
		runGaps := w.decodeJSONText(runGapsRaw.String)
		runIDStr := strconvFormat(runID.Int64)
		pipelineRunIDs[runIDStr] = true
		report := map[string]any{
			"run_id":        runIDStr,
			"status":        runStatus.String,
			"formal":        formal.Int64 == 1,
			"trigger_kind":  runTrigger.String,
			"target_date":   target.String,
			"for_date":      forDateVal,
			"session_phase": nilIfEmpty(phase.String),
			"analysis_at":   isoOrEmpty(analysisAt.String),
			"market_as_of":  marketAsOf,
			"headline":      jsonMapValue(envelope, "headline")["title"],
			"commentary":    visibleSummary(envelope["commentary"], envelope["indices"]),
			"findings":      commentaryFindings(envelope["commentary"]),
			"status_label":  statusLabel(runStatus.String),
			"material_gaps": homeGapList(runGaps, envelope["gaps"]),
			"source":        "pipeline",
		}
		candidates = append(candidates, candidate{publishedAt: isoOrEmpty(published.String), report: report})
	}
	if err := rowRows.Err(); err != nil {
		return nil, nil, err
	}
	rowRows.Close()
	if len(pipelineRunIDs) > 0 {
		deduped := candidates[:0]
		for _, item := range candidates {
			if asString(item.report["source"]) == "legacy" && pipelineRunIDs[asString(item.report["run_id"])] {
				continue
			}
			deduped = append(deduped, item)
		}
		candidates = deduped
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].publishedAt != candidates[j].publishedAt {
			return candidates[i].publishedAt > candidates[j].publishedAt
		}
		return asString(candidates[i].report["run_id"]) > asString(candidates[j].report["run_id"])
	})
	var latest map[string]any
	if len(candidates) > 0 {
		latest = candidates[0].report
	}
	failureRows, err := w.loadRuns(ctx, "d.code = ? AND r.target_date <= ?", "market_postclose_expectation", day)
	if err != nil {
		return nil, nil, err
	}
	var failure map[string]any
	for _, run := range failureRows {
		if historical && run.TargetDate != day {
			continue
		}
		if asBool(run.RunSnapshot["shadow_product"]) {
			continue
		}
		if run.Status == "failed" {
			code := any(nil)
			if len(run.Gaps) > 0 {
				code = strings.TrimSpace(strings.SplitN(run.Gaps[0], "：", 2)[0])
			}
			label := "最近一次运行失败（不影响上方历史报告）"
			if historical {
				label = "所选日最近一次盘后预期失败"
			}
			failure = map[string]any{
				"run_id": strconvFormat(run.ID), "status": run.Status,
				"target_date": nilIfEmpty(run.TargetDate),
				"finished_at": nilIfEmpty(isoOrEmpty(run.FinishedAt)),
				"code":        code, "label": label,
			}
		}
		break
	}
	return latest, failure, nil
}

func legacyHomeReport(run *jobRun, envelope map[string]any) map[string]any {
	marketAsOf := any(nil)
	if run.EvidenceAnchorAt != "" {
		marketAsOf = isoOrEmpty(run.EvidenceAnchorAt)
	} else if recap := asMap(envelope["recap"]); recap != nil {
		marketAsOf = recap["as_of"]
	}
	gaps := append([]string{}, run.Gaps...)
	for _, item := range asSlice(envelope["gaps"]) {
		if text := asString(item); text != "" {
			gaps = append(gaps, text)
		}
	}
	return map[string]any{
		"run_id":        strconvFormat(run.ID),
		"status":        run.Status,
		"formal":        asBool(envelope["formal"]),
		"trigger_kind":  run.TriggerKind,
		"target_date":   firstNonEmpty(asString(envelope["target_date"]), run.TargetDate),
		"for_date":      nilIfEmpty(asString(envelope["for_date"])),
		"session_phase": nilIfEmpty(firstNonEmpty(asString(envelope["session_phase"]), run.SessionPhase, "postclose")),
		"analysis_at":   isoOrEmpty(firstNonEmpty(run.AnalysisAt, run.CreatedAt)),
		"market_as_of":  marketAsOf,
		"headline":      headlineOf(envelope),
		"commentary":    visibleSummary(envelope["commentary"], envelope["indices"]),
		"findings":      commentaryFindings(envelope["commentary"]),
		"status_label":  statusLabel(run.Status),
		"material_gaps": homeGapList(gaps),
		"source":        "legacy",
	}
}

func (w *Workbench) readHomeNewsBias(ctx context.Context, day string, historical bool) (map[string]any, error) {
	unknown := map[string]any{
		"label": "未知", "as_of": nil, "summary": nil, "target_date": nil,
		"stale": true, "previous": nil,
	}
	row := w.store.OLTP.Reader.QueryRowContext(ctx, `SELECT target_date, captured_at, market_bias,
		COALESCE(summary, '') FROM market_news_snapshot
		WHERE target_date <= ? ORDER BY captured_at DESC, id DESC LIMIT 1`, day)
	var target, captured, bias, summary sql.NullString
	if err := row.Scan(&target, &captured, &bias, &summary); err != nil {
		if err == sql.ErrNoRows {
			return unknown, nil
		}
		return nil, err
	}
	if resolved, err := w.resolveText(summary.String); err == nil {
		summary.String = resolved
	}
	labels := map[string]string{
		"positive": "偏多", "negative": "偏空", "neutral": "中性", "mixed": "多空并存",
		"mixed_positive": "偏多分化", "mixed_negative": "偏空分化", "unknown": "未知",
	}
	label := labels[bias.String]
	if label == "" {
		label = "未知"
	}
	capturedISO := isoOrEmpty(captured.String)
	capturedAt, _ := time.Parse(time.RFC3339Nano, capturedISO)
	visible := target.String == day && !capturedAt.IsZero() && !capturedAt.After(w.now()) &&
		(historical || w.now().Sub(capturedAt) <= 4*time.Hour)
	if visible {
		return map[string]any{
			"label": label, "as_of": capturedISO, "summary": nilIfEmpty(summary.String),
			"target_date": target.String, "stale": historical, "previous": nil,
		}, nil
	}
	if historical {
		return unknown, nil
	}
	return map[string]any{
		"label": "未知", "as_of": nil, "summary": nil, "target_date": nil, "stale": true,
		"previous": map[string]any{
			"label": label, "target_date": target.String,
			"captured_at": capturedISO, "summary": summary.String,
		},
	}, nil
}

func emptySectorTodayMap(day, reason, message string) map[string]any {
	return map[string]any{
		"status": "unpublished", "reason": nilIfEmpty(reason), "message": message,
		"target_date": day, "produced_date": nil, "run_id": nil, "run_status": nil,
		"formal": nil, "trigger_kind": nil, "for_date": nil, "for_date_source": nil,
		"protocol": nil, "branches_total": nil, "branches_done": nil,
		"candidates": nil, "boards": []map[string]any{}, "link": nil, "later_failure": nil,
	}
}

func (w *Workbench) readHomeSectorToday(ctx context.Context, day string) (map[string]any, error) {
	open, err := w.duckTradingDayOpen(ctx, day)
	if err != nil {
		return nil, err
	}
	if open != nil && !*open {
		return emptySectorTodayMap(day, "market_closed", fmt.Sprintf("%s 休市，暂无当日适用的板块结论。", day)), nil
	}
	runs, err := w.loadRuns(ctx, "d.code = ? AND r.target_date <= ?", "workbench_sector_analysis", day)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		forDate := runSnapshotForDate(run.RunSnapshot)
		applicable := forDate == day
		if forDate == "" {
			applicable = run.TargetDate < day || run.TargetDate == day
		}
		if !applicable || !isTerminalStatus(run.Status) {
			continue
		}
		artifact := findArtifact(run.Artifacts, branchArtifactKind)
		slots := asMap(artifact["slots"])
		total, done := 0, 0
		candidateCodes := map[string]bool{}
		seenBoards := map[string]bool{}
		boards := []map[string]any{}
		for _, slotValue := range slots {
			slot := asMap(slotValue)
			total++
			if asString(slot["status"]) != "success" {
				continue
			}
			done++
			output := asMap(slot["output"])
			for _, pickValue := range asSlice(output["instruments"]) {
				if code := strings.TrimSpace(asString(asMap(pickValue)["code"])); code != "" {
					candidateCodes[code] = true
				}
			}
			for _, boardValue := range asSlice(output["sectors"]) {
				board := asMap(boardValue)
				code := strings.TrimSpace(firstNonEmpty(asString(board["board_code"]), asString(board["code"])))
				if code == "" || seenBoards[code] {
					continue
				}
				seenBoards[code] = true
				if len(boards) < 3 {
					boards = append(boards, map[string]any{
						"board_code": code,
						"name":       firstNonEmpty(asString(board["board_name"]), asString(board["name"]), code),
					})
				}
			}
		}
		if total == 0 {
			continue
		}
		candidates := len(candidateCodes)
		reviewStatus := ""
		branchShortlisted := false
		if asMap(run.RunSnapshot["sector_runtime"])["reviewer"] != nil {
			review := asMap(artifact["review"])
			reviewStatus = firstNonEmpty(asString(review["status"]), "pending")
			chosen := map[string]bool{}
			if reviewStatus == "complete" {
				for _, item := range asSlice(review["items"]) {
					row := asMap(item)
					code := asString(row["code"])
					if rank := asInt(row["rank"]); rank > 0 && (rank <= 3 || rank <= 5 && row["plan"] != nil) && candidateCodes[code] {
						chosen[code] = true
					}
				}
			}
			candidates = len(chosen)
		} else {
			chosen := map[string]bool{}
			for _, rawSlot := range asMap(artifact["slots"]) {
				slot := asMap(rawSlot)
				if asString(slot["status"]) != "success" {
					continue
				}
				sl := asMap(asMap(slot["output"])["shortlist"])
				if len(sl) == 0 {
					continue
				}
				branchShortlisted = true
				for _, item := range asSlice(sl["items"]) {
					row := asMap(item)
					code := asString(row["code"])
					if rank := asInt(row["rank"]); rank > 0 && candidateCodes[code] {
						chosen[code] = true
					}
				}
			}
			if branchShortlisted {
				candidates = len(chosen)
			}
		}
		status := "published"
		message := fmt.Sprintf("已发布 %d 个分支，候选 %d 只。", done, candidates)
		if branchShortlisted {
			message = fmt.Sprintf("各派初选 %d 只，自对比精选 %d 只。", len(candidateCodes), candidates)
		}
		switch {
		case run.Status == "partial":
			status = "partial"
			if branchShortlisted {
				message = fmt.Sprintf("部分分支完成：%d/%d，已精选 %d 只。", done, total, candidates)
			} else {
				message = fmt.Sprintf("部分分支完成：%d/%d，候选 %d 只。", done, total, candidates)
			}
		case run.Status == "failed":
			status = "failed"
			message = "最近一次板块分析失败，可在板块页查看缺项。"
		case run.Status == "success" && candidates == 0:
			status = "no_candidates"
			if branchShortlisted {
				message = fmt.Sprintf("各派初选 %d 只，自对比后暂无精选。", len(candidateCodes))
			} else {
				message = "本次板块分析已完成，没有候选。"
			}
		}
		if reviewStatus == "complete" {
			message = fmt.Sprintf("主 Agent 逐股复核 %d 只，精选 %d 只。", len(candidateCodes), candidates)
		} else if reviewStatus != "" {
			message = "主 Agent 复核未完成，暂无精选。"
		}
		protocol := "legacy"
		if run.PipelineProtocol == evidenceSchema {
			protocol = "evidence"
		} else if run.PipelineProtocol != "" {
			protocol = "pipeline"
		}
		var forDateValue any
		var forDateSource any
		if forDate != "" {
			forDateValue, forDateSource = forDate, "recorded"
		}
		return map[string]any{
			"status": status, "reason": nil, "message": message,
			"target_date": day, "produced_date": nilIfEmpty(run.TargetDate),
			"run_id": strconvFormat(run.ID), "run_status": run.Status,
			"formal": run.Formal, "trigger_kind": run.TriggerKind,
			"for_date": forDateValue, "for_date_source": forDateSource,
			"protocol": protocol, "branches_total": total, "branches_done": done,
			"candidates": candidates, "boards": boards, "review_status": reviewStatus,
			"link":          fmt.Sprintf("/sectors?date=%s&run=%d", run.TargetDate, run.ID),
			"later_failure": nil,
		}, nil
	}
	return emptySectorTodayMap(day, "no_run", fmt.Sprintf("%s 暂无适用的板块结论。", day)), nil
}

func (w *Workbench) readHomeRecap(ctx context.Context, day string) (map[string]any, error) {
	if closed, err := w.homeClosedDay(ctx, day); err != nil {
		return nil, err
	} else if closed {
		base := homeClosedBase(day)
		base["formal"], base["artifact_class"], base["deviations"] = nil, nil, nil
		base["facts"], base["gaps"], base["summary"] = nil, nil, nil
		return base, nil
	}
	rows, err := w.expectationCandidates(ctx, expectationFilter{kind: "recap", date: day, limit: 20})
	if err != nil {
		return nil, err
	}
	if len(rows) > 0 {
		chosen := rows[0]
		for _, row := range rows {
			if row.Formal {
				chosen = row
				break
			}
		}
		deviations := stringSlice(chosen.Envelope["deviations"])
		facts := asSlice(chosen.Envelope["facts"])
		gaps := stringSlice(chosen.Envelope["gaps"])
		summary := ""
		if len(deviations) > 0 {
			summary = firstSentence(deviations[0])
			if len(deviations) > 1 {
				summary += fmt.Sprintf("（共 %d 条）", len(deviations))
			}
		} else if len(gaps) > 0 {
			summary = fmt.Sprintf("原文没有记录偏离；记录 %d 项缺项", len(gaps))
		} else {
			summary = fmt.Sprintf("原文没有记录偏离；对照 %d 个指数", len(facts))
		}
		return map[string]any{
			"status": "published", "reason": nil, "message": summary,
			"target_date": day, "run_id": strconvFormat(chosen.RunID),
			"run_status": nil, "trigger_kind": chosen.Run.TriggerKind,
			"link":           fmt.Sprintf("/expectation?date=%s&run=%d#recap", day, chosen.RunID),
			"formal":         asBool(chosen.Envelope["formal"]),
			"artifact_class": nilIfEmpty(asString(chosen.Envelope["artifact_class"])),
			"deviations":     len(deviations), "facts": len(facts), "gaps": len(gaps),
			"summary": summary,
		}, nil
	}
	missing := w.homeMissingDaily(ctx, day, "复盘", "market_postclose_review",
		fmt.Sprintf("%s 暂无复盘产物。", day),
		"复盘任务已结束，但没有留下当日的复盘产物；历史复盘可进大盘结论页查看。",
		"尚未产出复盘结论。")
	missing["formal"] = nil
	missing["artifact_class"] = nil
	missing["deviations"] = nil
	missing["facts"] = nil
	missing["gaps"] = nil
	missing["summary"] = nil
	return missing, nil
}

func (w *Workbench) readHomePoolReview(ctx context.Context, day string) (map[string]any, error) {
	if closed, err := w.homeClosedDay(ctx, day); err != nil {
		return nil, err
	} else if closed {
		base := homeClosedBase(day)
		base["counts"] = nil
		return base, nil
	}
	runs, err := w.loadRuns(ctx, "d.code = ? AND r.target_date = ? AND COALESCE(r.scope_key, '') = 'global'", "workbench_pool_review", day)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		for _, value := range run.Artifacts {
			artifact := asMap(value)
			if asString(artifact["kind"]) != poolReviewKind || asString(artifact["business_key"]) != "pool_review:"+day {
				continue
			}
			entries := asMap(artifact["entries"])
			counts := map[string]int{"total": 0, "success": 0, "failed": 0, "pending": 0, "skipped": 0, "invalidated": 0}
			for _, entryValue := range entries {
				entry := asMap(entryValue)
				if entry == nil {
					continue
				}
				counts["total"]++
				switch asString(entry["state"]) {
				case "success":
					counts["success"]++
					if asString(entry["verdict"]) == "invalidated" {
						counts["invalidated"]++
					}
				case "failed":
					counts["failed"]++
				case "skipped":
					counts["skipped"]++
				default:
					counts["pending"]++
				}
			}
			status := "published"
			message := fmt.Sprintf("全池复核完成：成功 %d（失效 %d）· 失败 %d · 待复核 %d。",
				counts["success"], counts["invalidated"], counts["failed"], counts["pending"])
			if counts["total"] == 0 {
				status, message = "no_work", "本次全池复核没有需要处理的来源。"
			} else if counts["failed"] == counts["total"] {
				status, message = "failed", fmt.Sprintf("全部 %d 个来源复核失败，可到任务页重试。", counts["total"])
			} else if counts["failed"] > 0 || counts["pending"] > 0 || counts["skipped"] > 0 {
				status = "partial"
				message = "复核未全部完成，未完成来源可到任务页重试。"
			}
			return map[string]any{
				"status": status, "reason": nil, "message": message,
				"target_date": day, "run_id": strconvFormat(run.ID),
				"run_status": run.Status, "trigger_kind": run.TriggerKind,
				"link":   fmt.Sprintf("/tasks?code=workbench_pool_review&run=%d", run.ID),
				"counts": counts,
			}, nil
		}
	}
	missing := w.homeMissingDaily(ctx, day, "全池复核", "workbench_pool_review",
		"今天还没有全池复核。",
		"全池复核已结束，但没有留下逐来源的复核工件，不能据此说「无待复核」。",
		"尚未产出逐来源结论。")
	missing["counts"] = nil
	return missing, nil
}

func (w *Workbench) readHomeWatchResearch(ctx context.Context, day string) (map[string]any, error) {
	if closed, err := w.homeClosedDay(ctx, day); err != nil {
		return nil, err
	} else if closed {
		base := homeClosedBase(day)
		base["reports"], base["item_id"], base["instrument_code"] = nil, nil, nil
		return base, nil
	}
	runs, err := w.loadRuns(ctx, "d.code IN (?, ?) AND r.target_date = ?", "workbench_watch_research", "workbench_watch_daily", day)
	if err != nil {
		return nil, err
	}
	reports := map[string]int{"total": 0, "success": 0, "partial": 0, "failed": 0, "active": 0}
	var latestReadable map[string]any
	var latestRun *jobRun
	for _, run := range runs {
		artifact := findArtifact(run.Artifacts, branchArtifactKind)
		if artifact == nil {
			continue
		}
		reports["total"]++
		switch run.Status {
		case "success":
			reports["success"]++
		case "partial":
			reports["partial"]++
		case "failed":
			reports["failed"]++
		default:
			if run.Status != "missed" && run.Status != "cancelled" {
				reports["active"]++
			}
		}
		if latestReadable == nil && readableBranchReport(artifact) {
			latestReadable = map[string]any{"run": run, "artifact": artifact}
			latestRun = run
		}
	}
	if latestReadable == nil {
		if reports["total"] == 0 {
			parents, err := w.loadRuns(ctx, `d.code = ? AND r.target_date = ? AND r.pipeline_protocol IS NULL AND COALESCE(r.scope_key, '') = 'global'`,
				"workbench_watch_daily", day)
			if err != nil {
				return nil, err
			}
			if len(parents) > 0 {
				missing := w.homeMissingDaily(ctx, day, "每日自选研究", "workbench_watch_daily",
					"今天还没有自选研究报告。",
					"每日自选研究已执行，但没有生成标的报告（可能没有启用每日复核的标的，或数据未就绪）。",
					"尚未产出标的报告。")
				missing["reports"] = nil
				missing["item_id"] = nil
				missing["instrument_code"] = nil
				return missing, nil
			}
			return map[string]any{
				"status": "unpublished", "reason": "no_run", "message": "今天还没有自选研究报告。",
				"target_date": day, "run_id": nil, "run_status": nil, "trigger_kind": nil,
				"link": nil, "reports": nil, "item_id": nil, "instrument_code": nil,
			}, nil
		}
		status, reason, message := "failed", "run_failed", "自选研究报告全部失败，可到自选研究页重试。"
		if reports["active"] > 0 {
			status, reason, message = "pending", "in_flight", fmt.Sprintf("%d 份标的报告仍在执行，尚未产出结论。", reports["total"])
		} else if reports["success"] > 0 || reports["partial"] > 0 {
			status, reason = "unpublished", "no_artifact"
			message = "标的报告运行结束但分支没有正文，不算可读结论。"
		}
		var runID, runStatus, trigger any
		if len(runs) > 0 {
			runID, runStatus, trigger = strconvFormat(runs[0].ID), runs[0].Status, runs[0].TriggerKind
		}
		return map[string]any{
			"status": status, "reason": reason, "message": message,
			"target_date": day, "run_id": runID, "run_status": runStatus, "trigger_kind": trigger,
			"link": nil, "reports": nil, "item_id": nil, "instrument_code": nil,
		}, nil
	}
	itemID := watchItemIDFromKey(asString(asMap(latestReadable["artifact"])["business_key"]))
	var instrumentCode any
	if itemID != "" {
		var code string
		err := w.store.OLTP.Reader.QueryRowContext(ctx,
			"SELECT instrument_code FROM workbench_watch_item WHERE id = ?", itemID).Scan(&code)
		if err == nil {
			instrumentCode = code
		}
	}
	status := "published"
	if reports["failed"] > 0 || reports["active"] > 0 || reports["partial"] > 0 {
		status = "partial"
	}
	message := fmt.Sprintf("%d 份标的报告：成功 %d", reports["total"], reports["success"])
	if reports["partial"] > 0 {
		message += fmt.Sprintf(" · 部分成功 %d", reports["partial"])
	}
	if reports["failed"] > 0 {
		message += fmt.Sprintf(" · 失败 %d", reports["failed"])
	}
	if reports["active"] > 0 {
		message += fmt.Sprintf(" · 进行中 %d", reports["active"])
	}
	var link any
	if itemID != "" {
		link = fmt.Sprintf("/watch?item=%s&date=%s&run=%d", itemID, day, latestRun.ID)
	}
	return map[string]any{
		"status": status, "reason": nil, "message": message,
		"target_date": day, "run_id": strconvFormat(latestRun.ID),
		"run_status": latestRun.Status, "trigger_kind": latestRun.TriggerKind,
		"link": link, "reports": reports, "item_id": nilIfEmpty(itemID),
		"instrument_code": instrumentCode,
	}, nil
}

func (w *Workbench) homeClosedDay(ctx context.Context, day string) (bool, error) {
	open, err := w.duckTradingDayOpen(ctx, day)
	if err != nil {
		return false, err
	}
	return open != nil && !*open, nil
}

func homeClosedBase(day string) map[string]any {
	return map[string]any{
		"status": "unpublished", "reason": "market_closed",
		"message":     fmt.Sprintf("%s 休市，暂无当日复盘与复核。", day),
		"target_date": day, "run_id": nil, "run_status": nil, "trigger_kind": nil, "link": nil,
	}
}

func (w *Workbench) homeMissingDaily(
	ctx context.Context, day, label, jobCode, noRunMessage, noArtifactMessage, pendingTail string,
) map[string]any {
	base := map[string]any{
		"status": "unpublished", "reason": "no_run", "message": noRunMessage,
		"target_date": day, "run_id": nil, "run_status": nil, "trigger_kind": nil, "link": nil,
	}
	runs, err := w.loadRuns(ctx, "d.code = ? AND r.target_date = ?", jobCode, day)
	if err != nil || len(runs) == 0 {
		return base
	}
	run := runs[0]
	base["run_id"] = strconvFormat(run.ID)
	base["run_status"] = run.Status
	base["trigger_kind"] = run.TriggerKind
	base["link"] = fmt.Sprintf("/tasks?code=%s&run=%d", jobCode, run.ID)
	switch {
	case isActiveStatus(run.Status):
		base["status"], base["reason"] = "pending", "in_flight"
		base["message"] = fmt.Sprintf("%s进行中（运行 #%d），%s", label, run.ID, pendingTail)
	case run.Status == "planned":
		base["status"], base["reason"] = "pending", "planned"
		base["message"] = fmt.Sprintf("%s计划待执行（运行 #%d）。", label, run.ID)
	case run.Status == "failed":
		base["status"], base["reason"] = "failed", "run_failed"
		base["message"] = fmt.Sprintf("最近一次%s失败（运行 #%d）。", label, run.ID)
	case run.Status == "missed":
		base["status"], base["reason"] = "failed", "missed"
		base["message"] = fmt.Sprintf("%s的%s错过计划时刻（运行 #%d）。", day, label, run.ID)
	case run.Status == "cancelled":
		base["status"], base["reason"] = "failed", "cancelled"
		base["message"] = fmt.Sprintf("最近一次%s已取消（运行 #%d）。", label, run.ID)
	default:
		base["reason"] = "no_artifact"
		base["message"] = noArtifactMessage
	}
	return base
}

func (w *Workbench) decodeJSONText(raw string) any {
	text, err := w.resolveText(raw)
	if err != nil || strings.TrimSpace(text) == "" {
		return nil
	}
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		return nil
	}
	return value
}

func visibleMarketEnvelope(envelope map[string]any) bool {
	if mapValue := asMap(envelope["commentary"]); mapValue != nil && usableText(asString(mapValue["summary"])) != "" {
		return true
	}
	for _, item := range asSlice(envelope["indices"]) {
		if usableText(asString(asMap(item)["trend_summary"])) != "" {
			return true
		}
	}
	return false
}

func homeGapList(values ...any) []map[string]any {
	var out []map[string]any
	seen := map[string]bool{}
	for _, value := range values {
		switch items := value.(type) {
		case []string:
			for _, text := range items {
				if text != "" && !seen[text] {
					seen[text] = true
					out = append(out, gapItem(text))
				}
			}
		default:
			for _, item := range asSlice(value) {
				text := strings.TrimSpace(asString(item))
				if text != "" && !seen[text] {
					seen[text] = true
					out = append(out, gapItem(text))
				}
			}
		}
	}
	if out == nil {
		return []map[string]any{}
	}
	return out
}

func gapItem(text string) map[string]any {
	raw := strings.TrimSpace(text)
	at := strings.Index(raw, "：")
	if at <= 0 {
		code := truncateRunes(raw, 40)
		if code == "" {
			code = "GAP"
		}
		return map[string]any{"code": code, "label": raw, "impact": nil}
	}
	label := strings.TrimSpace(raw[at+len("："):])
	if label == "" {
		label = raw
	}
	return map[string]any{"code": raw[:at], "label": label, "impact": nil}
}

func commentarySummary(value any) any {
	commentary := asMap(value)
	if commentary == nil {
		return nil
	}
	text := usableText(asString(commentary["summary"]))
	if text == "" {
		return nil
	}
	return text
}

func usableText(value string) string {
	text := strings.TrimSpace(value)
	if text == "" {
		return ""
	}
	compact := strings.Join(strings.Fields(text), "")
	if len([]rune(compact)) < 2 {
		return ""
	}
	switch compact {
	case "{}", "[]", "null", "undefined", "-", "—", "无", "略", "...":
		return ""
	}
	return text
}

func commentaryFindings(value any) []string {
	out := []string{}
	commentary := asMap(value)
	for _, item := range asSlice(commentary["findings"]) {
		if title := strings.TrimSpace(asString(asMap(item)["title"])); title != "" {
			out = append(out, title)
			if len(out) == 3 {
				break
			}
		}
	}
	return out
}

func visibleSummary(commentary, indices any) any {
	if value := commentarySummary(commentary); value != nil {
		return value
	}
	for _, item := range asSlice(indices) {
		entry := asMap(item)
		trend := usableText(asString(entry["trend_summary"]))
		if trend == "" {
			continue
		}
		code := firstNonEmpty(asString(entry["index_code"]), asString(entry["code"]))
		name := indexNames([]string{code})[code]
		if name == "" {
			name = firstNonEmpty(code, "指数")
		}
		head := trend
		if at := strings.Index(head, "。"); at > 0 {
			head = strings.TrimSpace(head[:at])
		}
		if len([]rune(head)) > 90 {
			head = truncateRunes(head, 90) + "…"
		}
		return name + "：" + head
	}
	return nil
}

func headlineOf(envelope map[string]any) any {
	if value := asMap(envelope["headline"]); value != nil {
		return nilIfEmpty(asString(value["title"]))
	}
	return nil
}

func statusLabel(status string) string {
	labels := map[string]string{
		"success": "成功", "partial": "部分成功", "failed": "失败", "running": "执行中",
		"queued": "排队中", "acquiring": "取数中", "committing": "提交中", "cancelled": "已取消",
	}
	if value := labels[status]; value != "" {
		return value
	}
	return status
}

func firstSentence(text string) string {
	body := strings.TrimSpace(text)
	if at := strings.Index(body, "。"); at > 0 {
		body = body[:at]
	}
	return truncateRunes(body, 72)
}

func runSnapshotForDate(snapshot map[string]any) string {
	if snapshot == nil {
		return ""
	}
	facts := asMap(snapshot["facts"])
	return asString(facts["for_date"])
}

func readableBranchReport(artifact map[string]any) bool {
	for _, slotValue := range asMap(artifact["slots"]) {
		slot := asMap(slotValue)
		if asString(slot["status"]) == "failed" {
			continue
		}
		for _, value := range asMap(slot["output"]) {
			if list, ok := value.([]any); ok && len(list) > 0 {
				return true
			}
			if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
				return true
			}
		}
	}
	return false
}

func watchItemIDFromKey(key string) string {
	parts := strings.Split(key, ":")
	if len(parts) >= 5 && parts[0] == "workbench_watch_research" {
		return parts[3]
	}
	return ""
}

func splitHomePoints(points []homeIndexPoint, step int) [][]homeIndexPoint {
	if len(points) == 0 {
		return [][]homeIndexPoint{}
	}
	if step <= 0 {
		step = 5
	}
	out := [][]homeIndexPoint{}
	current := []homeIndexPoint{}
	for _, point := range points {
		currentMinutes, currentOK := clockMinutes(point.At)
		var prevMinutes int
		prevOK := false
		if len(current) > 0 {
			prevMinutes, prevOK = clockMinutes(current[len(current)-1].At)
		}
		if len(current) > 0 && currentOK && prevOK {
			lunch := 0
			if prevMinutes <= 690 && currentMinutes >= 780 {
				lunch = 90
			}
			if currentMinutes-prevMinutes-lunch > step+1 || step == 1 && currentMinutes-prevMinutes-lunch > step {
				out = append(out, current)
				current = []homeIndexPoint{}
			}
		}
		current = append(current, point)
	}
	if len(current) > 0 {
		out = append(out, current)
	}
	return out
}

func clockMinutes(value string) (int, bool) {
	var hour, minute int
	if _, err := fmt.Sscanf(value, "%d:%d", &hour, &minute); err != nil {
		return 0, false
	}
	return hour*60 + minute, true
}

func inTradingClock(value string) bool {
	minute, ok := clockMinutes(value)
	if !ok {
		return false
	}
	return (minute >= 570 && minute <= 690) || (minute >= 780 && minute <= 900)
}

func isIndexRefreshWindow(now time.Time) bool {
	local := now.In(beijingLocation())
	minute := local.Hour()*60 + local.Minute()
	return minute >= 570 && minute < 900
}

func beijingInstant(date, clock string) time.Time {
	parsed, err := time.ParseInLocation("2006-01-02 15:04", date+" "+clock, beijingLocation())
	if err != nil {
		return time.Time{}
	}
	return parsed
}

func allHomePricesNil(items []homeIndexView) bool {
	for _, item := range items {
		if item.Price != nil {
			return false
		}
	}
	return true
}

func blockStateWithMessage(empty bool, err error, errMessage string) homeBlockStatus {
	if err != nil {
		msg := errMessage
		if msg == "" {
			msg = "读取失败，可稍后重试"
		}
		return homeBlockStatus{State: "error", Message: &msg}
	}
	if empty {
		return homeBlockStatus{State: "empty"}
	}
	return homeBlockStatus{State: "ok"}
}

func blockState(empty bool, err error) homeBlockStatus {
	return blockStateWithMessage(empty, err, "读取失败，可稍后重试")
}

func jsonMapValue(envelope map[string]any, key string) map[string]any {
	return asMap(envelope[key])
}

func nilIfEmpty(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func nilIfEmptyPtr(value string) *string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return &value
}

func stringPtr(value string) *string {
	return &value
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func contains(values []string, value string) bool {
	for _, item := range values {
		if item == value {
			return true
		}
	}
	return false
}

func ratio4(part, total int) float64 {
	if total <= 0 {
		return 0
	}
	return float64(int64(float64(part)/float64(total)*10000+0.5)) / 10000
}

func round2(value float64) float64 {
	return float64(int64(value*100+func() float64 {
		if value < 0 {
			return -0.5
		}
		return 0.5
	}())) / 100
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

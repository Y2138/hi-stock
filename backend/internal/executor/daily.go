package executor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

var dailyShanghai = time.FixedZone("CST", 8*3600)
var dailyCore = []string{"000001.SH", "000300.SH", "000852.SH", "399006.SZ", "000688.SH"}
var dailyIndices = append(slices.Clone(dailyCore), "000016.SH", "000905.SH", "399001.SZ")
var dailySlots = []string{"10:00", "10:30", "11:00", "11:30", "13:30", "14:00", "14:30", "15:00"}

// NewDailyCollectionHandler runs the legacy daily_market_update without futures or backup writes.
func NewDailyCollectionHandler(store *storage.Store) scheduler.JobHandler {
	return func(ctx context.Context, run int64, input map[string]any) (string, error) {
		return collectDaily(ctx, store, run, input, time.Now(), nil, nil)
	}
}

type dailyTicker struct {
	id                           int64
	code                         string
	stock, day, minute, mirrored bool
}
type dailyGap struct {
	Code    string   `json:"code"`
	Freq    string   `json:"freq"`
	Reason  string   `json:"reason"`
	Missing []string `json:"missing,omitempty"`
}
type dailyBar struct {
	datasource.BarRecord
	raw     *datasource.BarRecord
	rawOnly bool
}
type dailyExisting struct {
	day, raw bool
	slots    uint8
}

func collectDaily(ctx context.Context, store *storage.Store, run int64, input map[string]any, now time.Time, vendor *datasource.HithinkClient, sina *http.Client) (string, error) {
	if input["simulation"] == true {
		return "", errors.New("行情采集不支持模拟写入")
	}
	target, _ := input["target_date"].(string)
	if _, err := time.Parse(time.DateOnly, target); err != nil {
		return "", errors.New("无效行情目标日")
	}
	started := time.Now()
	local := now.In(dailyShanghai)
	today := local.Format(time.DateOnly)
	if target > today {
		return "", errors.New("不能采集未来行情")
	}
	var open bool
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT is_open FROM market_trading_day WHERE trade_date=?`, target).Scan(&open); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("目标日 %s 缺少交易日历，不推测开市", target)
		}
		return "", err
	}
	if !open {
		return fmt.Sprintf("%s 为已确认休市日，未采集或发布就绪。", target), nil
	}
	current := target == today
	if current && local.Hour()*60+local.Minute() < 15*60+30 {
		return "", errors.New("收盘行情须于北京时间 15:30 后采集")
	}
	scope, err := dailyScope(ctx, store)
	if err != nil {
		return "", err
	}
	before, err := readDailyExisting(ctx, store, target)
	if err != nil {
		return "", err
	}
	gaps := []dailyGap{}
	dayScope, minuteScope := []string{}, []string{}
	var dayWork, minuteWork []dailyTicker
	var stockScope, boardScope int
	for _, s := range scope {
		if s.day {
			dayScope = append(dayScope, s.code)
			if s.stock {
				stockScope++
			} else if !slices.Contains(dailyIndices, s.code) {
				boardScope++
			}
		}
		if s.minute {
			minuteScope = append(minuteScope, s.code)
		}
		if !s.mirrored {
			if s.day {
				gaps = append(gaps, dailyGap{s.code, "day", "标的目录缺失或双引擎标的 ID 不一致", nil})
			}
			if s.minute {
				gaps = append(gaps, dailyGap{s.code, "30m", "标的目录缺失或双引擎标的 ID 不一致", nil})
			}
			continue
		}
		b := before[s.id]
		if s.day && (!b.day || s.stock && !b.raw) {
			dayWork = append(dayWork, s)
		}
		if s.minute && b.slots != 255 {
			minuteWork = append(minuteWork, s)
		}
	}
	if stockScope == 0 {
		gaps = append(gaps, dailyGap{"*", "day", "股票采集目录为空", nil})
	}
	if boardScope == 0 {
		gaps = append(gaps, dailyGap{"*", "day", "板块采集目录为空", nil})
	}
	var vendorErr error
	if len(dayWork) > 0 && vendor == nil {
		vendor, vendorErr = datasource.NewHithinkClientFromStore(ctx, store)
	}
	snapshots := map[string]datasource.BarRecord{}
	snapshotErrors := map[string]error{}
	if current && vendor != nil {
		for _, stock := range []bool{true, false} {
			var codes []string
			for _, s := range dayWork {
				if s.stock == stock {
					codes = append(codes, s.code)
				}
			}
			for group := range slices.Chunk(codes, 200) {
				batch, e := vendor.FetchCollectionSnapshot(ctx, group, stock, target, now.Add(time.Since(started)))
				for _, code := range group {
					if b, ok := batch[code]; ok {
						snapshots[code] = b
					} else if e != nil {
						snapshotErrors[code] = e
					}
				}
				if dailyVendorStop(e) {
					vendorErr = e
					break
				}
				if err := ctx.Err(); err != nil {
					return "", err
				}
			}
			if vendorErr != nil {
				break
			}
		}
	}
	var dayBars, minuteBars []dailyBar
	// ponytail: bounded per-code repair; use an authenticated bulk-history reader if a large target-day gap must be filled quickly.
	pointBudget := 200
	// Core facts before wide stock/board repairs on incomplete or historical targets.
	slices.SortStableFunc(dayWork, func(a, b dailyTicker) int {
		rank := func(s dailyTicker) int {
			if slices.Contains(dailyCore, s.code) {
				return 0
			}
			if slices.Contains(dailyIndices, s.code) {
				return 1
			}
			return 2
		}
		return rank(a) - rank(b)
	})
	for _, s := range dayWork {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		existing := before[s.id]
		main, hasSnapshot := snapshots[s.code]
		var raw *datasource.BarRecord
		var mainErr, rawErr error
		if hasSnapshot && s.stock {
			// A verified same-day closing snapshot is raw; on the current forward anchor only, the prices coincide.
			r := main
			raw = &r
			main.Adjustment = "forward"
		}
		if !hasSnapshot {
			fetch := func(adjust string) (datasource.BarRecord, error) {
				if vendorErr != nil {
					return datasource.BarRecord{}, vendorErr
				}
				if pointBudget == 0 {
					return datasource.BarRecord{}, errors.New("本轮历史点补已达到 200 次上限，保留待补")
				}
				pointBudget--
				b, e := vendor.FetchCollectionDay(ctx, s.code, target, s.stock, adjust)
				if dailyVendorStop(e) {
					vendorErr = e
				}
				return b, e
			}
			if !existing.day {
				main, mainErr = fetch("forward")
			}
			if s.stock && !existing.raw {
				var r datasource.BarRecord
				r, rawErr = fetch("none")
				if rawErr == nil {
					raw = &r
				}
			}
		}
		if mainErr != nil {
			reason := fmt.Sprintf("上游历史日线不可用：%v", mainErr)
			if e := snapshotErrors[s.code]; e != nil {
				reason = fmt.Sprintf("上游快照不可用：%v；%s", e, reason)
			}
			gaps = append(gaps, dailyGap{s.code, "day", reason, nil})
		}
		if rawErr != nil {
			gaps = append(gaps, dailyGap{s.code, "day", fmt.Sprintf("上游未复权日线不可用：%v", rawErr), nil})
		}
		if !existing.day && mainErr == nil {
			main.InstrumentID = s.id
			if raw != nil {
				main.PrevClose = raw.PrevClose
			} else if s.stock {
				// A forward-price response cannot attest to the exchange's raw reference.
				main.PrevClose = nil
			}
			dayBars = append(dayBars, dailyBar{BarRecord: main, raw: raw})
		} else if raw != nil && existing.day {
			raw.InstrumentID = s.id
			dayBars = append(dayBars, dailyBar{BarRecord: *raw, raw: raw, rawOnly: true})
		}
	}
	for _, s := range minuteWork {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		bars, e := datasource.FetchSina30mBars(ctx, sina, s.code, 240)
		mask := before[s.id].slots
		for _, b := range bars {
			at, e := time.Parse(time.RFC3339, b.BarTime)
			if e != nil || at.In(dailyShanghai).Format(time.DateOnly) != target || b.BarDate != target || !dailyOHLC(b) {
				continue
			}
			slot := dailySlot(at)
			if slot == 0 || mask&slot != 0 {
				continue
			}
			b.InstrumentID = s.id
			b.VolumeUnit = "股"
			if b.Volume != nil && (*b.Volume < 0 || math.IsNaN(*b.Volume) || math.IsInf(*b.Volume, 0)) {
				b.Volume = nil
			}
			minuteBars = append(minuteBars, dailyBar{BarRecord: b})
			mask |= slot
		}
		if mask != 255 {
			missing := []string{}
			for i, t := range dailySlots {
				if mask&(1<<i) == 0 {
					missing = append(missing, t)
				}
			}
			reason := "目标日 30 分钟线缺段（新浪仅提供近期窗口）"
			if e != nil {
				reason = "新浪上游不可用：" + e.Error()
			}
			gaps = append(gaps, dailyGap{s.code, "30m", reason, missing})
		}
	}
	dayCount, minuteCount, err := storeDailyBars(ctx, store, dayBars, minuteBars, now)
	if err != nil {
		return "", err
	}
	after, err := readDailyExisting(ctx, store, target)
	if err != nil {
		return "", err
	}
	fetchID, err := recordDailyCollection(ctx, store, run, target, now, dayScope, minuteScope, dayCount, minuteCount, gaps)
	if err != nil {
		return "", err
	}
	facts, stockHave, stockTotal, err := publishDailyCoverage(ctx, store, scope, after, target, run)
	if err != nil {
		return "", err
	}
	minuteHave, dayHave := 0, 0
	anyMinute := false
	for _, s := range scope {
		if !s.mirrored {
			continue
		}
		if s.day && after[s.id].day {
			dayHave++
		}
		if s.minute {
			anyMinute = anyMinute || after[s.id].slots != 0
			if after[s.id].slots == 255 {
				minuteHave++
			}
		}
	}
	report := fmt.Sprintf("%s 行情采集：日线写入/补原价 %d 行，覆盖 %d/%d；30 分钟线写入 %d 行，完整 %d/%d；五指数 %d/5，沪深个股 %d/%d，缺口 %d 项（采集记录 #%d）。", target, dayCount, dayHave, len(dayScope), minuteCount, minuteHave, len(minuteScope), facts, stockHave, stockTotal, len(gaps), fetchID)
	if len(gaps) == 0 {
		return report, nil
	}
	reason := fmt.Sprintf("%d 项行情缺口；采集记录 #%d（例如 %s %s：%s）", len(gaps), fetchID, gaps[0].Code, gaps[0].Freq, gaps[0].Reason)
	if dayHave == 0 && !anyMinute {
		return report, errors.New(reason)
	}
	if facts == len(dailyCore) && stockTotal > 0 && 100*stockHave >= 95*stockTotal && boardScope > 0 {
		return report, nil
	}
	return report, scheduler.PartialResult(reason)
}

func dailyVendorStop(err error) bool {
	if err == nil {
		return false
	}
	var env *datasource.HithinkEnvelopeError
	if errors.As(err, &env) && env.Code == 4001 {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "HTTP 429") || strings.Contains(s, "HTTP 401") || strings.Contains(s, "HTTP 403")
}

func dailySlot(at time.Time) uint8 {
	at = at.In(dailyShanghai)
	if at.Second() != 0 || at.Nanosecond() != 0 {
		return 0
	}
	if i := slices.Index(dailySlots, at.Format("15:04")); i >= 0 {
		return 1 << i
	}
	return 0
}

func dailyOHLC(b datasource.BarRecord) bool {
	return b.Low > 0 && b.Low <= min(b.Open, b.Close) && b.High >= max(b.Open, b.Close) && !math.IsInf(b.High, 0)
}

package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

const csi300Code = "000300.SH"

var valueBoards = []string{"881145.TI", "881146.TI", "881148.TI", "881155.TI", "881156.TI", "884154.TI", "884268.TI", csi300Code}
var valueStockCode = regexp.MustCompile(`^(600|601|603|605|000|001|002|003)[0-9]{3}\.(SH|SZ)$`)

type valueGap struct {
	Code   string `json:"code"`
	Domain string `json:"domain"`
	Reason string `json:"reason"`
}
type valueCandidate struct {
	ID       int64
	Code     string
	CSI      bool
	Turnover float64
	Count    int
}

func NewValueCandidateHandler(store *storage.Store) scheduler.JobHandler {
	return func(ctx context.Context, run int64, input map[string]any) (string, error) {
		if input["simulation"] == true {
			return "", errors.New("价值候选同步不支持模拟写入")
		}
		target, _ := input["target_date"].(string)
		now := time.Now()
		if target != now.In(time.FixedZone("CST", 8*3600)).Format(time.DateOnly) {
			return "", errors.New("成分与当前估值接口不支持历史或未来日期同步")
		}
		client, err := datasource.NewHithinkClientFromStore(ctx, store)
		if err != nil {
			return "", err
		}
		return syncValueCandidates(ctx, store, client, run, target, now)
	}
}

func valueUniverse(ctx context.Context, store *storage.Store, target string) ([]valueCandidate, []valueGap, error) {
	db := store.OLAP.DB
	rows, err := store.OLTP.Reader.QueryContext(ctx, `SELECT id,code,name FROM market_instrument WHERE kind='stock' AND lifecycle_status='active' ORDER BY code`)
	if err != nil {
		return nil, nil, err
	}
	ids := map[int64]string{}
	for rows.Next() {
		var id int64
		var code, name string
		if err := rows.Scan(&id, &code, &name); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if valueStockCode.MatchString(code) && !strings.HasPrefix(strings.TrimPrefix(strings.ToUpper(name), "*"), "ST") {
			ids[id] = code
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	candidates := map[int64]valueCandidate{}
	var gaps []valueGap
	for _, board := range valueBoards {
		var boardID int64
		err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT id FROM market_instrument WHERE code=?`, board).Scan(&boardID)
		if err == sql.ErrNoRows {
			gaps = append(gaps, valueGap{board, "membership", "缺少板块身份"})
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		rows, err := db.QueryContext(ctx, `SELECT DISTINCT member_instrument_id FROM market_board_membership WHERE board_instrument_id=? AND effective_from<=CAST(? AS DATE) AND (effective_to IS NULL OR effective_to>CAST(? AS DATE))`, boardID, target, target)
		if err != nil {
			return nil, nil, err
		}
		n := 0
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, nil, err
			}
			n++
			if code, ok := ids[id]; ok {
				c := candidates[id]
				c.ID = id
				c.Code = code
				c.CSI = c.CSI || board == csi300Code
				candidates[id] = c
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, nil, err
		}
		if n == 0 {
			gaps = append(gaps, valueGap{board, "membership", "目标日无已知成分"})
		}
	}
	out := make([]valueCandidate, 0, len(candidates))
	for _, c := range candidates {
		err := db.QueryRowContext(ctx, `SELECT coalesce(median(turnover),0),count(*) FROM (SELECT turnover FROM market_bar WHERE instrument_id=? AND freq='day' AND bar_date<=CAST(? AS DATE) AND turnover>0 ORDER BY bar_date DESC LIMIT 60)`, c.ID, target).Scan(&c.Turnover, &c.Count)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out, gaps, nil
}
func formalValueCount(candidates []valueCandidate) int {
	var turnovers []float64
	for _, c := range candidates {
		if !c.CSI && c.Count >= 60 {
			turnovers = append(turnovers, c.Turnover)
		}
	}
	sort.Float64s(turnovers)
	threshold := 150e6
	if len(turnovers) > 0 {
		threshold = max(threshold, turnovers[(len(turnovers)-1)/2])
	}
	n := 0
	for _, c := range candidates {
		if c.CSI || c.Count >= 60 && c.Turnover >= threshold {
			n++
		}
	}
	return n
}

func syncValueCandidates(ctx context.Context, store *storage.Store, client *datasource.HithinkClient, run int64, target string, now time.Time) (string, error) {
	date, err := time.Parse(time.DateOnly, target)
	if err != nil {
		return "", err
	}
	if target != now.In(time.FixedZone("CST", 8*3600)).Format(time.DateOnly) {
		return "", errors.New("价值候选必须按当前来源日期同步")
	}
	db := store.OLAP.DB
	ts := now.UTC().Format(time.RFC3339Nano)
	gaps := []valueGap{}
	limited := false
	add := func(code, domain string, err error) {
		gaps = append(gaps, valueGap{code, domain, err.Error()})
		s := strings.ToLower(err.Error())
		limited = limited || strings.Contains(s, "429") || strings.Contains(s, "4001") || strings.Contains(s, "request limit exceeded")
	}
	// CSI300 is the sole refreshed board; the seven industry memberships are read as of target.
	members, err := client.FetchBoardConstituents(ctx, csi300Code)
	if err == nil && len(members) != 300 {
		err = fmt.Errorf("沪深300成分数 %d 非300，保留已有成分", len(members))
	}
	if err == nil {
		ids, e := storeCatalogIdentities(ctx, store, map[string]datasource.TickerIdentity{csi300Code: {Code: csi300Code, Name: "沪深300", Ticker: "000300", Kind: "index", Exchange: "SH", AssetType: "a-share-index", Currency: "CNY"}}, now)
		if e != nil {
			return "", e
		}
		if e := store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `INSERT INTO market_board(instrument_id,board_type,source,active,created_at,updated_at) VALUES (?,'special','hithink',1,?,?) ON CONFLICT(instrument_id) DO UPDATE SET board_type='special',source='hithink',active=1,updated_at=excluded.updated_at`, ids[csi300Code], ts, ts)
			return e
		}); e != nil {
			return "", e
		}
		_, _, err = storeBoardMembership(ctx, store, run, ids[csi300Code], csi300Code, target, members, time.Now())
	}
	if err != nil {
		add(csi300Code, "membership", err)
	}
	candidates, missing, err := valueUniverse(ctx, store, target)
	if err != nil {
		return "", err
	}
	gaps = append(gaps, missing...)
	if len(candidates) == 0 {
		add("*", "universe", errors.New("没有候选标的"))
	}
	var barDate sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT CAST(max(trade_date) AS VARCHAR) FROM market_trading_day WHERE is_open AND trade_date<=CAST(? AS DATE)`, target).Scan(&barDate); err != nil {
		return "", err
	}
	barN, finN, valN, actionN := 0, 0, 0, 0
	if !barDate.Valid {
		add("*", "daily_bar", errors.New("缺少已确认交易日"))
	} else {
		day, _ := time.Parse(time.DateOnly, barDate.String)
		for _, c := range candidates {
			if limited {
				break
			}
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			count, current, err := valueBarCoverage(ctx, store, c.ID, barDate.String)
			if err != nil {
				return "", err
			}
			if count >= 250 && current {
				continue
			}
			bars, err := client.FetchKline(ctx, c.Code, day.AddDate(0, 0, -400).Format(time.DateOnly), barDate.String, "none")
			if err != nil {
				add(c.Code, "daily_bar", err)
				continue
			}
			for i := range bars {
				bars[i].InstrumentID = c.ID
			}
			n, err := datasource.UpsertBarsToDuckDB(ctx, store.OLAP, bars)
			if err != nil {
				add(c.Code, "daily_bar", err)
				continue
			}
			barN += n
			count, current, err = valueBarCoverage(ctx, store, c.ID, barDate.String)
			if err != nil {
				return "", err
			}
			if count < 250 || !current {
				add(c.Code, "daily_bar", fmt.Errorf("有效日线 %d/250，最新交易日有效=%t", count, current))
			}
		}
	}
	for _, c := range candidates {
		if limited {
			break
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var fresh bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM fundamental_snapshot WHERE instrument_id=? AND source='hithink' AND as_of_date<=CAST(? AS DATE) AND report_period<=as_of_date AND created_at BETWEEN (as_of_date::TIMESTAMP AT TIME ZONE 'Asia/Shanghai') AND ? AND (report_period>=?::DATE OR created_at>=(?::DATE::TIMESTAMP AT TIME ZONE 'Asia/Shanghai')))`, c.ID, target, now, lastCompletedQuarter(date), target).Scan(&fresh); err != nil {
			return "", err
		}
		if fresh {
			continue
		}
		q, err := client.FetchLatestFundamental(ctx, c.Code)
		if err == nil && (q.AsOfDate > target || q.AsOfDate == "" || q.ReportPeriod > q.AsOfDate) {
			err = errors.New("财报时点无效或晚于目标日")
		}
		if err != nil {
			add(c.Code, "fundamental", err)
			continue
		}
		if err := storeValueFundamental(ctx, db, c.ID, q, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			add(c.Code, "fundamental", err)
			continue
		}
		finN++
		if q.Revenue == nil || q.NetProfit == nil || q.OperatingCashflow == nil || q.ROE == nil || q.GrossMargin == nil || q.DebtRatio == nil {
			add(c.Code, "fundamental", errors.New("部分财务字段缺失"))
		}
	}
	// Split only failing non-rate-limited batches to isolate unavailable symbols.
	var valuations func([]valueCandidate)
	valuations = func(batch []valueCandidate) {
		if limited || ctx.Err() != nil {
			return
		}
		codes := make([]string, len(batch))
		for i, c := range batch {
			codes[i] = c.Code
		}
		quotes, err := client.FetchValuations(ctx, codes)
		if err != nil {
			if len(batch) > 1 && !strings.Contains(err.Error(), "429") && !strings.Contains(err.Error(), "4001") {
				mid := len(batch) / 2
				valuations(batch[:mid])
				valuations(batch[mid:])
				return
			}
			add(strings.Join(codes, ","), "valuation", err)
			return
		}
		byCode := map[string]datasource.ValuationQuote{}
		for _, q := range quotes {
			byCode[q.Code] = q
		}
		for _, c := range batch {
			q, ok := byCode[c.Code]
			if !ok || q.AsOfDate == "" || q.AsOfDate > target || barDate.Valid && q.AsOfDate < barDate.String {
				add(c.Code, "valuation", errors.New("缺失或估值来源日期未覆盖目标交易日"))
				continue
			}
			if err := storeValueValuation(ctx, db, c.ID, q, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
				add(c.Code, "valuation", err)
				continue
			}
			valN++
			if q.PeTTM == nil || q.PB == nil || q.PsTTM == nil {
				add(c.Code, "valuation", errors.New("部分估值字段缺失"))
			}
		}
	}
	for i := 0; i < len(candidates) && !limited; i += 100 {
		valuations(candidates[i:min(i+100, len(candidates))])
	}
	for _, c := range candidates {
		if limited {
			break
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		n, err := syncValueActions(ctx, store, client, c, target, now)
		actionN += n
		if err != nil {
			add(c.Code, "corporate_action", err)
		}
	}
	if limited {
		add("*", "provider", errors.New("数据源限流，未完成域待下次补齐"))
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	summary := map[string]any{"pipeline": "value_candidate_sync", "target_date": target, "source_count": len(candidates), "formal_count": formalValueCount(candidates), "bar_synced": barN, "financial_synced": finN, "valuation_synced": valN, "corporate_action_synced": actionN}
	scope, _ := json.Marshal(summary)
	gapJSON, _ := json.Marshal(gaps)
	var id int64
	if err := store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `INSERT INTO market_fetch_run(job_run_id,channel,scope,rows_written,gaps,started_at,finished_at) VALUES (?,'hithink',?,?,?,?,?) RETURNING id`, run, string(scope), barN+finN+valN+actionN, string(gapJSON), ts, time.Now().UTC().Format(time.RFC3339Nano)).Scan(&id)
	}); err != nil {
		return "", err
	}
	summary["fetch_run_id"] = id
	summary["gaps"] = gaps
	summary["note"] = "只同步成分、行情、财报、估值与公司行动；不生成旧排名与策略打分"
	report, _ := json.Marshal(summary)
	if len(gaps) > 0 {
		return string(report), scheduler.PartialResult(fmt.Sprintf("价值候选数据缺口 %d 项", len(gaps)))
	}
	return string(report), nil
}

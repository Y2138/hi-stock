package executor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

var futuresProducts = [...]string{"CU", "AL", "AU", "SC", "LH", "RB", "I", "J", "MA", "TA", "UR", "PP", "LC"}
var futuresContinuousCode = regexp.MustCompile(`^[A-Z]+ZL\.[A-Z0-9]+$`)

const (
	futuresSource = datasource.FuturesSource
	futuresMethod = "source_defined_current"
)

// NewFuturesDailyHandler syncs Fuyao contracts, listings, daily bars, rolls and warehouse warrants.
func NewFuturesDailyHandler(store *storage.Store) scheduler.JobHandler {
	return newFuturesDailyHandler(store, datasource.NewHithinkClientFromStore, time.Now)
}

func newFuturesDailyHandler(store *storage.Store, clientFromStore func(context.Context, *storage.Store) (*datasource.HithinkClient, error), now func() time.Time) scheduler.JobHandler {
	return func(ctx context.Context, _ int64, input map[string]any) (string, error) {
		target, _ := input["target_date"].(string)
		if _, err := time.Parse(time.DateOnly, target); err != nil {
			return "", errors.New("期货日更需要有效目标日")
		}
		if input["simulation"] == true {
			return "", errors.New("期货日更不支持模拟写入")
		}
		today := now().In(time.FixedZone("CST", 8*3600)).Format(time.DateOnly)
		if target > today {
			return "", errors.New("期货日更不能同步未来日期")
		}
		client, err := clientFromStore(ctx, store)
		if err != nil {
			return "", err
		}
		r := futuresRun{store: store, client: client, target: target, historical: target < today}
		return r.sync(ctx)
	}
}

type futuresRun struct {
	store      *storage.Store
	client     *datasource.HithinkClient
	target     string
	historical bool
}

type futuresGap struct {
	Code         string `json:"code,omitempty"`
	Kind         string `json:"kind"`
	Stage        string `json:"stage"`
	Reason       string `json:"reason,omitempty"`
	BusinessCode int    `json:"business_code,omitempty"`
}

func futuresFetchGap(code, stage string, err error) futuresGap {
	gap := futuresGap{Code: code, Kind: "upstream_failed", Stage: stage}
	var envelope *datasource.HithinkEnvelopeError
	var payload *datasource.FuturesDataError
	if errors.As(err, &envelope) {
		gap.BusinessCode = envelope.Code
	} else if errors.As(err, &payload) {
		gap.Kind, gap.Reason = "invalid", payload.Error()
	}
	return gap
}

func (r futuresRun) sync(ctx context.Context) (string, error) {
	excluded, err := r.exclusions(ctx)
	if err != nil {
		return "", fmt.Errorf("读取期货合约剔除名单：%w", err)
	}
	dir, err := r.client.FetchFuturesDirectory(ctx, !r.historical)
	if err != nil {
		gap := futuresFetchGap("", "directory", err)
		if gap.BusinessCode != 0 {
			return "", fmt.Errorf("扶摇期货目录获取失败（业务码 %d）", gap.BusinessCode)
		}
		return "", errors.New("扶摇期货目录获取失败或目录无效")
	}
	var report strings.Builder
	fmt.Fprintf(&report, "期货日更 %s（扶摇）\n\n| 品种 | 日线覆盖 | 主连 | 仓单 | 剔除 | 缺口 |\n| --- | ---: | --- | --- | ---: | ---: |\n", r.target)
	complete, priced := 0, 0
	for _, product := range futuresProducts {
		if err := ctx.Err(); err != nil {
			return report.String(), err
		}
		p, err := r.syncProduct(ctx, product, dir, excluded)
		if err != nil {
			return report.String(), fmt.Errorf("期货 %s 同步覆盖写入失败：%w", product, err)
		}
		if p.written != 0 || p.continuous {
			priced++
		}
		if p.expected != 0 && p.written == p.expected && p.continuousOK && (!r.historical || (p.hasVariety && p.warrant == "ok")) {
			complete++
		}
		continuous := "缺失"
		if p.continuous {
			continuous = "已覆盖"
		}
		fmt.Fprintf(&report, "| %s | %d/%d | %s | %s | %d | %d |\n", product, p.written, p.expected, continuous, p.warrant, p.excluded, p.gaps)
	}
	report.WriteString("\n结算价缺失，不用收盘价代替；仓单原值不作为库存或换算单位。详见逐品种覆盖记录。")
	if priced == 0 {
		return report.String(), errors.New("期货核心行情全部缺失或失败")
	}
	if complete < len(futuresProducts) {
		if priced < len(futuresProducts) {
			return report.String(), scheduler.PartialResult(fmt.Sprintf("期货核心覆盖完整 %d/%d 个品种", complete, len(futuresProducts)))
		}
		fmt.Fprintf(&report, "\n核心覆盖完整 %d/%d 个品种，零星缺口见表。", complete, len(futuresProducts))
	}
	return report.String(), nil
}

type futuresProductCoverage struct {
	expected, written, excluded, gaps    int
	continuous, continuousOK, hasVariety bool
	warrant                              string
}

type futuresCoverage struct {
	dataset, status string
	expected        *int
	written         int
	gaps            any
}

func (r futuresRun) syncProduct(ctx context.Context, product string, dir datasource.FuturesDirectory, excluded map[string]bool) (futuresProductCoverage, error) {
	var p futuresProductCoverage
	variety, hasVariety := dir.Varieties[product]
	ids := make(map[string]int64)
	seen := make(map[string]bool)
	dailyGaps := []futuresGap{}
	for _, row := range dir.Contracts {
		if !row.ActiveOn(product, r.target) || seen[row.Code] {
			continue
		}
		seen[row.Code] = true
		if excluded[row.Code] {
			p.excluded++
			continue
		}
		p.expected++
		id, gap := r.syncContract(ctx, row, product, "listed", variety)
		if id != 0 {
			ids[row.Code] = id
		}
		if gap != nil {
			dailyGaps = append(dailyGaps, *gap)
		} else {
			p.written++
		}
	}
	dailyStatus := "missing"
	if p.written > 0 {
		dailyStatus = "partial"
		if p.written == p.expected {
			dailyStatus = "ok"
		}
	}
	catalogStatus := "missing"
	catalogGaps := []string{}
	if !hasVariety {
		catalogGaps = append(catalogGaps, "品种资料缺失")
	}
	if p.expected == 0 {
		catalogGaps = append(catalogGaps, "无目标日活动合约")
	}
	if len(ids) < p.expected {
		catalogGaps = append(catalogGaps, "部分合约目录写入失败")
	}
	if len(catalogGaps) == 0 {
		catalogStatus = "ok"
	}

	var continuous datasource.FuturesContract
	for _, row := range dir.Continuous {
		if strings.HasPrefix(row.Code, product+"ZL.") && futuresContinuousCode.MatchString(row.Code) {
			continuous = row
			break
		}
	}
	var receiptCode string
	if r.historical && continuous.Code != "" {
		var err error
		receiptCode, err = r.historicalMain(ctx, continuous.Code)
		if err != nil {
			return p, err
		}
	} else if !r.historical {
		for _, row := range dir.Mains {
			if ids[row.Code] != 0 {
				receiptCode = row.Code
				break
			}
		}
	}

	one := 1
	contCoverage := futuresCoverage{"continuous", "missing", &one, 0, []string{"主连清单缺失"}}
	if continuous.Code != "" {
		id, gap := r.syncContract(ctx, continuous, product, "main_continuous", variety)
		if gap == nil {
			p.continuous = true
			contCoverage.status, contCoverage.written = "ok", 1
			contCoverage.gaps = []string{"供应商换月算法未披露；历史成分映射未覆盖"}
			if !r.historical && receiptCode != "" {
				if err := r.storeRoll(ctx, id, ids[receiptCode]); err != nil {
					contCoverage.status, contCoverage.gaps = "partial", []futuresGap{{Code: continuous.Code, Kind: "storage_failed", Stage: "store_mapping"}}
				}
			}
		} else {
			contCoverage.status, contCoverage.gaps = gap.Kind, []futuresGap{*gap}
		}
	}
	warrant := r.syncReceipts(ctx, product, receiptCode)
	p.warrant = warrant.status
	p.gaps = len(dailyGaps) + len(catalogGaps)
	p.continuousOK, p.hasVariety = contCoverage.status == "ok", hasVariety
	if !p.continuousOK {
		p.gaps++
	}
	if p.warrant != "ok" {
		p.gaps++
	}
	if err := ctx.Err(); err != nil {
		return p, err
	}
	return p, r.storeCoverage(ctx, product,
		futuresCoverage{"catalog", catalogStatus, &p.expected, len(ids), catalogGaps},
		futuresCoverage{"daily", dailyStatus, &p.expected, p.written, dailyGaps},
		contCoverage, warrant,
		futuresCoverage{"settlement", "unsupported", &p.expected, 0, []string{"日K接口不提供结算价；未用收盘替代"}},
		futuresCoverage{"inventory", "unsupported", nil, 0, []string{"本接口无总库存；仓单不作库存"}},
	)
}

func (r futuresRun) syncContract(ctx context.Context, row datasource.FuturesContract, product, kind string, variety datasource.FuturesVariety) (int64, *futuresGap) {
	id, err := r.storeContract(ctx, row, product, kind, variety)
	if err != nil {
		return 0, &futuresGap{Code: row.Code, Kind: "storage_failed", Stage: "catalog"}
	}
	bar, err := r.client.FetchFuturesDailyBar(ctx, row.Code, r.target)
	if err != nil {
		gap := futuresFetchGap(row.Code, "fetch", err)
		return id, &gap
	}
	if bar == nil {
		return id, &futuresGap{Code: row.Code, Kind: "missing", Stage: "fetch", Reason: "三次请求仍无目标日日线"}
	}
	if err := r.storeBar(ctx, id, bar, kind == "listed"); err != nil {
		return id, &futuresGap{Code: row.Code, Kind: "storage_failed", Stage: "store_bar"}
	}
	return id, nil
}

func (r futuresRun) syncReceipts(ctx context.Context, product, code string) futuresCoverage {
	out := futuresCoverage{dataset: "warehouse_warrant", status: "missing"}
	if r.historical {
		var n int
		err := r.store.OLTP.Reader.QueryRowContext(ctx, `SELECT count(*) FROM futures_receipt_observation
			WHERE product_code=? AND report_date=? AND source=? AND (?='' OR external_code=?)`, product, r.target, futuresSource, code, code).Scan(&n)
		if err != nil {
			out.status, out.gaps = "storage_failed", []string{"仓单历史查询失败"}
			return out
		}
		if n > 0 {
			out.status, out.written, out.gaps = "ok", n, []string{"复用库内目标日仓单"}
			return out
		}
	}
	if code == "" {
		out.gaps = []string{"目标日缺可核主力合约映射，仓单待补"}
		return out
	}
	receipts, err := r.client.FetchFuturesReceipts(ctx, code, r.target)
	if err != nil {
		gap := futuresFetchGap(code, "warehouse_warrant", err)
		out.status, out.gaps = gap.Kind, []futuresGap{gap}
		return out
	}
	if len(receipts) == 0 {
		out.gaps = []string{"上游没有返回目标日仓单"}
		return out
	}
	if err := r.storeReceipts(ctx, product, code, receipts); err != nil {
		out.status, out.gaps = "storage_failed", []string{"仓单写入失败"}
		return out
	}
	out.status, out.written, out.gaps = "ok", len(receipts), []string{"原始数量单位未披露，不作换算"}
	return out
}

func (r futuresRun) exclusions(ctx context.Context) (map[string]bool, error) {
	rows, err := r.store.OLTP.Reader.QueryContext(ctx, `SELECT code FROM market_futures_contract_exclusion`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	excluded := make(map[string]bool)
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, err
		}
		excluded[strings.ToUpper(strings.TrimSpace(code))] = true
	}
	return excluded, rows.Err()
}

func (r futuresRun) historicalMain(ctx context.Context, continuous string) (string, error) {
	var code string
	err := r.store.OLTP.Reader.QueryRowContext(ctx, `SELECT u.code FROM market_futures_roll roll
		JOIN market_instrument c ON c.id=roll.continuous_instrument_id
		JOIN market_instrument u ON u.id=roll.underlying_instrument_id
		WHERE c.code=? AND roll.trade_date=? AND roll.method_code=? AND roll.source=?`, continuous, r.target, futuresMethod, futuresSource).Scan(&code)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return code, err
}

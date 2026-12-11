package executor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"hi-stock/backend/internal/datasource"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

// NewMarketStructureHandler syncs the daily limit pools, ladder and dragon-tiger boards.
func NewMarketStructureHandler(store *storage.Store) scheduler.JobHandler {
	return newMarketStructureHandler(store, datasource.NewHithinkClientFromStore)
}

func newMarketStructureHandler(store *storage.Store, clientFromStore func(context.Context, *storage.Store) (*datasource.HithinkClient, error)) scheduler.JobHandler {
	return func(ctx context.Context, runID int64, input map[string]any) (string, error) {
		date, _ := input["target_date"].(string)
		if _, err := time.Parse(time.DateOnly, date); err != nil {
			return "", errors.New("市场结构同步需要有效目标日")
		}
		if input["simulation"] == true {
			return "", errors.New("市场结构同步不支持模拟写入")
		}
		client, err := clientFromStore(ctx, store)
		if err != nil {
			return "", err
		}
		r := structureRun{store: store, client: client, date: date, jobRunID: runID}
		return r.sync(ctx)
	}
}

type structureRun struct {
	store    *storage.Store
	client   *datasource.HithinkClient
	date     string
	jobRunID int64
}

type structureProgress struct {
	completed, rows int
	total           *int
	sourceTime      time.Time
}

type structureDataset struct {
	name, kind string
}

func (r structureRun) sync(ctx context.Context) (string, error) {
	datasets := []structureDataset{
		{"limit_up", "up"}, {"limit_down", "down"}, {"limit_break", "break"}, {"limit_ladder", ""},
		{"dragon_tiger_all", "all"}, {"dragon_tiger_org", "org"}, {"dragon_tiger_hot_money", "hot_money"},
	}
	var report strings.Builder
	fmt.Fprintf(&report, "市场结构同步 %s（扶摇）\n\n| 数据集 | 状态 | 记录 | 已完成页 | 缺口 |\n| --- | --- | ---: | ---: | --- |\n", r.date)
	complete, usable := 0, 0
	for _, dataset := range datasets {
		if err := ctx.Err(); err != nil {
			return report.String(), err
		}
		id, err := r.startCoverage(ctx, dataset.name)
		if err != nil {
			return report.String(), fmt.Errorf("记录市场结构同步开始状态（%s）：%w", dataset.name, err)
		}
		var p structureProgress
		switch {
		case dataset.name == "limit_ladder":
			p, err = r.syncLadder(ctx)
		case strings.HasPrefix(dataset.name, "limit_"):
			p, err = r.syncLimit(ctx, dataset.kind)
		default:
			p, err = r.syncDragon(ctx, dataset.kind)
		}
		status, reason := "success", ""
		if err == nil {
			complete++
			usable++
		} else {
			status, reason = "failed", err.Error()
			if p.completed > 0 {
				status = "partial"
				usable++
			}
		}
		if err := r.finishCoverage(ctx, id, p, status, reason); err != nil {
			return report.String(), fmt.Errorf("记录市场结构同步终态（%s）：%w", dataset.name, err)
		}
		fmt.Fprintf(&report, "| %s | %s | %d | %d | %s |\n", dataset.name, status, p.rows, p.completed, reason)
	}
	if err := ctx.Err(); err != nil {
		return report.String(), err
	}
	if usable == 0 {
		return report.String(), fmt.Errorf("市场结构数据集全部失败（%d 项）", len(datasets))
	}
	if complete < len(datasets) {
		return report.String(), scheduler.PartialResult(fmt.Sprintf("市场结构数据集完整 %d/%d", complete, len(datasets)))
	}
	return report.String(), nil
}

func (r structureRun) syncLimit(ctx context.Context, kind string) (structureProgress, error) {
	var p structureProgress
	seen := make(map[string]bool)
	totalRows := 0
	for page := 1; ; page++ {
		data, err := r.client.FetchStructureLimitPage(ctx, kind, r.date, page)
		if err != nil {
			return p, err
		}
		if page == 1 {
			p.total = &data.Pages
			totalRows = data.Total
		}
		final := page >= data.Pages
		newCount := p.rows + len(data.Items)
		if *p.total != data.Pages || totalRows != data.Total || newCount > totalRows ||
			(final && newCount != totalRows) || (!final && (len(data.Items) == 0 || newCount == totalRows)) {
			return p, errors.New("扶摇涨跌停分页总数不一致")
		}
		for _, row := range data.Items {
			code := structureStockCode(row)
			if code == "" || seen[code] {
				return p, errors.New("扶摇涨跌停股票代码无效或分页重复")
			}
			seen[code] = true
		}
		if err := r.storeLimitPage(ctx, kind, data); err != nil {
			return p, errors.New("涨跌停记录写入失败")
		}
		p.rows, p.sourceTime = newCount, data.SourceTime
		if data.Pages > 0 {
			p.completed++
		}
		if final {
			return p, nil
		}
	}
}

func (r structureRun) syncLadder(ctx context.Context) (structureProgress, error) {
	one := 1
	p := structureProgress{total: &one}
	data, err := r.client.FetchStructureLadder(ctx, r.date)
	if err != nil {
		return p, err
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return p, errors.New("连板天梯编码失败")
	}
	payload, _, err := r.store.Blobs.MaybeOffload(string(raw), storage.DefaultOffloadThreshold)
	if err != nil {
		return p, errors.New("连板天梯存储失败")
	}
	_, err = r.store.OLTP.Writer.ExecContext(ctx, `INSERT INTO market_limit_ladder_snapshot
		(target_date, coverage_start, coverage_end, ladder, source_sha256, fetched_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (target_date, source_sha256) DO NOTHING`, r.date, data.StartDate, data.EndDate, payload, structureHash(raw), structureNow())
	if err != nil {
		return p, errors.New("连板天梯记录写入失败")
	}
	p.completed, p.rows, p.sourceTime = 1, len(data.Items), data.SourceTime
	return p, nil
}

func (r structureRun) syncDragon(ctx context.Context, kind string) (structureProgress, error) {
	one := 1
	p := structureProgress{total: &one}
	stamp, rows, err := r.client.FetchStructureDragonTiger(ctx, kind, r.date)
	if err != nil {
		return p, err
	}
	for _, row := range rows {
		if len(row) == 0 {
			return p, errors.New("扶摇龙虎榜记录无效")
		}
	}
	n, err := r.storeDragon(ctx, kind, stamp, rows)
	if err != nil {
		return p, errors.New("龙虎榜记录写入失败")
	}
	p.completed, p.rows, p.sourceTime = 1, n, stamp
	return p, nil
}

func (r structureRun) startCoverage(ctx context.Context, dataset string) (int64, error) {
	var id int64
	var runID any
	if r.jobRunID > 0 {
		runID = r.jobRunID
	}
	now := structureNow()
	err := r.store.OLTP.Writer.QueryRowContext(ctx, `INSERT INTO market_special_sync_run
		(job_run_id, dataset, target_date, status, completed_pages, row_count, gaps, started_at, created_at)
		VALUES (?, ?, ?, 'running', 0, 0, '[]', ?, ?)
		ON CONFLICT (job_run_id, dataset) WHERE job_run_id IS NOT NULL DO UPDATE SET target_date=excluded.target_date,
		status='running', completed_pages=0, total_pages=NULL, row_count=0, gaps='[]', source_time=NULL,
		started_at=excluded.started_at, finished_at=NULL RETURNING id`, runID, dataset, r.date, now, now).Scan(&id)
	return id, err
}

func (r structureRun) finishCoverage(ctx context.Context, id int64, p structureProgress, status, reason string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	gaps := []map[string]any{}
	if reason != "" {
		gaps = append(gaps, map[string]any{"page": p.completed + 1, "reason": reason})
	}
	payload, _ := json.Marshal(gaps)
	var stamp sql.NullString
	if !p.sourceTime.IsZero() {
		stamp = sql.NullString{String: p.sourceTime.Format(time.RFC3339Nano), Valid: true}
	}
	_, err := r.store.OLTP.Writer.ExecContext(ctx, `UPDATE market_special_sync_run SET status=?, completed_pages=?,
		total_pages=?, row_count=?, gaps=?, source_time=?, finished_at=? WHERE id=?`, status, p.completed, p.total, p.rows, string(payload), stamp, structureNow(), id)
	return err
}

func structureNow() string { return time.Now().UTC().Format(time.RFC3339Nano) }
